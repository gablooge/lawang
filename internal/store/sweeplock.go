package store

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/tenancy"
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

// sweepLockClass is the first half of every sweep's advisory lock key, and connectionLockClass
// the first half of every connection's (WithConnectionLock).
//
// Both take the TWO-key form, pg_try_advisory_lock(int4, int4), on purpose. The one-key form,
// pg_advisory_xact_lock(bigint), is where internal/outbox and internal/pipeline take their locks
// and split the 64 bits between them (architecture 3.2, "One namespace, one order"), and goose
// takes its migration lock there too. Postgres keeps the two forms in key spaces that do not
// overlap (the documentation says so in as many words, and pg_locks tells them apart by objsubid),
// so no value chosen here can ever wait for, or be waited for by, an ordering-key lock, an entity
// lock or a migration. TestASweepLockNeverMeetsAOneKeyLock holds that. The classes keep the two
// kinds apart from each other and from any two-key lock a later module takes: they spell "LWSW"
// and "LWCN".
const (
	sweepLockClass      int32 = 0x4c575357
	connectionLockClass int32 = 0x4c57434e
)

// DefaultSweepLockCheck is how often a held session lock is checked when the caller passes zero.
//
// A session lock lives as long as its session, and the two ends of a session can disagree about
// whether it is alive:
//
//   - The holder finds out that its connection stopped answering within about twice this: the
//     next ping starts at most one check after the connection went quiet, and is given one check
//     to answer. A ping can also wait behind a TryConnectionLock query on the same session, which
//     is given one check as well, so the worst case is three checks. Its work is then cancelled
//     with ErrSweepLockLost.
//   - The server releases the lock of a holder it no longer hears from within three times this,
//     because the lock's session is given an idle_session_timeout of three checks and the holder
//     pings every check. Without that, a partitioned holder's session (packets dropped, the socket
//     still open) would keep the lock until the server's own TCP keepalive gave up, which on
//     Linux defaults is about two hours. TestAPartitionedHolderIsToldAndItsLockReleased holds
//     both bounds with a proxy that stops forwarding.
//
// A dead connection (the backend terminated, the process killed) is faster than either: the
// server releases the lock as the session ends, and the holder's next ping fails at once.
const DefaultSweepLockCheck = 5 * time.Second

// ErrSweepLockLost is the cause of the cancelled context a sweep's pass sees when the connection
// holding its lock stopped answering. Another replica may be running the same sweep by then.
var ErrSweepLockLost = errors.New("store: the sweep lock was lost")

// ErrConnectionLockLost is what WithConnectionLock returns when the session holding a
// connection's lock stopped answering part of the way through fn: a renewal of the connection may
// have started meanwhile, and fn's work was cut off. What fn does (a deletion) must be safe to
// run again, and the caller says so.
var ErrConnectionLockLost = errors.New("store: the connection lock was lost")

// Session is the connection a held session lock lives on, as a running pass sees it: it can take
// further locks on the same session, which are released with it (TryConnectionLock).
type Session struct {
	mu    sync.Mutex
	conn  *pgx.Conn
	check time.Duration
}

// ConnectionKey is the second half of the advisory lock key of one tenant's connection to one
// provider: a 32-bit FNV-1a of the tenant and the provider key. Two connections whose keys collide
// only wait for each other, which costs a moment and changes no answer.
func ConnectionKey(t tenancy.ID, provider string) int32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(t.String() + "\x1f" + provider))
	return int32(h.Sum32()) //nolint:gosec // G115: a hash, any 32 bits will do, and the wrap is the point
}

// TryConnectionLock takes the lock of one tenant's connection to one provider on this session,
// unless another session holds it, and returns how to release it. While it is held, the operator
// API cannot delete that connection (WithConnectionLock waits for it), which is what keeps a
// renewal and a deletion of one connection from interleaving while this session lives (ADR 20,
// decision 4). A lock the release fails to give back is released with the session at the end of
// the pass.
//
// The query is given one check to answer, like a ping, because it holds the session's mutex and
// the pings wait for it: a session that hangs here is noticed within the bound
// DefaultSweepLockCheck states, and not after the caller's own deadline.
func (s *Session) TryConnectionLock(ctx context.Context, t tenancy.ID, provider string) (release func(), ok bool, err error) {
	key := ConnectionKey(t, provider)
	s.mu.Lock()
	defer s.mu.Unlock()
	qctx, cancel := context.WithTimeout(ctx, s.check)
	defer cancel()
	if err := s.conn.QueryRow(qctx, "SELECT pg_try_advisory_lock($1::int4, $2::int4)", connectionLockClass, key).Scan(&ok); err != nil {
		return nil, false, fmt.Errorf("store: connection lock: %w", scrub(ctx, err))
	}
	if !ok {
		return nil, false, nil
	}
	return func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		_, _ = s.conn.Exec(uctx, "SELECT pg_advisory_unlock($1::int4, $2::int4)", connectionLockClass, key)
	}, true, nil
}

