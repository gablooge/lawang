package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// SweepLock names one cluster-wide sweep: the work that exactly one replica may run at a time,
// whichever replica it is (docs/architecture.md, section 9). Each sweep has its own, so two
// different sweeps run side by side and two runs of the same one never do.
type SweepLock int32

// The sweeps. A value is part of the lock key every replica takes, so it is a constant of the
// program and never changes once released: a replica of the old build and one of the new must
// meet on the same key.
const (
	// SweepRenewal is the renewal sweep (B19, ADR 20).
	SweepRenewal SweepLock = 1
)

// sweepLockClass is the first half of every sweep's advisory lock key.
//
// Sweeps take the TWO-key form, pg_try_advisory_lock(int4, int4), on purpose. The one-key form,
// pg_advisory_xact_lock(bigint), is where internal/outbox and internal/pipeline take their locks
// and split the 64 bits between them (architecture 3.2, "One namespace, one order"), and goose
// takes its migration lock there too. Postgres keeps the two forms in key spaces that do not
// overlap (the documentation says so in as many words, and pg_locks tells them apart by objsubid),
// so no value chosen here can ever wait for, or be waited for by, an ordering-key lock, an entity
// lock or a migration. TestASweepLockNeverMeetsAOneKeyLock holds that. The class keeps sweeps
// apart from any two-key lock a later module takes: it spells "LWSW".
const sweepLockClass int32 = 0x4c575357

// DefaultSweepLockCheck is how often a held sweep lock is checked. A lock lives as long as its
// connection, so a connection that dies (the server restarted, a proxy cut it, the process
// was partitioned from the database) releases it, and another replica can take it while this one
// is still running its pass. The check is how this one finds out: within this long, the context
// the pass runs on is cancelled with ErrSweepLockLost.
const DefaultSweepLockCheck = 5 * time.Second

// ErrSweepLockLost is the cause of the cancelled context a sweep's pass sees when the connection
// holding its lock stopped answering. Another replica may be running the same sweep by then.
var ErrSweepLockLost = errors.New("store: the sweep lock was lost")

// WithSweepLock runs fn only if no other process holds lock, and reports whether it ran. A lock
// that is taken is not an error: it is another replica doing the work, and the caller waits for
// its next turn.
//
// The lock is a session-level advisory lock, taken on a connection of its own that is taken out of
// the pool for the length of the pass and closed afterwards. So:
//
//   - It is released however the pass ends: on return, on a panic in fn (the deferred close runs),
//     and when the process dies, because Postgres releases a session's locks when the session
//     ends. A crashed holder never keeps a sweep from running.
//   - No transaction is held while fn runs. The lock's connection only holds the lock, so a long
//     pass keeps no snapshot open and holds back no vacuum (architecture principle 6), and fn does
//     its database work in transactions of its own, on the pool.
//   - The connection is never handed back to the pool. A session lock left on a pooled connection
//     would be held, unseen, by whatever borrowed that connection next. The pool may open another
//     connection meanwhile, so a pass costs one connection beyond pool_max_conns while it runs.
//
// While fn runs the connection is pinged every check (DefaultSweepLockCheck when zero). When a
// ping fails the lock may already be someone else's, so fn's context is cancelled with
// ErrSweepLockLost (context.Cause tells it from a shutdown). fn must therefore stop between units
// of work when its context is done, and must not leave a unit half done when it is: the lock
// narrows the window in which two replicas overlap to one unit of work, and does not close it.
// What a unit does must stay correct if it is ever done twice.
func (db *DB) WithSweepLock(ctx context.Context, lock SweepLock, check time.Duration, fn func(ctx context.Context) error) (bool, error) {
	if check <= 0 {
		check = DefaultSweepLockCheck
	}
	pooled, err := db.pool.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("store: sweep lock: %w", scrub(ctx, err))
	}
	conn := pooled.Hijack()
	defer func() {
		// Closing the session is what releases the lock, whatever happened before. Not on ctx,
		// which may be what ended the pass.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = conn.Close(cctx)
	}()

	var got bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::int4, $2::int4)", sweepLockClass, int32(lock)).Scan(&got); err != nil {
		return false, fmt.Errorf("store: sweep lock: %w", scrub(ctx, err))
	}
	if !got {
		return false, nil
	}

	pass, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(check)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-pass.Done():
				return
			case <-ticker.C:
				pctx, pcancel := context.WithTimeout(pass, check)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil && pass.Err() == nil {
					cancel(ErrSweepLockLost)
					return
				}
			}
		}
	})
	err = fn(pass)
	close(stop)
	wg.Wait()
	if errors.Is(context.Cause(pass), ErrSweepLockLost) && !errors.Is(err, ErrSweepLockLost) {
		// What fn returned is most likely the cancellation itself, which reads like a shutdown.
		if err == nil {
			err = ErrSweepLockLost
		} else {
			err = fmt.Errorf("%w: %w", ErrSweepLockLost, err)
		}
	}

	// Released at once rather than when the close reaches the server. An error here changes
	// nothing: the deferred close releases it anyway.
	uctx, ucancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer ucancel()
	_, _ = conn.Exec(uctx, "SELECT pg_advisory_unlock($1::int4, $2::int4)", sweepLockClass, int32(lock))
	return true, err
}
