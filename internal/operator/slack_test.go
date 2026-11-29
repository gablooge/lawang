package operator_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/vault"
)

// slackAuth answers auth.test for the bot tokens it knows, with the team each belongs to, and
// invalid_auth for any other, as Slack does (with a 200).
func slackAuth(teams map[string]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		team, ok := teams[token]
		if r.URL.Path != "/api/auth.test" || !ok {
			_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_auth"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"team_id":"` + team + `","user_id":"U0PLACEBOT","is_enterprise_install":false}`))
	})
}

// The refusal issue #19 asks for, as the operator sees it: with one Slack app per deployment, a
// second tenant connecting a workspace another tenant holds is a 409 that says so, its credential
// is not kept, nothing is written for it, and the first tenant's connection is untouched. The
// workspace comes from Slack's answer to each tenant's own token, never from the request.
func TestASecondTenantConnectingAHeldSlackWorkspaceIsRefused(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	srv := httptest.NewServer(slackAuth(map[string]string{
		"xoxb-placeholder-a": "T0PLACEHOLD",
		"xoxb-placeholder-b": "T0PLACEHOLD",
	}))
	t.Cleanup(srv.Close)
	sl, err := slack.New(slack.Options{Tokens: slack.VaultTokens(e.v), BaseURL: srv.URL + "/api",
		SigningSecret: []byte("placeholder-signing-secret-0000")})
	if err != nil {
		t.Fatal(err)
	}
	e.pr, err = provider.NewRegistry(sl)
	if err != nil {
		t.Fatal(err)
	}
	e.handler = e.handlerWith(e.v)
	a, b := e.issue(tenantA), e.issue(tenantB)

	for _, tok := range []string{a, b} {
		e.want(e.do(tok, http.MethodPost, "/v1/connections", map[string]string{"provider": slack.Key}), http.StatusCreated, "create")
	}
	r := e.do(a, http.MethodPost, "/v1/connections/slack/complete",
		map[string]any{"credential": map[string]string{"token": "xoxb-placeholder-a"}})
	e.want(r, http.StatusOK, "tenant A completes")
	var conn operator.Connection
	r.decode(t, &conn)
	if len(conn.Subscriptions) != 1 || conn.Subscriptions[0].Workspace != "T0PLACEHOLD" {
		t.Fatalf("tenant A's connection is %+v, want the workspace Slack named", conn)
	}

	r = e.do(b, http.MethodPost, "/v1/connections/slack/complete",
		map[string]any{"credential": map[string]string{"token": "xoxb-placeholder-b"}})
	e.want(r, http.StatusConflict, "tenant B on tenant A's workspace")
	if msg := r.errorText(t); !strings.Contains(msg, "another tenant already holds this workspace") ||
		strings.Contains(msg, "T0PLACEHOLD") || strings.Contains(msg, tenantA.String()) {
		t.Errorf("the refusal says %q, want it to say the workspace is held, and not which or by whom", msg)
	}
	if n := e.subscriptionCount(tenantB); n != 0 {
		t.Errorf("tenant B has %d subscription rows after the refusal, want 0", n)
	}
	if _, err := e.v.Fetch(e.ctx, tenantB, slack.Key); !errors.Is(err, vault.ErrNotFound) {
		t.Errorf("tenant B's refused credential is still in the vault: %v", err)
	}
	if n := e.subscriptionCount(tenantA); n != 1 {
		t.Errorf("tenant A has %d subscription rows, want its 1", n)
	}
}
