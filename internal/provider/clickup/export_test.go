package clickup

import (
	"context"
	"time"
)

// WaitOnAnEmptyBucket drains a limiter of burst 1 whose clock never moves, so no token ever comes
// back, and then waits on it under ctx. It is how a test reaches limiter.wait's context bound,
// which no request through the public API can reach without a real refill getting there first.
func WaitOnAnEmptyBucket(ctx context.Context) error {
	frozen := time.Unix(1_700_000_000, 0)
	l, err := newLimiter(1, 1, func() time.Time { return frozen })
	if err != nil {
		return err
	}
	if !l.allow() {
		panic("a fresh limiter of burst 1 refused its first token")
	}
	return l.wait(ctx)
}
