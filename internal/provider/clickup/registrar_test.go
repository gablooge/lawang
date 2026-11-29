package clickup_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/vault"
)

const (
	regToken    = "pk_registrar_test_token"
	regEndpoint = "https://lawang.example.com/ingress/clickup"
)

func credential(t *testing.T, fields map[string]string) vault.Credential {
	t.Helper()
	c, err := vault.NewCredential(fields)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// newRegistrar returns a provider pointed at a fake ClickUp on which regToken sees teams, and the
// fake. Its Tokens hands out regToken, which is what Deregister authenticates with.
func newRegistrar(t *testing.T, endpoint string, teams ...string) (*clickup.Provider, *clickuptest.Server) {
	t.Helper()
	fake := clickuptest.New(regToken, teams...)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	p, err := clickup.New(clickup.Options{Tokens: fixedToken(regToken), BaseURL: srv.URL, WebhookEndpoint: endpoint})
	if err != nil {
		t.Fatal(err)
	}
	return p, fake
}

func register(t *testing.T, p *clickup.Provider, existing []provider.Subscription) []provider.Subscription {
	t.Helper()
	subs, err := p.Register(context.Background(), testTenant, credential(t, map[string]string{"token": regToken}), existing)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	return subs
}

// withoutSecrets is what hub.Subscriptions.List hands a registrar: the rows, with no secret.
func withoutSecrets(subs []provider.Subscription) []provider.Subscription {
	out := slices.Clone(subs)
	for i := range out {
		out[i].Secret = nil
	}
	return out
}

func TestRegisterCreatesOneWorkspaceWebhookPerTeam(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001", "9002")
	subs := register(t, p, nil)

	hooks := fake.Webhooks()
	if len(subs) != 2 || len(hooks) != 2 {
		t.Fatalf("got %d subscriptions and %d webhooks, want one of each per team", len(subs), len(hooks))
	}
	for i, s := range subs {
		h := hooks[i]
		want, err := clickup.SubscriptionFor(testTenant, h.Team, h.ID, []byte(h.Secret))
		if err != nil {
			t.Fatal(err)
		}
		// The row is exactly SubscriptionFor's (ADR 15 decision 2), with the webhook's own secret.
		if s.String() != want.String() || string(s.Secret) != h.Secret {
			t.Errorf("subscription %d is %v, want %v with the webhook's secret", i, s, want)
		}
		if h.Endpoint != regEndpoint || !slices.Equal(h.Events, clickup.Events()) {
			t.Errorf("webhook %s points at %q for %v, want %q for %v", h.ID, h.Endpoint, h.Events, regEndpoint, clickup.Events())
		}
	}
}

func TestReRegisteringUpdatesTheWebhookInPlace(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001")
	first := register(t, p, nil)
	second := register(t, p, withoutSecrets(first))

	if n := fake.Count(http.MethodPost, "/api/v2/team/"); n != 1 {
		t.Errorf("%d webhooks were created, want 1: a re-registration updates the one it has", n)
	}
	if n := fake.Count(http.MethodPut, "/api/v2/webhook/"+first[0].External); n != 1 {
		t.Errorf("the existing webhook was updated %d times, want 1", n)
	}
	if len(second) != 1 || second[0].External != first[0].External || second[0].Resource != first[0].Resource {
		t.Errorf("re-registering gave %v, want the same webhook id on the same workspace as %v", second, first)
	}
	if len(second[0].Secret) == 0 || len(fake.Webhooks()) != 1 {
		t.Errorf("the update must carry the webhook's secret and leave one webhook, have %d", len(fake.Webhooks()))
	}
}

func TestAWebhookClickUpLostIsCreatedAgain(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001")
	first := register(t, p, nil)
	fake.Forget(first[0].External)

	second := register(t, p, withoutSecrets(first))
	if len(second) != 1 || second[0].External == first[0].External {
		t.Fatalf("got %v, want a new webhook id once ClickUp no longer has %s", second, first[0].External)
	}
	if hooks := fake.Webhooks(); len(hooks) != 1 || hooks[0].ID != second[0].External {
		t.Errorf("ClickUp holds %v, want exactly the new webhook", hooks)
	}
}

func TestRegisterRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		endpoint string
		cred     provider.Credential
		refuse   string // a path the fake answers 401 for
		want     error
	}{
		{"no token field", regEndpoint, nil, "", provider.ErrBadCredential},
		{"a token ClickUp refuses", regEndpoint, nil, "/api/v2/team", provider.ErrBadCredential},
		{"no public URL", "", nil, "", provider.ErrNotConfigured},
		{"not a vault credential", regEndpoint, "pk_a_string", "", provider.ErrBadCredential},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, fake := newRegistrar(t, tc.endpoint, "9001")
			cred := tc.cred
			switch {
			case tc.name == "no token field":
				cred = credential(t, map[string]string{"client_secret": regToken})
			case cred == nil:
				cred = credential(t, map[string]string{"token": regToken})
			}
			if tc.refuse != "" {
				fake.Refuse(http.MethodGet, tc.refuse, http.StatusUnauthorized)
			}
			_, err := p.Register(context.Background(), testTenant, cred, nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), regToken) {
				t.Errorf("the error carries the token: %v", err)
			}
			if len(fake.Webhooks()) != 0 {
				t.Error("a refused registration left a webhook behind")
			}
		})
	}
}

