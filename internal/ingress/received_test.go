package ingress_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/fake"
)

// eofFlag is a body that says when it has been read to the end, so a test can tell whether
// something happened before or after the edge finished reading it.
type eofFlag struct {
	r    io.Reader
	done atomic.Bool
}

func (e *eofFlag) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		e.done.Store(true)
	}
	return n, err
}

// The replay window of a provider like Slack is checked against provider.Request.ReceivedAt, so
// the edge must stamp it, from its own clock, and only once the body is whole: a sender that
// trickles a captured body in is judged by when it finished, not by when it started.
func TestTheEdgeStampsWhenTheDeliveryWasReceived(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	body := &eofFlag{r: strings.NewReader(delivery)}
	var readFirst atomic.Bool
	hub := &testHub{}
	mux, _ := edge(t, hub, ingress.Options{Now: func() time.Time {
		readFirst.Store(body.done.Load())
		return at
	}})

	r := httptest.NewRequest(http.MethodPost, "/ingress/"+fake.DefaultKey, body)
	// A delivery that names times of its own, none of which may be what the edge records.
	r.Header.Set("X-Slack-Request-Timestamp", "1531420618")
	r.Header.Set("Date", "Mon, 01 Jan 2001 00:00:00 GMT")
	mux.ServeHTTP(httptest.NewRecorder(), r)

	calls := hub.recorded()
	if len(calls) != 1 {
		t.Fatalf("hub called %d times", len(calls))
	}
	if got := calls[0].req.ReceivedAt; !got.Equal(at) {
		t.Fatalf("Request.ReceivedAt = %v, want the edge's clock %v", got, at)
	}
	if !readFirst.Load() {
		t.Fatal("the edge read its clock before the body was whole")
	}
}

// With no clock configured the edge uses the real one, and never leaves the field at the zero
// time, which a provider with a replay window reads as "the caller did not say" and refuses.
func TestTheEdgeStampsWithTheRealClockByDefault(t *testing.T) {
	t.Parallel()

	hub := &testHub{}
	mux, _ := edge(t, hub, ingress.Options{})
	before := time.Now()
	mux.ServeHTTP(httptest.NewRecorder(), signedRequest(delivery))
	after := time.Now()

	calls := hub.recorded()
	if len(calls) != 1 {
		t.Fatalf("hub called %d times", len(calls))
	}
	got := calls[0].req.ReceivedAt
	if got.IsZero() || got.Before(before) || got.After(after) {
		t.Fatalf("Request.ReceivedAt = %v, want a time between %v and %v", got, before, after)
	}
}

// clocked is a WebhookSource that records the receive time its handshake is handed, and answers
// the handshake only when answer is set. It is the edge's own proof that a signed challenge (the
// one Slack sends) is judged by the edge's clock: scripted drops the argument.
type clocked struct {
	scripted
	answer bool
	mu     sync.Mutex
	seen   []time.Time
}

func (*clocked) Key() string { return "clocked" }

func (c *clocked) Handshake(_ *http.Request, _ []byte, receivedAt time.Time) (provider.Reply, bool) {
	c.mu.Lock()
	c.seen = append(c.seen, receivedAt)
	c.mu.Unlock()
	if !c.answer {
		return provider.Reply{}, false
	}
	return provider.Reply{Body: []byte("ok")}, true
}

func (c *clocked) handed() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.seen...)
}

// The handshake gets the edge's receive stamp, the configured clock's and not the real one's, and
// never the zero time. The clock is set far from today, so a handshake handed time.Now would fail
// as plainly as one handed nothing.
func TestTheEdgeHandsTheHandshakeItsOwnReceiveStamp(t *testing.T) {
	t.Parallel()

	at := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	src := &clocked{answer: true}
	hub := &testHub{}
	mux, _ := edge(t, hub, ingress.Options{Now: func() time.Time { return at }}, src)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/ingress/clocked", strings.NewReader(delivery)))

	if rec.Code != http.StatusOK {
		t.Fatalf("the handshake answered %d", rec.Code)
	}
	seen := src.handed()
	if len(seen) != 1 {
		t.Fatalf("the handshake ran %d times", len(seen))
	}
	if !seen[0].Equal(at) {
		t.Fatalf("the handshake was handed %v, want the edge's clock %v", seen[0], at)
	}
	if n := hub.count(); n != 0 {
		t.Fatalf("an answered handshake reached the hub %d times", n)
	}
}

// When the handshake does not answer, the delivery goes on to the hub with the very stamp the
// handshake was handed: the edge reads its clock once, so the challenge and the delivery are judged
// by the same moment. The clock moves on every read, so a second read would show.
func TestTheHandshakeAndTheHubShareOneReceiveStamp(t *testing.T) {
	t.Parallel()

	var reads atomic.Int64
	start := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	src := &clocked{}
	hub := &testHub{}
	mux, _ := edge(t, hub, ingress.Options{Now: func() time.Time {
		return start.Add(time.Duration(reads.Add(1)) * time.Second)
	}}, src)

	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/ingress/clocked", strings.NewReader(delivery)))

	seen := src.handed()
	calls := hub.recorded()
	if len(seen) != 1 || len(calls) != 1 {
		t.Fatalf("the handshake ran %d times and the hub %d, want once each", len(seen), len(calls))
	}
	if !seen[0].Equal(calls[0].req.ReceivedAt) {
		t.Fatalf("the handshake was handed %v and the hub %v: the clock was read twice", seen[0], calls[0].req.ReceivedAt)
	}
	if !seen[0].After(start) {
		t.Fatalf("the handshake was handed %v, not a reading of the edge's clock", seen[0])
	}
}
