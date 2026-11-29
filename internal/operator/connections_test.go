package operator_test

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/vault"
)

// complete posts a completion with the given credential fields.
func (e *env) complete(token, key string, fields map[string]string) response {
	e.t.Helper()
	return e.do(token, http.MethodPost, "/v1/connections/"+key+"/complete", map[string]any{"credential": fields})
}

func (e *env) create(token, key string) response {
	e.t.Helper()
	return e.do(token, http.MethodPost, "/v1/connections", map[string]string{"provider": key})
}

func resources(c operator.Connection) []string {
	var out []string
	for _, s := range c.Subscriptions {
		out = append(out, s.Resource)
	}
	return out
}

func TestAConnectionIsCreatedCompletedAndDeleted(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)

	r := e.create(tok, regKey)
	e.want(r, http.StatusCreated, "create")
	var c operator.Connection
	r.decode(t, &c)
	if c.Provider != regKey || c.State != operator.StatePending || len(c.Subscriptions) != 0 {
		t.Errorf("created %+v, want a pending connection with nothing registered", c)
	}
	// Creating again is safe and changes nothing.
	r = e.create(tok, regKey)
	e.want(r, http.StatusOK, "create again")

	r = e.complete(tok, regKey, map[string]string{"token": goodToken})
	e.want(r, http.StatusOK, "complete")
	r.decode(t, &c)
	if c.State != operator.StateActive || !slices.Equal(resources(c), []string{"ws1", "ws2"}) {
		t.Fatalf("completed %+v, want active with ws1 and ws2", c)
	}
	// The webhook secret the registrar issued is in no answer, under any name.
	if bytes.Contains(r.body, []byte("lawang-test-webhook-secret")) || bytes.Contains(r.body, []byte(goodToken)) {
		t.Errorf("the completion echoes a secret: %s", r.body)
	}
	for _, s := range c.Subscriptions {
		if s.ID == "chosen-by-the-registrar" || len(s.ID) != 26 {
			t.Errorf("subscription id %q: Lawang mints the id, and never takes one it is handed", s.ID)
		}
	}
	stored, err := e.v.Fetch(e.ctx, tenantA, regKey)
	if err != nil {
		t.Fatalf("the credential is not in the vault: %v", err)
	}
	if tok, _ := stored.Field("token"); tok != goodToken {
		t.Error("the vault holds a different credential")
	}

	r = e.do(tok, http.MethodDelete, "/v1/connections/"+regKey, nil)
	e.want(r, http.StatusOK, "delete")
	if got := e.reg.deregisteredResources(); !slices.Equal(got, []string{"ws1", "ws2"}) {
		t.Errorf("deregistered %v, want every subscription deregistered at the provider", got)
	}
	if n := e.subscriptionCount(tenantA); n != 0 {
		t.Errorf("%d subscription rows are left", n)
	}
	if _, err := e.v.Fetch(e.ctx, tenantA, regKey); !errors.Is(err, vault.ErrNotFound) {
		t.Errorf("the credential is still in the vault: %v", err)
	}
	e.want(e.do(tok, http.MethodGet, "/v1/connections/"+regKey, nil), http.StatusNotFound, "read after delete")
	e.want(e.do(tok, http.MethodDelete, "/v1/connections/"+regKey, nil), http.StatusNotFound, "delete twice")
}

