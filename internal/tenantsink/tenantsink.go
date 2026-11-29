// Package tenantsink is a tenant's sink configuration: what an operator stores through the /v1
// API (PUT /v1/sink) and what the worker builds the tenant's sink from (docs/adr/0018-tenant-sink.md).
//
// # Where it is kept
//
// A tenant's sink is an http sink (internal/sink, the frozen wire protocol of architecture
// section 7): an endpoint, and the bearer token that establishes the tenant at the receiver
// (architecture section 4, "sink delivery: per-tenant sink credential"). Both are kept in the
// vault, as one credential with the fields "endpoint" and "token", under the vault key
// provider.SinkKey, which the provider registry refuses as a provider key. The token is a
// credential and the vault is where credentials go. The endpoint goes with it because a receiver
// may take its API key in the query string (sink.HTTPConfig.Endpoint), and a plain column would
// put that key in every backup.
//
// # What is not configurable
//
// The kind. A deployment worker builds the http sink and nothing else. The strict stub keeps what
// it receives in the memory of the process that runs it, so a worker delivering to it would mark
// records delivered that are gone at the next restart; the compose stack runs the stub as a
// receiver of its own, behind the http sink, which also puts the wire protocol itself between the
// drain and the stub. The jsonl sink writes files under a directory, which is a property of the
// machine the worker runs on rather than of a tenant. Both stay what they are: internal/sink's,
// for tests and for development.
package tenantsink

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/sink"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/vault"
)

// The fields of the vault entry.
const (
	FieldEndpoint = "endpoint"
	FieldToken    = "token"
)

// Kind is the one kind of sink a tenant can be given, as the API names it.
const Kind = "http"

// ErrNotConfigured reports a tenant with no sink. The drain halts its rows (architecture section
// 11, "No sink can be built for the tenant"): nothing is delivered, nothing is killed, and the next
// claim after an operator has configured one delivers.
var ErrNotConfigured = errors.New("tenantsink: no sink is configured for this tenant")

// ErrInvalid reports an endpoint or a token that cannot be a sink's. Its messages name the field
// and never its value: the endpoint may carry a key, and the token is one.
var ErrInvalid = errors.New("tenantsink: invalid sink configuration")

// errWrongTenant is what a tenant's sink answers when it is asked for another tenant's token.
var errWrongTenant = errors.New("tenantsink: this sink belongs to another tenant")

// Credential checks a sink's endpoint and token and returns them as the vault credential they are
// stored as.
//
// The endpoint is an absolute http or https URL with a host, no user information and no fragment;
// it may carry a path and a query. Plain http is refused unless insecure is set
// (LAWANG_INSECURE_SINKS), because every request to it carries every record of the tenant and the
// tenant's token. The token is held to vault.NewCredential's rules for a value (not empty, no
// whitespace around it, bounded).
func Credential(endpoint, token string, insecure bool) (vault.Credential, error) {
	if err := checkEndpoint(endpoint, insecure); err != nil {
		return vault.Credential{}, err
	}
	c, err := vault.NewCredential(map[string]string{FieldEndpoint: endpoint, FieldToken: token})
	if err != nil {
		// vault's message names the field and never the value.
		return vault.Credential{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return c, nil
}

// checkEndpoint is the rule for an endpoint, applied when one is stored and again when a sink is
// built from one, so that an entry stored while LAWANG_INSECURE_SINKS was true is refused by a
// worker started without it.
func checkEndpoint(raw string, insecure bool) error {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Opaque != "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("%w: %s must be an absolute http or https URL with a host, no user information and no fragment",
			ErrInvalid, FieldEndpoint)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !insecure {
			return fmt.Errorf("%w: %s must be https: it receives every record of the tenant and its token, "+
				"and plain http is allowed only with LAWANG_INSECURE_SINKS=true", ErrInvalid, FieldEndpoint)
		}
	default:
		return fmt.Errorf("%w: %s must be an http or https URL", ErrInvalid, FieldEndpoint)
	}
	return nil
}

// Config is a stored sink entry that passed Read: an endpoint the rule accepts and a token.
type Config struct {
	Endpoint string
	Token    string
}

// Origin is the scheme and host of the endpoint: what the API shows an operator, which names the
// receiver and carries nothing a query string or a path could hold.
func (c Config) Origin() string {
	// Read has parsed this endpoint already, as an absolute URL with a host.
	u, _ := url.Parse(c.Endpoint)
	return u.Scheme + "://" + u.Host
}

// Read is the one rule for whether a stored entry is a sink's configuration, and the worker's
// rule: both fields present, and the endpoint held to checkEndpoint under insecure
// (LAWANG_INSECURE_SINKS). Sinks.Sink builds a sink from nothing Read refused, and GET /v1/sink
// answers 200 for nothing Read refused, so the operator and the worker cannot disagree about an
// entry under the same switch. A refusal is ErrInvalid, naming the field and never the value.
func Read(c vault.Credential, insecure bool) (Config, error) {
	endpoint, err := c.Field(FieldEndpoint)
	if err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	token, err := c.Field(FieldToken)
	if err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkEndpoint(endpoint, insecure); err != nil {
		return Config{}, err
	}
	return Config{Endpoint: endpoint, Token: token}, nil
}

