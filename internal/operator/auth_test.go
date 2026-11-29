package operator_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/tenancy"
)

func TestEveryEndpointRefusesARequestWithoutAValidCredential(t *testing.T) {
	t.Parallel()
	e := setup(t)
	valid := e.issue(tenantA)
	revoked := e.issue(tenantB)
	if _, err := operator.RevokeCredentials(e.ctx, e.db, tenantB.String()); err != nil {
		t.Fatal(err)
	}
	// The right shape, and nobody holds it.
	unknown := operator.TokenPrefix + strings.Repeat("A", len(valid)-len(operator.TokenPrefix))

	headers := map[string][]string{
		"none":               nil,
		"empty":              {""},
		"another scheme":     {"Basic " + valid},
		"no scheme":          {valid},
		"two headers":        {"Bearer " + valid, "Bearer " + valid},
		"cut short":          {"Bearer " + valid[:len(valid)-1]},
		"one too long":       {"Bearer " + valid + "A"},
		"no prefix":          {"Bearer " + "xxxx" + valid[4:]},
		"not base64":         {"Bearer " + valid[:len(valid)-1] + "!"},
		"nobody holds it":    {"Bearer " + unknown},
		"revoked":            {"Bearer " + revoked},
		"two spaces":         {"Bearer  " + valid},
		"a megabyte of junk": {"Bearer " + strings.Repeat("x", 1<<20)},
	}
	endpoints := []struct{ method, path string }{
		{http.MethodGet, "/v1/health"},
		{http.MethodGet, "/v1/providers"},
		{http.MethodGet, "/v1/providers/" + regKey},
		{http.MethodGet, "/v1/connections"},
		{http.MethodPost, "/v1/connections"},
		{http.MethodGet, "/v1/connections/" + regKey},
		{http.MethodPost, "/v1/connections/" + regKey + "/complete"},
		{http.MethodDelete, "/v1/connections/" + regKey},
		{http.MethodGet, "/v1/sink"},
		{http.MethodPut, "/v1/sink"},
		{http.MethodDelete, "/v1/sink"},
		{http.MethodGet, "/v1"},
		{http.MethodGet, "/v1/"},
		{http.MethodGet, "/v1/no/such/thing"},
	}
	for name, values := range headers {
		for _, ep := range endpoints {
			req := httptest.NewRequestWithContext(e.ctx, ep.method, "http://lawang.test"+ep.path,
				bytes.NewBufferString(`{"provider":"`+regKey+`"}`))
			for _, v := range values {
				req.Header.Add("Authorization", v)
			}
			rec := httptest.NewRecorder()
			e.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s, %s %s: status %d, want 401", name, ep.method, ep.path, rec.Code)
				continue
			}
			if !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%s, %s %s: no WWW-Authenticate challenge", name, ep.method, ep.path)
			}
		}
	}
	// Nothing about a refused request created anything.
	if n := e.adminCount("SELECT count(*) FROM lawang.connections"); n != 0 {
		t.Errorf("refused requests left %d connections", n)
	}

	// And the control: the valid token is let in, so the refusals above are about the credential.
	r := e.do(valid, http.MethodGet, "/v1/health", nil)
	e.want(r, http.StatusOK, "the valid token")
	var h struct{ Status, Tenant string }
	r.decode(t, &h)
	if h.Status != "ok" || h.Tenant != tenantA.String() {
		t.Errorf("health = %+v, want ok for %s", h, tenantA)
	}
	if !strings.Contains(r.header.Get("Content-Type"), "application/json") || r.header.Get("Cache-Control") != "no-store" {
		t.Errorf("headers %v, want JSON that is not cached", r.header)
	}
}

func TestTheSchemeWordIsCaseInsensitive(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	req := httptest.NewRequestWithContext(e.ctx, http.MethodGet, "http://lawang.test/v1/health", nil)
	req.Header.Set("Authorization", "bearer "+tok)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("status %d, want 200: RFC 7235 makes the scheme case insensitive", rec.Code)
	}
}

