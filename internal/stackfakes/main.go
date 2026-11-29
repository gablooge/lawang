// Command stackfakes is the two test doubles of the compose stack (backlog item B27,
// docs/adr/0018-tenant-sink.md): a fake ClickUp and the strict stub sink, each a server of its own
// so that the stack's serve and worker reach them over the network the way they reach the real
// ones. It is never part of the lawang image, and nothing the program runs imports it.
//
//	stackfakes clickup FIXTURES    the fake ClickUp API on :8080, its control on :9090
//	stackfakes sink                the strict stub sink on :8080, its control on :9090
//
// # Two ports, and why
//
// Port 8080 is the double, and it answers exactly what the real system answers and refuses
// exactly what it refuses: nothing on it is a test's back door, so a client that strays onto a
// path the real API does not have is refused here as it would be there. Port 9090 is the control:
// what a test needs to set up (an account, a sink tenant) and to observe (the calls made, the
// batches offered, the documents held). Neither port is published by compose.yaml, so nothing
// outside the stack's network can reach either, or pass for ClickUp or for a sink.
//
// # The fake ClickUp
//
// It is internal/provider/clickup/clickuptest, which is what the registrar's tests run against,
// with the two hydration endpoints of the M1 acceptance suite's fakeClickUp in front of it,
// answered from the ClickUp fixtures, and every call recorded under the account whose token made
// it, because the M1 suite counts a tenant's calls to the API.
//
// # The stub sink
//
// It is sink.Stub, the strict test double of architecture principle 5, behind the http sink's
// wire protocol v1 (architecture section 7): a request carries {"v":1,"records":[...]}, the bearer
// token decides the tenant, and each record document goes through Stub.Accept, the door a
// document off the wire comes through. A refused record comes back in "rejected", which is the
// only way a receiver refuses one record. It can also be told to hold the next request of a
// tenant and then drop it unanswered, which is what a worker killed between its two commits
// looks like from the receiver's side (the M1 crash test).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	apiAddr     = ":8080"
	controlAddr = ":9090"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	err := run(ctx, os.Args[1:], logger)
	stop()
	if err != nil {
		logger.Error("exiting", "error", err)
		os.Exit(1)
	}
}

const usage = "usage: stackfakes clickup FIXTURES | stackfakes sink"

func run(ctx context.Context, args []string, logger *slog.Logger) error {
	var api, control http.Handler
	switch {
	case len(args) == 2 && args[0] == "clickup":
		f, err := newFakeClickUp(args[1])
		if err != nil {
			return err
		}
		api, control = f, f.control()
	case len(args) == 1 && args[0] == "sink":
		s, err := newStubSink()
		if err != nil {
			return err
		}
		api, control = s, s.control()
	default:
		return errors.New(usage)
	}
	return serve(ctx, logger.With("fake", args[0]), map[string]http.Handler{apiAddr: api, controlAddr: control})
}

// serve runs one server per address until ctx is done or one of them fails.
func serve(ctx context.Context, logger *slog.Logger, handlers map[string]http.Handler) error {
	var lc net.ListenConfig
	errc := make(chan error, len(handlers))
	var servers []*http.Server
	for addr, h := range handlers {
		ln, err := lc.Listen(ctx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("listen on %s: %w", addr, err)
		}
		srv := &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       time.Minute,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		}
		servers = append(servers, srv)
		go func() { errc <- srv.Serve(ln) }()
		logger.Info("listening", "addr", addr)
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(shutdown)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// readJSONLimit bounds a control request's body.
const readJSONLimit = 64 << 10

// readAllLimited reads at most limit bytes of r, and reports a body that was longer.
func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("the body is too large")
	}
	return b, nil
}
