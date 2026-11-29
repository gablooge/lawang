package operator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/operator/operatordb"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/record"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/vault"
)

// The connection states, as migration 00008 spells them.
const (
	StatePending = "pending"
	StateActive  = "active"
)

// maxConnections bounds a listing. A tenant has at most one connection per registered provider,
// and this program registers a handful.
const maxConnections = 100

// ErrNoSuchProvider reports a provider key this deployment does not serve.
var ErrNoSuchProvider = errors.New("api: no such provider")

// ErrNoSuchConnection reports a provider this tenant has no connection to. Another tenant's
// connection is invisible under row-level security, so it is this answer too.
var ErrNoSuchConnection = errors.New("api: no connection to this provider")

// ErrProvider reports a provider whose API did not complete a registration or a deregistration
// for a reason that is not the operator's credential. What went wrong is logged; the caller is
// told only that the provider did not answer as it should.
var ErrProvider = errors.New("api: the provider did not complete the request")

// Connection is one tenant's connection to one provider, as the operator API shows it.
//
// Its subscriptions carry no secret, and there is no field that could hold one: a webhook's
// signing secret is issued by the provider to Lawang, and no operator needs it back.
type Connection struct {
	Provider      string         `json:"provider"`
	State         string         `json:"state"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
	Subscriptions []Subscription `json:"subscriptions"`
}

// Subscription is one webhook registration of a connection, without its secret.
type Subscription struct {
	ID        string `json:"id"`
	Resource  string `json:"resource"`
	Workspace string `json:"workspace,omitempty"`
	External  string `json:"external,omitempty"`
}

// connections is the connection lifecycle: create, complete, read and delete. Every method takes
// the tenant the operator credential resolved to, and nothing else can name one.
type connections struct {
	db    *store.DB
	reg   *provider.Registry
	vault vault.Vault
	subs  *hub.Subscriptions
	// lockCheck is the interval of the connection lock a deletion holds (Options.LockCheck).
	lockCheck time.Duration

	// locks serializes the lifecycle of one connection within this process: a completion and a
	// deletion of the same connection that interleaved could each act on a subscription list the
	// other was changing, and leave a webhook registered that no row records. It is per process
	// only; see ADR 17 for what that leaves across replicas. Entries are never removed: there is
	// at most one per authenticated tenant and registered provider, which is small for v0.1.
	locks sync.Map // connKey to *sync.Mutex
}

type connKey struct {
	tenant   tenancy.ID
	provider string
}

func (c *connections) lock(t tenancy.ID, key string) func() {
	m, _ := c.locks.LoadOrStore(connKey{t, key}, new(sync.Mutex))
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// lookup returns the registered provider named key. The key is text a request carried, so the
// grammar is checked first and the registry is asked only about a string that could be a key.
func (c *connections) lookup(key string) (provider.Entry, error) {
	if !record.ValidProviderKey(key) {
		return provider.Entry{}, ErrNoSuchProvider
	}
	e, ok := c.reg.Lookup(key)
	if !ok {
		return provider.Entry{}, ErrNoSuchProvider
	}
	return e, nil
}

// create makes a pending connection, or returns the one that exists, and says which it did.
func (c *connections) create(ctx context.Context, t tenancy.ID, key string) (Connection, bool, error) {
	e, err := c.lookup(key)
	if err != nil {
		return Connection{}, false, err
	}
	var row operatordb.CreateConnectionRow
	err = c.db.TenantTx(ctx, t, func(tx pgx.Tx) error {
		var err error
		row, err = operatordb.New(tx).CreateConnection(ctx, operatordb.CreateConnectionParams{TenantID: t.String(), Provider: e.Key()})
		return err
	})
	if err != nil {
		return Connection{}, false, fmt.Errorf("api: create connection: %w", err)
	}
	conn, err := c.withSubscriptions(ctx, t, Connection{
		Provider: row.Provider, State: row.State, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	})
	return conn, row.Inserted, err
}

// get returns one connection with its subscriptions.
func (c *connections) get(ctx context.Context, t tenancy.ID, key string) (Connection, error) {
	e, err := c.lookup(key)
	if err != nil {
		return Connection{}, err
	}
	var row operatordb.GetConnectionRow
	err = c.db.TenantTx(ctx, t, func(tx pgx.Tx) error {
		var err error
		row, err = operatordb.New(tx).GetConnection(ctx, operatordb.GetConnectionParams{TenantID: t.String(), Provider: e.Key()})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Connection{}, ErrNoSuchConnection
	}
	if err != nil {
		return Connection{}, fmt.Errorf("api: read connection: %w", err)
	}
	return c.withSubscriptions(ctx, t, Connection{
		Provider: row.Provider, State: row.State, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	})
}

// list returns every connection of the tenant, without their subscriptions.
func (c *connections) list(ctx context.Context, t tenancy.ID) ([]Connection, error) {
	var rows []operatordb.ListConnectionsRow
	err := c.db.TenantTx(ctx, t, func(tx pgx.Tx) error {
		var err error
		rows, err = operatordb.New(tx).ListConnections(ctx, operatordb.ListConnectionsParams{TenantID: t.String(), MaxRows: maxConnections})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("api: list connections: %w", err)
	}
	out := make([]Connection, 0, len(rows))
	for _, r := range rows {
		out = append(out, Connection{
			Provider: r.Provider, State: r.State, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
			Subscriptions: []Subscription{},
		})
	}
	return out, nil
}

func (c *connections) withSubscriptions(ctx context.Context, t tenancy.ID, conn Connection) (Connection, error) {
	subs, err := c.subs.List(ctx, t, conn.Provider)
	if err != nil {
		return Connection{}, err
	}
	conn.Subscriptions = make([]Subscription, 0, len(subs))
	for _, s := range subs {
		conn.Subscriptions = append(conn.Subscriptions, Subscription{
			ID: s.ID, Resource: s.Resource, Workspace: s.Workspace, External: s.External,
		})
	}
	return conn, nil
}

// complete stores the tenant's credential for the provider, registers the provider's webhooks with
// it and marks the connection active. Completing an active connection again is a re-registration:
// the registrar updates what exists in place, the subscription rows are updated on (tenant,
// provider, resource), and nothing is duplicated.
//
// Order matters, and none of it runs inside a transaction that is open across the provider's API:
//
//  1. The credential is checked, and the one already stored, if any, is kept aside.
//  2. The new credential is stored, so that the registrar and its Deregister read the one being
//     registered with.
//  3. The registrar runs with what is registered already, so it can update in place.
//  4. Every subscription it returns is written; a registration a row cannot hold is refused
//     there, by hub.Subscriptions.Register, with the error the caller is given.
//  5. An existing subscription whose resource the registrar no longer returned (a workspace the
//     token can no longer see) is deregistered at the provider, then its row deleted.
//  6. The connection becomes active.
//
// **Steps 2 to 4 are undone when any of them fails** (see rollback): every webhook the registrar
// created in this call is deregistered and the row written for it deleted, and the credential kept
// aside in step 1 is put back, or the new one revoked when there was none. A token the provider
// refuses therefore never replaces one that works, and a registration the table refuses leaves no
// webhook posting for a row that does not exist. Once step 4 has finished the new registration is
// the connection's, so a failure in step 5 or 6 is answered as an error and not undone: completing
// again finishes it.
func (c *connections) complete(ctx context.Context, t tenancy.ID, key string, fields map[string]string) (Connection, error) {
	e, err := c.lookup(key)
	if err != nil {
		return Connection{}, err
	}
	unlock := c.lock(t, e.Key())
	defer unlock()
	if _, err := c.get(ctx, t, e.Key()); err != nil {
		return Connection{}, err
	}
	cred, err := vault.NewCredential(fields)
	if err != nil {
		return Connection{}, err
	}
	previous, hadPrevious, err := c.previousCredential(ctx, t, e.Key())
	if err != nil {
		return Connection{}, err
	}
	if err := c.vault.Store(ctx, t, e.Key(), cred); err != nil {
		return Connection{}, fmt.Errorf("api: store the credential: %w", err)
	}
	rb := &rollback{c: c, t: t, key: e.Key(), previous: previous, hadPrevious: hadPrevious}

	if r, ok := e.Provider().(provider.Registrar); ok {
		rb.r = r
		existing, err := c.subs.List(ctx, t, e.Key())
		if err != nil {
			return Connection{}, rb.undo(ctx, err)
		}
		got, err := r.Register(ctx, t, cred, existing)
		if err != nil {
			// The registrar removes what it created before it returns an error, so only the
			// credential is put back here.
			return Connection{}, rb.undo(ctx, registrarError(err))
		}
		had := make(map[string]string, len(existing)) // resource to the webhook its row records
		recorded := make(map[string]bool, len(existing))
		for _, s := range existing {
			had[s.Resource] = s.External
			if s.External != "" {
				recorded[s.External] = true
			}
		}
		// What an undo would deregister: every webhook the registrar returned that no existing row
		// records. One an existing row records is that row's, whether it came back as an unchanged
		// update in place or as the id a conflicting row already carries, and deregistering it would
		// disconnect a workspace that works; it is left, and the error says so.
		//
		// Each is undone as THIS call's tenant and provider, never as the registrar labelled it:
		// everything in got was made with this call's credential, and the label is exactly what the
		// guard below distrusts. Undoing a subscription labelled with tenant B as tenant B would read
		// B's credential on a request authenticated as A.
		for _, s := range got {
			if ext, ok := had[s.Resource]; ok && ext == s.External {
				continue
			}
			if recorded[s.External] {
				rb.shared++
				continue
			}
			rb.created = append(rb.created, provider.Subscription{
				Tenant: t, Provider: e.Key(), Resource: s.Resource, External: s.External,
			})
		}
		for _, s := range got {
			if s.Tenant != t || s.Provider != e.Key() {
				// A registrar bug, and a dangerous one: a row for another tenant would be refused by
				// row-level security, but a row for another provider would not.
				return Connection{}, rb.undo(ctx, fmt.Errorf("%w: the registrar returned a subscription for another tenant or provider", ErrProvider))
			}
		}
		kept := make(map[string]bool, len(got))
		for _, s := range got {
			// The id is always minted by Lawang (hub.Subscriptions.Register keeps an existing
			// row's), never taken from a registrar or a request: subscriptions.id is a global key,
			// and a chosen one that collided would tell the chooser another tenant holds it.
			s.ID = ""
			stored, err := c.subs.Register(ctx, s)
			if err != nil {
				return Connection{}, rb.undo(ctx, err)
			}
			if _, ok := had[s.Resource]; !ok {
				rb.newRows = append(rb.newRows, stored.ID)
			}
			kept[s.Resource] = true
		}
		// The new registration is stored: from here on it is the connection's, and nothing is
		// undone.
		for _, s := range existing {
			if kept[s.Resource] {
				continue
			}
			if err := c.deregister(ctx, r, s); err != nil {
				return Connection{}, err
			}
		}
	}

	err = c.db.TenantTx(ctx, t, func(tx pgx.Tx) error {
		_, err := operatordb.New(tx).ActivateConnection(ctx, operatordb.ActivateConnectionParams{TenantID: t.String(), Provider: e.Key()})
		return err
	})
	if err != nil {
		return Connection{}, fmt.Errorf("api: activate connection: %w", err)
	}
	return c.get(ctx, t, e.Key())
}

// previousCredential returns the credential stored for the connection, if there is one it can
// read. A stored credential the vault can no longer open (another key, a damaged row) is treated
// as none: it authenticates nothing, and connecting again is ADR 16's recovery for exactly that.
// A vault that does not answer is an error, because putting back what was there would then be
// impossible.
func (c *connections) previousCredential(ctx context.Context, t tenancy.ID, key string) (vault.Credential, bool, error) {
	prev, err := c.vault.Fetch(ctx, t, key)
	switch {
	case err == nil:
		return prev, true, nil
	case errors.Is(err, vault.ErrNotFound), errors.Is(err, vault.ErrWrongKey),
		errors.Is(err, vault.ErrDecrypt), errors.Is(err, vault.ErrNotSealed):
		return vault.Credential{}, false, nil
	default:
		return vault.Credential{}, false, fmt.Errorf("api: read the stored credential: %w", err)
	}
}

// rollbackTimeout bounds the undoing of one failed completion. It runs on a context of its own,
// because the request's own deadline is the commonest reason it is needed.
const rollbackTimeout = 60 * time.Second

// rollback is what a failed completion undoes: the webhooks the registrar created in this call,
// the rows written for them, and the credential.
type rollback struct {
	c           *connections
	r           provider.Registrar
	t           tenancy.ID
	key         string
	previous    vault.Credential
	hadPrevious bool
	// created is what the registrar returned that no existing row records, relabelled with this
	// call's tenant and provider; shared counts the ones an existing row records, which are left.
	created []provider.Subscription
	shared  int
	newRows []string // ids of the rows this call inserted
}

// undo reverses what the completion did and returns cause, with a word added for whatever could
// not be reversed. Every step is tried, whatever the one before it did.
func (rb *rollback) undo(ctx context.Context, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	left := 0
	// The webhooks first, while the vault still holds the credential they were created with, which
	// is the one the registrar's Deregister reads.
	for _, s := range rb.created {
		if err := rb.r.Deregister(ctx, s); err != nil {
			left++
		}
	}
	for _, id := range rb.newRows {
		if err := rb.c.subs.Delete(ctx, rb.t, id); err != nil && !errors.Is(err, hub.ErrNoSuchSubscription) {
			left++
		}
	}
	var err error
	if rb.hadPrevious {
		err = rb.c.vault.Store(ctx, rb.t, rb.key, rb.previous)
	} else if err = rb.c.vault.Revoke(ctx, rb.t, rb.key); errors.Is(err, vault.ErrNotFound) {
		err = nil
	}
	var notes []string
	if left > 0 {
		notes = append(notes, fmt.Sprintf("%d webhooks or rows this call created could not be removed again: check the provider's webhook list", left))
	}
	if err != nil {
		notes = append(notes, "the credential stored before could not be put back")
	}
	if rb.shared > 0 {
		notes = append(notes, fmt.Sprintf("%d webhooks the registrar returned were left in place, because another row of this tenant records them", rb.shared))
	}
	if len(notes) == 0 {
		return cause
	}
	return fmt.Errorf("%w (and %s)", cause, strings.Join(notes, "; and "))
}

// remove deletes a connection: every subscription is deregistered at the provider and then its row
// deleted, the credential is revoked, and the connection row goes last. A deregistration the
// provider refuses stops the deletion there, with everything not yet removed left in place, so the
// operator can try again rather than be left with a webhook posting at nobody.
func (c *connections) remove(ctx context.Context, t tenancy.ID, key string) error {
	e, err := c.lookup(key)
	if err != nil {
		return err
	}
	unlock := c.lock(t, e.Key())
	defer unlock()
	// Across processes too, against the renewal sweep (ADR 20, decision 4): while both lock
	// sessions live, a renewal in flight is finished, and what it wrote is read below and
	// deregistered, before anything is removed; and no renewal of this connection starts until
	// the deletion is done. Either session lost part of the way frees the lock under the other
	// side, which can leave one webhook no row records; the fence for that is #75's. Without it, a renewal
	// that found the webhook just deregistered here would create a new one, record it, and have
	// its row deleted under it, leaving a webhook posting with no row and no credential.
	return c.db.WithConnectionLock(ctx, t, e.Key(), c.lockCheck, func(ctx context.Context) error {
		return c.removeLocked(ctx, t, e)
	})
}

// removeLocked is remove, holding the connection's lock.
func (c *connections) removeLocked(ctx context.Context, t tenancy.ID, e provider.Entry) error {
	if _, err := c.get(ctx, t, e.Key()); err != nil {
		return err
	}
	existing, err := c.subs.List(ctx, t, e.Key())
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		r, ok := e.Provider().(provider.Registrar)
		if !ok {
			// Only a registrar writes subscriptions through this API, so this is a row put there by
			// hand. Deleting it without deregistering would leave its webhook posting.
			return fmt.Errorf("%w: the provider cannot deregister the subscriptions this connection has", ErrProvider)
		}
		for _, s := range existing {
			if err := c.deregister(ctx, r, s); err != nil {
				return err
			}
		}
	}
	if err := c.vault.Revoke(ctx, t, e.Key()); err != nil && !errors.Is(err, vault.ErrNotFound) {
		// Not found is a connection that was never completed, which has no credential to revoke.
		return fmt.Errorf("api: revoke the credential: %w", err)
	}
	err = c.db.TenantTx(ctx, t, func(tx pgx.Tx) error {
		_, err := operatordb.New(tx).DeleteConnection(ctx, operatordb.DeleteConnectionParams{TenantID: t.String(), Provider: e.Key()})
		return err
	})
	if err != nil {
		return fmt.Errorf("api: delete connection: %w", err)
	}
	return nil
}

// deregister removes one subscription at the provider and then its row, in that order
// (provider.Registrar.Deregister).
func (c *connections) deregister(ctx context.Context, r provider.Registrar, s provider.Subscription) error {
	if err := r.Deregister(ctx, s); err != nil {
		return registrarError(err)
	}
	if err := c.subs.Delete(ctx, s.Tenant, s.ID); err != nil && !errors.Is(err, hub.ErrNoSuchSubscription) {
		return err
	}
	return nil
}

// registrarError keeps the refusals a caller acts on and folds everything else into ErrProvider,
// keeping the original for the log.
func registrarError(err error) error {
	if errors.Is(err, provider.ErrBadCredential) || errors.Is(err, provider.ErrNotConfigured) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrProvider, err)
}
