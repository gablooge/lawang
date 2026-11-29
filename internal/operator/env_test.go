package operator_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/fake"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/testdb"
	"github.com/gablooge/lawang/internal/vault"
)

// regKey is the provider key of the registrar double, and plainKey that of a provider with no
// registrar at all.
const (
	regKey   = "fakereg"
	plainKey = "fakeplain"
	// goodToken is the only credential the registrar double takes.
	goodToken = "lawang-test-provider-token-3f9a1c"
	tenantA   = tenancy.ID("tenant_a")
	tenantB   = tenancy.ID("tenant_b")
)

// testKey is a throwaway vault master key, 32 bytes of this file's own.
var testKey = []byte("lawang-operator-test-vault-key!!")

// registrar is a strict double of a provider with a Registrar: it takes a vault credential whose
// token is goodToken and nothing else, registers one subscription per resource it is told about,
// keeps an existing registration's external id the way an update in place does, and records every
// call.
type registrar struct {
	*fake.Provider

	mu            sync.Mutex
	resources     []string
	registerErr   error
	deregisterErr error
	tamper        func(*provider.Subscription) // a registrar bug, applied to what it returns
	generation    int
	existingSeen  [][]provider.Subscription
	deregistered  []provider.Subscription
	// v is the vault Deregister reads the tenant's token from, the way ClickUp's does, so that a
	// deregistration with a refused credential in the vault fails here too.
	v vault.Vault
	// entered and release, when set, hold Register open until the test lets it go: entered is
	// closed once Register has started, and Register then waits for release to be closed.
	entered, release chan struct{}
	events           []string // "registered" and "deregistered", in the order they happened
	onRegister       func()   // called at the start of Register, outside the mutex
}

func newRegistrar(resources ...string) *registrar {
	return &registrar{Provider: fake.New(regKey), resources: resources}
}

func (r *registrar) Register(_ context.Context, t tenancy.ID, cred provider.Credential, existing []provider.Subscription) ([]provider.Subscription, error) {
	r.mu.Lock()
	entered, release, onRegister := r.entered, r.release, r.onRegister
	r.mu.Unlock()
	if onRegister != nil {
		onRegister()
	}
	if release != nil {
		// Waited for outside the mutex, so that nothing about this double serializes what the
		// code under test does not.
		close(entered)
		<-release
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	defer func() { r.events = append(r.events, "registered") }()
	r.existingSeen = append(r.existingSeen, slices.Clone(existing))
	if r.registerErr != nil {
		return nil, r.registerErr
	}
	c, ok := cred.(vault.Credential)
	if !ok {
		return nil, provider.ErrBadCredential
	}
	if tok, err := c.Field("token"); err != nil || tok != goodToken {
		return nil, fmt.Errorf("%w: the token is not the one this double takes", provider.ErrBadCredential)
	}
	for _, s := range existing {
		if len(s.Secret) != 0 {
			return nil, errors.New("the registrar was handed a secret, which List never returns")
		}
	}
	r.generation++
	var out []provider.Subscription
	for _, res := range r.resources {
		ext := fmt.Sprintf("ext-%s-%d", res, r.generation)
		for _, s := range existing {
			if s.Resource == res {
				ext = s.External // updated in place
			}
		}
		s := provider.Subscription{
			ID: "chosen-by-the-registrar", Tenant: t, Provider: regKey, Resource: res, External: ext,
			Secret: []byte("lawang-test-webhook-secret-" + res),
		}
		if r.tamper != nil {
			r.tamper(&s)
		}
		out = append(out, s)
	}
	return out, nil
}

func (r *registrar) Renew(_ context.Context, s provider.Subscription) (provider.Subscription, error) {
	return s, nil
}

func (r *registrar) Deregister(ctx context.Context, s provider.Subscription) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deregisterErr != nil {
		return r.deregisterErr
	}
	c, err := r.v.Fetch(ctx, s.Tenant, regKey)
	if err != nil {
		return err
	}
	if tok, err := c.Field("token"); err != nil || tok != goodToken {
		return fmt.Errorf("%w: the vault holds a token the provider refuses", provider.ErrBadCredential)
	}
	r.deregistered = append(r.deregistered, s)
	r.events = append(r.events, "deregistered")
	return nil
}

func (r *registrar) set(f func(*registrar)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r)
}

func (r *registrar) deregisteredResources() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, s := range r.deregistered {
		out = append(out, s.Resource)
	}
	slices.Sort(out)
	return out
}

// stubHub is never reached: these tests post to /v1 only.
type stubHub struct{}

func (stubHub) Accept(context.Context, provider.Entry, provider.Request) (ingress.Verdict, error) {
	return ingress.Parked, nil
}

type env struct {
	t       testing.TB
	ctx     context.Context
	db      *store.DB
	tdb     testdb.Database
	v       *vault.Local
	reg     *registrar
	pr      *provider.Registry
	handler http.Handler
	logs    *bytes.Buffer
	// lockCheck is the API's Options.LockCheck, for the tests that lose a deletion's lock.
	lockCheck time.Duration
}

// setup gives a test its own migrated database, as the application role, a local vault, the
// registrar double and the handler serve builds around the API's routes.
func setup(t *testing.T) *env {
	t.Helper()
	e := openEnv(t)
	r := newRegistrar("ws1", "ws2")
	r.v = e.v
	pr, err := provider.NewRegistry(r, fake.New(plainKey))
	if err != nil {
		t.Fatal(err)
	}
	e.reg, e.pr = r, pr
	e.handler = e.handlerWith(e.v)
	return e
}

