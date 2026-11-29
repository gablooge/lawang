package tenantsink_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/record"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/tenantsink"
	"github.com/gablooge/lawang/internal/testdb"
	"github.com/gablooge/lawang/internal/vault"
	"github.com/gablooge/lawang/internal/worker"
)

const (
	tenantA = tenancy.ID("tenant_a")
	tenantB = tenancy.ID("tenant_b")
	// marker is planted in endpoints and tokens: no error may carry it.
	marker = "s3cr3t-marker-7d1e"
)

var testKey = []byte("lawang-tenantsink-test-vault-k!!")

// localVault is the vault the worker reads, over a migrated database of the test's own, as the
// application role.
func localVault(t *testing.T) *vault.Local {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	tdb := testdb.New(t)
	db, err := store.Open(ctx, tdb.URL)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(db.Close)
	if _, err := db.Migrate(ctx, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	v, err := vault.NewLocal(db, vault.LocalOptions{Key: testKey})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// configure stores a sink as the API would with LAWANG_INSECURE_SINKS on, so that a test's
// plain http receiver can be stored; what a worker without the switch does with one is a test of
// its own.
func configure(t *testing.T, v vault.Vault, tenant tenancy.ID, endpoint, token string) {
	t.Helper()
	c, err := tenantsink.Credential(endpoint, token, true)
	if err != nil {
		t.Fatalf("Credential: %v", err)
	}
	if err := v.Store(context.Background(), tenant, provider.SinkKey, c); err != nil {
		t.Fatalf("Store: %v", err)
	}
}

func rec(t *testing.T, tenant tenancy.ID) record.Record {
	t.Helper()
	scope, err := record.ScopeID("clickup", "list", "901")
	if err != nil {
		t.Fatal(err)
	}
	r := record.Record{
		Op: record.OpUpsert, Kind: record.KindTask, ExternalID: "clickup:task:86a1", Version: "1",
		OccurredAt: time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC), Title: "t", Text: "x",
		Author:     record.Author{ID: "1", Display: "a"},
		Container:  record.Container{Kind: "task", ID: "86a1"},
		Visibility: record.Visibility{Scope: scope, Audience: record.AudienceGroup},
		Meta:       record.Meta{Delivery: "01JZXA8Q2K4M7N9P0R3S5T6V8W"},
	}
	sealed, err := r.Seal("clickup", tenant)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// receiver is a sink endpoint that records the bearer token of every request, and reports each
// connection it sees closed.
type receiver struct {
	srv    *httptest.Server
	mu     sync.Mutex
	tokens []string
	closed chan struct{}
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{closed: make(chan struct{}, 16)}
	r.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.tokens = append(r.tokens, req.Header.Get("Authorization"))
		r.mu.Unlock()
		_, _ = io.Copy(io.Discard, req.Body)
		w.WriteHeader(http.StatusOK)
	}))
	r.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			r.closed <- struct{}{}
		}
	}
	r.srv.Start()
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.tokens...)
}

func newSinks(t *testing.T, v vault.Vault, insecure bool) *tenantsink.Sinks {
	t.Helper()
	s, err := tenantsink.New(tenantsink.Options{Vault: v, Insecure: insecure})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestCredentialRefusesWhatCannotBeASink. An endpoint is held to an absolute http or https URL
// with a host, and to https unless LAWANG_INSECURE_SINKS says otherwise; the token to what the
// vault can store. No refusal repeats the value: an endpoint can carry a key and a token is one.
func TestCredentialRefusesWhatCannotBeASink(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		endpoint, token string
		insecure        bool
	}{
		{"http://receiver.example.test/" + marker, "tok", false},
		{"ftp://receiver.example.test/" + marker, "tok", true},
		{"/relative/" + marker, "tok", true},
		{"https:///" + marker, "tok", true},
		{"https://:443/" + marker, "tok", true},
		{"https://user:" + marker + "@receiver.example.test/", "tok", true},
		{"https://receiver.example.test/#" + marker, "tok", true},
		{"https:" + marker, "tok", true},
		{"https://receiver.example.test/", "", false},
		{"https://receiver.example.test/", " " + marker, false},
		{"https://receiver.example.test/", marker + "\n", false},
	} {
		_, err := tenantsink.Credential(tc.endpoint, tc.token, tc.insecure)
		if !errors.Is(err, tenantsink.ErrInvalid) {
			t.Errorf("endpoint %q, token %q, insecure %v: err = %v, want ErrInvalid", tc.endpoint, tc.token, tc.insecure, err)
			continue
		}
		if strings.Contains(err.Error(), marker) {
			t.Errorf("the refusal repeats the value: %v", err)
		}
	}
	for _, tc := range []struct {
		endpoint string
		insecure bool
	}{
		{"https://receiver.example.test", false},
		{"https://receiver.example.test:8443/records?key=" + marker, false},
		{"http://stub-sink:8080/records", true},
	} {
		if _, err := tenantsink.Credential(tc.endpoint, "tok", tc.insecure); err != nil {
			t.Errorf("%s (insecure %v): %v, want it accepted", tc.endpoint, tc.insecure, err)
		}
	}
}

