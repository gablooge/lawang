package hub_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/hub/hubdb"
	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/fake"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/testdb"
)

var renewalNow = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

func renewing(resource string, renewAt, expires time.Time) provider.Subscription {
	return provider.Subscription{
		Tenant: tenantA, Provider: fake.DefaultKey, Resource: resource, Workspace: "W-" + resource,
		External: "S-" + resource, Secret: secretA, RenewAt: renewAt, Expires: expires,
	}
}

// A registration that lapses must be renewed, and before it lapses; one that does not lapse may
// have a recheck or nothing. Both the hub and the table refuse the first two, by name.
func TestARegistrationThatLapsesMustBeRenewedFirst(t *testing.T) {
	t.Parallel()
	e := setup(t)
	exp := renewalNow.Add(time.Hour)
	for name, sub := range map[string]provider.Subscription{
		"an expiry and no renewal":        renewing("R1", time.Time{}, exp),
		"a renewal at the expiry":         renewing("R2", exp, exp),
		"a renewal after the expiry":      renewing("R3", exp.Add(time.Second), exp),
		"a renewal long after the expiry": renewing("R4", exp.Add(24*time.Hour), exp),
	} {
		_, err := e.sub.Register(e.ctx, sub)
		if !errors.Is(err, hub.ErrInvalidSubscription) {
			t.Errorf("%s: Register = %v, want ErrInvalidSubscription", name, err)
		}
	}
	for name, sub := range map[string]provider.Subscription{
		"a renewal before the expiry": renewing("R5", exp.Add(-time.Minute), exp),
		"a recheck and no expiry":     renewing("R6", exp, time.Time{}),
		"neither":                     renewing("R7", time.Time{}, time.Time{}),
	} {
		got, err := e.sub.Register(e.ctx, sub)
		if err != nil {
			t.Errorf("%s: Register = %v", name, err)
			continue
		}
		if !got.RenewAt.Equal(sub.RenewAt) || !got.Expires.Equal(sub.Expires) {
			t.Errorf("%s: Register returned renew %v and expiry %v, want what it was given", name, got.RenewAt, got.Expires)
		}
	}
	admin, err := pgx.Connect(e.ctx, e.tdb.AdminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(e.ctx) }()
	_, err = admin.Exec(e.ctx, `INSERT INTO lawang.subscriptions
		(id, tenant_id, provider, resource, workspace_id, external_id, secret, expires_at)
		VALUES ('x1', 'tenant_a', 'fake', 'R9', 'W9', '', 'x', now())`)
	if err == nil || !strings.Contains(err.Error(), "subscriptions_that_lapse_are_renewed") {
		t.Errorf("the table took a row that lapses with no renewal: %v", err)
	}
}

// Due returns what is due at the caller's clock and nothing else, across tenants, oldest due
// first, at most the limit; it carries the id and the tenant and nothing more.
func TestDueIsWhatHasFallenDueAcrossTenants(t *testing.T) {
	t.Parallel()
	e := setup(t)
	early, late := renewalNow.Add(-2*time.Hour), renewalNow.Add(-time.Hour)
	a := e.mustRegister(renewing("R1", late, time.Time{}))
	bSub := renewing("R2", early, time.Time{})
	bSub.Tenant = tenantB
	b := e.mustRegister(bSub)
	e.mustRegister(renewing("R3", renewalNow.Add(time.Second), time.Time{}))
	e.mustRegister(renewing("R4", time.Time{}, time.Time{}))
	exact := e.mustRegister(renewing("R5", renewalNow, renewalNow.Add(time.Hour)))

	got, err := e.sub.Due(e.ctx, renewalNow, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []hub.Due{{ID: b.ID, Tenant: tenantB, Provider: fake.DefaultKey}, {ID: a.ID, Tenant: tenantA, Provider: fake.DefaultKey},
		{ID: exact.ID, Tenant: tenantA, Provider: fake.DefaultKey}}
	if len(got) != len(want) {
		t.Fatalf("Due = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Due = %+v, want %+v, oldest due first", got, want)
		}
	}
	if got, err := e.sub.Due(e.ctx, renewalNow, 1); err != nil || len(got) != 1 || got[0].ID != b.ID {
		t.Errorf("Due with a limit of 1 = %+v, %v, want the oldest", got, err)
	}
	for _, limit := range []int{0, -1, hub.MaxListed + 1} {
		if _, err := e.sub.Due(e.ctx, renewalNow, limit); err == nil {
			t.Errorf("Due accepted a limit of %d", limit)
		}
	}
}