// WithSweepLock runs fn only if no other process holds lock, and reports whether it ran. A lock
// that is taken is not an error: it is another replica doing the work, and the caller waits for
// its next turn.
//
// The lock is a session-level advisory lock, taken on a connection of its own that is taken out of
// the pool for the length of the pass and closed afterwards. So:
//
//   - It is released however the pass ends: on return, on a panic in fn (the deferred close runs),
//     and when the process dies, because Postgres releases a session's locks when the session
//     ends. A crashed holder never keeps a sweep from running, and a partitioned one keeps it for
//     at most three checks (DefaultSweepLockCheck says how).
//   - No transaction is held while fn runs. The lock's connection only holds locks, so a long
//     pass keeps no snapshot open and holds back no vacuum (architecture principle 6), and fn does
//     its database work in transactions of its own, on the pool.
//   - The connection is never handed back to the pool. A session lock left on a pooled connection
//     would be held, unseen, by whatever borrowed that connection next. The pool may open another
//     connection meanwhile, so a pass costs one connection beyond pool_max_conns while it runs.
//
// fn is handed the Session, so that it can take a connection's lock beside the sweep's on the same
// session. While fn runs the connection is pinged every check (DefaultSweepLockCheck when zero).
// When a ping fails or does not answer within check, the lock may already be someone else's, so
// fn's context is cancelled with ErrSweepLockLost (context.Cause tells it from a shutdown). fn must
// therefore stop between units of work when its context is done, and must not leave a unit half
// done when it is: the lock narrows the window in which two replicas overlap to one unit of work,
// and does not close it. What a unit does must stay correct if it is ever done twice.
func (db *DB) WithSweepLock(ctx context.Context, lock SweepLock, check time.Duration, fn func(ctx context.Context, s *Session) error) (bool, error) {
	return db.holdSessionLock(ctx, sweepLockClass, int32(lock), false, check, fn)
}

// WithConnectionLock runs fn holding the lock of one tenant's connection to one provider, waiting
// for it as long as ctx allows. The operator API takes it around deleting a connection, so that a
// renewal of one of its subscriptions (which takes it with TryConnectionLock) is either finished
// before the deletion reads what to deregister, or does not start, for as long as both sessions
// live. A session lost in the middle of a renewal frees the lock under it (ADR 20, decision 4). It is held on a session of its own and checked like a sweep's (DefaultSweepLockCheck),
// with check as the interval (DefaultSweepLockCheck when zero); if that session stops answering,
// fn's context is cancelled and the answer is ErrConnectionLockLost.
func (db *DB) WithConnectionLock(ctx context.Context, t tenancy.ID, provider string, check time.Duration, fn func(ctx context.Context) error) error {
	_, err := db.holdSessionLock(ctx, connectionLockClass, ConnectionKey(t, provider), true, check,
		func(ctx context.Context, _ *Session) error { return fn(ctx) })
	if errors.Is(err, ErrSweepLockLost) {
		return fmt.Errorf("%w: %w", ErrConnectionLockLost, err)
	}
	return err
}

// holdSessionLock takes the two-key advisory lock (class, key) on a session of its own, waiting
// for it or not, and runs fn holding it, as WithSweepLock describes.
func (db *DB) holdSessionLock(ctx context.Context, class, key int32, wait bool, check time.Duration, fn func(context.Context, *Session) error) (bool, error) {
	if check <= 0 {
		check = DefaultSweepLockCheck
	}
	pooled, err := db.pool.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("store: session lock: %w", scrub(ctx, err))
	}
	conn := pooled.Hijack()
	defer func() {
		// Closing the session is what releases the lock, whatever happened before. Not on ctx,
		// which may be what ended the pass.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = conn.Close(cctx)
	}()

	// The server's half of the bound: a session the holder stops pinging is ended by the server
	// after three checks, and its locks with it. Set before the lock is taken, so that no moment
	// exists in which the lock is held by a session with no such bound.
	timeout := strconv.FormatInt((3 * check).Milliseconds(), 10)
	if _, err := conn.Exec(ctx, "SELECT set_config('idle_session_timeout', $1, false)", timeout); err != nil {
		return false, fmt.Errorf("store: session lock: %w", scrub(ctx, err))
	}
	got := true
	if wait {
		_, err = conn.Exec(ctx, "SELECT pg_advisory_lock($1::int4, $2::int4)", class, key)
	} else {
		err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::int4, $2::int4)", class, key).Scan(&got)
	}
	if err != nil {
		return false, fmt.Errorf("store: session lock: %w", scrub(ctx, err))
	}
	if !got {
		return false, nil
	}

	session := &Session{conn: conn, check: check}
	pass, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(check)
		defer ticker.Stop()
		for {
			// Until fn returns, and not until pass is done. fn may run on after a shutdown has
			// cancelled pass (a renewal in flight is finished on a context of its own), and its
			// locks must live as long as it does: a session nobody pings is ended by the server
			// after three checks (idle_session_timeout), and a connection lock freed under a
			// renewal in flight lets a deletion through (the round 2 review of #95, probe P2).
			select {
			case <-stop:
				return
			case <-ticker.C:
				// Bounded by check: a ping that does not come back is a session that may already
				// have lost the lock, just as one that fails is. Not derived from pass, which a
				// shutdown cancels.
				pctx, pcancel := context.WithTimeout(context.WithoutCancel(pass), check)
				session.mu.Lock()
				err := conn.Ping(pctx)
				session.mu.Unlock()
				pcancel()
				if err != nil {
					cancel(ErrSweepLockLost)
					return
				}
			}
		}
	})
	err = fn(pass, session)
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

	// Released at once rather than when the close reaches the server, so that the next holder
	// does not wait on the backend's exit. An error here changes nothing: the deferred close
	// releases it anyway. pg_advisory_unlock_all also releases any connection lock fn took and
	// did not give back.
	uctx, ucancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer ucancel()
	_, _ = conn.Exec(uctx, "SELECT pg_advisory_unlock_all()")
	return true, err
}
