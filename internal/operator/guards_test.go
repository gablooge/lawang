package operator_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/vault"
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
			// Tenant B holds a credential of its own, so that using it by mistake would succeed and
			// be seen, rather than fail quietly.
			cred, err := vault.NewCredential(map[string]string{"token": goodToken})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.v.Store(e.ctx, tenantB, regKey, cred); err != nil {
				t.Fatal(err)
			}
			rv := &recordingVault{Vault: e.v}
			h := e.handlerWith(rv)
			e.reg.set(func(r *registrar) { r.tamper = tamper; r.v = rv })
			r := e.doOn(h, tok, http.MethodPost, "/v1/connections/"+regKey+"/complete",
				map[string]any{"credential": map[string]string{"token": goodToken}})
			e.want(r, http.StatusBadGateway, "complete")
			if n := e.adminCount("SELECT count(*) FROM lawang.subscriptions"); n != 0 {
				t.Errorf("%d rows were stored from a registrar that returned %s's subscription", n, name)
			}
			// The undo still removes both webhooks, which were made with tenant A's credential,
			// and it does so as tenant A and this provider, whatever the registrar labelled them.
			e.reg.mu.Lock()
			deregistered := slices.Clone(e.reg.deregistered)
			e.reg.mu.Unlock()
			if len(deregistered) != 2 {
				t.Errorf("%d deregistrations, want both webhooks undone", len(deregistered))
			}
			for _, s := range deregistered {
				if s.Tenant != tenantA || s.Provider != regKey {
					t.Errorf("the undo deregistered %v as tenant %s, provider %s, on a request authenticated as %s",
						s.Resource, s.Tenant, s.Provider, tenantA)
				}
			}
			for _, read := range rv.reads() {
				if read != tenantA {
					t.Errorf("the vault was read for tenant %s on a request authenticated as %s", read, tenantA)
				}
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
	// And it is undone: both webhooks the registrar created are deregistered, the row that was
	// written before the refusal is gone, and so is the credential nothing was registered with.
	// A webhook left behind would post deliveries no row records, and the retry would meet it.
	if got := e.reg.deregisteredResources(); !slices.Equal(got, []string{"ws1", "ws2"}) {
		t.Errorf("deregistered %v, want both webhooks this completion created", got)
	}
	if n := e.subscriptionCount(tenantA); n != 0 {
		t.Errorf("%d rows are left from the refused registration", n)
	}
	if _, err := e.v.Fetch(e.ctx, tenantA, regKey); !errors.Is(err, vault.ErrNotFound) {
		t.Errorf("the credential of a refused completion is still stored: %v", err)
	}
	// The retry works once the registrar behaves.
	e.reg.set(func(r *registrar) { r.tamper = nil })
	e.want(e.complete(tok, regKey, map[string]string{"token": goodToken}), http.StatusOK, "the retry")
}

// TestAnUpdatedRowIsNotUndone. On a re-registration a webhook an existing row records is that
// row's, and the undo leaves it whatever happened: one that came back as an unchanged update in
// place, and one the registrar returned for a new workspace while another row already carries it,
// which is exactly what the 409 is. Deregistering that one would delete ws1's live webhook at the
// provider while ws1's row and the connection still read active. The error says it was left.
func TestAnUpdatedRowIsNotUndone(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	e.want(e.complete(tok, regKey, map[string]string{"token": goodToken}), http.StatusOK, "complete")
	// ws3 is new and collides with ws1's webhook id, so the second completion is refused after ws1
	// and ws2 were updated in place.
	e.reg.set(func(r *registrar) {
		r.resources = []string{"ws1", "ws2", "ws3"}
		r.tamper = func(s *provider.Subscription) {
			if s.Resource == "ws3" {
				s.External = "ext-ws1-1"
			}
		}
	})
	r := e.complete(tok, regKey, map[string]string{"token": goodToken})
	e.want(r, http.StatusConflict, "complete again")
	if got := e.reg.deregisteredResources(); len(got) != 0 {
		t.Errorf("deregistered %v, want nothing: every webhook returned is one a kept row records", got)
	}
	if msg := r.errorText(t); !strings.Contains(msg, "1 webhooks the registrar returned were left in place") {
		t.Errorf("error %q, want it to say the shared webhook was left", msg)
	}
	if n := e.subscriptionCount(tenantA); n != 2 {
		t.Errorf("%d rows, want ws1 and ws2 kept", n)
	}
	if c := e.connection(tok); c.State != operator.StateActive {
		t.Errorf("the connection is %s, want it still active", c.State)
	}
}

