package slack_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/vault"
)

// The bot tokens of these tests. None is real.
const (
	botTokenA     = "xoxb-placeholder-a"
	botTokenB     = "xoxb-placeholder-b"
	botTokenOther = "xoxb-placeholder-other"
)

// fakeAuth is Slack's auth.test as strictly as the registrar needs: GET only, a bearer token
// required (not_authed without one, invalid_auth for one it does not know, as Slack answers both
// with a 200), and for a token it knows the answer that token was given.
type fakeAuth struct {
	mu      sync.Mutex
	answers map[string]string // token to the JSON answer
	calls   int
}

func (f *fakeAuth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls++
	answers := f.answers
	f.mu.Unlock()
	if r.URL.Path != "/api/auth.test" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		_, _ = w.Write([]byte(`{"ok":false,"error":"not_authed"}`))
		return
	}
	answer, ok := answers[token]
	if !ok {
		_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_auth"}`))
		return
	}
	_, _ = w.Write([]byte(answer))
}

func (f *fakeAuth) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// authOK is auth.test's answer for a bot token of team, in the shape Slack documents
// (https://docs.slack.dev/reference/methods/auth.test/), with placeholders for every name.
func authOK(team string) string {
	return `{"ok":true,"url":"https://placeholder.slack.com/","team":"Placeholder","user":"lawang_bot",` +
		`"team_id":"` + team + `","user_id":"U0PLACEBOT","bot_id":"B0PLACEBOT","is_enterprise_install":false}`
}

// newRegistering is a Slack provider whose Web API is a fakeAuth with answers, signing with
// testSecret.
func newRegistering(t *testing.T, answers map[string]string, opts ...func(*slack.Options)) (*slack.Provider, *fakeAuth) {
	t.Helper()
	fake := &fakeAuth{answers: answers}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	o := slack.Options{Tokens: fixedToken("unused"), BaseURL: srv.URL + "/api", SigningSecret: testSecret}
	for _, f := range opts {
		f(&o)
	}
	p, err := slack.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return p, fake
}

func botCredential(t *testing.T, token string) vault.Credential {
	t.Helper()
	c, err := vault.NewCredential(map[string]string{slack.TokenField: token})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The team id is Slack's answer to the tenant's own token, never something the operator says, and
// the row is the one shape SubscriptionFor builds, under the app's signing secret, with nothing to
// renew.
func TestRegisterProvesTheWorkspaceFromSlack(t *testing.T) {
	t.Parallel()
	p, fake := newRegistering(t, map[string]string{botTokenA: authOK(team1)})
	got, err := p.Register(context.Background(), testTenant, botCredential(t, botTokenA), nil)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	want, err := slack.SubscriptionFor(testTenant, team1, testSecret)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].String() != want.String() || string(got[0].Secret) != string(testSecret) {
		t.Fatalf("Register = %v, want exactly %v", got, want)
	}
	if !got[0].Expires.IsZero() || !got[0].RenewAt.IsZero() {
		t.Errorf("Register set Expires %v and RenewAt %v, want neither: a Slack workspace's events do not lapse",
			got[0].Expires, got[0].RenewAt)
	}
	if n := fake.count(); n != 1 {
		t.Errorf("%d calls to Slack, want the one auth.test", n)
	}

	// Another token is another workspace, whatever the operator thinks it is: the answer decides.
	p2, _ := newRegistering(t, map[string]string{botTokenA: authOK(team2)})
	got, err = p2.Register(context.Background(), testTenant, botCredential(t, botTokenA), []provider.Subscription{want})
	if err != nil || len(got) != 1 || got[0].Resource != team2 || got[0].Workspace != team2 {
		t.Fatalf("Register = %v, %v, want the workspace auth.test named", got, err)
	}
}

