package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/store"
)

// Defaults for RenewalOptions.
const (
	// DefaultRenewalBatch is how many due subscriptions one pass renews. What is left is the next
	// pass's, a minute later by default.
	DefaultRenewalBatch = 100
	// DefaultRenewalTimeout bounds the renewal of one subscription: the provider's API, the row
	// written afterwards, and the cleanup when that write is refused.
	DefaultRenewalTimeout = time.Minute
	// DefaultRenewalRetry is how long the first failed renewal of a subscription waits before
	// the next attempt. Each failure in a row doubles it, up to DefaultRenewalMaxRetry.
	DefaultRenewalRetry = time.Minute
	// DefaultRenewalMaxRetry is the longest a failing subscription waits between attempts.
	DefaultRenewalMaxRetry = time.Hour
)

// RenewalOptions configure a Renewal. Every field has a default.
type RenewalOptions struct {
	// Now is the clock the sweep decides what is due by, and what it schedules the next attempt
	// from. Nil means time.Now. A test moves it forward instead of waiting.
	Now func() time.Time
	// Batch is how many due subscriptions one pass takes. Zero means DefaultRenewalBatch.
	Batch int
	// Timeout bounds one subscription's renewal. Zero means DefaultRenewalTimeout.
	Timeout time.Duration
	// Retry is the wait after a first failure. Zero means DefaultRenewalRetry.
	Retry time.Duration
	// MaxRetry is the longest wait after failures in a row. Zero means DefaultRenewalMaxRetry.
	MaxRetry time.Duration
	// Logger is where the sweep writes. Zero means slog.Default.
	Logger *slog.Logger
}

// Renewal is the renewal sweep's pass (B19, ADR 20): every subscription whose renewal time has
// come is handed to its provider's Registrar.Renew, and what comes back is written over the row.
// A Sweeper runs it on one replica at a time (store.SweepRenewal).
//
// # Tenant isolation
//
// What is due is found across tenants, as lawang_worker, which reads the id, the tenant, the
// provider and the renewal time and nothing else. Each subscription is then read, renewed and written under its
// own tenant: the row comes from a transaction bound to that tenant, so the Subscription handed to
// Renew names the tenant whose row it is, and Renew reads that tenant's credential and no other.
// Nothing here reads a credential itself.
//
// # What a renewal can come back with
//
//   - The registration as it now stands, extended or rechecked. It is written, and the failure
//     count goes back to zero.
//   - A new registration, because the provider no longer had the old one and the registrar made
//     it again (Registrar.Renew). It is written only while the row still records the old one. A
//     row registered again by the operator API meanwhile is left alone, and the new registration
//     is deregistered, as this subscription's tenant and provider whatever the registrar
//     labelled it, so a renewal never overwrites a newer registration and never leaves a webhook
//     posting deliveries no row records. A deletion does not run meanwhile while the renewal's
//     lock session lives: the renewal holds the connection's lock, which the operator API's
//     deletion waits for. If that session is lost in the middle of a renewal, a deletion can
//     overlap it and leave one webhook no row records (ADR 20, decision 4; the fence is #75's).
//   - An error. The attempt is counted and the next one put off, doubling from Retry to MaxRetry.
//     Nothing is removed for failing: a registration that lapses is retried, and retrying it is
//     what recovers it once the provider answers again.
type Renewal struct {
	subs *hub.Subscriptions
	reg  *provider.Registry
	opts RenewalOptions
	log  *slog.Logger
}

