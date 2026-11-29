package operator_test

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/tenantsink"
	"github.com/gablooge/lawang/internal/vault"
)

// The markers of these tests: a receiver's key in the endpoint's query and the sink token. No
// answer of the API and nothing in the database may carry either in the clear.
const (
	sinkKeyMarker   = "sink-query-key-marker-91c4"
	sinkTokenMarker = "sink-token-marker-0b7e"
)

func (e *env) insecureSinkHandler() http.Handler {
	e.t.Helper()
	api, err := operator.New(operator.Options{DB: e.db, Registry: e.pr, Vault: e.v, InsecureSinks: true,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := ingress.New(e.pr, stubHub{}, ingress.Options{Routes: api.Routes(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

// TestASinkIsStoredReadAndDeletedAndNeverEchoed. The whole lifecycle through /v1, with what the
// operator gets back limited to the kind and the origin, and the endpoint and token sealed in the
// vault where the worker reads them (internal/tenantsink).
func TestASinkIsStoredReadAndDeletedAndNeverEchoed(t *testing.T) {
	e := setup(t)
	tok := e.issue(tenantA)

	r := e.do(tok, http.MethodGet, "/v1/sink", nil)
	e.want(r, http.StatusNotFound, "GET before any sink")
	if got := r.errorText(t); got != operator.ErrNoSink.Error() {
		t.Errorf("GET before any sink says %q, want %q", got, operator.ErrNoSink)
	}

	endpoint := "https://receiver.example.test:8443/records?key=" + sinkKeyMarker
	r = e.do(tok, http.MethodPut, "/v1/sink", operator.SinkRequest{Endpoint: endpoint, Token: sinkTokenMarker})
	e.want(r, http.StatusOK, "PUT the sink")
	var got operator.Sink
	r.decode(t, &got)
	if got != (operator.Sink{Kind: "http", Origin: "https://receiver.example.test:8443"}) {
		t.Errorf("PUT answered %+v, want the kind and the origin", got)
	}
	for _, m := range []string{sinkKeyMarker, sinkTokenMarker, "/records"} {
		if strings.Contains(string(r.body), m) {
			t.Errorf("the answer to PUT carries %q: %s", m, r.body)
		}
	}

	// What the worker will read is what was stored.
	c, err := e.v.Fetch(e.ctx, tenantA, provider.SinkKey)
	if err != nil {
		t.Fatalf("the vault holds no sink for the tenant: %v", err)
	}
	if ep, _ := c.Field(tenantsink.FieldEndpoint); ep != endpoint {
		t.Error("the vault holds another endpoint than the one put")
	}
	if tk, _ := c.Field(tenantsink.FieldToken); tk != sinkTokenMarker {
		t.Error("the vault holds another token than the one put")
	}
	// And sealed: no column of any table carries either marker in the clear.
	for _, m := range []string{sinkKeyMarker, sinkTokenMarker} {
		if n := e.adminCount("SELECT count(*) FROM lawang.vault_credentials WHERE position('" + m + "'::bytea in ciphertext) > 0"); n != 0 {
			t.Errorf("%d vault rows carry %q in the clear", n, m)
		}
	}

	r = e.do(tok, http.MethodGet, "/v1/sink", nil)
	e.want(r, http.StatusOK, "GET the sink")
	r.decode(t, &got)
	if got.Origin != "https://receiver.example.test:8443" || strings.Contains(string(r.body), sinkKeyMarker) {
		t.Errorf("GET answered %s", r.body)
	}

	// Putting again replaces it.
	r = e.do(tok, http.MethodPut, "/v1/sink", operator.SinkRequest{Endpoint: "https://other.example.test/in", Token: "other-token"})
	e.want(r, http.StatusOK, "PUT a second sink")
	r = e.do(tok, http.MethodGet, "/v1/sink", nil)
	r.decode(t, &got)
	if got.Origin != "https://other.example.test" {
		t.Errorf("after a second PUT the sink is %+v, want the second one", got)
	}

	e.want(e.do(tok, http.MethodDelete, "/v1/sink", nil), http.StatusOK, "DELETE the sink")
	if _, err := e.v.Fetch(e.ctx, tenantA, provider.SinkKey); err == nil {
		t.Error("the vault still holds the sink after DELETE")
	}
	e.want(e.do(tok, http.MethodGet, "/v1/sink", nil), http.StatusNotFound, "GET after DELETE")
	e.want(e.do(tok, http.MethodDelete, "/v1/sink", nil), http.StatusNotFound, "a second DELETE")
}

// TestASinkIsTheTenantsOwn. The tenant comes from the credential: another tenant can neither see
// nor delete it, and no body can name a tenant.
func TestASinkIsTheTenantsOwn(t *testing.T) {
	e := setup(t)
	a, b := e.issue(tenantA), e.issue(tenantB)
	e.want(e.do(a, http.MethodPut, "/v1/sink", operator.SinkRequest{Endpoint: "https://a.example.test", Token: "token-a"}),
		http.StatusOK, "A puts")

	e.want(e.do(b, http.MethodGet, "/v1/sink", nil), http.StatusNotFound, "B reads")
	e.want(e.do(b, http.MethodDelete, "/v1/sink", nil), http.StatusNotFound, "B deletes")
	e.want(e.do(b, http.MethodPut, "/v1/sink",
		`{"endpoint":"https://b.example.test","token":"token-b","tenant":"`+tenantA.String()+`"}`),
		http.StatusBadRequest, "B names A in the body")

	r := e.do(a, http.MethodGet, "/v1/sink", nil)
	e.want(r, http.StatusOK, "A reads after B's attempts")
	var got operator.Sink
	r.decode(t, &got)
	if got.Origin != "https://a.example.test" {
		t.Errorf("A's sink is now %+v", got)
	}
	if c, err := e.v.Fetch(e.ctx, tenantA, provider.SinkKey); err != nil {
		t.Errorf("A's sink is gone: %v", err)
	} else if tk, _ := c.Field(tenantsink.FieldToken); tk != "token-a" {
		t.Error("A's sink token was replaced")
	}

	// B's own sink, stored successfully, is B's alone: A's endpoint and token are as they were.
	e.want(e.do(b, http.MethodPut, "/v1/sink", operator.SinkRequest{Endpoint: "https://b.example.test/in", Token: "token-b"}),
		http.StatusOK, "B puts its own")
	for _, tc := range []struct {
		tenant          tenancy.ID
		endpoint, token string
	}{
		{tenantA, "https://a.example.test", "token-a"},
		{tenantB, "https://b.example.test/in", "token-b"},
	} {
		c, err := e.v.Fetch(e.ctx, tc.tenant, provider.SinkKey)
		if err != nil {
			t.Fatalf("%s's sink: %v", tc.tenant, err)
		}
		ep, _ := c.Field(tenantsink.FieldEndpoint)
		tk, _ := c.Field(tenantsink.FieldToken)
		if ep != tc.endpoint || tk != tc.token {
			t.Errorf("%s's sink is %q with another token than its own, want %q: B's PUT reached another tenant",
				tc.tenant, ep, tc.endpoint)
		}
	}
	r = e.do(a, http.MethodGet, "/v1/sink", nil)
	r.decode(t, &got)
	if got.Origin != "https://a.example.test" {
		t.Errorf("after B's PUT, A's sink reads %+v", got)
	}
}

// TestPutSinkRefusesWhatCannotBeASink. Every refusal is a 400 that names the field or the
// variable and repeats no value, and stores nothing.
func TestPutSinkRefusesWhatCannotBeASink(t *testing.T) {
	e := setup(t)
	tok := e.issue(tenantA)
	for name, body := range map[string]any{
		"plain http without the switch": operator.SinkRequest{Endpoint: "http://stub-sink:8080/?key=" + sinkKeyMarker, Token: sinkTokenMarker},
		"no token":                      operator.SinkRequest{Endpoint: "https://receiver.example.test/?key=" + sinkKeyMarker},
		"no endpoint":                   operator.SinkRequest{Token: sinkTokenMarker},
		"a token with a newline":        operator.SinkRequest{Endpoint: "https://receiver.example.test/", Token: sinkTokenMarker + "\n"},
		"not JSON":                      `{"endpoint":`,
		"an unknown field":              `{"endpoint":"https://r.example.test","token":"t","kind":"stub"}`,
	} {
		r := e.do(tok, http.MethodPut, "/v1/sink", body)
		if r.status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %s", name, r.status, r.body)
			continue
		}
		for _, m := range []string{sinkKeyMarker, sinkTokenMarker} {
			if strings.Contains(string(r.body), m) {
				t.Errorf("%s: the refusal repeats %q", name, m)
			}
		}
	}
	r := e.do(tok, http.MethodPut, "/v1/sink", operator.SinkRequest{Endpoint: "http://stub-sink:8080/records", Token: "t"})
	if !strings.Contains(r.errorText(t), "LAWANG_INSECURE_SINKS") {
		t.Errorf("the refusal of plain http does not name the switch: %s", r.body)
	}
	if n := e.adminCount("SELECT count(*) FROM lawang.vault_credentials"); n != 0 {
		t.Errorf("refused requests left %d vault rows", n)
	}

	// The control: the same plain http endpoint with the switch on is stored.
	e.want(e.doOn(e.insecureSinkHandler(), tok, http.MethodPut, "/v1/sink",
		operator.SinkRequest{Endpoint: "http://stub-sink:8080/records", Token: "t"}), http.StatusOK, "plain http with the switch")
}

// TestASinkEntryThatIsNotASinksIsAConflict. PUT never stores one, so an entry under the sink's
// key that the worker would refuse was written by something else, or stored under
// LAWANG_INSECURE_SINKS before it was turned off: the request is fine and the stored state is not,
// which is a 409 naming no value, and putting the sink again replaces it. Each case is an entry the
// worker halts the tenant on (tenantsink.Read), so GET never shows it as a working sink.
func TestASinkEntryThatIsNotASinksIsAConflict(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields map[string]string
	}{
		{"a token and no endpoint", map[string]string{tenantsink.FieldToken: sinkTokenMarker}},
		{"an endpoint and no token", map[string]string{tenantsink.FieldEndpoint: "https://receiver.example.test/?key=" + sinkKeyMarker}},
		{"an ftp endpoint", map[string]string{tenantsink.FieldEndpoint: "ftp://receiver.example.test/" + sinkKeyMarker, tenantsink.FieldToken: sinkTokenMarker}},
		{"an endpoint with user information", map[string]string{tenantsink.FieldEndpoint: "https://u:" + sinkKeyMarker + "@receiver.example.test/", tenantsink.FieldToken: sinkTokenMarker}},
		{"plain http, with serve's switch off", map[string]string{tenantsink.FieldEndpoint: "http://stub-sink:8080/records?key=" + sinkKeyMarker, tenantsink.FieldToken: sinkTokenMarker}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			tok := e.issue(tenantA)
			c, err := vault.NewCredential(tc.fields)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.v.Store(e.ctx, tenantA, provider.SinkKey, c); err != nil {
				t.Fatal(err)
			}
			r := e.do(tok, http.MethodGet, "/v1/sink", nil)
			e.want(r, http.StatusConflict, "GET a stored entry that is not a sink's")
			if got := r.errorText(t); got != operator.ErrStoredSinkInvalid.Error() {
				t.Errorf("the conflict says %q, want %q", got, operator.ErrStoredSinkInvalid)
			}
			for _, m := range []string{sinkTokenMarker, sinkKeyMarker} {
				if strings.Contains(string(r.body), m) {
					t.Errorf("the conflict repeats a stored value: %s", r.body)
				}
			}
			e.want(e.do(tok, http.MethodPut, "/v1/sink", operator.SinkRequest{Endpoint: "https://r.example.test", Token: "t"}),
				http.StatusOK, "PUT over it")
			e.want(e.do(tok, http.MethodGet, "/v1/sink", nil), http.StatusOK, "GET after the PUT")
		})
	}

	// The control for the last case: the same plain http entry, read by a serve that runs with
	// the switch on, is a working sink, as it is to a worker with the switch on.
	e := setup(t)
	tok := e.issue(tenantA)
	c, err := vault.NewCredential(map[string]string{tenantsink.FieldEndpoint: "http://stub-sink:8080/records", tenantsink.FieldToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.v.Store(e.ctx, tenantA, provider.SinkKey, c); err != nil {
		t.Fatal(err)
	}
	e.want(e.doOn(e.insecureSinkHandler(), tok, http.MethodGet, "/v1/sink", nil), http.StatusOK, "GET plain http with the switch on")
}

// TestPutSinkAnswers503WhenTheVaultDoesNot. An unreachable vault is waited out, not fixed by the
// operator, so it is not a 400.
func TestPutSinkAnswers503WhenTheVaultDoesNot(t *testing.T) {
	e := setup(t)
	tok := e.issue(tenantA)
	h := e.handlerWith(&failingVault{Vault: e.v, failStoreAfter: 0})
	r := e.doOn(h, tok, http.MethodPut, "/v1/sink", operator.SinkRequest{Endpoint: "https://r.example.test", Token: "t"})
	e.want(r, http.StatusServiceUnavailable, "PUT with the vault down")
}