func TestReCompletingUpdatesInPlaceAndDuplicatesNothing(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	r := e.complete(tok, regKey, map[string]string{"token": goodToken})
	e.want(r, http.StatusOK, "complete")
	var first, second operator.Connection
	r.decode(t, &first)

	r = e.complete(tok, regKey, map[string]string{"token": goodToken})
	e.want(r, http.StatusOK, "complete again")
	r.decode(t, &second)

	if n := e.subscriptionCount(tenantA); n != 2 {
		t.Errorf("%d subscription rows after completing twice, want 2", n)
	}
	for i := range first.Subscriptions {
		if first.Subscriptions[i] != second.Subscriptions[i] {
			t.Errorf("subscription %d changed from %+v to %+v: re-registering keeps the row and its id", i,
				first.Subscriptions[i], second.Subscriptions[i])
		}
	}
	// The second registration was handed what the first stored, without secrets.
	e.reg.mu.Lock()
	seen := e.reg.existingSeen
	e.reg.mu.Unlock()
	if len(seen) != 2 || len(seen[0]) != 0 || len(seen[1]) != 2 {
		t.Fatalf("Register saw %v, want nothing the first time and the two rows the second", seen)
	}
	if len(e.reg.deregisteredResources()) != 0 {
		t.Error("re-registering deregistered something it kept")
	}
}

func TestAResourceTheProviderNoLongerReturnsIsDeregistered(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	e.want(e.complete(tok, regKey, map[string]string{"token": goodToken}), http.StatusOK, "complete")

	e.reg.set(func(r *registrar) { r.resources = []string{"ws2"} })
	r := e.complete(tok, regKey, map[string]string{"token": goodToken})
	e.want(r, http.StatusOK, "complete with one workspace gone")
	var c operator.Connection
	r.decode(t, &c)
	if !slices.Equal(resources(c), []string{"ws2"}) {
		t.Errorf("subscriptions %v, want ws2 alone", resources(c))
	}
	if got := e.reg.deregisteredResources(); !slices.Equal(got, []string{"ws1"}) {
		t.Errorf("deregistered %v, want ws1, whose webhook would otherwise go on posting", got)
	}
}

func TestCompleteRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		key    string
		body   any
		setup  func(*registrar)
		status int
		says   string
	}{
		{"an unknown provider", "nosuch", map[string]any{"credential": map[string]string{"token": goodToken}}, nil, http.StatusNotFound, "no such provider"},
		{"a provider key that is not one", "No-Such", map[string]any{"credential": map[string]string{"token": goodToken}}, nil, http.StatusNotFound, "no such provider"},
		{"no credential", regKey, map[string]any{}, nil, http.StatusBadRequest, "at least one field"},
		{"an empty field", regKey, map[string]any{"credential": map[string]string{"token": ""}}, nil, http.StatusBadRequest, "token"},
		{"a token with a newline", regKey, map[string]any{"credential": map[string]string{"token": goodToken + "\n"}}, nil, http.StatusBadRequest, "token"},
		{"the wrong token", regKey, map[string]any{"credential": map[string]string{"token": "not-it"}}, nil, http.StatusBadRequest, "credential was refused"},
		{"an unknown field", regKey, `{"credential":{"token":"x"},"extra":1}`, nil, http.StatusBadRequest, "request body"},
		{"two objects", regKey, `{"credential":{"token":"x"}}{}`, nil, http.StatusBadRequest, "request body"},
		{"not JSON", regKey, `token=` + goodToken, nil, http.StatusBadRequest, "request body"},
		{"a body over the limit", regKey, `{"credential":{"token":"` + strings.Repeat("a", operator.MaxBody) + `"}}`, nil, http.StatusBadRequest, "request body"},
		{"a provider outage", regKey, map[string]any{"credential": map[string]string{"token": goodToken}},
			func(r *registrar) { r.registerErr = errors.New("lawang-test-internal-detail") }, http.StatusBadGateway, "provider did not complete"},
		{"a deployment with no public URL", regKey, map[string]any{"credential": map[string]string{"token": goodToken}},
			func(r *registrar) { r.registerErr = provider.ErrNotConfigured }, http.StatusServiceUnavailable, "not configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := setup(t)
			tok := e.issue(tenantA)
			e.want(e.create(tok, regKey), http.StatusCreated, "create")
			if tc.setup != nil {
				e.reg.set(tc.setup)
			}
			r := e.do(tok, http.MethodPost, "/v1/connections/"+tc.key+"/complete", tc.body)
			e.want(r, tc.status, tc.name)
			if msg := r.errorText(t); !strings.Contains(msg, tc.says) {
				t.Errorf("error %q, want it to say %q", msg, tc.says)
			}
			for _, secret := range []string{goodToken, "lawang-test-internal-detail"} {
				if bytes.Contains(r.body, []byte(secret)) {
					t.Errorf("the answer carries %q: %s", secret, r.body)
				}
			}
			// Nothing became active, and nothing was registered.
			if c := e.connection(tok); c.State != operator.StatePending || len(c.Subscriptions) != 0 {
				t.Errorf("after a refused completion the connection is %+v", c)
			}
		})
	}
}

