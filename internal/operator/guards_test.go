package operator_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider"
)

// TestARegistrarsSubscriptionForAnotherTenantOrProviderIsNotStored. Row-level security would
// refuse a row for another tenant on its own, but nothing would refuse a row for another provider:
// it would be stored under this tenant and resolve deliveries of a provider this connection is not.
func TestARegistrarsSubscriptionForAnotherTenantOrProviderIsNotStored(t *testing.T) {
	t.Parallel()
	for name, tamper := range map[string]func(*provider.Subscription){
		"another provider": func(s *provider.Subscription) { s.Provider = plainKey },
		"another tenant":   func(s *provider.Subscription) { s.Tenant = tenantB },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := setup(t)
			tok := e.issue(tenantA)
			e.want(e.create(tok, regKey), http.StatusCreated, "create")
			e.reg.set(func(r *registrar) { r.tamper = tamper })
			e.want(e.complete(tok, regKey, map[string]string{"token": goodToken}), http.StatusBadGateway, "complete")
			if n := e.adminCount("SELECT count(*) FROM lawang.subscriptions"); n != 0 {
				t.Errorf("%d rows were stored from a registrar that returned %s's subscription", n, name)
			}
		})
	}
}

// TestARegistrationTheTableRefusesIsAConflictAndNotAnOutage. ADR 15 decision 3: a second row of
// one tenant carrying one registration id is refused by the table, and the operator API answers it
// as something to look at (409) rather than as an outage to retry (5xx), naming no value.
func TestARegistrationTheTableRefusesIsAConflictAndNotAnOutage(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	// Both workspaces come back carrying one webhook id.
	e.reg.set(func(r *registrar) { r.tamper = func(s *provider.Subscription) { s.External = "ext-shared" } })
	r := e.complete(tok, regKey, map[string]string{"token": goodToken})
	e.want(r, http.StatusConflict, "complete")
	if msg := r.errorText(t); !strings.Contains(msg, "subscription conflict") || strings.Contains(msg, "ext-shared") {
		t.Errorf("error %q, want the conflict named and the registration id left out", msg)
	}
	if c := e.connection(tok); c.State != operator.StatePending {
		t.Errorf("the connection became %s after a refused registration", c.State)
	}
}

// TestAMalformedCredentialIsRefusedBeforeTheDatabase. The shape of a token is checked before
// anything is looked up, so a header nobody could hold costs no query. It is shown with a database
// that is closed: a malformed credential is still a 401, and the control, a well-formed token,
// is not, because answering that one needs the lookup.
func TestAMalformedCredentialIsRefusedBeforeTheDatabase(t *testing.T) {
	t.Parallel()
	e := setup(t)
	valid := e.issue(tenantA)
	reg, err := provider.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	api, err := operator.New(operator.Options{DB: e.db, Registry: reg, Vault: e.v,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	h, err := ingress.New(reg, stubHub{}, ingress.Options{Routes: api.Routes(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	e.db.Close()
	status := func(authorization string) int {
		req := httptest.NewRequestWithContext(e.ctx, http.MethodGet, "http://lawang.test/v1/health", nil)
		req.Header.Set("Authorization", authorization)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for name, token := range map[string]string{
		"no prefix":         "xxxx" + valid[len(operator.TokenPrefix):],
		"not base64":        valid[:len(valid)-1] + "!",
		"a padded spelling": valid[:len(valid)-1] + "=",
	} {
		if got := status("Bearer " + token); got != http.StatusUnauthorized {
			t.Errorf("%s: status %d with the database closed, want 401 before any lookup", name, got)
		}
	}
	if got := status("Bearer " + valid); got == http.StatusUnauthorized || got == http.StatusOK {
		t.Errorf("the control: a well-formed token answered %d with the database closed, so the cases above prove nothing", got)
	}
}
