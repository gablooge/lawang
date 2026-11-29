package hub_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/provider/fake"
	"github.com/gablooge/lawang/internal/testdb"
)

// TestListReturnsTheTenantsRowsWithoutTheirSecrets. List is what the operator API hands a
// registrar and what it shows an operator, so it is one tenant's rows at one provider, ordered,
// and never a secret: the two candidate queries stay the only readers of that column.
func TestListReturnsTheTenantsRowsWithoutTheirSecrets(t *testing.T) {
	t.Parallel()
	e := setup(t)
	b := e.register(tenantA, "W2", "W2", "S2", secretA)
	a := e.register(tenantA, "W1", "W1", "S1", secretA)
	e.register(tenantB, "W1", "W1", "S1", secretB)

	got, err := e.sub.List(e.ctx, tenantA, fake.DefaultKey)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 || got[0].ID != a.ID || got[1].ID != b.ID {
		t.Fatalf("List = %v, want tenant A's two rows ordered by resource", got)
	}
	for _, s := range got {
		if len(s.Secret) != 0 || s.Tenant != tenantA || s.Provider != fake.DefaultKey || s.External == "" {
			t.Errorf("listed %v, want tenant A's row with every key and no secret", s)
		}
	}
	if other, err := e.sub.List(e.ctx, tenantA, "other"); err != nil || len(other) != 0 {
		t.Errorf("List for another provider = %v, %v, want nothing", other, err)
	}
	if _, err := e.sub.List(e.ctx, "", fake.DefaultKey); !errors.Is(err, hub.ErrInvalidSubscription) {
		t.Errorf("List with no tenant: err = %v, want ErrInvalidSubscription", err)
	}
	if _, err := e.sub.List(e.ctx, tenantA, "Not-A-Key"); !errors.Is(err, hub.ErrInvalidSubscription) {
		t.Errorf("List with a provider that is not a key: err = %v, want ErrInvalidSubscription", err)
	}
}

// TestListRefusesRatherThanTruncates. A cut-short list handed to a deletion would leave webhooks
// registered that nothing deregisters, so a tenant over the bound is a refusal.
func TestListRefusesRatherThanTruncates(t *testing.T) {
	t.Parallel()
	e := setup(t)
	// One over the bound, written in one statement as the superuser; the rows need nothing but
	// their keys for List to count them.
	testdb.Exec(t, e.tdb.AdminURL, fmt.Sprintf(`INSERT INTO lawang.subscriptions (id, tenant_id, provider, resource, workspace_id, external_id, secret)
		SELECT 'id' || g, '%s', '%s', 'r' || g, 'w', '', '\x01' FROM generate_series(1, %d) g`,
		tenantA, fake.DefaultKey, hub.MaxListed+1))
	if _, err := e.sub.List(e.ctx, tenantA, fake.DefaultKey); !errors.Is(err, hub.ErrTooManySubscriptions) {
		t.Errorf("List over the bound: err = %v, want ErrTooManySubscriptions", err)
	}
	testdb.Exec(t, e.tdb.AdminURL, `DELETE FROM lawang.subscriptions WHERE id = 'id1'`)
	if got, err := e.sub.List(e.ctx, tenantA, fake.DefaultKey); err != nil || len(got) != hub.MaxListed {
		t.Errorf("List at the bound = %d rows, %v, want all %d", len(got), err, hub.MaxListed)
	}
}

// TestDeleteRemovesOneRowOfTheBoundTenantOnly. A row deleted is a delivery that no longer
// resolves, so the operator API calls it only after the webhook is gone; and another tenant's row
// is invisible to it, which is the same answer as a row that is not there.
func TestDeleteRemovesOneRowOfTheBoundTenantOnly(t *testing.T) {
	t.Parallel()
	e := setup(t)
	a := e.register(tenantA, "W1", "W1", "S1", secretA)
	b := e.register(tenantB, "W1", "W1", "S1", secretB)

	if err := e.sub.Delete(e.ctx, tenantA, b.ID); !errors.Is(err, hub.ErrNoSuchSubscription) {
		t.Errorf("tenant A deleting tenant B's row: err = %v, want ErrNoSuchSubscription", err)
	}
	if err := e.sub.Delete(e.ctx, tenantA, a.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := e.sub.Delete(e.ctx, tenantA, a.ID); !errors.Is(err, hub.ErrNoSuchSubscription) {
		t.Errorf("deleting twice: err = %v, want ErrNoSuchSubscription", err)
	}
	if err := e.sub.Delete(e.ctx, "", a.ID); !errors.Is(err, hub.ErrInvalidSubscription) {
		t.Errorf("Delete with no tenant: err = %v, want ErrInvalidSubscription", err)
	}
	// Tenant B's row still resolves its deliveries; tenant A's no longer does.
	h, entry := e.hub(fake.New(fake.DefaultKey), hub.Options{})
	if got := e.accept(h, entry, signed(delivery("W1", "S1", "1"), secretB)); got != ingress.Stored {
		t.Errorf("tenant B's delivery: verdict = %s, want stored", got)
	}
	if got := e.accept(h, entry, signed(delivery("W1", "S1", "2"), secretA)); got != ingress.Unverified {
		t.Errorf("a delivery for tenant A's deleted row: verdict = %s, want unverified", got)
	}
}