func TestRegisterRefuses(t *testing.T) {
	t.Parallel()
	answers := map[string]string{
		botTokenA:            authOK(team1),
		"xoxb-revoked":       `{"ok":false,"error":"token_revoked"}`,
		"xoxb-inactive":      `{"ok":false,"error":"account_inactive"}`,
		"xoxb-org":           `{"ok":true,"team_id":"T0PLACEHOLD","is_enterprise_install":true}`,
		"xoxb-no-team":       `{"ok":true,"user_id":"U0PLACEBOT"}`,
		"xoxb-bad-team":      `{"ok":true,"team_id":"T0/../1"}`,
		"xoxb-fatal":         `{"ok":false,"error":"fatal_error"}`,
		"xoxb-not-json":      `<html>`,
		"xoxb-ok-not-object": `[]`,
	}
	p, fake := newRegistering(t, answers)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		token string
		want  error
	}{
		{"a token Slack does not know", "xoxb-unknown", provider.ErrBadCredential},
		{"a revoked token", "xoxb-revoked", provider.ErrBadCredential},
		{"an inactive account", "xoxb-inactive", provider.ErrBadCredential},
		{"an org-wide install", "xoxb-org", provider.ErrBadCredential},
		{"an answer with no team", "xoxb-no-team", slack.ErrAPI},
		{"an answer whose team is not an id", "xoxb-bad-team", slack.ErrAPI},
		{"an outage", "xoxb-fatal", slack.ErrAPI},
		{"an answer that is not JSON", "xoxb-not-json", slack.ErrAPI},
		{"an answer that is not an object", "xoxb-ok-not-object", slack.ErrAPI},
	} {
		_, err := p.Register(ctx, testTenant, botCredential(t, tc.token), nil)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
		if errors.Is(tc.want, slack.ErrAPI) && errors.Is(err, provider.ErrBadCredential) {
			t.Errorf("%s: err = %v, an outage is not the operator's credential", tc.name, err)
		}
		if err != nil && strings.Contains(err.Error(), tc.token) {
			t.Errorf("%s: the error quotes the token: %v", tc.name, err)
		}
	}

	if _, err := p.Register(ctx, testTenant, "a token", nil); !errors.Is(err, provider.ErrBadCredential) {
		t.Errorf("a credential that is not a vault credential: err = %v, want ErrBadCredential", err)
	}
	other, err := vault.NewCredential(map[string]string{"client_secret": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Register(ctx, testTenant, other, nil); !errors.Is(err, provider.ErrBadCredential) {
		t.Errorf("a credential with no token: err = %v, want ErrBadCredential", err)
	}
	if _, err := p.Register(ctx, "", botCredential(t, botTokenA), nil); !errors.Is(err, slack.ErrBadRegistration) {
		t.Errorf("no tenant: err = %v, want ErrBadRegistration", err)
	}

	before := fake.count()
	unsigned, _ := newRegistering(t, answers, func(o *slack.Options) { o.SigningSecret = nil })
	if _, err := unsigned.Register(ctx, testTenant, botCredential(t, botTokenA), nil); !errors.Is(err, provider.ErrNotConfigured) {
		t.Errorf("no signing secret: err = %v, want ErrNotConfigured", err)
	}
	if fake.count() != before {
		t.Error("a deployment with no signing secret asked Slack anyway")
	}
}

// Nothing is registered at Slack, so nothing is renewed or removed there: Renew hands the row back
// as it is and Deregister succeeds for any Slack row, including the rows the operator API's undo
// builds, which carry the resource and not the workspace.
func TestRenewAndDeregisterTouchNothingAtSlack(t *testing.T) {
	t.Parallel()
	p, fake := newRegistering(t, nil)
	sub, err := slack.SubscriptionFor(testTenant, team1, testSecret)
	if err != nil {
		t.Fatal(err)
	}
	sub.Secret = nil
	got, err := p.Renew(context.Background(), sub)
	if err != nil || got.String() != sub.String() || !got.RenewAt.IsZero() {
		t.Errorf("Renew = %v, %v, want the row unchanged and nothing to renew again", got, err)
	}
	if err := p.Deregister(context.Background(), sub); err != nil {
		t.Errorf("Deregister: %v", err)
	}
	undo := provider.Subscription{Tenant: testTenant, Provider: slack.Key, Resource: team1}
	if err := p.Deregister(context.Background(), undo); err != nil {
		t.Errorf("Deregister of an undo's row: %v", err)
	}
	if err := p.Deregister(context.Background(), provider.Subscription{Tenant: testTenant, Provider: "clickup", Resource: team1}); !errors.Is(err, slack.ErrBadRegistration) {
		t.Errorf("Deregister of another provider's row: err = %v, want ErrBadRegistration", err)
	}
	if n := fake.count(); n != 0 {
		t.Errorf("%d calls to Slack, want none", n)
	}
}

// The cross-tenant denial of service of issue #19: with one app, a second tenant holding a
// workspace makes every delivery from it ambiguous. The registrar proves the team id from the
// tenant's own token, so a tenant can only name a workspace it is in; and when two tenants really
// are in one workspace, the second registration is refused, the first tenant's row is untouched,
// and its deliveries go on being stored.
func TestASecondTenantCannotTakeAWorkspaceAnotherHolds(t *testing.T) {
	t.Parallel()
	e := setupRegistration(t)
	p, _ := newRegistering(t, map[string]string{botTokenA: authOK(team1), botTokenB: authOK(team1), botTokenOther: authOK(team2)})

	registerWith := func(tenant tenancy.ID, token string) error {
		subs, err := p.Register(e.ctx, tenant, botCredential(t, token), nil)
		if err != nil {
			return err
		}
		for _, s := range subs {
			if _, err := e.subs.Register(e.ctx, s); err != nil {
				return err
			}
		}
		return nil
	}
	if err := registerWith(tenantA, botTokenA); err != nil {
		t.Fatalf("tenant A: %v", err)
	}
	err := registerWith(tenantB, botTokenB)
	if !errors.Is(err, hub.ErrWorkspaceHeld) || !errors.Is(err, hub.ErrSubscriptionConflict) {
		t.Fatalf("tenant B on tenant A's workspace: err = %v, want ErrWorkspaceHeld, a kind of ErrSubscriptionConflict", err)
	}
	if strings.Contains(err.Error(), team1) || strings.Contains(err.Error(), string(tenantA)) {
		t.Errorf("the refusal names the workspace or its holder: %v", err)
	}
	if err := registerWith(tenantB, botTokenOther); err != nil {
		t.Errorf("tenant B on a workspace of its own: %v", err)
	}
	rows := e.rows()
	if len(rows) != 2 || rows[0].Tenant != string(tenantA) || rows[0].Workspace != team1 ||
		rows[1].Tenant != string(tenantB) || rows[1].Workspace != team2 {
		t.Fatalf("the table holds %+v, want tenant A on its workspace and tenant B on its own", rows)
	}
	if got := e.deliver(team1, testSecret, signedAt); got != ingress.Stored {
		t.Errorf("tenant A's delivery after the refusal: %s, want stored", got)
	}
	// Registering again is still an update in place for the tenant that holds the workspace.
	if err := registerWith(tenantA, botTokenA); err != nil {
		t.Errorf("tenant A again: %v", err)
	}
}

// fakeVault is a vault.Vault over a map, strict about what the real one refuses: nothing stored
// is vault.ErrNotFound.
type fakeVault struct {
	creds map[string]vault.Credential // tenant "/" provider
	reads []string
}

func (f *fakeVault) Store(_ context.Context, t tenancy.ID, p string, c vault.Credential) error {
	f.creds[string(t)+"/"+p] = c
	return nil
}

func (f *fakeVault) Fetch(_ context.Context, t tenancy.ID, p string) (vault.Credential, error) {
	f.reads = append(f.reads, string(t)+"/"+p)
	c, ok := f.creds[string(t)+"/"+p]
	if !ok {
		return vault.Credential{}, vault.ErrNotFound
	}
	return c, nil
}

func (f *fakeVault) Revoke(_ context.Context, t tenancy.ID, p string) error {
	delete(f.creds, string(t)+"/"+p)
	return nil
}

// VaultTokens reads the tenant's own Slack credential and nothing else, and a tenant with none,
// or with a credential that has no token, has no token: a refusal, never a default.
func TestVaultTokensReadsTheTenantsOwnToken(t *testing.T) {
	t.Parallel()
	v := &fakeVault{creds: map[string]vault.Credential{
		"tenant_a/slack": botCredential(t, botTokenA),
		"tenant_b/slack": botCredential(t, botTokenB),
	}}
	other, err := vault.NewCredential(map[string]string{"client_secret": "x"})
	if err != nil {
		t.Fatal(err)
	}
	v.creds["tenant_c/slack"] = other
	tokens := slack.VaultTokens(v)
	if got, err := tokens.Token(context.Background(), tenantB); err != nil || got != botTokenB {
		t.Errorf("tenant B's token: %q, %v", got, err)
	}
	if len(v.reads) != 1 || v.reads[0] != "tenant_b/slack" {
		t.Errorf("the vault was read for %v, want tenant B's Slack credential alone", v.reads)
	}
	for _, tenant := range []tenancy.ID{"tenant_none", "tenant_c"} {
		if _, err := tokens.Token(context.Background(), tenant); !errors.Is(err, slack.ErrNoToken) {
			t.Errorf("%s: err = %v, want ErrNoToken", tenant, err)
		}
	}
}