func TestRegisterRefusesAWorkspaceListItCannotUse(t *testing.T) {
	t.Parallel()
	many := make([]string, 101)
	for i := range many {
		many[i] = fmt.Sprintf("9%03d", i)
	}
	for name, teams := range map[string][]string{
		"more workspaces than it will register": many,
		"a workspace id that is not one":        {"9001", "../9002"},
		"a workspace named twice":               {"9001", "9001"},
		"an empty workspace id":                 {""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, fake := newRegistrar(t, regEndpoint)
			fake.SetTeams(teams...)
			_, err := p.Register(context.Background(), testTenant, credential(t, map[string]string{"token": regToken}), nil)
			if !errors.Is(err, clickup.ErrAPI) {
				t.Errorf("err = %v, want ErrAPI", err)
			}
			if len(fake.Webhooks()) != 0 || fake.Count(http.MethodPost, "/") != 0 {
				t.Error("a webhook was created from an answer that was refused")
			}
		})
	}
}

// TestMoreWorkspacesThanTheBurstAreAllRegistered. The rate limiter refuses hydration above its
// burst, and the registrar shares it, so a registrar that took the same refusal could not connect a
// token with more workspaces than DefaultBurst, and could not clean up after itself either. It
// waits instead, under the default limiter, and spends the same budget.
func TestMoreWorkspacesThanTheBurstAreAllRegistered(t *testing.T) {
	t.Parallel()
	teams := make([]string, clickup.DefaultBurst+2)
	for i := range teams {
		teams[i] = fmt.Sprintf("8%03d", i)
	}
	p, fake := newRegistrar(t, regEndpoint, teams...)
	subs := register(t, p, nil)
	if len(subs) != len(teams) || len(fake.Webhooks()) != len(teams) {
		t.Fatalf("%d subscriptions and %d webhooks for %d workspaces", len(subs), len(fake.Webhooks()), len(teams))
	}
	for _, s := range subs {
		if err := p.Deregister(context.Background(), s); err != nil {
			t.Fatalf("Deregister after the burst is spent: %v", err)
		}
	}
	if len(fake.Webhooks()) != 0 {
		t.Errorf("%d webhooks are left", len(fake.Webhooks()))
	}
}

// TestACleanupAfterTheBurstIsNotRefused is the other half: a registration that fails once the
// bucket is empty still deletes every webhook it created, because the cleanup waits for the
// limiter rather than taking its refusal.
func TestACleanupAfterTheBurstIsNotRefused(t *testing.T) {
	t.Parallel()
	teams := make([]string, clickup.DefaultBurst+2)
	for i := range teams {
		teams[i] = fmt.Sprintf("8%03d", i)
	}
	p, fake := newRegistrar(t, regEndpoint, teams...)
	fake.Refuse(http.MethodPost, "/api/v2/team/"+teams[len(teams)-1]+"/webhook", http.StatusInternalServerError)
	if _, err := p.Register(context.Background(), testTenant, credential(t, map[string]string{"token": regToken}), nil); err == nil ||
		strings.Contains(err.Error(), "could not be removed") {
		t.Fatalf("err = %v, want the refusal and a cleanup that removed everything", err)
	}
	if hooks := fake.Webhooks(); len(hooks) != 0 {
		t.Errorf("%d webhooks are left at ClickUp after the cleanup", len(hooks))
	}
}

