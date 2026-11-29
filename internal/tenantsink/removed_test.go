package tenantsink_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/record"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/tenantsink"
	"github.com/gablooge/lawang/internal/vault"
)

// flaky is a vault whose backend can be taken down and brought back.
type flaky struct {
	vault.Vault
	mu   sync.Mutex
	down bool
}

func (f *flaky) Fetch(ctx context.Context, t tenancy.ID, p string) (vault.Credential, error) {
	f.mu.Lock()
	down := f.down
	f.mu.Unlock()
	if down {
		return vault.Credential{}, vault.ErrUnavailable
	}
	return f.Vault.Fetch(ctx, t, p)
}

func (f *flaky) set(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// TestARemovedSinkIsDroppedWithItsConnections. DELETE /v1/sink, or an entry that is no longer a
// sink's, halts the tenant's rows (ADR 18 decision 3), and nothing of the removed receiver may
// stay behind in the worker: not the sink, not its token, not its open connections. A vault that
// is only down for a moment is not a removal, and keeps the sink.
func TestARemovedSinkIsDroppedWithItsConnections(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		remove func(t *testing.T, v vault.Vault)
		want   error
	}{
		{"deleted", func(t *testing.T, v vault.Vault) {
			t.Helper()
			if err := v.Revoke(ctx, tenantA, provider.SinkKey); err != nil {
				t.Fatal(err)
			}
		}, tenantsink.ErrNotConfigured},
		{"no longer a sink's", func(t *testing.T, v vault.Vault) {
			t.Helper()
			c, err := vault.NewCredential(map[string]string{"token": "tok"})
			if err != nil {
				t.Fatal(err)
			}
			if err := v.Store(ctx, tenantA, provider.SinkKey, c); err != nil {
				t.Fatal(err)
			}
		}, tenantsink.ErrInvalid},
	} {
		v := &flaky{Vault: localVault(t)}
		recv := newReceiver(t)
		configure(t, v, tenantA, recv.srv.URL, "token-of-a")
		s := newSinks(t, v, true)
		first, err := s.Sink(ctx, tenantA)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := first.Deliver(ctx, tenantA, []record.Record{rec(t, tenantA)}); err != nil {
			t.Fatal(err)
		}

		// Down for a moment: the vault's error, and the sink stays as it is.
		v.set(true)
		if _, err := s.Sink(ctx, tenantA); !errors.Is(err, vault.ErrUnavailable) {
			t.Errorf("%s: with the vault down, err = %v, want ErrUnavailable", tc.name, err)
		}
		select {
		case <-recv.closed:
			t.Errorf("%s: a vault that did not answer closed the tenant's connections", tc.name)
		case <-time.After(100 * time.Millisecond):
		}
		v.set(false)

		tc.remove(t, v)
		if snk, err := s.Sink(ctx, tenantA); !errors.Is(err, tc.want) || snk != nil {
			t.Fatalf("%s: Sink = %v, %v, want no sink and %v", tc.name, snk, err, tc.want)
		}
		select {
		case <-recv.closed:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the removed sink's idle connection was never closed", tc.name)
		}
		// Configured again with the very same values, it is a sink built anew: the old one was
		// forgotten, not kept aside.
		configure(t, v, tenantA, recv.srv.URL, "token-of-a")
		again, err := s.Sink(ctx, tenantA)
		if err != nil {
			t.Fatal(err)
		}
		if again == first {
			t.Errorf("%s: the sink built before the removal came back", tc.name)
		}
	}
}
