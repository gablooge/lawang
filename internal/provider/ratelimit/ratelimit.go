// Package ratelimit is the token bucket every provider's API client paces itself with: one
// bucket for a provider whose limit is per credential (ClickUp), and one bucket per key for a
// provider whose limit is per workspace (Slack).
//
// # Refuse, or wait
//
// A bucket can be asked two ways, and which one a caller uses is a decision about where it runs.
//
// Allow REFUSES a request it cannot make, rather than waiting for one. That is hydration's: a
// hydration call runs inside a drain goroutine that holds a claimed outbox row on a lease, so a
// limiter that slept would hold the row (and its entity's whole queue) for as long as it slept,
// and a backlog of deliveries would turn into a pile of sleeping goroutines each sitting on a
// lease that may expire under it. The retry ladder is already the thing that paces a provider
// that cannot keep up: a refusal puts the delivery back with a backoff (the provider reports it
// as provider.ErrRateLimited, which internal/pipeline retries and never degrades on), the worker
// gets its goroutine back at once, and nothing is lost.
//
// Wait blocks until a token is free or the context is done. It is for a caller that has an
// operator waiting on it and no ladder to fall back on, such as a registration (ClickUp's
// registrar, B14). Waiting still spends the shared budget, so the provider's limit holds.
//
// It is a bucket rather than a counter per minute so that a burst after a quiet period is allowed
// (which is what a drain catching up looks like) without ever exceeding the rate over any window
// longer than the burst.
package ratelimit

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrBadRate reports a rate or a burst that is not positive. A bucket of either can never give
// out a token, so it is refused when it is built rather than refusing every request later.
var ErrBadRate = errors.New("ratelimit: the rate and the burst must be positive")

// rate is what every bucket of one limiter shares: its capacity, how long one token takes to come
// back, and the clock it reads.
type rate struct {
	burst    float64
	perToken time.Duration
	now      func() time.Time
}

func newRate(perMinute, burst int, now func() time.Time) (rate, error) {
	if perMinute <= 0 || burst <= 0 {
		return rate{}, ErrBadRate
	}
	if now == nil {
		now = time.Now
	}
	return rate{burst: float64(burst), perToken: time.Minute / time.Duration(perMinute), now: now}, nil
}

// state is one bucket's level. It is guarded by the mutex of whatever holds it.
type state struct {
	tokens float64
	last   time.Time
}

func (r rate) full(now time.Time) state { return state{tokens: r.burst, last: now} }

// refill adds what has come back since the bucket was last read, up to the burst. A clock that
// went backwards adds nothing and does not move last, so the bucket is never credited twice for
// one stretch of time.
func (r rate) refill(s *state, now time.Time) {
	if elapsed := now.Sub(s.last); elapsed > 0 {
		s.last = now
		s.tokens = min(r.burst, s.tokens+float64(elapsed)/float64(r.perToken))
	}
}

// take takes one token if there is one. When there is not, it says how long until there will be.
func (r rate) take(s *state, now time.Time) (time.Duration, bool) {
	r.refill(s, now)
	if s.tokens < 1 {
		return time.Duration((1 - s.tokens) * float64(r.perToken)), false
	}
	s.tokens--
	return 0, true
}

// Bucket is one token bucket. It is safe for concurrent use.
type Bucket struct {
	mu sync.Mutex
	r  rate
	s  state
}

// New returns a full bucket that gives out perMinute tokens a minute and holds at most burst. now
// is the clock it reads; nil means time.Now. A test passes a clock it moves by hand.
func New(perMinute, burst int, now func() time.Time) (*Bucket, error) {
	r, err := newRate(perMinute, burst, now)
	if err != nil {
		return nil, err
	}
	return &Bucket{r: r, s: r.full(r.now())}, nil
}

// Allow takes one token and reports whether there was one. It never waits.
func (b *Bucket) Allow() bool {
	_, ok := b.Take()
	return ok
}

// Take takes one token if there is one. When there is not, it says how long until there will be.
func (b *Bucket) Take() (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.r.take(&b.s, b.r.now())
}

// Wait takes one token, sleeping until one is free, or returns the context's error. It never
// waits past what one token takes to refill, then asks again, because another caller may have
// taken the token it was waiting for. It sleeps on the real clock: the clock New was given moves
// the bucket, not the sleep, so a test that freezes the clock must not use a waiting call.
func (b *Bucket) Wait(ctx context.Context) error {
	for {
		d, ok := b.Take()
		if ok {
			return nil
		}
		t := time.NewTimer(max(d, time.Millisecond))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// DefaultMaxKeys is how many keys a Keyed limiter holds a bucket for before it makes room.
const DefaultMaxKeys = 4096

// Keyed is one token bucket per key, all at the same rate: Slack's limits are per method, per
// workspace, per app, so one workspace's traffic must not spend another's allowance. It is safe
// for concurrent use.
//
// # Its memory is bounded, and the bound changes no answer
//
// A key's bucket is created full the first time the key is asked about. A bucket that has
// refilled to its burst is indistinguishable from one that was never created, so when the map
// reaches its bound those are dropped first, and dropping them changes no answer this limiter
// gives. Only when every bucket held is still refilling, which takes more keys than the bound
// all active within one refill time, is a new key refused until one of them is full again: that
// refusal is a rate limit like any other, and the retry ladder carries the delivery.
type Keyed struct {
	mu      sync.Mutex
	r       rate
	max     int
	buckets map[string]*state
}

// NewKeyed returns a limiter that gives each key perMinute tokens a minute and holds at most
// burst for each, for at most DefaultMaxKeys keys at once. now is as for New.
func NewKeyed(perMinute, burst int, now func() time.Time) (*Keyed, error) {
	return newKeyed(perMinute, burst, DefaultMaxKeys, now)
}

func newKeyed(perMinute, burst, maxKeys int, now func() time.Time) (*Keyed, error) {
	r, err := newRate(perMinute, burst, now)
	if err != nil {
		return nil, err
	}
	if maxKeys <= 0 {
		return nil, errors.New("ratelimit: the key bound must be positive")
	}
	return &Keyed{r: r, max: maxKeys, buckets: make(map[string]*state)}, nil
}

// Allow takes one of key's tokens and reports whether there was one. It never waits.
func (k *Keyed) Allow(key string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.r.now()
	s, ok := k.buckets[key]
	if !ok {
		if len(k.buckets) >= k.max && !k.makeRoom(now) {
			return false
		}
		fresh := k.r.full(now)
		s = &fresh
		k.buckets[key] = s
	}
	_, took := k.r.take(s, now)
	return took
}

// makeRoom drops every bucket that has refilled to its burst, and reports whether that left room
// for one more. It runs only at the bound, so its linear sweep is paid once per many inserts.
func (k *Keyed) makeRoom(now time.Time) bool {
	for key, s := range k.buckets {
		k.r.refill(s, now)
		if s.tokens >= k.r.burst {
			delete(k.buckets, key)
		}
	}
	return len(k.buckets) < k.max
}

// held is how many buckets the limiter is holding, for the test of its bound.
func (k *Keyed) held() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.buckets)
}