// TestTheCleanupOutlivesTheCallersContext. The registration runs under the request's deadline,
// and the failure that most often ends one is that deadline. The cleanup runs on a context of its
// own, so a webhook created before the caller gave up is still deleted.
func TestTheCleanupOutlivesTheCallersContext(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001", "9002")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	second := "POST /api/v2/team/9002/webhook"
	fake.OnRequest(func(call string) {
		if call == second {
			cancel()
		}
	})
	fake.Refuse(http.MethodPost, "/api/v2/team/9002/webhook", http.StatusInternalServerError)

	if _, err := p.Register(ctx, testTenant, credential(t, map[string]string{"token": regToken}), nil); err == nil {
		t.Fatal("Register succeeded after its context was cancelled")
	}
	if ctx.Err() == nil {
		t.Fatal("the context was never cancelled, so this proves nothing")
	}
	if hooks := fake.Webhooks(); len(hooks) != 0 {
		t.Errorf("ClickUp still holds %v: the cleanup ran on the caller's dead context", hooks)
	}
}

// TestAWaitEndsWithItsContext. A registration waits for the rate limiter, and only its context
// ends that wait: once hydration shares the bucket, a waiter can sit far longer than one refill.
// The bucket here is empty and its clock frozen, so no token ever comes, and the wait must still
// return the context's error, promptly. Per minute 1 means a refill takes a minute, so a wait that
// ignored its context would run past the test's own deadline.
func TestAWaitEndsWithItsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- clickup.WaitOnAnEmptyBucket(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("wait = %v, want the context's own error", err)
		}
		if waited := time.Since(start); waited > 5*time.Second {
			t.Errorf("wait returned after %v, long after its context ended", waited)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("wait did not return after its context ended")
	}
}

// TestTheCleanupHasOneBoundInTotal. The cleanup runs under the operator API's per-connection lock,
// so a ClickUp that never answers a DELETE must not hold that lock for one bound per webhook. Five
// webhooks are created and the sixth create is refused, every delete hangs, and the bound is 500
// ms. One bound in total returns after about 0.5 s; a bound per delete would take five times that,
// 2.5 s. The ceiling of 1.5 s sits between the two, a full second clear of each, so it tells the
// shapes apart and leaves room for a slow runner.
func TestTheCleanupHasOneBoundInTotal(t *testing.T) {
	t.Parallel()
	const bound = 500 * time.Millisecond
	fake := clickuptest.New(regToken, "9001", "9002", "9003", "9004", "9005", "9006")
	srv := httptest.NewServer(fake)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); srv.Close() })
	p, err := clickup.New(clickup.Options{Tokens: fixedToken(regToken), BaseURL: srv.URL,
		WebhookEndpoint: regEndpoint, CleanupTimeout: bound})
	if err != nil {
		t.Fatal(err)
	}
	fake.Refuse(http.MethodPost, "/api/v2/team/9006/webhook", http.StatusInternalServerError)
	// When the first delete arrived, in Unix nanoseconds. It is written on the fake's goroutine
	// while the test reads it on its own, so it is an atomic.
	var cleanupStarted atomic.Int64
	fake.OnRequest(func(call string) {
		if strings.HasPrefix(call, http.MethodDelete+" ") {
			cleanupStarted.CompareAndSwap(0, time.Now().UnixNano())
			<-stop // a ClickUp that never answers
		}
	})

	_, err = p.Register(context.Background(), testTenant, credential(t, map[string]string{"token": regToken}), nil)
	started := cleanupStarted.Load()
	if started == 0 {
		t.Fatal("no delete was attempted, so this proves nothing")
	}
	if took := time.Since(time.Unix(0, started)); took > 3*bound {
		t.Errorf("the cleanup took %v with every delete hanging, want about one bound of %v in total", took, bound)
	}
	if err == nil || !strings.Contains(err.Error(), "5 webhooks this call created could not be removed again") {
		t.Errorf("err = %v, want it to say all five created webhooks were left", err)
	}
}

func TestNewRefusesANegativeCleanupTimeout(t *testing.T) {
	t.Parallel()
	if _, err := clickup.New(clickup.Options{Tokens: fixedToken("t"), CleanupTimeout: -time.Second}); err == nil {
		t.Error("New took a negative CleanupTimeout")
	}
}