// openEnv is the part of an env every test shares: its own migrated database, as the application
// role, and a local vault. The providers and the handler are the caller's.
func openEnv(t *testing.T) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	tdb := testdb.New(t)
	db, err := store.Open(ctx, tdb.URL)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(db.Close)
	if _, err := db.Migrate(ctx, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	v, err := vault.NewLocal(db, vault.LocalOptions{Key: testKey})
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, ctx: ctx, db: db, tdb: tdb, v: v, logs: &bytes.Buffer{}}
}

// handlerWith is the handler serve builds around an API whose vault is v.
func (e *env) handlerWith(v vault.Vault) http.Handler {
	e.t.Helper()
	api, err := operator.New(operator.Options{DB: e.db, Registry: e.pr, Vault: v, Logger: slog.New(slog.NewTextHandler(e.logs, nil)),
		LockCheck: e.lockCheck})
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := ingress.New(e.pr, stubHub{}, ingress.Options{Routes: api.Routes(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		e.t.Fatalf("ingress.New with the API's routes: %v", err)
	}
	return h
}

// failingVault is a vault whose Store succeeds failStoreAfter times and then refuses, the way a
// vault whose backend went away part of the way through would.
type failingVault struct {
	vault.Vault
	mu             sync.Mutex
	stores         int
	failStoreAfter int
}

func (f *failingVault) Store(ctx context.Context, t tenancy.ID, p string, c vault.Credential) error {
	f.mu.Lock()
	f.stores++
	n := f.stores
	f.mu.Unlock()
	if n > f.failStoreAfter {
		return vault.ErrUnavailable
	}
	return f.Vault.Store(ctx, t, p, c)
}

// issue returns a new operator token for tenant.
func (e *env) issue(t tenancy.ID) string {
	e.t.Helper()
	tok, err := operator.IssueCredential(e.ctx, e.db, t.String())
	if err != nil {
		e.t.Fatalf("IssueCredential: %v", err)
	}
	return tok
}

// response is one answer of the API.
type response struct {
	status int
	header http.Header
	body   []byte
}

func (r response) decode(t testing.TB, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("the answer is not JSON (%v): %s", err, r.body)
	}
}

func (r response) errorText(t testing.TB) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	r.decode(t, &e)
	return e.Error
}

// do sends one request with token as the bearer credential (none when it is empty).
func (e *env) do(token, method, path string, body any) response {
	e.t.Helper()
	return e.doOn(e.handler, token, method, path, body)
}

// doOn is do, served by h.
func (e *env) doOn(h http.Handler, token, method, path string, body any) response {
	e.t.Helper()
	var raw []byte
	switch b := body.(type) {
	case nil:
	case string:
		raw = []byte(b)
	default:
		var err error
		if raw, err = json.Marshal(b); err != nil {
			e.t.Fatal(err)
		}
	}
	var rd io.Reader = http.NoBody
	if body != nil {
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequestWithContext(e.ctx, method, "http://lawang.test"+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return e.serve(h, req, raw)
}

// serve answers req with h and holds the answer to docs/api/openapi.yaml (openapi_test.go).
// Every request a test of this package sends goes through here, the ones a test builds itself
// included, so every answer any test sees is also a test of the spec. body is what req carries,
// for the check that the spec takes the body of a request that succeeded.
func (e *env) serve(h http.Handler, req *http.Request, body []byte) response {
	e.t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	r := response{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
	checkAgainstSpec(e.t, req.Method, req.URL.RequestURI(), body, r)
	return r
}

func (e *env) want(r response, status int, what string) {
	e.t.Helper()
	if r.status != status {
		e.t.Fatalf("%s: status %d, want %d: %s", what, r.status, status, r.body)
	}
}

// connection reads the registrar double's connection through the API.
func (e *env) connection(token string) operator.Connection {
	e.t.Helper()
	r := e.do(token, http.MethodGet, "/v1/connections/"+regKey, nil)
	e.want(r, http.StatusOK, "GET the connection")
	var c operator.Connection
	r.decode(e.t, &c)
	return c
}

// subscriptionCount counts a tenant's subscription rows as the superuser, so that row-level
// security cannot hide a row from the count.
func (e *env) subscriptionCount(t tenancy.ID) int {
	e.t.Helper()
	return e.adminCount("SELECT count(*) FROM lawang.subscriptions WHERE tenant_id = '" + t.String() + "'")
}

func (e *env) adminCount(sql string) int {
	e.t.Helper()
	var n int
	if err := e.admin().QueryRow(e.ctx, sql).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// admin is a connection as the superuser, closed when the test ends.
func (e *env) admin() *pgx.Conn {
	e.t.Helper()
	conn, err := pgx.Connect(e.ctx, e.tdb.AdminURL)
	if err != nil {
		e.t.Fatalf("connect as the superuser: %v", err)
	}
	e.t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// recordingVault records the tenant of every Fetch, so a test can show whose credential was read.
type recordingVault struct {
	vault.Vault
	mu      sync.Mutex
	fetched []tenancy.ID
}

func (r *recordingVault) Fetch(ctx context.Context, t tenancy.ID, p string) (vault.Credential, error) {
	r.mu.Lock()
	r.fetched = append(r.fetched, t)
	r.mu.Unlock()
	return r.Vault.Fetch(ctx, t, p)
}

func (r *recordingVault) reads() []tenancy.ID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.fetched)
}
