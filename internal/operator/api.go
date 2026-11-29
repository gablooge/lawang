// Package operator is the /v1 operator API (docs/architecture.md section 4, and
// docs/adr/0017-operator-api.md): the providers this deployment serves and what each can do, the
// lifecycle of a tenant's connection to one of them, created, completed and deleted, and the
// tenant's sink (docs/adr/0018-tenant-sink.md), stored, read and deleted.
//
// # Who is asking
//
// Every request carries an operator credential, a bearer token issued by "lawang operator issue",
// and the tenant of the request is the one that token was issued to. Nothing the request says can
// name a tenant: there is no tenant in any path, query or body here. A request with no credential,
// a malformed one or one nobody holds is a 401 before anything else about it is read.
//
// # What never leaves
//
// A provider credential goes in, through the body of a completion, and never comes out: it is
// sealed into the vault and no response carries it. A sink's endpoint and token are the same: the
// vault holds them, and the API answers with the endpoint's origin and nothing else of either. A webhook's signing secret is issued by the
// provider to Lawang, and no response carries that either; the types this package answers with
// have no field that could hold one. Neither is ever logged: the handlers log errors, and every
// error this program writes names a field and never a value.
//
// # Routing
//
// Every route is an ingress.Route, one per method and path, because the server's routing table is
// internal/ingress's (architecture 3.1). A request under /v1 that matches no route, and /v1
// itself, is answered by this package with its own 404 after the credential is checked, rather
// than by the webhook edge's "no such provider", which would send an operator looking for a
// provider registry problem.
package operator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/tenantsink"
	"github.com/gablooge/lawang/internal/vault"
)

// MaxBody bounds a request body. The largest thing sent here is a credential, which the vault
// bounds at 16 fields of 8 KiB; anything larger is refused before it is decoded.
const MaxBody = 256 << 10

// DefaultTimeout bounds one request, a completion included, which makes one request to the
// provider per workspace the credential can see. It is below the server's write timeout, so a
// request that runs out is answered rather than cut off.
const DefaultTimeout = 25 * time.Second

// Options configure the API. Everything but Logger and Timeout is required.
type Options struct {
	DB       *store.DB
	Registry *provider.Registry
	Vault    vault.Vault
	Logger   *slog.Logger
	// Timeout bounds one request; zero means DefaultTimeout.
	Timeout time.Duration
	// InsecureSinks is LAWANG_INSECURE_SINKS: whether PUT /v1/sink may store a plain http
	// endpoint.
	InsecureSinks bool
	// LockCheck is how often the connection lock a deletion holds is checked (store.
	// WithConnectionLock); zero means store.DefaultSweepLockCheck. A test shortens it.
	LockCheck time.Duration
}

// API is the /v1 operator API. It is safe for concurrent use.
type API struct {
	db      *store.DB
	reg     *provider.Registry
	conns   *connections
	vault   vault.Vault
	log     *slog.Logger
	timeout time.Duration

	insecureSinks bool
}

// New returns the API, or says what is missing.
func New(opts Options) (*API, error) {
	if opts.DB == nil || opts.Registry == nil || opts.Vault == nil {
		return nil, errors.New("api: New needs a database, a provider registry and a vault")
	}
	if opts.Timeout < 0 || opts.LockCheck < 0 {
		return nil, errors.New("api: Timeout and LockCheck cannot be negative")
	}
	a := &API{
		db:      opts.DB,
		reg:     opts.Registry,
		log:     opts.Logger,
		timeout: opts.Timeout,
		vault:   opts.Vault,

		insecureSinks: opts.InsecureSinks,
		conns: &connections{
			db: opts.DB, reg: opts.Registry, vault: opts.Vault, subs: hub.NewSubscriptions(opts.DB),
			lockCheck: opts.LockCheck,
		},
	}
	if a.log == nil {
		a.log = slog.Default()
	}
	if a.timeout == 0 {
		a.timeout = DefaultTimeout
	}
	return a, nil
}