// The renewal sweep's cross-tenant read uses the partial index, under the generic plan pgx ends up
// running it with, on a table where almost nothing is due.
func TestTheDueQueryUsesItsIndex(t *testing.T) {
	t.Parallel()
	e := setup(t)
	testdb.Exec(t, e.tdb.AdminURL, `
		ALTER TABLE lawang.subscriptions SET (autovacuum_enabled = false);
		INSERT INTO lawang.subscriptions (id, tenant_id, provider, resource, workspace_id, external_id, secret, renew_at)
		SELECT 'sub' || i, 'tenant_' || (i % 500), 'fake', 'r' || i, 'W' || i, 'S' || i, 'x',
		       CASE WHEN i % 10 = 0 THEN NULL ELSE '2026-12-01'::timestamptz + i * interval '1 minute' END
		  FROM generate_series(1, 50000) AS i;
		UPDATE lawang.subscriptions SET renew_at = '2026-11-01' WHERE id IN ('sub1', 'sub2', 'sub3');`)
	e.analyze("lawang.subscriptions")
	plan := e.explainAsSentAs(store.RoleWorker, "DueSubscriptions", "'2026-11-29T00:00:00Z', 100", func(q *hubdb.Queries) error {
		_, err := q.DueSubscriptions(e.ctx, hubdb.DueSubscriptionsParams{Now: renewalNow, MaxRows: 100})
		return err
	})
	if !strings.Contains(plan, "subscriptions_renew_due") || strings.Contains(plan, "Seq Scan") {
		t.Errorf("the due query does not use subscriptions_renew_due:\n%s", plan)
	}
	if got := actualRows(plan); got != 3 {
		t.Errorf("the due query returned %d rows, want the 3 that are due:\n%s", got, plan)
	}
	if buffers := readBuffers(plan); buffers < 1 || buffers > 20 {
		t.Errorf("the due query read %d buffers for 3 rows:\n%s", buffers, plan)
	}
}