func TestTheTenantComesFromTheCredentialAlone(t *testing.T) {
	t.Parallel()
	e := setup(t)
	a, b := e.issue(tenantA), e.issue(tenantB)

	e.want(e.do(a, http.MethodPost, "/v1/connections", map[string]string{"provider": regKey}), http.StatusCreated, "A creates")
	e.want(e.do(a, http.MethodPost, "/v1/connections/"+regKey+"/complete",
		map[string]any{"credential": map[string]string{"token": goodToken}}), http.StatusOK, "A completes")

	// B sees none of it, and can delete none of it.
	e.want(e.do(b, http.MethodGet, "/v1/connections/"+regKey, nil), http.StatusNotFound, "B reads A's connection")
	e.want(e.do(b, http.MethodDelete, "/v1/connections/"+regKey, nil), http.StatusNotFound, "B deletes A's connection")
	r := e.do(b, http.MethodGet, "/v1/connections", nil)
	e.want(r, http.StatusOK, "B lists")
	var list struct{ Connections []operator.Connection }
	r.decode(t, &list)
	if len(list.Connections) != 0 {
		t.Errorf("B lists %v, want nothing of A's", list.Connections)
	}
	// A field naming a tenant is not a field this API has.
	e.want(e.do(b, http.MethodPost, "/v1/connections", map[string]string{"provider": regKey, "tenant": tenantA.String()}),
		http.StatusBadRequest, "a body naming a tenant")
	if got := e.connection(a); len(got.Subscriptions) != 2 || got.State != operator.StateActive {
		t.Errorf("A's connection after B's attempts: %+v", got)
	}
	if n := e.subscriptionCount(tenantB); n != 0 {
		t.Errorf("tenant B has %d subscriptions", n)
	}
}

func TestIssueCredentialRefuses(t *testing.T) {
	t.Parallel()
	e := setup(t)
	if _, err := operator.IssueCredential(e.ctx, e.db, tenancy.Sentinel.String()); !errors.Is(err, operator.ErrSentinelTenant) {
		t.Errorf("the sentinel tenant: err = %v, want ErrSentinelTenant", err)
	}
	for _, bad := range []string{"", "a b", strings.Repeat("a", 65), "t;drop"} {
		if _, err := operator.IssueCredential(e.ctx, e.db, bad); !errors.Is(err, tenancy.ErrInvalidID) {
			t.Errorf("tenant %q: err = %v, want ErrInvalidID", bad, err)
		}
	}
	if _, err := operator.RevokeCredentials(e.ctx, e.db, ""); !errors.Is(err, tenancy.ErrInvalidID) {
		t.Errorf("revoke for no tenant: err = %v, want ErrInvalidID", err)
	}
	if n := e.adminCount("SELECT count(*) FROM lawang.operator_credentials"); n != 0 {
		t.Errorf("%d credentials were stored by refused calls", n)
	}
}

func TestTheSentinelCannotHoldACredentialEvenWrittenByHand(t *testing.T) {
	t.Parallel()
	e := setup(t)
	// Past IssueCredential's own refusal: the foreign key needs a tenants row, and the tenants
	// table refuses the sentinel, so the database says no on its own.
	conn := e.admin()
	_, err := conn.Exec(e.ctx, `INSERT INTO lawang.operator_credentials (token_hash, tenant_id) VALUES ($1, '_parked')`,
		make([]byte, 32))
	if err == nil {
		t.Fatal("the table took a credential for the sentinel tenant")
	}
}

func TestATokenIsStoredOnlyAsItsHash(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tok := e.issue(tenantA)
	second := e.issue(tenantA)
	if tok == second {
		t.Fatal("two credentials came out the same")
	}
	sum := sha256.Sum256([]byte(tok))
	conn := e.admin()
	var stored, found int
	if err := conn.QueryRow(e.ctx, `SELECT count(*) FROM lawang.operator_credentials WHERE token_hash = $1`, sum[:]).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(e.ctx, `SELECT count(*) FROM lawang.operator_credentials
		WHERE position(convert_to($1, 'UTF8') in token_hash) > 0 OR tenant_id::text LIKE '%' || $1 || '%'`, tok).Scan(&found); err != nil {
		t.Fatal(err)
	}
	if stored != 1 || found != 0 {
		t.Errorf("rows with the hash %d (want 1), rows with the token itself %d (want 0)", stored, found)
	}
	// Both work, and revoking takes both.
	e.want(e.do(tok, http.MethodGet, "/v1/health", nil), http.StatusOK, "the first")
	e.want(e.do(second, http.MethodGet, "/v1/health", nil), http.StatusOK, "the second")
	n, err := operator.RevokeCredentials(e.ctx, e.db, tenantA.String())
	if err != nil || n != 2 {
		t.Fatalf("revoke = %d, %v, want 2", n, err)
	}
	e.want(e.do(tok, http.MethodGet, "/v1/health", nil), http.StatusUnauthorized, "after revoke")
}