// Routes are the API's routes, for ingress.Options.Routes.
func (a *API) Routes() []ingress.Route {
	return []ingress.Route{
		{Method: http.MethodGet, Path: "/v1/health", Handler: a.authed(a.health)},
		{Method: http.MethodGet, Path: "/v1/providers", Handler: a.authed(a.providers)},
		{Method: http.MethodGet, Path: "/v1/providers/{provider}", Handler: a.authed(a.oneProvider)},
		{Method: http.MethodGet, Path: "/v1/connections", Handler: a.authed(a.listConnections)},
		{Method: http.MethodPost, Path: "/v1/connections", Handler: a.authed(a.createConnection)},
		{Method: http.MethodGet, Path: "/v1/connections/{provider}", Handler: a.authed(a.getConnection)},
		{Method: http.MethodPost, Path: "/v1/connections/{provider}/complete", Handler: a.authed(a.completeConnection)},
		{Method: http.MethodDelete, Path: "/v1/connections/{provider}", Handler: a.authed(a.deleteConnection)},
		{Method: http.MethodGet, Path: "/v1/sink", Handler: a.authed(a.getSink)},
		{Method: http.MethodPut, Path: "/v1/sink", Handler: a.authed(a.putSink)},
		{Method: http.MethodDelete, Path: "/v1/sink", Handler: a.authed(a.deleteSink)},
		// The rest of /v1, and /v1 itself, which ingress would otherwise answer with the webhook
		// edge's 404 (issue #14, from the review of #47).
		{Path: "/v1/", Handler: a.authed(a.notFound)},
		{Path: "/v1", Handler: a.authed(a.notFound)},
	}
}

// handler is one endpoint, given the tenant the credential resolved to. What it returns is
// written as JSON with the status, or, for an error, mapped by fail.
type handler func(ctx context.Context, t tenancy.ID, r *http.Request) (int, any, error)

// authed resolves the operator credential, then runs h under the request's deadline.
func (a *API) authed(h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), a.timeout)
		defer cancel()
		t, err := authenticate(ctx, a.db, r)
		if err != nil {
			a.fail(w, err)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, MaxBody)
		status, body, err := h(ctx, t, r)
		if err != nil {
			a.fail(w, err)
			return
		}
		writeJSON(w, status, body)
	})
}

// errorBody is every error this API answers with.
type errorBody struct {
	Error string `json:"error"`
}

// errBadRequest reports a body that is not the JSON an endpoint takes.
var errBadRequest = errors.New("api: the request body is not what this endpoint takes")

// errNoEndpoint is the answer for a path under /v1 that is no endpoint.
var errNoEndpoint = errors.New("api: no such endpoint")

