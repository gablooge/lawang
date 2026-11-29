package store_test

import (
	"context"
	"testing"

	"github.com/gablooge/lawang/internal/store"
)

// A connection lock is held for one renewal, not for the pass: TryConnectionLock's release gives
// it back at once, while the sweep's own session lives on. Another session is refused the lock
// while it is held, takes it the moment it is released, and another connection's lock is free
// all along.
func TestAConnectionLockIsGivenBackByItsRelease(t *testing.T) {
	dbs, _ := replicas(t, 2)
	ctx := testCtx(t)
	other := func() bool {
		var ok bool
		ran, err := dbs[1].WithSweepLock(ctx, store.SweepRenewal+1, 0, func(ctx context.Context, s *store.Session) error {
			release, got, err := s.TryConnectionLock(ctx, tenantA, "clickup")
			if got {
				release()
			}
			ok = got
			return err
		})
		if err != nil || !ran {
			t.Errorf("the other session: ran %v, %v", ran, err)
		}
		return ok
	}
	ran, err := dbs[0].WithSweepLock(ctx, store.SweepRenewal, 0, func(ctx context.Context, s *store.Session) error {
		release, ok, err := s.TryConnectionLock(ctx, tenantA, "clickup")
		if err != nil || !ok {
			t.Errorf("TryConnectionLock = %v, %v", ok, err)
			return nil
		}
		if other() {
			t.Error("another session took a connection lock that is held")
		}
		if release2, ok, err := s.TryConnectionLock(ctx, tenantB, "clickup"); err != nil || !ok {
			t.Errorf("another connection's lock = %v, %v, want it free", ok, err)
		} else {
			release2()
		}
		release()
		if !other() {
			t.Error("the lock was not given back by its release: it is still held while the pass runs")
		}
		return nil
	})
	if !ran || err != nil {
		t.Fatalf("the pass: %v, %v", ran, err)
	}
}