// NewRenewal returns the renewal pass over db's subscriptions and reg's registrars.
func NewRenewal(db *store.DB, reg *provider.Registry, opts RenewalOptions) (*Renewal, error) {
	if db == nil || reg == nil {
		return nil, errors.New("worker: a renewal sweep needs a database and a provider registry")
	}
	if opts.Batch < 0 || opts.Timeout < 0 || opts.Retry < 0 || opts.MaxRetry < 0 {
		return nil, errors.New("worker: a renewal sweep's batch, timeout and retries cannot be negative")
	}
	if opts.Batch > hub.MaxListed {
		return nil, fmt.Errorf("worker: a renewal batch is at most %d", hub.MaxListed)
	}
	setDefault(&opts.Batch, DefaultRenewalBatch)
	setDefault(&opts.Timeout, DefaultRenewalTimeout)
	setDefault(&opts.Retry, DefaultRenewalRetry)
	setDefault(&opts.MaxRetry, DefaultRenewalMaxRetry)
	if opts.Retry > opts.MaxRetry {
		return nil, errors.New("worker: a renewal sweep's first retry cannot be longer than its longest")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Renewal{subs: hub.NewSubscriptions(db), reg: reg, opts: opts, log: opts.Logger.With("sweep", "renewal")}, nil
}

// Pass renews what is due now, at most one batch, one subscription after the other. It stops
// between two subscriptions when ctx is done (a shutdown, or the sweep lock lost), and never in
// the middle of one: each runs to its end under a context of its own, bounded by Timeout.
//
// session is the sweep lock's session (store.WithSweepLock). Each subscription is renewed holding
// its connection's lock on it, so that, while that lock's session lives, the operator API cannot
// delete the connection in the middle of a renewal: a deletion waits until the renewal is written,
// and then deregisters what it wrote. A lost session frees the lock under the renewal (ADR 20,
// decision 4, and #75 for the fence).
// A connection whose lock is held (it is being deleted) is skipped and left due, for a later pass.
func (r *Renewal) Pass(ctx context.Context, session *store.Session) error {
	if session == nil {
		return errors.New("worker: a renewal pass runs on the sweep lock's session")
	}
	now := r.opts.Now()
	due, err := r.subs.Due(ctx, now, r.opts.Batch)
	if err != nil {
		return err
	}
	for _, d := range due {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		r.renew(ctx, session, d, now)
	}
	return nil
}

// renew works one due subscription to its end.
func (r *Renewal) renew(parent context.Context, session *store.Session, d hub.Due, now time.Time) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), r.opts.Timeout)
	defer cancel()
	log := r.log.With("subscription_id", d.ID, "tenant", d.Tenant.String())

	// The connection's lock first, and the row only then: what is read under the lock is what no
	// deletion can change until the renewal is written.
	release, ok, err := session.TryConnectionLock(ctx, d.Tenant, d.Provider)
	if err != nil {
		log.Error("could not take a subscription's connection lock to renew it", "error", err)
		return
	}
	if !ok {
		log.Info("a subscription's connection is being changed, so its renewal waits for a later pass")
		return
	}
	defer release()
	cur, err := r.subs.ForRenewal(ctx, d.Tenant, d.ID)
	if errors.Is(err, hub.ErrNoSuchSubscription) {
		return // deleted since it was found due
	}
	if err != nil {
		log.Error("could not read a subscription to renew it", "error", err)
		return
	}
	if cur.RenewAt.IsZero() || cur.RenewAt.After(now) {
		return // renewed, or registered again, since it was found due
	}
	log = log.With("provider", cur.Provider)
	lapsed := !cur.Expires.IsZero() && !cur.Expires.After(now)

	renewed, err := r.callRenew(ctx, cur.Subscription)
	if err == nil {
		err = checkRenewal(cur.Subscription, renewed, now)
		if err != nil && renewed.External != cur.External {
			r.undo(ctx, log, cur.Subscription, renewed)
		}
	}
	if err != nil {
		r.failed(ctx, log, cur, now, lapsed, err)
		return
	}

	err = r.subs.Renewed(ctx, cur.Subscription, renewed)
	recovered := renewed.External != cur.External
	switch {
	case errors.Is(err, hub.ErrNoSuchSubscription):
		// The row was deleted, or registered again, while the provider was being asked. What it
		// records now is somebody else's to keep; what this renewal made, nothing records.
		if recovered {
			r.undo(ctx, log, cur.Subscription, renewed)
		}
		log.Info("a subscription changed while it was being renewed, and was left as it now is")
	case err != nil:
		if recovered {
			r.undo(ctx, log, cur.Subscription, renewed)
		}
		r.failed(ctx, log, cur, now, lapsed, err)
	case recovered:
		log.Warn("the provider no longer had a subscription, and it was registered again",
			"lapsed", lapsed, "renew_at", renewed.RenewAt)
	default:
		log.Info("renewed a subscription", "lapsed", lapsed, "expires", renewed.Expires, "renew_at", renewed.RenewAt)
	}
}