// fail answers err with the status a caller acts on. The message of a refusal is passed through,
// because every refusal in this program names a field and never a value. Anything else is logged
// and answered with a fixed text: an error from a database or a provider is this program's to
// read, not a caller's.
func (a *API) fail(w http.ResponseWriter, err error) {
	var (
		status = http.StatusInternalServerError
		msg    = "internal error"
	)
	switch {
	case errors.Is(err, store.ErrConnectionLockLost):
		// First, because what cut the work off is the lost lock, whatever error the cut-off step
		// returned. Repeating the request is safe: a row whose delete did not happen still records
		// its webhook, and the next deletion deregisters it.
		status, msg = http.StatusServiceUnavailable, "the connection's lock was lost part of the way through: run the request again"
	case errors.Is(err, ErrUnauthenticated):
		w.Header().Set("WWW-Authenticate", `Bearer realm="lawang"`)
		status, msg = http.StatusUnauthorized, err.Error()
	case errors.Is(err, errNoEndpoint), errors.Is(err, ErrNoSuchProvider), errors.Is(err, ErrNoSuchConnection),
		errors.Is(err, ErrNoSink):
		status, msg = http.StatusNotFound, err.Error()
	case errors.Is(err, errBadRequest), errors.Is(err, vault.ErrInvalidCredential), errors.Is(err, provider.ErrBadCredential),
		errors.Is(err, tenantsink.ErrInvalid):
		status, msg = http.StatusBadRequest, err.Error()
	case errors.Is(err, hub.ErrInvalidSubscription), errors.Is(err, hub.ErrSubscriptionConflict),
		errors.Is(err, ErrStoredSinkInvalid):
		// Stored state somebody has to look at: what the provider issued cannot be stored next to
		// what this tenant already has, or what is stored as the tenant's sink is not a sink's
		// configuration. Not a retry and not an outage, and not the request's fault.
		status, msg = http.StatusConflict, err.Error()
	case errors.Is(err, provider.ErrNotConfigured):
		status, msg = http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, ErrProvider):
		status, msg = http.StatusBadGateway, ErrProvider.Error()
	case errors.Is(err, vault.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		status, msg = http.StatusServiceUnavailable, "the request did not finish in time, or the vault did not answer"
	}
	if status >= 500 {
		a.log.Error("api: request failed", "status", status, "error", err)
	}
	writeJSON(w, status, errorBody{Error: msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// decode reads a JSON body into v, strictly: one object, no unknown field, nothing after it.
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		// The decoder's message can quote the body, which may be a pasted credential.
		return errBadRequest
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errBadRequest
	}
	return nil
}

func (a *API) notFound(context.Context, tenancy.ID, *http.Request) (int, any, error) {
	return 0, nil, errNoEndpoint
}

type healthBody struct {
	Status string `json:"status"`
	Tenant string `json:"tenant"`
}

// health answers that the API is up and the credential is good, and whose it is: the database has
// already answered the credential lookup by the time this runs.
func (a *API) health(_ context.Context, t tenancy.ID, _ *http.Request) (int, any, error) {
	return http.StatusOK, healthBody{Status: "ok", Tenant: t.String()}, nil
}

// The capabilities a provider can have, as the API names them. Each is an optional interface of
// internal/provider, discovered the way the rest of the program discovers it.
const (
	CapWebhook        = "webhook"
	CapRegistrar      = "registrar"
	CapDegrader       = "degrader"
	CapSignsPublicURL = "signs_public_url"
)

// ProviderInfo is one provider this deployment serves and what it can do.
type ProviderInfo struct {
	Key          string   `json:"key"`
	Capabilities []string `json:"capabilities"`
}

func describe(e provider.Entry) ProviderInfo {
	p := e.Provider()
	caps := []string{}
	if _, ok := p.(provider.WebhookSource); ok {
		caps = append(caps, CapWebhook)
	}
	if _, ok := p.(provider.URLSigner); ok {
		caps = append(caps, CapSignsPublicURL)
	}
	if _, ok := p.(provider.Registrar); ok {
		caps = append(caps, CapRegistrar)
	}
	if _, ok := p.(provider.Degrader); ok {
		caps = append(caps, CapDegrader)
	}
	return ProviderInfo{Key: e.Key(), Capabilities: caps}
}

type providersBody struct {
	Providers []ProviderInfo `json:"providers"`
}

func (a *API) providers(context.Context, tenancy.ID, *http.Request) (int, any, error) {
	out := providersBody{Providers: []ProviderInfo{}}
	for _, e := range a.reg.Entries() {
		out.Providers = append(out.Providers, describe(e))
	}
	return http.StatusOK, out, nil
}

func (a *API) oneProvider(_ context.Context, _ tenancy.ID, r *http.Request) (int, any, error) {
	e, err := a.conns.lookup(r.PathValue("provider"))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, describe(e), nil
}

type connectionsBody struct {
	Connections []Connection `json:"connections"`
}

func (a *API) listConnections(ctx context.Context, t tenancy.ID, _ *http.Request) (int, any, error) {
	conns, err := a.conns.list(ctx, t)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, connectionsBody{Connections: conns}, nil
}

// CreateRequest is the body of POST /v1/connections.
type CreateRequest struct {
	Provider string `json:"provider"`
}

// createConnection answers 201 for a connection it created and 200 for one that already existed,
// in whatever state that one is in, so running "lawang connect" again is safe.
func (a *API) createConnection(ctx context.Context, t tenancy.ID, r *http.Request) (int, any, error) {
	var req CreateRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	conn, created, err := a.conns.create(ctx, t, req.Provider)
	if err != nil {
		return 0, nil, err
	}
	if created {
		return http.StatusCreated, conn, nil
	}
	return http.StatusOK, conn, nil
}

func (a *API) getConnection(ctx context.Context, t tenancy.ID, r *http.Request) (int, any, error) {
	conn, err := a.conns.get(ctx, t, r.PathValue("provider"))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, conn, nil
}

// CompleteRequest is the body of POST /v1/connections/{provider}/complete: the credential's named
// fields, which for ClickUp is {"token": "..."}. It carries a credential on its way into the
// vault, and is decoded from a request and never encoded into a response or a log line.
type CompleteRequest struct {
	Credential map[string]string `json:"credential"`
}

func (a *API) completeConnection(ctx context.Context, t tenancy.ID, r *http.Request) (int, any, error) {
	var req CompleteRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	conn, err := a.conns.complete(ctx, t, r.PathValue("provider"), req.Credential)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, conn, nil
}

func (a *API) deleteConnection(ctx context.Context, t tenancy.ID, r *http.Request) (int, any, error) {
	if err := a.conns.remove(ctx, t, r.PathValue("provider")); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, struct {
		Deleted string `json:"deleted"`
	}{Deleted: r.PathValue("provider")}, nil
}