func TestAFailedRegistrationRemovesTheWebhooksItCreated(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001", "9002")
	fake.Refuse(http.MethodPost, "/api/v2/team/9002/webhook", http.StatusInternalServerError)

	_, err := p.Register(context.Background(), testTenant, credential(t, map[string]string{"token": regToken}), nil)
	if !errors.Is(err, clickup.ErrAPI) {
		t.Fatalf("err = %v, want ErrAPI", err)
	}
	if hooks := fake.Webhooks(); len(hooks) != 0 {
		t.Errorf("ClickUp still holds %v: a webhook no row records goes on posting deliveries", hooks)
	}
	if fake.Count(http.MethodDelete, "/api/v2/webhook/") != 1 {
		t.Errorf("calls %v, want the first workspace's webhook deleted again", fake.Calls())
	}
}

func TestAFailedRegistrationKeepsAWebhookItOnlyUpdated(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001")
	first := register(t, p, nil)
	fake.SetTeams("9001", "9002")
	fake.Refuse(http.MethodPost, "/api/v2/team/9002/webhook", http.StatusInternalServerError)

	if _, err := p.Register(context.Background(), testTenant, credential(t, map[string]string{"token": regToken}), withoutSecrets(first)); err == nil {
		t.Fatal("Register succeeded with a workspace whose webhook could not be created")
	}
	// The row of 9001 still records this webhook, so deleting it would park every delivery.
	if hooks := fake.Webhooks(); len(hooks) != 1 || hooks[0].ID != first[0].External {
		t.Errorf("ClickUp holds %v, want the updated webhook %s kept", hooks, first[0].External)
	}
}

func TestRegisterSaysWhenItCouldNotCleanUp(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001", "9002")
	fake.Refuse(http.MethodPost, "/api/v2/team/9002/webhook", http.StatusInternalServerError)
	fake.Refuse(http.MethodDelete, "/api/v2/webhook/wh-0001", http.StatusInternalServerError)

	_, err := p.Register(context.Background(), testTenant, credential(t, map[string]string{"token": regToken}), nil)
	if err == nil || !strings.Contains(err.Error(), "could not be removed again") {
		t.Fatalf("err = %v, want it to say a webhook was left at ClickUp", err)
	}
}

func TestDeregisterDeletesTheWebhook(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001")
	subs := register(t, p, nil)

	if err := p.Deregister(context.Background(), subs[0]); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if len(fake.Webhooks()) != 0 {
		t.Error("the webhook is still at ClickUp")
	}
	// A second time finds nothing at ClickUp, which is already the state asked for.
	if err := p.Deregister(context.Background(), subs[0]); err != nil {
		t.Errorf("deregistering a webhook ClickUp no longer has: %v, want nil", err)
	}
}

