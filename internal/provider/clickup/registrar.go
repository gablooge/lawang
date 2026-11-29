package clickup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/vault"
)

// TokenField is the one field of a vault.Credential this provider reads: the tenant's ClickUp API
// token (https://developer.clickup.com/docs/authentication), which is what "lawang connect
// clickup" stores.
const TokenField = "token"

// DefaultCleanupTimeout bounds the whole of a failed registration's cleanup. At the rate limiter's pace,
// an empty bucket refills one token every 0.6 seconds, so a minute deletes about 100 webhooks,
// which is maxTeams.
const DefaultCleanupTimeout = 60 * time.Second

// DefaultRecheckEvery is how often the renewal sweep checks each ClickUp webhook when
// Options.RecheckEvery is zero: once a day, one request per workspace per tenant.
const DefaultRecheckEvery = 24 * time.Hour

// maxTeams bounds how many workspaces one token may cover. A ClickUp account is in a handful of
// workspaces; an answer naming more is not one this registrar will create webhooks for one by one.
const maxTeams = 100

var _ provider.Registrar = (*Provider)(nil)

// VaultTokens is the Tokens a deployment hands New: each tenant's token, fetched from the vault
// it was stored in when the connection was completed. It is the only adapter between the two,
// so the field name is written once, here.
func VaultTokens(v vault.Vault) Tokens { return vaultTokens{v: v} }

type vaultTokens struct{ v vault.Vault }

func (vt vaultTokens) Token(ctx context.Context, t tenancy.ID) (string, error) {
	c, err := vt.v.Fetch(ctx, t, Key)
	if errors.Is(err, vault.ErrNotFound) {
		return "", ErrNoToken
	}
	if err != nil {
		return "", err
	}
	tok, err := c.Field(TokenField)
	if err != nil {
		return "", ErrNoToken
	}
	return tok, nil
}

// webhook is the part of ClickUp's answer to Create Webhook and Update Webhook this package reads
// (https://developer.clickup.com/reference/createwebhook, .../updatewebhook). Both carry the
// webhook's id and its secret.
type webhook struct {
	Webhook struct {
		ID string `json:"id"`
		// Secret is decoded from ClickUp's answer and goes straight into a provider.Subscription,
		// whose printing methods redact it. Nothing encodes this struct.
		Secret string `json:"secret"` //nolint:gosec // G117: a secret on purpose, see above
	} `json:"webhook"`
}

// webhookRequest is the body of Create Webhook and Update Webhook. Status is sent on an update
// only, where ClickUp requires it and where "active" also revives a webhook ClickUp suspended
// after failed deliveries.
type webhookRequest struct {
	Endpoint string   `json:"endpoint"`
	Events   []string `json:"events"`
	Status   string   `json:"status,omitempty"`
}