// callRenew asks the subscription's registrar to renew it. A provider this deployment no longer
// serves, and one that is not a registrar, is an error like any other, so the row is retried
// later rather than renewed by nobody in silence. A panic in the registrar is one too.
func (r *Renewal) callRenew(ctx context.Context, s provider.Subscription) (renewed provider.Subscription, err error) {
	e, ok := r.reg.Lookup(s.Provider)
	if !ok {
		return provider.Subscription{}, errors.New("worker: this deployment does not serve the subscription's provider")
	}
	reg, ok := e.Provider().(provider.Registrar)
	if !ok {
		return provider.Subscription{}, errors.New("worker: the subscription's provider cannot renew a registration")
	}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("worker: the registrar panicked: %v", p)
		}
	}()
	return reg.Renew(ctx, s)
}

// checkRenewal refuses a renewal that could not be written or that would be due again at once.
// The rest of what makes a row usable is hub.Subscriptions.Renewed's to check.
func checkRenewal(was, renewed provider.Subscription, now time.Time) error {
	if renewed.Tenant != was.Tenant || renewed.Provider != was.Provider || renewed.Resource != was.Resource {
		return fmt.Errorf("%w: the registrar returned another tenant's, provider's or resource's subscription", hub.ErrInvalidSubscription)
	}
	if !renewed.Expires.IsZero() && !renewed.Expires.After(now) {
		return errors.New("worker: the renewal returned a subscription that has already expired")
	}
	if !renewed.RenewAt.IsZero() && !renewed.RenewAt.After(now) {
		// Written, it would be found due again by the next pass, and the next, for ever.
		return errors.New("worker: the renewal did not move the next renewal forward")
	}
	return nil
}

// undo deregisters a registration a renewal created that no row will record. It is deregistered as
// was's tenant and provider, never as the registrar labelled it: it was made with was's tenant's
// credential, and the label is exactly what checkRenewal distrusts.
func (r *Renewal) undo(ctx context.Context, log *slog.Logger, was, created provider.Subscription) {
	e, ok := r.reg.Lookup(was.Provider)
	if !ok {
		return
	}
	reg, ok := e.Provider().(provider.Registrar)
	if !ok {
		return
	}
	orphan := provider.Subscription{
		ID: was.ID, Tenant: was.Tenant, Provider: was.Provider, Resource: was.Resource,
		Workspace: was.Workspace, External: created.External,
	}
	if err := reg.Deregister(ctx, orphan); err != nil {
		log.Error("a registration the renewal created could not be removed again: check the provider's webhook list", "error", err)
	}
}

// failed counts a failed renewal and puts the next attempt off.
func (r *Renewal) failed(ctx context.Context, log *slog.Logger, cur hub.Renewing, now time.Time, lapsed bool, cause error) {
	failures := cur.Failures + 1
	next := now.Add(r.backoff(failures))
	err := r.subs.RenewalFailed(ctx, cur.Subscription, next)
	if err != nil && !errors.Is(err, hub.ErrNoSuchSubscription) {
		log.Error("could not record a failed renewal", "error", err)
	}
	log.Warn("a subscription could not be renewed", "error", cause, "failures", failures, "lapsed", lapsed, "next_attempt", next)
}

// backoff is the wait after the n-th failure in a row: Retry doubled n-1 times, at most MaxRetry.
func (r *Renewal) backoff(n int) time.Duration {
	wait := r.opts.Retry
	for i := 1; i < n && wait < r.opts.MaxRetry; i++ {
		wait *= 2
	}
	return min(wait, r.opts.MaxRetry)
}
