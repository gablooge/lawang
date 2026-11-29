package ingress_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/ingress"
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