// Options configure Sinks.
type Options struct {
	// Vault is where the configuration is read. Required.
	Vault vault.Vault
	// Insecure is LAWANG_INSECURE_SINKS: whether a plain http endpoint may be delivered to.
	Insecure bool
}

// Sinks builds each tenant's sink from its vault entry. It is the worker.Sinks of the "lawang
// worker" command, and it is safe for concurrent use.
//
// It reads the entry on every call, which is once per delivery: one tenant-bound read of one row
// by its primary key, and one AES-GCM open. That is what makes a change an operator makes through
// the API reach the next delivery without a restart and without a cache lifetime to reason about.
// What it does not do on every call is build a sink: worker.Sinks says why a sink is kept per
// tenant (each owns a connection pool), so one is built only when the tenant has none yet or its
// endpoint or token changed, and the one it replaces has its idle connections closed. A tenant
// whose entry is gone or no longer a sink's has its sink dropped by the read that finds it so,
// connections closed, within the race below.
//
// The read is outside the lock, so that one tenant's slow vault read never holds up another
// tenant's delivery. That leaves one race, which is accepted: a goroutine that read the entry just
// before an operator changed it can take the lock after one that read it just after, rebuild the
// previous sink and close the new one's idle connections. The next read builds the new one again.
// The cost is a rebuild and at most one delivery with the previous endpoint and token right after
// a change, which a delivery already in flight at the moment of the change has anyway. A removal
// is a change too: a goroutine that read the entry before a DELETE can rebuild the removed sink
// after the read that dropped it, and make its one delivery. That sink, and its token, then stay
// in the map until the tenant's next call, which for a tenant without a sink may be a long time;
// that next call finds the entry gone and drops it again, and no delivery is made with it in
// between. So the map is the latest sink built, not the latest configuration stored; the vault is
// that.
type Sinks struct {
	vault    vault.Vault
	insecure bool

	mu    sync.Mutex
	built map[tenancy.ID]*built
}

type built struct {
	endpoint, token string
	sink            *sink.HTTP
}

// New returns a Sinks, or says what is missing.
func New(opts Options) (*Sinks, error) {
	if opts.Vault == nil {
		return nil, errors.New("tenantsink: New needs a vault")
	}
	return &Sinks{vault: opts.Vault, insecure: opts.Insecure, built: map[tenancy.ID]*built{}}, nil
}

// Sink returns t's sink. A tenant with no entry is ErrNotConfigured, an entry that is not a sink's
// (or an http endpoint while insecure endpoints are not allowed) is ErrInvalid, and a vault that
// did not answer is the vault's own error. Every one of them halts the row in the drain, and none
// is a default.
func (s *Sinks) Sink(ctx context.Context, t tenancy.ID) (sink.Sink, error) {
	endpoint, token, err := s.entry(ctx, t)
	switch {
	case errors.Is(err, ErrNotConfigured), errors.Is(err, ErrInvalid):
		// The operator removed the sink, or what is stored is no sink a worker may deliver to:
		// the sink built from what was there before goes, with its token and its connections.
		// A vault that did not answer is not that, and leaves it as it is.
		s.drop(t)
		return nil, err
	case err != nil:
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.built[t]; b != nil && b.endpoint == endpoint && b.token == token {
		return b.sink, nil
	}
	snk, err := sink.NewHTTP(sink.HTTPConfig{
		Endpoint: endpoint,
		// The token this sink was built with. A change to it builds a new sink, so a sink never
		// sends a token other than the one beside its endpoint in the same vault entry. It is
		// this tenant's token and nobody else's: a sink handed another tenant's records would
		// otherwise deliver them under this tenant's credential.
		Token: func(_ context.Context, asked tenancy.ID) (string, error) {
			if asked != t {
				return "", errWrongTenant
			}
			return token, nil
		},
	})
	if err != nil {
		// NewHTTP names the field and never its value.
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if old := s.built[t]; old != nil {
		old.sink.CloseIdleConnections()
	}
	s.built[t] = &built{endpoint: endpoint, token: token, sink: snk}
	return snk, nil
}

// entry is the tenant's stored endpoint and token, held to the endpoint rule.
func (s *Sinks) entry(ctx context.Context, t tenancy.ID) (endpoint, token string, err error) {
	c, err := s.vault.Fetch(ctx, t, provider.SinkKey)
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return "", "", ErrNotConfigured
	case err != nil:
		return "", "", err
	}
	cfg, err := Read(c, s.insecure)
	if err != nil {
		return "", "", err
	}
	return cfg.Endpoint, cfg.Token, nil
}

// drop forgets t's sink and closes its idle connections.
func (s *Sinks) drop(t tenancy.ID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.built[t]; old != nil {
		old.sink.CloseIdleConnections()
		delete(s.built, t)
	}
}