// TestAnUndoThatFailsSaysWhatItLeft. The error is the only record of what a failed undo left
// behind, so each thing it could not do is in it: a webhook it could not deregister, and a
// credential it could not put back.
func TestAnUndoThatFailsSaysWhatItLeft(t *testing.T) {
	t.Parallel()
	t.Run("a webhook", func(t *testing.T) {
		t.Parallel()
		e := setup(t)
		tok := e.issue(tenantA)
		e.want(e.create(tok, regKey), http.StatusCreated, "create")
		e.reg.set(func(r *registrar) {
			r.tamper = func(s *provider.Subscription) { s.External = "ext-shared" }
			r.deregisterErr = errors.New("the provider is down")
		})
		r := e.complete(tok, regKey, map[string]string{"token": goodToken})
		e.want(r, http.StatusConflict, "complete")
		if msg := r.errorText(t); !strings.Contains(msg, "2 webhooks or rows this call created could not be removed again") {
			t.Errorf("error %q, want it to say what was left at the provider", msg)
		}
	})
	t.Run("the credential", func(t *testing.T) {
		t.Parallel()
		e := setup(t)
		tok := e.issue(tenantA)
		e.want(e.create(tok, regKey), http.StatusCreated, "create")
		e.want(e.complete(tok, regKey, map[string]string{"token": goodToken}), http.StatusOK, "complete")
		// A vault that takes the new credential and then refuses the put-back.
		fv := &failingVault{Vault: e.v, failStoreAfter: 1}
		h := e.handlerWith(fv)
		r := e.doOn(h, tok, http.MethodPost, "/v1/connections/"+regKey+"/complete",
			map[string]any{"credential": map[string]string{"token": "a-token-the-provider-refuses"}})
		e.want(r, http.StatusBadRequest, "complete with a refused token")
		if msg := r.errorText(t); !strings.Contains(msg, "the credential stored before could not be put back") {
			t.Errorf("error %q, want it to say the credential was not put back", msg)
		}
	})
}

// TestARefusedTokenDoesNotReplaceAWorkingOne. Re-running "lawang connect" is documented as safe.
// With a mistyped token it must leave the connection as it was: the vault keeps the token that
// works, and the connection can still be deleted, which needs that token to deregister.
func TestARefusedTokenDoesNotReplaceAWorkingOne(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	e.want(e.complete(tok, regKey, map[string]string{"token": goodToken}), http.StatusOK, "complete")

	e.want(e.complete(tok, regKey, map[string]string{"token": "a-mistyped-token"}), http.StatusBadRequest, "complete with a refused token")
	c, err := e.v.Fetch(e.ctx, tenantA, regKey)
	if err != nil {
		t.Fatalf("the credential is gone: %v", err)
	}
	if got, _ := c.Field("token"); got != goodToken {
		t.Error("the vault holds the refused token in place of the one that works")
	}
	if c := e.connection(tok); c.State != operator.StateActive || len(c.Subscriptions) != 2 {
		t.Errorf("connection %+v, want it as it was", c)
	}
	e.want(e.do(tok, http.MethodDelete, "/v1/connections/"+regKey, nil), http.StatusOK, "delete afterwards")
}

// TestTheUndoOutlivesTheRequest. The commonest reason a completion fails is that its request ran
// out of time, so the undo runs on a context of its own: the credential that worked is put back
// even when the request's context is already gone.
func TestTheUndoOutlivesTheRequest(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	e.want(e.complete(tok, regKey, map[string]string{"token": goodToken}), http.StatusOK, "complete")

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	e.reg.set(func(r *registrar) {
		r.onRegister = cancel
		r.registerErr = context.Canceled
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://lawang.test/v1/connections/"+regKey+"/complete",
		strings.NewReader(`{"credential":{"token":"a-token-that-never-registered"}}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	e.handler.ServeHTTP(httptest.NewRecorder(), req)
	if ctx.Err() == nil {
		t.Fatal("the request's context was never cancelled, so this proves nothing")
	}
	c, err := e.v.Fetch(e.ctx, tenantA, regKey)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := c.Field("token"); got != goodToken {
		t.Error("the credential was not put back: the undo ran on the request's dead context")
	}
}

// TestACompletionAndADeletionOfOneConnectionDoNotInterleave. A deletion that ran while a
// completion was between its registration and its rows would list no subscription, revoke the
// credential, delete the connection, and leave the completion to write rows for webhooks nobody
// will ever deregister. The per-connection lock makes the deletion wait.
func TestACompletionAndADeletionOfOneConnectionDoNotInterleave(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	e.want(e.create(tok, regKey), http.StatusCreated, "create")
	entered, release := make(chan struct{}), make(chan struct{})
	e.reg.set(func(r *registrar) { r.entered, r.release = entered, release })

	completed := make(chan response, 1)
	go func() { completed <- e.complete(tok, regKey, map[string]string{"token": goodToken}) }()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the completion never reached the registrar")
	}
	e.reg.set(func(r *registrar) { r.entered, r.release = nil, nil })
	deleted := make(chan response, 1)
	go func() { deleted <- e.do(tok, http.MethodDelete, "/v1/connections/"+regKey, nil) }()
	select {
	case r := <-deleted:
		close(release)
		<-completed
		t.Fatalf("the deletion finished (%d) while the completion was still registering", r.status)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	if r := <-completed; r.status != http.StatusOK {
		t.Fatalf("complete: %d %s", r.status, r.body)
	}
	if r := <-deleted; r.status != http.StatusOK {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	e.reg.mu.Lock()
	events := slices.Clone(e.reg.events)
	e.reg.mu.Unlock()
	if !slices.Equal(events, []string{"registered", "deregistered", "deregistered"}) {
		t.Errorf("events %v, want the registration and then both deregistrations", events)
	}
	if n := e.subscriptionCount(tenantA); n != 0 {
		t.Errorf("%d rows are left after the deletion", n)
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