// Register creates or updates this tenant's ClickUp webhooks, one per workspace the token can see
// (ADR 15 decision 2): at workspace level, with no list, folder or space filter, for the events
// Events names, pointed at the deployment's WebhookEndpoint.
//
// **Update in place.** A workspace that already has a subscription in existing keeps its webhook:
// the registrar updates that webhook (PUT /webhook/{id}) instead of creating a second one, so the
// webhook id, and with it the subscription row, stays what it was, and nothing is left posting
// deliveries for an id no row records. Only when ClickUp no longer has that webhook (404) is a new
// one created. The row it returns then carries the new id, and hub.Subscriptions.Register writes
// it over the old one on (tenant, provider, resource).
//
// **A failure leaves nothing behind that this call created.** Register makes one request per
// workspace, so it can fail halfway, and a webhook created before the failure is one no row would
// record. Those are deleted again before the error is returned. A webhook it only updated is left
// as it is, because its row still records it.
//
// The refusals: a credential with no token is provider.ErrBadCredential, and so is a token ClickUp
// answers 401 or 403 to; a deployment with no WebhookEndpoint is provider.ErrNotConfigured.
func (p *Provider) Register(ctx context.Context, t tenancy.ID, cred provider.Credential, existing []provider.Subscription) ([]provider.Subscription, error) {
	if _, err := tenancy.Parse(t.String()); err != nil {
		return nil, fmt.Errorf("%w: tenant: %w", ErrBadRegistration, err)
	}
	c, ok := cred.(vault.Credential)
	if !ok {
		return nil, fmt.Errorf("%w: clickup takes a vault credential", provider.ErrBadCredential)
	}
	token, err := c.Field(TokenField)
	if err != nil {
		return nil, fmt.Errorf("%w: clickup needs the field %q", provider.ErrBadCredential, TokenField)
	}
	if p.endpoint == "" {
		return nil, fmt.Errorf("%w: ClickUp needs a public URL to post to, and LAWANG_PUBLIC_BASE_URL is not set", provider.ErrNotConfigured)
	}

	teams, err := p.api.teams(ctx, token)
	if err != nil {
		return nil, credentialError(err)
	}
	current := make(map[string]string, len(existing)) // workspace id to webhook id
	for _, s := range existing {
		if s.Provider == Key && s.Tenant == t && validID(s.External) {
			current[s.Resource] = s.External
		}
	}

	var created []string
	out := make([]provider.Subscription, 0, len(teams))
	fail := func(err error) ([]provider.Subscription, error) {
		left := 0
		// One bound for the whole cleanup and not only for each delete, because it runs under the
		// operator API's per-connection lock: a ClickUp that hangs must not hold that lock for
		// one timeout per webhook. A delete the bound cuts off is counted as left, and said.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.cleanup)
		defer cancel()
		for _, id := range created {
			// Every one is tried, on the cleanup's own context: the caller's may be what ran out.
			// A webhook this fails to delete is named nowhere but ClickUp's own list, which is why
			// the error says so.
			derr := p.api.deleteWebhook(cctx, token, id)
			if derr != nil && !errors.Is(derr, ErrNotFound) {
				left++
			}
		}
		if left > 0 {
			return nil, fmt.Errorf("%w (and %d webhooks this call created could not be removed again: check ClickUp's webhook list)", err, left)
		}
		return nil, err
	}
	for _, team := range teams {
		var wh webhook
		id, had := current[team]
		if had {
			wh, err = p.api.updateWebhook(ctx, token, id, p.endpoint)
		}
		if !had || errors.Is(err, ErrNotFound) {
			wh, err = p.api.createWebhook(ctx, token, team, p.endpoint)
			if err == nil && validID(wh.Webhook.ID) {
				created = append(created, wh.Webhook.ID)
			}
		}
		if err != nil {
			return fail(credentialError(err))
		}
		sub, err := SubscriptionFor(t, team, wh.Webhook.ID, []byte(wh.Webhook.Secret))
		if err != nil {
			// ClickUp answered 200 without an id or a secret this package can use.
			return fail(fmt.Errorf("%w: the webhook ClickUp returned for a workspace: %w", ErrAPI, err))
		}
		sub.RenewAt = p.now().Add(p.recheck)
		out = append(out, sub)
	}
	return out, nil
}

// Renew checks the ClickUp webhook s records and brings it back if it is gone. A ClickUp webhook
// does not expire, so there is nothing to extend; what can happen to one is that somebody deletes
// it in ClickUp, or that ClickUp suspends it after deliveries failed, and either way its
// workspace's changes stop arriving with nothing to show for it. So the renewal sweep calls this
// every RecheckEvery (Register sets the first RenewAt), with the tenant's token from Tokens:
//
//   - The webhook is updated in place (PUT /webhook/{id}, the call Register makes for an existing
//     one), which sets the endpoint and the events again and its status to active, so a
//     suspended webhook delivers again. Its id stays the same.
//   - A webhook ClickUp no longer has (404) is created again for the workspace s covers, and the
//     new one is returned, with its new id and secret. The sweep writes it over the row only
//     while the row still records the old one, and deregisters it otherwise.
//
// The refusals are Register's: a token ClickUp refuses is provider.ErrBadCredential, and a
// deployment with no WebhookEndpoint is provider.ErrNotConfigured, because neither call can be
// made without one.
func (p *Provider) Renew(ctx context.Context, s provider.Subscription) (provider.Subscription, error) {
	if s.Provider != Key || !validID(s.External) || !validID(s.Resource) {
		return provider.Subscription{}, fmt.Errorf("%w: not a ClickUp subscription with a workspace and a webhook id", ErrBadRegistration)
	}
	if p.endpoint == "" {
		return provider.Subscription{}, fmt.Errorf("%w: ClickUp needs a public URL to post to, and LAWANG_PUBLIC_BASE_URL is not set", provider.ErrNotConfigured)
	}
	token, err := p.api.tokens.Token(ctx, s.Tenant)
	if err != nil {
		return provider.Subscription{}, err
	}
	wh, err := p.api.updateWebhook(ctx, token, s.External, p.endpoint)
	if errors.Is(err, ErrNotFound) {
		wh, err = p.api.createWebhook(ctx, token, s.Resource, p.endpoint)
	}
	if err != nil {
		return provider.Subscription{}, credentialError(err)
	}
	renewed, err := SubscriptionFor(s.Tenant, s.Resource, wh.Webhook.ID, []byte(wh.Webhook.Secret))
	if err != nil {
		// ClickUp answered 200 without an id or a secret this package can use. A webhook this
		// call created and cannot describe is one no row would record, so it is removed again.
		if wh.Webhook.ID != s.External && validID(wh.Webhook.ID) {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.cleanup)
			defer cancel()
			if derr := p.api.deleteWebhook(cctx, token, wh.Webhook.ID); derr != nil && !errors.Is(derr, ErrNotFound) {
				return provider.Subscription{}, fmt.Errorf("%w: the webhook ClickUp returned for a workspace: %w (and the webhook this call created could not be removed again: check ClickUp's webhook list)", ErrAPI, err)
			}
		}
		return provider.Subscription{}, fmt.Errorf("%w: the webhook ClickUp returned for a workspace: %w", ErrAPI, err)
	}
	renewed.ID = s.ID
	renewed.RenewAt = p.now().Add(p.recheck)
	return renewed, nil
}

