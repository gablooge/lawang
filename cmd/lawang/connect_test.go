package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/testdb"
)

// The markers of these tests: values that must never appear in anything the command prints.
const (
	connectOperatorToken = "lwo_connect-test-operator-marker-0000000000000"
	connectProviderToken = "pk_connect-test-provider-marker-5e2a"
)

// fakeAPI is a strict stand-in for /v1 as "lawang connect" uses it: it refuses a request without
// the operator token, takes exactly the two bodies the command sends, and records them.
type fakeAPI struct {
	mu       sync.Mutex
	paths    []string
	complete operator.CompleteRequest
	status   int    // what the completion answers; zero means 200
	message  string // the error it answers with, when status is set
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer "+connectOperatorToken {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "api: an operator credential is required"})
		return
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	switch r.Method + " " + r.URL.Path {
	case "POST /v1/connections":
		var req operator.CreateRequest
		if dec.Decode(&req) != nil || req.Provider != "clickup" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(operator.Connection{Provider: "clickup", State: operator.StatePending})
	case "POST /v1/connections/clickup/complete":
		if dec.Decode(&f.complete) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": f.message})
			return
		}
		_ = json.NewEncoder(w).Encode(operator.Connection{
			Provider: "clickup", State: operator.StateActive,
			Subscriptions: []operator.Subscription{{ID: "01JSUB", Resource: "9001", External: "wh-1"}},
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func connectEnv(apiURL string, extra map[string]string) func(string) string {
	return func(k string) string {
		switch k {
		case envAPIURL:
			return apiURL
		case envOperatorToken:
			return connectOperatorToken
		}
		return extra[k]
	}
}

func runConnect(t *testing.T, getenv func(string) string, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	code := run(ctx, append([]string{"connect"}, args...), getenv, &out, &errOut)
	for _, marker := range []string{connectOperatorToken, connectProviderToken} {
		if strings.Contains(out.String()+errOut.String(), marker) {
			t.Errorf("the output carries a secret: %s%s", out.String(), errOut.String())
		}
	}
	return code, out.String(), errOut.String()
}

func TestConnectCreatesAndCompletesWithTheEnvironmentsCredential(t *testing.T) {
	t.Parallel()
	api := &fakeAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	code, out, errOut := runConnect(t, connectEnv(srv.URL, map[string]string{"LAWANG_CONNECT_TOKEN": connectProviderToken}), "clickup")
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if strings.Join(api.paths, ", ") != "POST /v1/connections, POST /v1/connections/clickup/complete" {
		t.Errorf("requests %v, want create then complete", api.paths)
	}
	if len(api.complete.Credential) != 1 || api.complete.Credential["token"] != connectProviderToken {
		t.Errorf("the completion carried fields %v, want the token from LAWANG_CONNECT_TOKEN alone", keys(api.complete.Credential))
	}
	if !strings.Contains(out, "connected clickup: active, 1 subscriptions") || !strings.Contains(out, "01JSUB covers 9001") {
		t.Errorf("stdout = %q", out)
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestConnectSaysWhatTheAPIRefused(t *testing.T) {
	t.Parallel()
	api := &fakeAPI{status: http.StatusBadRequest, message: `provider: the credential was refused: clickup needs the field "token"`}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	code, out, errOut := runConnect(t, connectEnv(srv.URL, map[string]string{"LAWANG_CONNECT_CLIENT_SECRET": connectProviderToken}), "clickup")
	if code != 1 || out != "" {
		t.Errorf("exit = %d, stdout = %q, want 1 and nothing", code, out)
	}
	if !strings.Contains(errOut, "status 400") || !strings.Contains(errOut, `needs the field "token"`) {
		t.Errorf("stderr = %q, want the status and the API's own message", errOut)
	}
}

func TestConnectDoesNotFollowARedirect(t *testing.T) {
	t.Parallel()
	elsewhere := &fakeAPI{}
	other := httptest.NewServer(elsewhere)
	t.Cleanup(other.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)

	code, _, _ := runConnect(t, connectEnv(redirect.URL, map[string]string{"LAWANG_CONNECT_TOKEN": connectProviderToken}), "clickup")
	if code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	elsewhere.mu.Lock()
	defer elsewhere.mu.Unlock()
	if len(elsewhere.paths) != 0 {
		t.Errorf("the redirect was followed, carrying the operator token to %v", elsewhere.paths)
	}
}

func TestConnectRefusesItsConfiguration(t *testing.T) {
	t.Parallel()
	withToken := map[string]string{"LAWANG_CONNECT_TOKEN": connectProviderToken}
	for _, tc := range []struct {
		name   string
		getenv func(string) string
		args   []string
		code   int
		says   string
	}{
		{"no provider", connectEnv("https://lawang.example.com", withToken), nil, 2, "usage: lawang connect <provider>"},
		{"two providers", connectEnv("https://lawang.example.com", withToken), []string{"clickup", "slack"}, 2, "usage: lawang connect <provider>"},
		{"not a provider key", connectEnv("https://lawang.example.com", withToken), []string{"Click-Up"}, 1, "not a provider key"},
		{"no API URL", connectEnv("", withToken), []string{"clickup"}, 1, envAPIURL + " is not set"},
		{"http to another machine", connectEnv("http://lawang.example.com", withToken), []string{"clickup"}, 1, "loopback"},
		{"another scheme", connectEnv("ftp://lawang.example.com", withToken), []string{"clickup"}, 1, "http or https"},
		{"a path", connectEnv("https://lawang.example.com/v1", withToken), []string{"clickup"}, 1, "nothing after it"},
		{"credentials in the URL", connectEnv("https://u:"+connectProviderToken+"@lawang.example.com", withToken), []string{"clickup"}, 1, "nothing after it"},
		{"no operator token", func(k string) string {
			if k == envAPIURL {
				return "https://lawang.example.com"
			}
			return withToken[k]
		}, []string{"clickup"}, 1, envOperatorToken + " is not set"},
		{"no credential field", connectEnv("https://lawang.example.com", nil), []string{"clickup"}, 1, "no credential field"},
		{"an API that is not there", connectEnv("http://127.0.0.1:1", withToken), []string{"clickup"}, 1, "could not be reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, out, errOut := runConnect(t, tc.getenv, tc.args...)
			if code != tc.code || !strings.Contains(errOut, tc.says) || out != "" {
				t.Errorf("exit = %d, stdout %q, stderr %.200q; want %d saying %q", code, out, errOut, tc.code, tc.says)
			}
		})
	}
}

func TestConnectAllowsHTTPToLoopbackOnly(t *testing.T) {
	t.Parallel()
	for _, u := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080", "https://lawang.example.com/"} {
		if _, err := apiBase(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"http://10.0.0.5:8080", "http://localhost.example.com", "http://127.0.0.1.nip.io"} {
		if _, err := apiBase(u); err == nil {
			t.Errorf("%s was allowed over plain http", u)
		}
	}
}

func TestOperatorIssueAndRevoke(t *testing.T) {
	tdb := testdb.New(t)
	if code, printed := runMigrate(t, tdb.URL); code != 0 {
		t.Fatalf("migrate: %d %s", code, printed)
	}
	getenv := func(k string) string {
		switch k {
		case "LAWANG_DATABASE_URL":
			return tdb.URL
		case "LAWANG_VAULT_KEY":
			return testVaultKey
		}
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	var out, errOut bytes.Buffer
	if code := run(ctx, []string{"operator", "issue", "acme_corp"}, getenv, &out, &errOut); code != 0 {
		t.Fatalf("issue: exit = %d, stderr = %s", code, errOut.String())
	}
	token := strings.TrimSpace(out.String())
	if !strings.HasPrefix(token, operator.TokenPrefix) || strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("issue printed %q, want one token on one line", out.String())
	}
	if strings.Contains(errOut.String(), token) || strings.Contains(errOut.String(), "acme_corp") {
		t.Errorf("the log repeats the token or the tenant: %s", errOut.String())
	}
	conn, err := pgx.Connect(ctx, tdb.AdminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	count := func() int {
		var n int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM lawang.operator_credentials WHERE tenant_id = 'acme_corp'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 1 {
		t.Fatal("issue stored no credential")
	}

	out.Reset()
	errOut.Reset()
	if code := run(ctx, []string{"operator", "revoke", "acme_corp"}, getenv, &out, &errOut); code != 0 {
		t.Fatalf("revoke: exit = %d, stderr = %s", code, errOut.String())
	}
	if count() != 0 {
		t.Error("revoke left the credential")
	}

	for _, args := range [][]string{{"operator"}, {"operator", "issue"}, {"operator", "grant", "acme_corp"}, {"operator", "issue", "a", "b"}} {
		var o, e bytes.Buffer
		if code := run(ctx, args, getenv, &o, &e); code != 2 || !strings.Contains(e.String(), "usage: lawang operator issue|revoke <tenant>") {
			t.Errorf("%v: exit = %d, stderr %.80q, want a usage error", args, code, e.String())
		}
	}
	var o, e bytes.Buffer
	if code := run(ctx, []string{"operator", "issue", "_parked"}, getenv, &o, &e); code != 1 || o.Len() != 0 {
		t.Errorf("the sentinel tenant: exit = %d, stdout %q, want a refusal and no token", code, o.String())
	}
	o.Reset()
	e.Reset()
	if code := run(ctx, []string{"operator", "issue", "not a tenant;"}, getenv, &o, &e); code != 1 || strings.Contains(e.String(), "not a tenant;") {
		t.Errorf("a bad tenant id: exit = %d, stderr %q, want a refusal that does not repeat it", code, e.String())
	}
}
