package store_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/store"
)

// stallingProxy forwards TCP to a Postgres until it is told to stall. From then on it forwards
// nothing in either direction and closes nothing, which is what a network partition looks like
// to both ends: the sockets stay open and no packet arrives.
type stallingProxy struct {
	ln      net.Listener
	target  string
	stalled atomic.Bool
	mu      sync.Mutex
	conns   []net.Conn
}

func newStallingProxy(t *testing.T, target string) *stallingProxy {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &stallingProxy{ln: ln, target: target}
	go p.accept()
	// Closing every socket is what lets the pool behind the proxy close at the end of the test.
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			_ = c.Close()
		}
	})
	return p
}

func (p *stallingProxy) accept() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		var d net.Dialer
		out, err := d.DialContext(context.Background(), "tcp", p.target)
		if err != nil {
			_ = in.Close()
			continue
		}
		p.mu.Lock()
		p.conns = append(p.conns, in, out)
		p.mu.Unlock()
		go p.pipe(out, in)
		go p.pipe(in, out)
	}
}

// pipe copies until the proxy stalls, and then swallows whatever arrives.
func (p *stallingProxy) pipe(dst io.Writer, src io.Reader) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if err != nil {
			return
		}
		if p.stalled.Load() {
			continue
		}
		if _, err := dst.Write(buf[:n]); err != nil {
			return
		}
	}
}

// TestAPartitionedHolderIsToldAndItsLockReleased: the holder's connection does not die, it goes
// quiet. Both ends must still give the lock up within the bounds DefaultSweepLockCheck states:
// the holder's pass is cancelled with ErrSweepLockLost within about two checks, because a ping
// that does not answer is given one check; and the server releases the lock within about three
// checks, because the lock's session has an idle_session_timeout of three checks, so another
// replica can run the sweep without waiting hours for the server's TCP keepalive.
func TestAPartitionedHolderIsToldAndItsLockReleased(t *testing.T) {
	ctx := testCtx(t)
	dbs, tdb := replicas(t, 1)
	direct := dbs[0]
	u, err := url.Parse(tdb.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := newStallingProxy(t, u.Host)
	u.Host = proxy.ln.Addr().String()
	viaProxy, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatalf("Open through the proxy: %v", err)
	}
	t.Cleanup(func() { closeWithin(t, viaProxy, 20*time.Second) })

	const check = 200 * time.Millisecond
	holding := make(chan struct{})
	told := make(chan time.Time, 1)
	done := make(chan error, 1)
	var stalledAt time.Time
	go func() {
		_, err := viaProxy.WithSweepLock(ctx, store.SweepRenewal, check, func(pass context.Context, _ *store.Session) error {
			close(holding)
			select {
			case <-pass.Done():
				told <- time.Now()
				return context.Cause(pass)
			case <-time.After(30 * time.Second):
				return errors.New("never told")
			}
		})
		done <- err
	}()
	<-holding
	stalledAt = time.Now()
	proxy.stalled.Store(true)

	select {
	case at := <-told:
		took := at.Sub(stalledAt)
		if took > 2*check+check/2 {
			t.Errorf("the holder was told after %s, want within about two checks (%s)", took, 2*check)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the partitioned holder was never told it lost the lock")
	}

	var took time.Duration
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		ran, err := direct.WithSweepLock(ctx, store.SweepRenewal, 0, func(context.Context, *store.Session) error { return nil })
		if err != nil {
			t.Fatalf("the other replica: %v", err)
		}
		if ran {
			took = time.Since(start)
			break
		}
		if time.Since(start) > 20*time.Second {
			t.Fatal("the server never released a partitioned holder's lock")
		}
	}
	if since := time.Since(stalledAt); since > 3*check+2*time.Second {
		t.Errorf("the lock was free again %s after the partition (%s of waiting), want about three checks (%s)", since, took, 3*check)
	}
	if err := <-done; !errors.Is(err, store.ErrSweepLockLost) {
		t.Errorf("the partitioned holder returned %v, want ErrSweepLockLost", err)
	}
}

// A connection lock asked for on a session that has gone quiet gives up within one check, even
// on a caller's context that would wait a minute (a renewal's), because the query holds the
// session's mutex and the pings wait behind it: unbounded, it would push the holder's detection
// out to the caller's deadline.
func TestATryConnectionLockOnAQuietSessionGivesUpWithinACheck(t *testing.T) {
	ctx := testCtx(t)
	_, tdb := replicas(t, 1)
	u, err := url.Parse(tdb.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := newStallingProxy(t, u.Host)
	u.Host = proxy.ln.Addr().String()
	viaProxy, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatalf("Open through the proxy: %v", err)
	}
	t.Cleanup(func() { closeWithin(t, viaProxy, 20*time.Second) })

	const check = 200 * time.Millisecond
	_, _ = viaProxy.WithSweepLock(ctx, store.SweepRenewal, check, func(_ context.Context, s *store.Session) error {
		proxy.stalled.Store(true)
		long, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		start := time.Now()
		_, ok, err := s.TryConnectionLock(long, tenantA, "clickup")
		if took := time.Since(start); err == nil || ok || took > 2*check {
			t.Errorf("TryConnectionLock on a quiet session = %v, %v after %s, want an error within one check (%s)", ok, err, took, check)
		}
		return nil
	})
}