// Deregister deletes the ClickUp webhook s records, with the tenant's token from Tokens. A webhook
// ClickUp no longer has is already deregistered, and is not an error.
func (p *Provider) Deregister(ctx context.Context, s provider.Subscription) error {
	if s.Provider != Key || !validID(s.External) {
		return fmt.Errorf("%w: not a ClickUp subscription with a webhook id", ErrBadRegistration)
	}
	token, err := p.api.tokens.Token(ctx, s.Tenant)
	if err != nil {
		return err
	}
	if err := p.api.deleteWebhook(ctx, token, s.External); err != nil && !errors.Is(err, ErrNotFound) {
		return credentialError(err)
	}
	return nil
}

// credentialError turns a 401 or a 403 from ClickUp into provider.ErrBadCredential and leaves
// every other error as it was.
func credentialError(err error) error {
	if errors.Is(err, errUnauthorized) {
		return fmt.Errorf("%w: %w", provider.ErrBadCredential, err)
	}
	return err
}

// teams lists the workspaces the token can see (https://developer.clickup.com/reference/getauthorizedteams),
// each held to the identifier grammar before it reaches a URL or a row.
func (a *api) teams(ctx context.Context, token string) ([]string, error) {
	var answer struct {
		Teams []struct {
			ID string `json:"id"`
		} `json:"teams"`
	}
	if err := a.get(ctx, wait, token, apiPrefix+"/team", nil, &answer); err != nil {
		return nil, err
	}
	if len(answer.Teams) > maxTeams {
		return nil, fmt.Errorf("%w: the token can see more than %d workspaces", ErrAPI, maxTeams)
	}
	ids := make([]string, 0, len(answer.Teams))
	seen := make(map[string]bool, len(answer.Teams))
	for _, tm := range answer.Teams {
		if !validID(tm.ID) || seen[tm.ID] {
			return nil, fmt.Errorf("%w: a workspace id in the answer is missing, repeated or not an identifier", ErrAPI)
		}
		seen[tm.ID] = true
		ids = append(ids, tm.ID)
	}
	return ids, nil
}

func (a *api) createWebhook(ctx context.Context, token, team, endpoint string) (webhook, error) {
	return a.writeWebhook(ctx, token, http.MethodPost, apiPrefix+"/team/"+url.PathEscape(team)+"/webhook",
		webhookRequest{Endpoint: endpoint, Events: Events()})
}

func (a *api) updateWebhook(ctx context.Context, token, id, endpoint string) (webhook, error) {
	return a.writeWebhook(ctx, token, http.MethodPut, apiPrefix+"/webhook/"+url.PathEscape(id),
		webhookRequest{Endpoint: endpoint, Events: Events(), Status: "active"})
}

func (a *api) writeWebhook(ctx context.Context, token, method, path string, req webhookRequest) (webhook, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return webhook{}, fmt.Errorf("%w: the request could not be encoded", ErrAPI)
	}
	var wh webhook
	err = a.do(ctx, wait, token, method, path, nil, body, &wh)
	return wh, err
}

func (a *api) deleteWebhook(ctx context.Context, token, id string) error {
	return a.do(ctx, wait, token, http.MethodDelete, apiPrefix+"/webhook/"+url.PathEscape(id), nil, nil, nil)
}