func TestAProviderOutageIsLoggedAndNotAnswered(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	e.reg.set(func(r *registrar) { r.registerErr = errors.New("lawang-test-internal-detail") })
	e.want(e.complete(tok, regKey, map[string]string{"token": goodToken}), http.StatusBadGateway, "outage")
	if !strings.Contains(e.logs.String(), "lawang-test-internal-detail") {
		t.Error("the cause of a 502 is not in the log, so nobody can find out what happened")
	}
	if strings.Contains(e.logs.String(), goodToken) {
		t.Error("the log carries the provider credential")
	}
}

func TestCompletingAConnectionThatWasNotCreatedIsRefused(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	r := e.complete(tok, regKey, map[string]string{"token": goodToken})
	e.want(r, http.StatusNotFound, "complete before create")
	if _, err := e.v.Fetch(e.ctx, tenantA, regKey); !errors.Is(err, vault.ErrNotFound) {
		t.Error("a credential was stored for a connection that does not exist")
	}
}

func TestAFailedDeregistrationStopsTheDeletion(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	e.want(e.complete(tok, regKey, map[string]string{"token": goodToken}), http.StatusOK, "complete")

	e.reg.set(func(r *registrar) { r.deregisterErr = errors.New("the provider is down") })
	e.want(e.do(tok, http.MethodDelete, "/v1/connections/"+regKey, nil), http.StatusBadGateway, "delete during an outage")
	if n := e.subscriptionCount(tenantA); n != 2 {
		t.Errorf("%d subscription rows are left, want both: a row is deleted only after its webhook is", n)
	}
	if _, err := e.v.Fetch(e.ctx, tenantA, regKey); err != nil {
		t.Errorf("the credential is gone, so the deregistration can never be retried: %v", err)
	}
	if c := e.connection(tok); c.State != operator.StateActive {
		t.Errorf("connection %+v, want it still there", c)
	}

	e.reg.set(func(r *registrar) { r.deregisterErr = provider.ErrBadCredential })
	e.want(e.do(tok, http.MethodDelete, "/v1/connections/"+regKey, nil), http.StatusBadRequest, "delete with a refused token")

	e.reg.set(func(r *registrar) { r.deregisterErr = nil })
	e.want(e.do(tok, http.MethodDelete, "/v1/connections/"+regKey, nil), http.StatusOK, "delete once it is back")
}

func TestAPendingConnectionIsDeletedWithoutAProviderCall(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	e.want(e.do(tok, http.MethodDelete, "/v1/connections/"+regKey, nil), http.StatusOK, "delete")
	if len(e.reg.deregisteredResources()) != 0 {
		t.Error("deregistered something a pending connection never had")
	}
}

func TestAProviderWithNoRegistrarIsCompletedWithoutSubscriptions(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, plainKey), http.StatusCreated, "create")
	r := e.complete(tok, plainKey, map[string]string{"token": goodToken})
	e.want(r, http.StatusOK, "complete")
	var c operator.Connection
	r.decode(t, &c)
	if c.State != operator.StateActive || len(c.Subscriptions) != 0 {
		t.Errorf("completed %+v, want active with nothing registered", c)
	}
	e.want(e.do(tok, http.MethodDelete, "/v1/connections/"+plainKey, nil), http.StatusOK, "delete")
}