func TestDeregisterRefuses(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001")
	subs := register(t, p, nil)

	fake.Refuse(http.MethodDelete, "/api/v2/webhook/"+subs[0].External, http.StatusInternalServerError)
	if err := p.Deregister(context.Background(), subs[0]); !errors.Is(err, clickup.ErrAPI) {
		t.Errorf("a ClickUp outage: err = %v, want ErrAPI", err)
	}
	fake.Refuse(http.MethodDelete, "/api/v2/webhook/"+subs[0].External, http.StatusUnauthorized)
	if err := p.Deregister(context.Background(), subs[0]); !errors.Is(err, provider.ErrBadCredential) {
		t.Errorf("a refused token: err = %v, want ErrBadCredential", err)
	}
	other := subs[0]
	other.Provider = "slack"
	if err := p.Deregister(context.Background(), other); !errors.Is(err, clickup.ErrBadRegistration) {
		t.Errorf("another provider's subscription: err = %v, want ErrBadRegistration", err)
	}
	none := subs[0]
	none.External = ""
	if err := p.Deregister(context.Background(), none); !errors.Is(err, clickup.ErrBadRegistration) {
		t.Errorf("no webhook id: err = %v, want ErrBadRegistration", err)
	}

	q, err := clickup.New(clickup.Options{Tokens: noToken{}, BaseURL: "https://clickup.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Deregister(context.Background(), subs[0]); err == nil {
		t.Error("a tenant with no token deregistered something")
	}
}

// newRecheckingRegistrar is newRegistrar with a clock of the test's own and a recheck interval.
func newRecheckingRegistrar(t *testing.T, now func() time.Time, every time.Duration, teams ...string) (*clickup.Provider, *clickuptest.Server) {
	t.Helper()
	fake := clickuptest.New(regToken, teams...)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	p, err := clickup.New(clickup.Options{Tokens: fixedToken(regToken), BaseURL: srv.URL, WebhookEndpoint: regEndpoint,
		Now: now, RecheckEvery: every})
	if err != nil {
		t.Fatal(err)
	}
	return p, fake
}

// A ClickUp webhook does not expire, so Register sets no expiry; it sets a recheck, counted from
// the provider's own clock, which is what puts the webhook in front of the renewal sweep at all.
func TestRegisterSetsARecheckAndNoExpiry(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p, _ := newRecheckingRegistrar(t, func() time.Time { return at }, 3*time.Hour, "9001")
	subs := register(t, p, nil)
	if len(subs) != 1 {
		t.Fatalf("got %d subscriptions, want 1", len(subs))
	}
	if !subs[0].Expires.IsZero() {
		t.Errorf("Expires = %v, want none: a ClickUp webhook does not lapse", subs[0].Expires)
	}
	if want := at.Add(3 * time.Hour); !subs[0].RenewAt.Equal(want) {
		t.Errorf("RenewAt = %v, want %v", subs[0].RenewAt, want)
	}

	q, _ := newRegistrar(t, regEndpoint, "9001")
	if got := register(t, q, nil)[0].RenewAt; got.Before(time.Now().Add(clickup.DefaultRecheckEvery - time.Minute)) {
		t.Errorf("with no RecheckEvery the recheck is at %v, want about %s from now", got, clickup.DefaultRecheckEvery)
	}
}

// Renewing an existing webhook updates it in place (which also revives one ClickUp suspended), so
// the webhook id stays what it was and nothing new is created.
func TestRenewUpdatesTheWebhookInPlace(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	now := at
	p, fake := newRecheckingRegistrar(t, func() time.Time { return now }, time.Hour, "9001")
	sub := withoutSecrets(register(t, p, nil))[0]
	sub.ID = "01SUB"

	now = at.Add(2 * time.Hour)
	got, err := p.Renew(context.Background(), sub)
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if got.External != sub.External || got.ID != sub.ID || got.Tenant != sub.Tenant || got.Resource != sub.Resource {
		t.Errorf("Renew = %v, want the same webhook of the same row", got)
	}
	if len(got.Secret) == 0 {
		t.Error("Renew returned no secret, although ClickUp's update answers with one")
	}
	if want := now.Add(time.Hour); !got.RenewAt.Equal(want) {
		t.Errorf("RenewAt = %v, want %v: the next recheck is counted from the renewal", got.RenewAt, want)
	}
	if n := fake.Count(http.MethodPut, "/api/v2/webhook/"+sub.External); n != 1 {
		t.Errorf("%d updates of the webhook, want 1", n)
	}
	if n := len(fake.Webhooks()); n != 1 {
		t.Errorf("the fake holds %d webhooks after a renewal, want the 1 it had", n)
	}
}

// A webhook somebody deleted in ClickUp answers the update with a 404, and Renew registers it
// again for the workspace the row covers: that is the recovery the sweep relies on.
func TestRenewRegistersAgainAWebhookClickUpNoLongerHas(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001")
	sub := withoutSecrets(register(t, p, nil))[0]
	fake.Forget(sub.External)

	got, err := p.Renew(context.Background(), sub)
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}
	hooks := fake.Webhooks()
	if len(hooks) != 1 || hooks[0].Team != "9001" || hooks[0].Endpoint != regEndpoint {
		t.Fatalf("the fake holds %v, want one new webhook on the workspace at the endpoint", hooks)
	}
	if got.External != hooks[0].ID || got.External == sub.External || string(got.Secret) != hooks[0].Secret {
		t.Errorf("Renew = %v, want the new webhook's id and secret", got)
	}
	if got.Resource != "9001" || got.Tenant != testTenant || got.RenewAt.IsZero() {
		t.Errorf("Renew = %v, want the same workspace and tenant, and a next recheck", got)
	}
}