// TestOriginNamesTheReceiverAndNothingElse. It is what the API shows, so the path and the query,
// where a receiver's key can be, stay sealed.
func TestOriginNamesTheReceiverAndNothingElse(t *testing.T) {
	t.Parallel()
	c, err := tenantsink.Credential("https://receiver.example.test:8443/records?key="+marker, "tok", false)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := tenantsink.Read(c, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Origin(); got != "https://receiver.example.test:8443" {
		t.Errorf("Origin = %q, want https://receiver.example.test:8443", got)
	}
}

// TestEachTenantsRecordsGoToItsOwnEndpointWithItsOwnToken. The token is what establishes the
// tenant at the receiver, so a tenant's sink sends that tenant's token, and a tenant with no
// configuration of its own is refused rather than handed somebody else's.
func TestEachTenantsRecordsGoToItsOwnEndpointWithItsOwnToken(t *testing.T) {
	t.Parallel()
	v := localVault(t)
	recv := newReceiver(t)
	configure(t, v, tenantA, recv.srv.URL+"/records", "token-of-a")
	s := newSinks(t, v, true)

	snk, err := s.Sink(context.Background(), tenantA)
	if err != nil {
		t.Fatalf("Sink(A): %v", err)
	}
	if _, err := snk.Deliver(context.Background(), tenantA, []record.Record{rec(t, tenantA)}); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if got := recv.seen(); len(got) != 1 || got[0] != "Bearer token-of-a" {
		t.Errorf("the receiver saw %q, want one request with tenant A's token", got)
	}

	if _, err := s.Sink(context.Background(), tenantB); !errors.Is(err, tenantsink.ErrNotConfigured) {
		t.Errorf("Sink(B) with nothing configured for B: err = %v, want ErrNotConfigured", err)
	}
	// Once B has a sink of its own, B's records go there with B's token, and A's are untouched.
	recvB := newReceiver(t)
	configure(t, v, tenantB, recvB.srv.URL, "token-of-b")
	snkB, err := s.Sink(context.Background(), tenantB)
	if err != nil {
		t.Fatalf("Sink(B): %v", err)
	}
	if _, err := snkB.Deliver(context.Background(), tenantB, []record.Record{rec(t, tenantB)}); err != nil {
		t.Fatalf("Deliver(B): %v", err)
	}
	if got := recvB.seen(); len(got) != 1 || got[0] != "Bearer token-of-b" {
		t.Errorf("B's receiver saw %q, want one request with tenant B's token", got)
	}

	// A's sink, handed B's records, sends nothing: B's records under A's token would be filed as
	// A's at the receiver.
	if _, err := snk.Deliver(context.Background(), tenantB, []record.Record{rec(t, tenantB)}); err == nil {
		t.Error("tenant A's sink delivered tenant B's records")
	}
	if got := recv.seen(); len(got) != 1 {
		t.Errorf("the receiver saw %d requests, want still 1: B's records reached it", len(got))
	}
}

// TestASinkIsKeptUntilItsConfigurationChanges. worker.Sinks asks for one sink per tenant that is
// kept, because each owns a connection pool; and a change an operator makes reaches the next
// delivery, with the replaced sink's idle connections closed.
func TestASinkIsKeptUntilItsConfigurationChanges(t *testing.T) {
	t.Parallel()
	v := localVault(t)
	recv := newReceiver(t)
	configure(t, v, tenantA, recv.srv.URL, "first-token")
	s := newSinks(t, v, true)
	ctx := context.Background()

	first, err := s.Sink(ctx, tenantA)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.Sink(ctx, tenantA)
	if err != nil {
		t.Fatal(err)
	}
	if first != again {
		t.Error("the same configuration built a second sink, so every delivery would pay for a new connection pool")
	}
	if _, err := first.Deliver(ctx, tenantA, []record.Record{rec(t, tenantA)}); err != nil {
		t.Fatal(err)
	}

	configure(t, v, tenantA, recv.srv.URL, "second-token")
	second, err := s.Sink(ctx, tenantA)
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatal("a changed token kept the old sink, which sends the old token")
	}
	select {
	case <-recv.closed:
	case <-time.After(5 * time.Second):
		t.Error("the replaced sink's idle connection was never closed")
	}
	if _, err := second.Deliver(ctx, tenantA, []record.Record{rec(t, tenantA)}); err != nil {
		t.Fatal(err)
	}
	if got := recv.seen(); len(got) != 2 || got[1] != "Bearer second-token" {
		t.Errorf("the receiver saw %q, want the second delivery with the second token", got)
	}

	// The endpoint alone changing is a change too.
	other := newReceiver(t)
	configure(t, v, tenantA, other.srv.URL, "second-token")
	third, err := s.Sink(ctx, tenantA)
	if err != nil {
		t.Fatal(err)
	}
	if third == second {
		t.Error("a changed endpoint kept the old sink")
	}
}