func TestAStoredRowWithoutARegistrarIsNotDeletedBlind(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, plainKey), http.StatusCreated, "create")
	e.want(e.complete(tok, plainKey, map[string]string{"token": goodToken}), http.StatusOK, "complete")
	// A row the API did not write, which nothing here can deregister.
	if _, err := e.admin().Exec(e.ctx, `INSERT INTO lawang.subscriptions (id, tenant_id, provider, resource, workspace_id, external_id, secret)
		VALUES ('01JAAAAAAAAAAAAAAAAAAAAAAA', $1, $2, 'by-hand', 'w', '', '\x01')`, tenantA.String(), plainKey); err != nil {
		t.Fatal(err)
	}
	e.want(e.do(tok, http.MethodDelete, "/v1/connections/"+plainKey, nil), http.StatusBadGateway, "delete")
	if n := e.subscriptionCount(tenantA); n != 1 {
		t.Errorf("%d rows, want the hand-written one kept", n)
	}
}

func TestProvidersAndCapabilities(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	r := e.do(tok, http.MethodGet, "/v1/providers", nil)
	e.want(r, http.StatusOK, "providers")
	var list struct{ Providers []operator.ProviderInfo }
	r.decode(t, &list)
	want := []operator.ProviderInfo{
		{Key: plainKey, Capabilities: []string{operator.CapWebhook, operator.CapDegrader}},
		{Key: regKey, Capabilities: []string{operator.CapWebhook, operator.CapRegistrar, operator.CapDegrader}},
	}
	if len(list.Providers) != len(want) {
		t.Fatalf("providers %+v, want %+v", list.Providers, want)
	}
	for i := range want {
		if list.Providers[i].Key != want[i].Key || !slices.Equal(list.Providers[i].Capabilities, want[i].Capabilities) {
			t.Errorf("provider %d is %+v, want %+v", i, list.Providers[i], want[i])
		}
	}
	r = e.do(tok, http.MethodGet, "/v1/providers/"+regKey, nil)
	e.want(r, http.StatusOK, "one provider")
	e.want(e.do(tok, http.MethodGet, "/v1/providers/nosuch", nil), http.StatusNotFound, "an unknown provider")
	e.want(e.do(tok, http.MethodGet, "/v1/providers/%2e%2e", nil), http.StatusNotFound, "an escaped segment")
}

func TestListShowsEveryConnectionOfTheTenant(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	e.want(e.create(tok, plainKey), http.StatusCreated, "create")
	r := e.do(tok, http.MethodGet, "/v1/connections", nil)
	e.want(r, http.StatusOK, "list")
	var list struct{ Connections []operator.Connection }
	r.decode(t, &list)
	if len(list.Connections) != 2 || list.Connections[0].Provider != plainKey || list.Connections[1].Provider != regKey {
		t.Errorf("listed %+v, want both, by provider key", list.Connections)
	}
	e.want(e.create(tok, "nosuch"), http.StatusNotFound, "create for an unknown provider")
}

func TestTheRestOfV1IsTheAPIsOwn404(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	for _, p := range []string{"/v1", "/v1/", "/v1/nothing", "/v1/connections/" + regKey + "/nothing"} {
		r := e.do(tok, http.MethodGet, p, nil)
		e.want(r, http.StatusNotFound, p)
		if msg := r.errorText(t); msg != "api: no such endpoint" {
			t.Errorf("%s answers %q, want the API's own 404 and not the webhook edge's", p, msg)
		}
		if loc := r.header.Get("Location"); loc != "" {
			t.Errorf("%s redirects to %q", p, loc)
		}
	}
	// A method a route does not take is no endpoint either, and never a redirect.
	e.want(e.do(tok, http.MethodPut, "/v1/connections", nil), http.StatusNotFound, "PUT /v1/connections")
}

func TestNewRefusesWhatIsMissing(t *testing.T) {
	t.Parallel()
	if _, err := operator.New(operator.Options{}); err == nil {
		t.Error("New took no database, registry or vault")
	}
}