// ForRenewal reads a row under its own tenant: another tenant's row is not there.
func TestForRenewalReadsOnlyTheTenantsOwnRow(t *testing.T) {
	t.Parallel()
	e := setup(t)
	exp := renewalNow.Add(time.Hour)
	a := e.mustRegister(renewing("R1", renewalNow, exp))
	got, err := e.sub.ForRenewal(e.ctx, tenantA, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != a.ID || got.Tenant != tenantA || got.External != a.External || got.Workspace != a.Workspace ||
		!got.Expires.Equal(exp) || !got.RenewAt.Equal(renewalNow) || got.Failures != 0 || len(got.Secret) != 0 {
		t.Errorf("ForRenewal = %+v, want the row as stored, without its secret", got)
	}
	if _, err := e.sub.ForRenewal(e.ctx, tenantB, a.ID); !errors.Is(err, hub.ErrNoSuchSubscription) {
		t.Errorf("tenant B reading tenant A's row: err = %v, want ErrNoSuchSubscription", err)
	}
	if _, err := e.sub.ForRenewal(e.ctx, "", a.ID); !errors.Is(err, hub.ErrInvalidSubscription) {
		t.Errorf("no tenant: err = %v, want ErrInvalidSubscription", err)
	}
}

// Renewed writes a renewal over the row it renewed, only while the row still records the
// registration renewed, and keeps the secret when the renewal brings none.
func TestRenewedWritesOnlyOverTheRegistrationItRenewed(t *testing.T) {
	t.Parallel()
	e := setup(t)
	a := e.mustRegister(renewing("R1", renewalNow, renewalNow.Add(time.Hour)))
	was, err := e.sub.ForRenewal(e.ctx, tenantA, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.sub.RenewalFailed(e.ctx, was.Subscription, renewalNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	extended := was.Subscription
	extended.Expires, extended.RenewAt = renewalNow.Add(2*time.Hour), renewalNow.Add(90*time.Minute)
	if err := e.sub.Renewed(e.ctx, was.Subscription, extended); err != nil {
		t.Fatalf("Renewed: %v", err)
	}
	now, err := e.sub.ForRenewal(e.ctx, tenantA, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !now.Expires.Equal(extended.Expires) || !now.RenewAt.Equal(extended.RenewAt) || now.Failures != 0 {
		t.Errorf("after the renewal the row is %+v, want the new times and no failures", now)
	}
	h, entry := e.hub(fake.New(fake.DefaultKey), hub.Options{})
	if got := e.accept(h, entry, signed(delivery(a.Workspace, a.External, "1"), secretA)); got != ingress.Stored {
		t.Errorf("a renewal that brought no secret changed it: verdict = %s", got)
	}

	// A registration made again has a new id and a new secret, and both are written.
	again := now.Subscription
	again.External, again.Secret = "S-new", secretB
	if err := e.sub.Renewed(e.ctx, now.Subscription, again); err != nil {
		t.Fatalf("Renewed with a new registration: %v", err)
	}
	if got := e.accept(h, entry, signed(delivery(a.Workspace, "S-new", "2"), secretB)); got != ingress.Stored {
		t.Errorf("the new registration's delivery: verdict = %s, want stored", got)
	}

	// The row no longer records what was renewed: neither a renewal nor a failure is written.
	if err := e.sub.Renewed(e.ctx, now.Subscription, extended); !errors.Is(err, hub.ErrNoSuchSubscription) {
		t.Errorf("a renewal of a registration the row no longer records: err = %v, want ErrNoSuchSubscription", err)
	}
	if err := e.sub.RenewalFailed(e.ctx, now.Subscription, renewalNow); !errors.Is(err, hub.ErrNoSuchSubscription) {
		t.Errorf("a failure of a registration the row no longer records: err = %v, want ErrNoSuchSubscription", err)
	}
	otherTenant := now.Subscription
	otherTenant.Tenant = tenantB
	if err := e.sub.Renewed(e.ctx, otherTenant, otherTenant); !errors.Is(err, hub.ErrNoSuchSubscription) {
		t.Errorf("tenant B renewing tenant A's row: err = %v, want ErrNoSuchSubscription", err)
	}

	cur, err := e.sub.ForRenewal(e.ctx, tenantA, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	for name, damage := range map[string]func(*provider.Subscription){
		"another tenant":                  func(s *provider.Subscription) { s.Tenant = tenantB },
		"another provider":                func(s *provider.Subscription) { s.Provider = "other" },
		"another resource":                func(s *provider.Subscription) { s.Resource = "R2" },
		"an expiry and no renewal":        func(s *provider.Subscription) { s.RenewAt = time.Time{} },
		"a renewal after the expiry":      func(s *provider.Subscription) { s.RenewAt = s.Expires.Add(time.Second) },
		"an external id over the bound":   func(s *provider.Subscription) { s.External = strings.Repeat("s", 257) },
		"no delivery key left on the row": func(s *provider.Subscription) { s.External = ""; s.Workspace = "" },
	} {
		bad := cur.Subscription
		bad.Expires, bad.RenewAt = renewalNow.Add(time.Hour), renewalNow.Add(time.Minute)
		damage(&bad)
		if name == "no delivery key left on the row" {
			// The row keeps its workspace, which a renewal never changes, so this one is allowed:
			// the control for the rule that Renewed checks the row as it will be.
			if err := e.sub.Renewed(e.ctx, cur.Subscription, bad); err != nil {
				t.Errorf("%s: Renewed = %v, want it written, the workspace stays", name, err)
			}
			continue
		}
		if err := e.sub.Renewed(e.ctx, cur.Subscription, bad); !errors.Is(err, hub.ErrInvalidSubscription) {
			t.Errorf("%s: Renewed = %v, want ErrInvalidSubscription", name, err)
		}
	}
}

func (e *env) mustRegister(sub provider.Subscription) provider.Subscription {
	e.t.Helper()
	stored, err := e.sub.Register(e.ctx, sub)
	if err != nil {
		e.t.Fatalf("Register: %v", err)
	}
	return stored
}