// TestAPlainHTTPEndpointNeedsTheSwitchWhereItIsDeliveredTo. An entry stored while
// LAWANG_INSECURE_SINKS was true is refused by a worker started without it, so turning the switch
// off is enough to stop records going out in clear text.
func TestAPlainHTTPEndpointNeedsTheSwitchWhereItIsDeliveredTo(t *testing.T) {
	t.Parallel()
	v := localVault(t)
	configure(t, v, tenantA, "http://stub-sink:8080/records?key="+marker, "tok")

	_, err := newSinks(t, v, false).Sink(context.Background(), tenantA)
	if !errors.Is(err, tenantsink.ErrInvalid) || !strings.Contains(err.Error(), "LAWANG_INSECURE_SINKS") {
		t.Errorf("a worker without the switch: err = %v, want ErrInvalid naming the variable", err)
	}
	if err != nil && strings.Contains(err.Error(), marker) {
		t.Errorf("the refusal repeats the endpoint: %v", err)
	}
	if _, err := newSinks(t, v, true).Sink(context.Background(), tenantA); err != nil {
		t.Errorf("a worker with the switch: %v", err)
	}
}

// unavailable is a vault whose backend is down.
type unavailable struct{ vault.Vault }

func (unavailable) Fetch(context.Context, tenancy.ID, string) (vault.Credential, error) {
	return vault.Credential{}, vault.ErrUnavailable
}

// TestAVaultThatDoesNotAnswerIsNotANoSink. Both halt the row, but an operator acts on one and
// waits out the other, so the vault's own error is what comes back.
func TestAVaultThatDoesNotAnswerIsNotANoSink(t *testing.T) {
	t.Parallel()
	_, err := newSinks(t, unavailable{}, false).Sink(context.Background(), tenantA)
	if !errors.Is(err, vault.ErrUnavailable) || errors.Is(err, tenantsink.ErrNotConfigured) {
		t.Errorf("err = %v, want vault.ErrUnavailable and not ErrNotConfigured", err)
	}
}

// TestAnEntryWithoutBothFieldsIsRefused. Something stored under the sink's key that is not a
// sink's configuration is refused by name, never delivered to with a default.
func TestAnEntryWithoutBothFieldsIsRefused(t *testing.T) {
	t.Parallel()
	v := localVault(t)
	for _, fields := range []map[string]string{
		{"token": "tok"},
		{"endpoint": "https://receiver.example.test"},
	} {
		c, err := vault.NewCredential(fields)
		if err != nil {
			t.Fatal(err)
		}
		if err := v.Store(context.Background(), tenantA, provider.SinkKey, c); err != nil {
			t.Fatal(err)
		}
		if _, err := newSinks(t, v, false).Sink(context.Background(), tenantA); !errors.Is(err, tenantsink.ErrInvalid) {
			t.Errorf("an entry with only %v: err = %v, want ErrInvalid", c.Names(), err)
		}
	}
}

// The compile-time proof that the worker can take it.
var _ worker.Sinks = (*tenantsink.Sinks)(nil)
