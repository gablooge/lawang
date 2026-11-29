package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/testdb"
)

// replicas opens n pools on one migrated database, the way n worker replicas share one Postgres,
// and returns them with the database.
func replicas(t *testing.T, n int) ([]*store.DB, testdb.Database) {
	t.Helper()
	ctx := testCtx(t)
	tdb := testdb.New(t)
	dbs := make([]*store.DB, n)
	for i := range dbs {
		db, err := store.Open(ctx, tdb.URL)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		// Longer than the other tests' bound: a pass here holds a connection out of the pool, and
		// the crash test leaves one terminated under it.
		t.Cleanup(func() { closeWithin(t, db, 20*time.Second) })
		dbs[i] = db
	}
	if _, err := dbs[0].Migrate(ctx, quiet); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return dbs, tdb
}

// sweepLocksHeld counts the sweep locks the server holds for lock, read as the superuser so that
// nothing is hidden. The two-key form shows in pg_locks as objsubid 2, with the keys in classid and
// objid.
func sweepLocksHeld(ctx context.Context, t *testing.T, adminURL string, lock store.SweepLock) int {
	t.Helper()
	conn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var n int
	err = conn.QueryRow(ctx, `SELECT count(*) FROM pg_locks
	                           WHERE locktype = 'advisory' AND objsubid = 2 AND granted
	                             AND classid = x'4c575357'::int::oid AND objid = $1::int::oid
	                             AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, int32(lock)).Scan(&n)
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return n
}

// TestTwoReplicasNeverRunTheSameSweepAtOnce is B19's third "Done when" at the lock itself: three
// replicas try the same sweep over and over at the same time, and no two passes ever overlap,
// while every replica gets to run some.
func TestTwoReplicasNeverRunTheSameSweepAtOnce(t *testing.T) {
	dbs, _ := replicas(t, 3)
	ctx := testCtx(t)
	var running, most, passes atomic.Int32
	ran := make([]atomic.Int32, len(dbs))
	var wg sync.WaitGroup
	deadline := time.Now().Add(3 * time.Second)
	for i, db := range dbs {
		wg.Go(func() {
			for time.Now().Before(deadline) {
				_, err := db.WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error {
					n := running.Add(1)
					for {
						m := most.Load()
						if n <= m || most.CompareAndSwap(m, n) {
							break
						}
					}
					time.Sleep(5 * time.Millisecond)
					running.Add(-1)
					passes.Add(1)
					ran[i].Add(1)
					return nil
				})
				if err != nil {
					t.Errorf("WithSweepLock: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	if m := most.Load(); m != 1 {
		t.Fatalf("%d passes of one sweep ran at once, want 1", m)
	}
	if passes.Load() < 10 {
		t.Fatalf("only %d passes ran in three seconds: the test proved nothing", passes.Load())
	}
	for i := range ran {
		if ran[i].Load() == 0 {
			t.Errorf("replica %d never ran the sweep: a released lock is not taken by the next replica", i)
		}
	}
}

// A lock another replica holds is not an error, and the pass is not run. Once the holder is done
// the lock is gone from the server, not left on an idle pooled connection, and the next replica
// takes it. A different sweep is never held up by this one.
func TestATakenSweepLockSkipsThePassAndIsReleasedAfterwards(t *testing.T) {
	dbs, tdb := replicas(t, 2)
	ctx := testCtx(t)
	holding, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := dbs[0].WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error {
			close(holding)
			<-release
			return nil
		})
		done <- err
	}()
	<-holding

	ran, err := dbs[1].WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error {
		t.Error("the pass ran while another replica held the lock")
		return nil
	})
	if ran || err != nil {
		t.Errorf("WithSweepLock while held = %v, %v, want false, nil", ran, err)
	}
	other, err := dbs[1].WithSweepLock(ctx, store.SweepRenewal+1, 0, func(context.Context, *store.Session) error { return nil })
	if !other || err != nil {
		t.Errorf("another sweep while this one is held = %v, %v, want it to run", other, err)
	}
	if n := sweepLocksHeld(ctx, t, tdb.AdminURL, store.SweepRenewal); n != 1 {
		t.Errorf("%d sweep locks held while one pass runs, want 1", n)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the holder: %v", err)
	}
	if n := sweepLocksHeld(ctx, t, tdb.AdminURL, store.SweepRenewal); n != 0 {
		t.Errorf("%d sweep locks held after the pass returned, want 0", n)
	}
	ran, err = dbs[1].WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error { return nil })
	if !ran || err != nil {
		t.Errorf("WithSweepLock after the release = %v, %v, want it to run", ran, err)
	}
}

// What fn returns is returned, and a pass that fails or panics releases the lock all the same.
func TestASweepThatFailsOrPanicsReleasesTheLock(t *testing.T) {
	dbs, tdb := replicas(t, 2)
	ctx := testCtx(t)
	boom := errors.New("the pass failed")
	ran, err := dbs[0].WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error { return boom })
	if !ran || !errors.Is(err, boom) {
		t.Errorf("a failing pass = %v, %v, want true and its error", ran, err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic did not reach the caller")
			}
		}()
		_, _ = dbs[0].WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error { panic("in the pass") })
	}()
	if n := sweepLocksHeld(ctx, t, tdb.AdminURL, store.SweepRenewal); n != 0 {
		t.Errorf("%d sweep locks held after a failure and a panic, want 0", n)
	}
	if ran, err := dbs[1].WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error { return nil }); !ran || err != nil {
		t.Errorf("the other replica afterwards = %v, %v, want it to run", ran, err)
	}
}

// A crashed holder releases the lock: when the session that holds it ends (here it is terminated
// from the server, which is what a killed process or a dead network looks like to Postgres),
// another replica takes the sweep at once, and the old holder's pass is told within a lock check
// that it lost the lock, so it stops rather than run on beside the new one.
func TestACrashedHolderReleasesTheSweepLock(t *testing.T) {
	dbs, tdb := replicas(t, 2)
	ctx := testCtx(t)
	holding := make(chan struct{})
	done := make(chan error, 1)
	var cause error
	go func() {
		_, err := dbs[0].WithSweepLock(ctx, store.SweepRenewal, 50*time.Millisecond, func(pass context.Context, _ *store.Session) error {
			close(holding)
			select {
			case <-pass.Done():
				cause = context.Cause(pass)
				return pass.Err()
			case <-time.After(20 * time.Second):
				return errors.New("the pass was never told the lock was lost")
			}
		})
		done <- err
	}()
	<-holding

	admin, err := pgx.Connect(ctx, tdb.AdminURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = admin.Close(ctx) }()
	var killed int
	err = admin.QueryRow(ctx, `SELECT count(pg_terminate_backend(pid)) FROM pg_locks
	                            WHERE locktype = 'advisory' AND objsubid = 2 AND granted
	                              AND classid = x'4c575357'::int::oid AND objid = $1::int::oid
	                             AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, int32(store.SweepRenewal)).Scan(&killed)
	if err != nil || killed != 1 {
		t.Fatalf("terminating the holder's session: %d, %v", killed, err)
	}

	took := false
	for deadline := time.Now().Add(10 * time.Second); !took && time.Now().Before(deadline); {
		took, err = dbs[1].WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error { return nil })
		if err != nil {
			t.Fatalf("the other replica: %v", err)
		}
		if !took {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !took {
		t.Fatal("the other replica never took the lock of a holder whose session ended")
	}
	select {
	case err := <-done:
		if !errors.Is(err, store.ErrSweepLockLost) || !errors.Is(cause, store.ErrSweepLockLost) {
			t.Errorf("the old holder returned %v with cause %v, want ErrSweepLockLost", err, cause)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the old holder's pass was not stopped")
	}
}

// A sweep lock is taken in Postgres's two-key space, which does not overlap the one-key space the
// outbox, the pipeline and the migrations lock in. So a one-key lock on exactly the same 64 bits
// as a sweep's two keys does not hold the sweep up, and the sweep does not hold it up either. If
// the two spaces were one, this is the collision that would make a sweep wait on an ordering key.
func TestASweepLockNeverMeetsAOneKeyLock(t *testing.T) {
	dbs, tdb := replicas(t, 1)
	ctx := testCtx(t)
	admin, err := pgx.Connect(ctx, tdb.AdminURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = admin.Close(ctx) }()
	same := int64(0x4c575357)<<32 | int64(store.SweepRenewal)
	if _, err := admin.Exec(ctx, `SELECT pg_advisory_lock($1::bigint)`, same); err != nil {
		t.Fatalf("take the one-key lock: %v", err)
	}
	ran, err := dbs[0].WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error {
		// And the other way round: with the one-key lock let go, another session takes it on the
		// same bits while the sweep holds its own.
		if _, err := admin.Exec(ctx, `SELECT pg_advisory_unlock($1::bigint)`, same); err != nil {
			return err
		}
		var got bool
		other, err := pgx.Connect(ctx, tdb.AdminURL)
		if err != nil {
			return err
		}
		defer func() { _ = other.Close(ctx) }()
		if err := other.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1::bigint)`, same).Scan(&got); err != nil {
			return err
		}
		if !got {
			t.Error("a one-key lock was refused while the sweep held its lock")
		}
		return nil
	})
	if !ran || err != nil {
		t.Errorf("the sweep beside a one-key lock on the same bits = %v, %v, want it to run", ran, err)
	}
}
