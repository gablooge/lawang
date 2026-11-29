package slack

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/vault"
)

// TokenField is the one field of a vault.Credential this provider reads: the workspace's bot
// token (xoxb-...), which is what "lawang connect slack" stores from LAWANG_CONNECT_TOKEN.
const TokenField = "token"

// registrationRateKey is the rate limiter's bucket for auth.test. The limiter is keyed by team id,
// and a registration does not know its team id until auth.test has answered, so it spends a bucket
// of its own. No team id can collide with it: validID admits uppercase letters and digits only.
const registrationRateKey = "auth.test"

// badCredential is every error code with which auth.test refuses the token itself
// (https://docs.slack.dev/reference/methods/auth.test/). A token in any of these states is the
// operator's to replace, so they are provider.ErrBadCredential and not an outage.
var badCredential = map[string]bool{
	"not_authed":             true,
	"invalid_auth":           true,
	"account_inactive":       true,
	"token_revoked":          true,
	"token_expired":          true,
	"not_allowed_token_type": true,
}

var _ provider.Registrar = (*Provider)(nil)

// VaultTokens is the Tokens a deployment hands New: each tenant's bot token, fetched from the vault
// it was stored in when the connection was completed.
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

// Register records the one Slack workspace the tenant's bot token belongs to (B19, ADR 20).
//
// **Lawang registers nothing at Slack.** The Events API subscription (the request URL and the
// events the app receives) is the Slack app's own configuration, set once in Slack's dashboard
// for the one app a deployment serves (ADR 19 decision 2), and installing the app in a workspace is
// what makes that workspace send events. So registering a workspace for a tenant means one thing:
// proving which workspace the tenant's token is for, and writing the row that routes that
// workspace's deliveries to the tenant.
//
// **The team id comes from Slack, never from the operator.** auth.test is called with the tenant's
// own token, and the team id it answers is the row's workspace. A tenant can therefore only ever
// register a workspace it holds a working token for; naming another tenant's team id is not
// something this API takes. And a workspace another tenant already holds is refused by the table
// (hub.ErrWorkspaceHeld), because two tenants on one workspace through the one app would both
// verify every delivery from it and every delivery would be parked
// (https://github.com/gablooge/lawang/issues/19#issuecomment-7250918257).
//
// existing is not needed: the row is keyed by the team id, so registering the same workspace again
// updates it in place, and a token for another workspace returns that workspace's row, which the
// caller writes and then removes the old one (Deregister removes nothing at Slack).
//
// The refusals: a credential with no token is provider.ErrBadCredential, and so is a token
// auth.test refuses; a deployment with no signing secret is provider.ErrNotConfigured, because the
// row's secret is the app's signing secret and an empty one verifies nothing; an org-wide
// Enterprise Grid install is refused as unsupported, because its events name each workspace's own
// team id and not the one auth.test answers.
func (p *Provider) Register(ctx context.Context, t tenancy.ID, cred provider.Credential, _ []provider.Subscription) ([]provider.Subscription, error) {
	if _, err := tenancy.Parse(t.String()); err != nil {
		return nil, fmt.Errorf("%w: tenant: %w", ErrBadRegistration, err)
	}
	c, ok := cred.(vault.Credential)
	if !ok {
		return nil, fmt.Errorf("%w: slack takes a vault credential", provider.ErrBadCredential)
	}
	token, err := c.Field(TokenField)
	if err != nil {
		return nil, fmt.Errorf("%w: slack needs the field %q", provider.ErrBadCredential, TokenField)
	}
	if len(p.signingSecret) == 0 {
		return nil, fmt.Errorf("%w: Slack's deliveries are verified with the app's signing secret, and LAWANG_SLACK_SIGNING_SECRET is not set", provider.ErrNotConfigured)
	}
	who, err := p.api.authTest(ctx, token)
	if err != nil {
		return nil, err
	}
	if who.EnterpriseInstall {
		return nil, fmt.Errorf("%w: an org-wide Enterprise Grid install is not supported: install the app in each workspace instead", provider.ErrBadCredential)
	}
	sub, err := SubscriptionFor(t, who.TeamID, p.signingSecret)
	if err != nil {
		// auth.test answered ok without a team id this package can use.
		return nil, fmt.Errorf("%w: auth.test did not name a workspace: %w", ErrAPI, err)
	}
	return []provider.Subscription{sub}, nil
}

// Renew returns s. A Slack workspace's events neither lapse nor can be deleted one subscription at
// a time: the Events API subscription is the app's, and it stops only when the app is uninstalled
// from the workspace, which revokes the token as well and is not something a renewal can undo.
// Register leaves RenewAt zero, so the renewal sweep never asks; this answers if anything does.
func (p *Provider) Renew(_ context.Context, s provider.Subscription) (provider.Subscription, error) {
	return s, nil
}

// Deregister removes nothing at Slack, for the reason Register registers nothing there: the
// workspace's events are the app's, and only uninstalling the app from the workspace stops them.
// The caller deletes the row afterwards, so a workspace whose connection was deleted while the app
// is still installed goes on sending events, and each of them is parked as unowned: an operator who
// deletes a Slack connection uninstalls the app from that workspace too (ADR 20 says so, and the
// operator API cannot do it for them). This checks only that s is a Slack subscription for a
// workspace; the operator API hands it rows that carry the resource, not always the workspace.
func (p *Provider) Deregister(_ context.Context, s provider.Subscription) error {
	if s.Provider != Key || !validID(s.Resource) {
		return fmt.Errorf("%w: not a Slack subscription for a workspace", ErrBadRegistration)
	}
	return nil
}

// identity is the part of auth.test's answer this package reads.
type identity struct {
	TeamID            string `json:"team_id"`
	EnterpriseInstall bool   `json:"is_enterprise_install"`
}

// authTest asks Slack which workspace token belongs to
// (https://docs.slack.dev/reference/methods/auth.test/).
func (a *api) authTest(ctx context.Context, token string) (identity, error) {
	var who identity
	err := a.call(ctx, registrationRateKey, token, "auth.test", url.Values{}, &who)
	var code errorCodeErr
	if errors.As(err, &code) && badCredential[string(code)] {
		return identity{}, fmt.Errorf("%w: %w", provider.ErrBadCredential, err)
	}
	return who, err
}
