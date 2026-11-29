package slack_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/testdb"
)

// The workspaces and the secrets of these tests. None of them is real, and no file under testdata
// carries any of them.
const (
	team1 = "T0PLACEHOLD"
	team2 = "T0PLACEOTHR"
)

var (
	tenantA = tenancy.ID("tenant_a")
	tenantB = tenancy.ID("tenant_b")
	secretA = []byte("signing-secret-of-tenant-a-app")
	secretB = []byte("signing-secret-of-tenant-b-app")
)

type regEnv struct {
	t    *testing.T
	ctx  context.Context
	tdb  testdb.Database
	subs *hub.Subscriptions
	h    *hub.Hub
	e    provider.Entry
}

func setupRegistration(t *testing.T) *regEnv {
	t.Helper()
	return setupRegistrationLogging(t, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// setupRegistrationLogging is setupRegistration with the hub logging to log, for the tests that
// read what the hub said.
func setupRegistrationLogging(t *testing.T, log *slog.Logger) *regEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	tdb := testdb.New(t)
	db, err := store.Open(ctx, tdb.URL)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(db.Close)
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := db.Migrate(ctx, discard); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	reg, err := provider.NewRegistry(newProvider(t))
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	h, err := hub.New(db, reg, hub.Options{Logger: log})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	entry, ok := reg.Lookup(slack.Key)
	if !ok {
		t.Fatal("the registry does not hold the slack provider")
	}
	return &regEnv{t: t, ctx: ctx, tdb: tdb, subs: hub.NewSubscriptions(db), h: h, e: entry}
}

func (r *regEnv) register(t tenancy.ID, teamID string, secret []byte) provider.Subscription {
	r.t.Helper()
	sub, err := slack.SubscriptionFor(t, teamID, secret)
	if err != nil {
		r.t.Fatalf("SubscriptionFor: %v", err)
	}
	stored, err := r.subs.Register(r.ctx, sub)
	if err != nil {
		r.t.Fatalf("Register: %v", err)
	}
	return stored
}

// deliver runs one message of teamID through the hub, signed with secret at signedAt and received
// at receivedAt, and returns what Slack would be told.
func (r *regEnv) deliver(teamID string, secret []byte, receivedAt time.Time) ingress.Verdict {
	r.t.Helper()
	body := []byte(`{"type":"event_callback","team_id":"` + teamID + `","api_app_id":"A0PLACEHOLD","event":` +
		`{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200","channel_type":"channel"}}`)
	return r.deliverBody(body, secret, receivedAt)
}

// deliverBody runs body through the hub, signed with secret at signedAt and received at
// receivedAt.
func (r *regEnv) deliverBody(body, secret []byte, receivedAt time.Time) ingress.Verdict {
	r.t.Helper()
	stamp := stampOf(signedAt)
	h := http.Header{}
	h.Set(slack.TimestampHeader, stamp)
	h.Set(slack.SignatureHeader, sign(secret, stamp, body))
	verdict, err := r.h.Accept(r.ctx, r.e, provider.Request{
		Method: http.MethodPost, Header: provider.NewHeader(h), Body: body, ReceivedAt: receivedAt,
	})
	if err != nil {
		r.t.Fatalf("Accept: %v", err)
	}
	return verdict
}

func (r *regEnv) rows() []struct{ Tenant, Resource, Workspace, External string } {
	r.t.Helper()
	conn, err := pgx.Connect(r.ctx, r.tdb.AdminURL)
	if err != nil {
		r.t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(r.ctx) }()
	q, err := conn.Query(r.ctx,
		`SELECT tenant_id, resource, workspace_id, external_id FROM lawang.subscriptions ORDER BY tenant_id, resource`)
	if err != nil {
		r.t.Fatalf("read the subscriptions: %v", err)
	}
	got, err := pgx.CollectRows(q, func(row pgx.CollectableRow) (struct{ Tenant, Resource, Workspace, External string }, error) {
		var s struct{ Tenant, Resource, Workspace, External string }
		err := row.Scan(&s.Tenant, &s.Resource, &s.Workspace, &s.External)
		return s, err
	})
	if err != nil {
		r.t.Fatalf("read the subscriptions: %v", err)
	}
	return got
}

// A signed Slack delivery reaches its owner through the real hub and the real table: the row
// SubscriptionFor builds is found by the workspace the delivery names, the signing secret on it
// verifies, and the delivery is stored. Re-sending it is the no-op the outbox promises.
func TestASignedDeliveryReachesItsOwner(t *testing.T) {
	t.Parallel()
	e := setupRegistration(t)
	e.register(tenantA, team1, secretA)

	if got := e.deliver(team1, secretA, signedAt); got != ingress.Stored {
		t.Fatalf("verdict = %s, want stored", got)
	}
	if got := e.deliver(team1, secretA, signedAt); got != ingress.Duplicate {
		t.Fatalf("the re-send: verdict = %s, want duplicate", got)
	}
	rows := e.rows()
	if len(rows) != 1 || rows[0].Resource != team1 || rows[0].Workspace != team1 || rows[0].External != "" {
		t.Fatalf("the table holds %+v, want one row keyed by the workspace and no registration id", rows)
	}
}

// The replay window, end to end: a delivery received more than five minutes after it was signed
// is a 401 and stores nothing, while the same bytes inside the window are stored. This is the
// stale-timestamp line of B15's Done when, through the hub rather than beside it.
func TestAStaleDeliveryIsRefusedByTheHub(t *testing.T) {
	t.Parallel()
	e := setupRegistration(t)
	e.register(tenantA, team1, secretA)

	if got := e.deliver(team1, secretA, signedAt.Add(slack.ReplayWindow+time.Second)); got != ingress.Unverified {
		t.Fatalf("a stale delivery: verdict = %s, want unverified (401)", got)
	}
	if got := e.deliver(team1, secretA, time.Time{}); got != ingress.Unverified {
		t.Fatalf("a delivery with no receive time: verdict = %s, want unverified (401)", got)
	}
	// Stored now, and not a duplicate: the refusals above stored nothing.
	if got := e.deliver(team1, secretA, signedAt.Add(slack.ReplayWindow)); got != ingress.Stored {
		t.Fatalf("the same delivery inside the window: verdict = %s, want stored", got)
	}
}

// One tenant may connect two workspaces through one app, which is one signing secret and one app
// id: the rows carry no registration id, so the table's one-registration-per-tenant rule does not
// refuse the second, and each workspace's deliveries resolve on their own. Two tenants on two
// workspaces resolve to themselves, and the other tenant's secret is a 401.
func TestWorkspacesAndTenantsResolveToThemselves(t *testing.T) {
	t.Parallel()
	e := setupRegistration(t)
	e.register(tenantA, team1, secretA)
	e.register(tenantA, team2, secretA)
	if got := e.deliver(team1, secretA, signedAt); got != ingress.Stored {
		t.Errorf("tenant A's first workspace: %s, want stored", got)
	}
	if got := e.deliver(team2, secretA, signedAt); got != ingress.Stored {
		t.Errorf("tenant A's second workspace: %s, want stored", got)
	}

	e2 := setupRegistration(t)
	e2.register(tenantA, team1, secretA)
	e2.register(tenantB, team2, secretB)
	if got := e2.deliver(team2, secretB, signedAt); got != ingress.Stored {
		t.Errorf("tenant B's delivery: %s, want stored", got)
	}
	if got := e2.deliver(team1, secretB, signedAt); got != ingress.Unverified {
		t.Errorf("tenant A's workspace signed with tenant B's secret: %s, want unverified (401)", got)
	}
}

// One Slack app per deployment (ADR 19, decision 2, the maintainer's of 2026-11-29) means one
// signing secret, so two tenants who connect one workspace would both verify every delivery from
// it. Since B19 the table refuses the second tenant (TestASecondTenantCannotTakeAWorkspaceAnotherHolds),
// so this state is built here by taking that index away first. The hub's answer to it is kept
// anyway, because it is the hub's guarantee and not the table's: parked as ambiguous rather than
// chosen (ADR 11), and stored under neither tenant.
func TestTwoTenantsOnOneWorkspaceThroughTheOneAppAreParked(t *testing.T) {
	t.Parallel()
	e := setupRegistration(t)
	e.allowTwoTenantsOnOneWorkspace()
	e.register(tenantA, team1, secretA)
	e.register(tenantB, team1, secretA)
	if got := e.deliver(team1, secretA, signedAt); got != ingress.Parked {
		t.Fatalf("verdict = %s, want parked", got)
	}
	for _, row := range e.outbox() {
		if row.Tenant != "_parked" {
			t.Fatalf("an ambiguous delivery was stored under tenant %s", row.Tenant)
		}
	}
}

// allowTwoTenantsOnOneWorkspace drops, as the superuser, the index that holds a Slack workspace to
// one tenant (migration 00009), so that a test can build the state it refuses.
func (r *regEnv) allowTwoTenantsOnOneWorkspace() {
	r.t.Helper()
	conn, err := pgx.Connect(r.ctx, r.tdb.AdminURL)
	if err != nil {
		r.t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(r.ctx) }()
	if _, err := conn.Exec(r.ctx, `DROP INDEX lawang.subscriptions_one_tenant_per_slack_workspace`); err != nil {
		r.t.Fatalf("drop the index: %v", err)
	}
}

// outboxRow is one row of the outbox, whoever owns it, parked rows included.
type outboxRow struct {
	Tenant string
	Body   []byte
}

func (r *regEnv) outbox() []outboxRow {
	r.t.Helper()
	conn, err := pgx.Connect(r.ctx, r.tdb.AdminURL)
	if err != nil {
		r.t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(r.ctx) }()
	q, err := conn.Query(r.ctx, `SELECT tenant_id, raw_body FROM lawang.outbox ORDER BY seq`)
	if err != nil {
		r.t.Fatalf("read the outbox: %v", err)
	}
	got, err := pgx.CollectRows(q, func(row pgx.CollectableRow) (outboxRow, error) {
		var o outboxRow
		err := row.Scan(&o.Tenant, &o.Body)
		return o, err
	})
	if err != nil {
		r.t.Fatalf("read the outbox: %v", err)
	}
	return got
}

// Registering a workspace again updates its row rather than adding one, which is what lets an
// operator rotate the signing secret (ADR 11).
func TestOneWorkspaceIsOneSubscriptionRow(t *testing.T) {
	t.Parallel()
	e := setupRegistration(t)
	first := e.register(tenantA, team1, secretA)
	rotated := []byte("signing-secret-after-rotation")
	second := e.register(tenantA, team1, rotated)
	if first.ID != second.ID {
		t.Errorf("re-registering the workspace made a new row (%s then %s)", first.ID, second.ID)
	}
	if n := len(e.rows()); n != 1 {
		t.Fatalf("the table holds %d rows for one workspace, want 1", n)
	}
	if got := e.deliver(team1, secretA, signedAt); got != ingress.Unverified {
		t.Errorf("the old secret after rotation: %s, want unverified", got)
	}
	if got := e.deliver(team1, rotated, signedAt); got != ingress.Stored {
		t.Errorf("the new secret: %s, want stored", got)
	}
}

func TestSubscriptionForRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		tenant tenancy.ID
		team   string
		secret []byte
	}{
		{"no tenant", "", team1, secretA},
		{"no team", tenantA, "", secretA},
		{"a team that is not an identifier", tenantA, "T0/../1", secretA},
		{"no secret", tenantA, team1, nil},
		{"an empty secret", tenantA, team1, []byte{}},
	} {
		_, err := slack.SubscriptionFor(tc.tenant, tc.team, tc.secret)
		if !errors.Is(err, slack.ErrBadRegistration) {
			t.Errorf("%s: err = %v, want ErrBadRegistration", tc.name, err)
		}
	}
}
