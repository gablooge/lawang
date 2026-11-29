package ratelimit_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/provider/ratelimit"
)

// clock is a clock a test moves by hand.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)} }

func (c *clock) read() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func bucket(t *testing.T, perMinute, burst int, c *clock) *ratelimit.Bucket {
	t.Helper()
	b, err := ratelimit.New(perMinute, burst, c.read)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A bucket gives out its burst at once, refuses the next request without waiting, and gives one
// more token for each token's worth of time that passes.
func TestABucketRefusesAboveItsBurstAndRefills(t *testing.T) {
	c := newClock()
	b := bucket(t, 60, 2, c) // one token a second
	for i := range 2 {
		if !b.Allow() {
			t.Fatalf("request %d of the burst was refused", i)
		}
	}
	if b.Allow() {
		t.Fatal("a third request in one instant was allowed")
	}
	c.advance(999 * time.Millisecond)
	if b.Allow() {
		t.Fatal("a token came back before a whole second had passed")
	}
	c.advance(time.Millisecond)
	if !b.Allow() {
		t.Fatal("no token came back after a second")
	}
	if b.Allow() {
		t.Fatal("one second gave back two tokens")
	}
}

// The bucket never holds more than its burst, however long it has been idle.
func TestABucketDoesNotHoardTokens(t *testing.T) {
	c := newClock()
	b := bucket(t, 60, 2, c)
	c.advance(time.Hour)
	for i := range 2 {
		if !b.Allow() {
			t.Fatalf("request %d after an idle hour was refused", i)
		}
	}
	if b.Allow() {
		t.Fatal("an idle hour let the bucket give out more than its burst")
	}
}

// A clock that goes backwards credits nothing and debits nothing, and the time it went back is not
// credited twice when it comes forward again.
func TestAClockThatGoesBackwardsCreditsNothing(t *testing.T) {
	c := newClock()
	full := bucket(t, 60, 1, c)
	c.advance(-time.Hour)
	if !full.Allow() {
		t.Fatal("a clock that went back an hour took the token of a full bucket away")
	}
	c.advance(time.Hour)

	b := bucket(t, 60, 1, c)
	if !b.Allow() {
		t.Fatal("the first token was refused")
	}
	c.advance(-time.Hour)
	if b.Allow() {
		t.Fatal("a clock that went back an hour gave a token")
	}
	c.advance(time.Hour)
	if b.Allow() {
		t.Fatal("coming back to where it was gave a token for time that never passed")
	}
	c.advance(time.Second)
	if !b.Allow() {
		t.Fatal("a second after that, no token")
	}
}

// Take says how long until the next token, which is what Wait sleeps for.
func TestTakeSaysHowLongUntilTheNextToken(t *testing.T) {
	c := newClock()
	b := bucket(t, 60, 1, c)
	if _, ok := b.Take(); !ok {
		t.Fatal("the first token was refused")
	}
	c.advance(250 * time.Millisecond)
	d, ok := b.Take()
	if ok {
		t.Fatal("a token was given a quarter of a second after the only one was taken")
	}
	if d != 750*time.Millisecond {
		t.Fatalf("Take says %v until the next token, want 750ms", d)
	}
}

// Wait returns as soon as a token is free, on the real clock.
func TestWaitTakesATokenOnceOneIsFree(t *testing.T) {
	b, err := ratelimit.New(6000, 1, nil) // one token every 10ms
	if err != nil {
		t.Fatal(err)
	}
	if !b.Allow() {
		t.Fatal("the first token was refused")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

// Wait on a bucket that never refills ends with its context, and says so.
func TestWaitEndsWithItsContext(t *testing.T) {
	c := newClock() // never moves, so no token ever comes back
	b := bucket(t, 1, 1, c)
	if !b.Allow() {
		t.Fatal("the first token was refused")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := b.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait: %v, want the context's deadline", err)
	}
}

// A rate or a burst that can never give out a token is refused when the limiter is built.
func TestNewRefusesANonPositiveRateOrBurst(t *testing.T) {
	for _, tc := range []struct{ perMinute, burst int }{{0, 1}, {1, 0}, {-1, 1}, {1, -1}} {
		if _, err := ratelimit.New(tc.perMinute, tc.burst, nil); !errors.Is(err, ratelimit.ErrBadRate) {
			t.Errorf("New(%d, %d): %v, want ErrBadRate", tc.perMinute, tc.burst, err)
		}
		if _, err := ratelimit.NewKeyed(tc.perMinute, tc.burst, nil); !errors.Is(err, ratelimit.ErrBadRate) {
			t.Errorf("NewKeyed(%d, %d): %v, want ErrBadRate", tc.perMinute, tc.burst, err)
		}
	}
	if _, err := ratelimit.NewKeyedBounded(1, 1, 0, nil); err == nil {
		t.Error("a key bound of zero was accepted")
	}
}

// Each key has a bucket of its own: one workspace spending its whole burst leaves another's
// untouched, and each refills on its own.
func TestEachKeyHasItsOwnBucket(t *testing.T) {
	c := newClock()
	k, err := ratelimit.NewKeyed(60, 2, c.read)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if !k.Allow("T1") {
			t.Fatalf("request %d of T1's burst was refused", i)
		}
	}
	if k.Allow("T1") {
		t.Fatal("T1 got more than its burst")
	}
	for i := range 2 {
		if !k.Allow("T2") {
			t.Fatalf("request %d of T2's burst was refused after T1 spent its own", i)
		}
	}
	if k.Allow("T2") {
		t.Fatal("T2 got more than its burst")
	}
	c.advance(time.Second)
	if !k.Allow("T1") || !k.Allow("T2") {
		t.Fatal("a second gave each key a token, and one of them was refused")
	}
	if k.Allow("T1") {
		t.Fatal("a second gave T1 two tokens")
	}
}

// At its bound the limiter drops the buckets that have refilled, and only those: a bucket still
// refilling is kept, so dropping it cannot hand its key a fresh burst.
func TestTheKeyBoundDropsOnlyFullBuckets(t *testing.T) {
	c := newClock()
	k, err := ratelimit.NewKeyedBounded(60, 1, 2, c.read)
	if err != nil {
		t.Fatal(err)
	}
	if !k.Allow("T1") || !k.Allow("T2") {
		t.Fatal("the first token of a new key was refused")
	}
	if k.Allow("T3") {
		t.Fatal("a third key was given a bucket while both held buckets were still refilling")
	}
	if n := ratelimit.Held(k); n != 2 {
		t.Fatalf("the limiter holds %d buckets, want 2", n)
	}
	c.advance(time.Second) // both refill
	if !k.Allow("T1") {
		t.Fatal("T1 was refused after a second")
	}
	// T1 is empty again and T2 is full: the bound drops T2 and keeps T1.
	if !k.Allow("T3") {
		t.Fatal("a third key was refused although a full bucket could be dropped")
	}
	if n := ratelimit.Held(k); n != 2 {
		t.Fatalf("the limiter holds %d buckets, want 2", n)
	}
	if k.Allow("T1") {
		t.Fatal("making room dropped T1's empty bucket, and T1 got a fresh burst")
	}
	// T2 was dropped full, so when there is room again it starts full, as it would have been.
	c.advance(time.Second)
	if !k.Allow("T2") {
		t.Fatal("T2 was refused once the bound had a full bucket to drop")
	}
}
