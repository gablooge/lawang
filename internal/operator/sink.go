package operator

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/tenantsink"
	"github.com/gablooge/lawang/internal/vault"
)

// ErrNoSink reports a tenant with no sink configured.
var ErrNoSink = errors.New("api: no sink is configured for this tenant")

// ErrStoredSinkInvalid reports a tenant whose stored entry under the sink's key is not a sink's
// configuration. The request is fine and the stored state is not, so it is a 409, like the other
// stored state that needs a person to look at it; putting a sink again replaces the entry.
var ErrStoredSinkInvalid = errors.New("api: what is stored as this tenant's sink is not a sink's configuration; put the sink again")

// SinkRequest is the body of PUT /v1/sink: the endpoint records are posted to and the bearer token
// that establishes the tenant there (architecture section 4). Both are secret material on their
// way into the vault, decoded from a request and never encoded into a response or a log line.
type SinkRequest struct {
	Endpoint string `json:"endpoint"`
	Token    string `json:"token"`
}

// Sink is a tenant's sink as the API shows it: the kind, and the origin of the endpoint. The path,
// the query and the token stay sealed, and there is no field that could hold them.
type Sink struct {
	Kind   string `json:"kind"`
	Origin string `json:"origin"`
}

// putSink stores the tenant's sink, replacing the one it had. The worker reads it on the next
// delivery (internal/tenantsink), so nothing has to be restarted.
func (a *API) putSink(ctx context.Context, t tenancy.ID, r *http.Request) (int, any, error) {
	var req SinkRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	c, err := tenantsink.Credential(req.Endpoint, req.Token, a.insecureSinks)
	if err != nil {
		return 0, nil, err
	}
	if err := a.vault.Store(ctx, t, provider.SinkKey, c); err != nil {
		return 0, nil, fmt.Errorf("api: store the sink: %w", err)
	}
	return a.sinkBody(c)
}

func (a *API) getSink(ctx context.Context, t tenancy.ID, _ *http.Request) (int, any, error) {
	c, err := a.vault.Fetch(ctx, t, provider.SinkKey)
	if errors.Is(err, vault.ErrNotFound) {
		return 0, nil, ErrNoSink
	}
	if err != nil {
		return 0, nil, fmt.Errorf("api: read the sink: %w", err)
	}
	if _, err := tenantsink.Origin(c); err != nil {
		// Not the caller's mistake: the entry was written by something other than PUT, which
		// checks what it stores.
		return 0, nil, ErrStoredSinkInvalid
	}
	return a.sinkBody(c)
}

// deleteSink removes the tenant's sink. Its rows then halt in the drain, as a tenant with no sink's
// do, and nothing is dead-lettered: configuring a sink again delivers them.
func (a *API) deleteSink(ctx context.Context, t tenancy.ID, _ *http.Request) (int, any, error) {
	err := a.vault.Revoke(ctx, t, provider.SinkKey)
	if errors.Is(err, vault.ErrNotFound) {
		return 0, nil, ErrNoSink
	}
	if err != nil {
		return 0, nil, fmt.Errorf("api: delete the sink: %w", err)
	}
	return http.StatusOK, struct {
		Deleted string `json:"deleted"`
	}{Deleted: "sink"}, nil
}

func (a *API) sinkBody(c vault.Credential) (int, any, error) {
	origin, err := tenantsink.Origin(c)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, Sink{Kind: tenantsink.Kind, Origin: origin}, nil
}