func TestRenewRefuses(t *testing.T) {
	t.Parallel()
	p, fake := newRegistrar(t, regEndpoint, "9001")
	sub := withoutSecrets(register(t, p, nil))[0]

	noEndpoint, _ := newRegistrar(t, "", "9001")
	if _, err := noEndpoint.Renew(context.Background(), sub); !errors.Is(err, provider.ErrNotConfigured) {
		t.Errorf("no public URL: err = %v, want ErrNotConfigured", err)
	}
	for name, s := range map[string]provider.Subscription{
		"another provider's": {Tenant: testTenant, Provider: "slack", Resource: "9001", External: sub.External},
		"no webhook id":      {Tenant: testTenant, Provider: clickup.Key, Resource: "9001"},
		"no workspace":       {Tenant: testTenant, Provider: clickup.Key, External: sub.External},
	} {
		if _, err := p.Renew(context.Background(), s); !errors.Is(err, clickup.ErrBadRegistration) {
			t.Errorf("%s: err = %v, want ErrBadRegistration", name, err)
		}
	}
	q, err := clickup.New(clickup.Options{Tokens: noToken{}, BaseURL: "https://clickup.invalid", WebhookEndpoint: regEndpoint})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Renew(context.Background(), sub); err == nil {
		t.Error("a tenant with no token renewed something")
	}
	fake.Refuse(http.MethodPut, "/api/v2/webhook/"+sub.External, http.StatusUnauthorized)
	if _, err := p.Renew(context.Background(), sub); !errors.Is(err, provider.ErrBadCredential) {
		t.Errorf("a token ClickUp refuses: err = %v, want ErrBadCredential", err)
	}
	if _, err := clickup.New(clickup.Options{Tokens: noToken{}, RecheckEvery: -time.Second}); err == nil {
		t.Error("New accepted a negative RecheckEvery")
	}
}

func TestNewRefusesAWebhookEndpointThatIsNotAnOrigin(t *testing.T) {
	t.Parallel()
	for _, e := range []string{"lawang.example.com/ingress/clickup", "ftp://x/ingress/clickup",
		"https://u:p@x/ingress/clickup", "https://x/ingress/clickup?a=b", "https://x/ingress/clickup#f", "https:///ingress/clickup"} {
		if _, err := clickup.New(clickup.Options{Tokens: fixedToken("t"), WebhookEndpoint: e}); err == nil {
			t.Errorf("New took the webhook endpoint %q", e)
		}
	}
}

// memVault is a vault.Vault in memory, refusing what the real one refuses about a missing entry.
type memVault map[string]vault.Credential

func (m memVault) Store(_ context.Context, t tenancy.ID, p string, c vault.Credential) error {
	m[t.String()+"/"+p] = c
	return nil
}

func (m memVault) Fetch(_ context.Context, t tenancy.ID, p string) (vault.Credential, error) {
	c, ok := m[t.String()+"/"+p]
	if !ok {
		return vault.Credential{}, vault.ErrNotFound
	}
	return c, nil
}

func (m memVault) Revoke(_ context.Context, t tenancy.ID, p string) error {
	if _, ok := m[t.String()+"/"+p]; !ok {
		return vault.ErrNotFound
	}
	delete(m, t.String()+"/"+p)
	return nil
}

// downVault is a vault whose backend does not answer.
type downVault struct{ memVault }

func (downVault) Fetch(context.Context, tenancy.ID, string) (vault.Credential, error) {
	return vault.Credential{}, vault.ErrUnavailable
}

func TestVaultTokensReadsTheTokenField(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	v := memVault{}
	tokens := clickup.VaultTokens(v)

	if _, err := tokens.Token(ctx, testTenant); !errors.Is(err, clickup.ErrNoToken) {
		t.Errorf("nothing stored: err = %v, want ErrNoToken", err)
	}
	_ = v.Store(ctx, testTenant, clickup.Key, credential(t, map[string]string{"client_secret": "x-1"}))
	if _, err := tokens.Token(ctx, testTenant); !errors.Is(err, clickup.ErrNoToken) {
		t.Errorf("no token field: err = %v, want ErrNoToken", err)
	}
	_ = v.Store(ctx, testTenant, "slack", credential(t, map[string]string{"token": "the-slack-one"}))
	_ = v.Store(ctx, testTenant, clickup.Key, credential(t, map[string]string{"token": "the-clickup-one"}))
	if tok, err := tokens.Token(ctx, testTenant); err != nil || tok != "the-clickup-one" {
		t.Errorf("Token = %q, %v, want the ClickUp credential's token", tok, err)
	}
	if _, err := clickup.VaultTokens(downVault{}).Token(ctx, testTenant); !errors.Is(err, vault.ErrUnavailable) {
		t.Errorf("a vault that does not answer: err = %v, want its own cause kept", err)
	}
}
