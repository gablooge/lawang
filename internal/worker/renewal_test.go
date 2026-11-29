package worker_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
	"github.com/gablooge/lawang/internal/provider/fake"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/testdb"
	"github.com/gablooge/lawang/internal/vault"
	"github.com/gablooge/lawang/internal/worker"
)

// clock is the fake clock every renewal test moves by hand. The sweep and the registrars read the
// same one, as they read the same wall clock in a deployment.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// leasing is a registrar whose registrations lapse, the way a Microsoft Graph subscription does:
// each lasts an hour (ttl) from when it was made or last renewed, and is due for renewal lead
// before that. It is as strict as the system it stands for. A registration renewed after it lapsed is gone,
// and Renew then makes a new one with a new id, the recovery a 404 leads to; and a registration
// is renewed only for the tenant that owns it.
type leasing struct {
	*fake.Provider
	clock     *clock
	ttl, lead time.Duration

	mu        sync.Mutex
	next      int
	live      map[string]leased           // external id to the registration
	renewals  []string                    // "tenant/external" per Renew, in order
	lapsed    int                         // renewals of a registration that had already lapsed
	fail      error                       // when set, every Renew answers it
	gone      bool                        // when set, every renewal finds the registration deleted
	block     chan struct{}               // when set, every Renew waits on it
	onRenew   func(provider.Subscription) // when set, called at the start of every Renew
	removed   []string                    // "tenant/external" per Deregister
	inRenew   atomic.Int32
	mostAtOne atomic.Int32
}

type leased struct {
	tenant  tenancy.ID
	expires time.Time
}

func newLeasing(c *clock, lead time.Duration) *leasing {
	return &leasing{Provider: fake.New(fake.DefaultKey), clock: c, ttl: time.Hour, lead: lead, live: map[string]leased{}}
}

var _ provider.Registrar = (*leasing)(nil)

func (l *leasing) issue(t tenancy.ID, resource string) provider.Subscription {
	l.next++
	ext := fmt.Sprintf("sub-%04d", l.next)
	exp := l.clock.Now().Add(l.ttl)
	l.live[ext] = leased{tenant: t, expires: exp}
	return provider.Subscription{
		Tenant: t, Provider: fake.DefaultKey, Resource: resource, Workspace: "W-" + resource, External: ext,
		Secret: []byte("secret-of-" + ext), Expires: exp, RenewAt: exp.Add(-l.lead),
	}
}

func (l *leasing) Register(_ context.Context, t tenancy.ID, _ provider.Credential, _ []provider.Subscription) ([]provider.Subscription, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// One resource per call, so that every connection a test makes is a row of its own.
	return []provider.Subscription{l.issue(t, fmt.Sprintf("R%d", l.next+1))}, nil
}

func (l *leasing) Renew(ctx context.Context, s provider.Subscription) (provider.Subscription, error) {
	n := l.inRenew.Add(1)
	defer l.inRenew.Add(-1)
	for {
		m := l.mostAtOne.Load()
		if n <= m || l.mostAtOne.CompareAndSwap(m, n) {
			break
		}
	}
	l.mu.Lock()
	block, hook := l.block, l.onRenew
	l.mu.Unlock()
	if hook != nil {
		hook(s)
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return provider.Subscription{}, ctx.Err()
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.renewals = append(l.renewals, string(s.Tenant)+"/"+s.External)
	if l.fail != nil {
		return provider.Subscription{}, l.fail
	}
	cur, ok := l.live[s.External]
	if ok && cur.tenant != s.Tenant {
		return provider.Subscription{}, errors.New("leasing: another tenant's registration")
	}
	if l.gone || !ok || !l.clock.Now().Before(cur.expires) {
		// Lapsed or deleted: the provider no longer has it, so it is made again.
		if ok && !l.gone {
			l.lapsed++
		}
		delete(l.live, s.External)
		fresh := l.issue(s.Tenant, s.Resource)
		fresh.ID, fresh.Workspace = s.ID, s.Workspace
		return fresh, nil
	}
	exp := l.clock.Now().Add(l.ttl)
	l.live[s.External] = leased{tenant: s.Tenant, expires: exp}
	s.Expires, s.RenewAt = exp, exp.Add(-l.lead)
	return s, nil
}

func (l *leasing) Deregister(_ context.Context, s provider.Subscription) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.removed = append(l.removed, string(s.Tenant)+"/"+s.External)
	delete(l.live, s.External)
	return nil
}

func (l *leasing) snapshot() (renewals, removed []string, lapsed int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.renewals), slices.Clone(l.removed), l.lapsed
}

// renewEnv is one test's database, a registry over its registrars, and the renewal sweep.
type renewEnv struct {
	t     *testing.T
	ctx   context.Context
	db    *store.DB
	tdb   testdb.Database
	reg   *provider.Registry
	subs  *hub.Subscriptions
	clock *clock
	sweep *worker.Sweeper
	logs  *lockedLog
	admin *pgx.Conn
}

type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func setupRenewal(t *testing.T, c *clock, providers ...provider.Provider) *renewEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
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
	reg, err := provider.NewRegistry(providers...)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	admin, err := pgx.Connect(ctx, tdb.AdminURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	e := &renewEnv{t: t, ctx: ctx, db: db, tdb: tdb, reg: reg, subs: hub.NewSubscriptions(db), clock: c, logs: &lockedLog{}, admin: admin}
	e.sweep = e.newSweeper(db)
	return e
}

// newSweeper is the renewal sweep over db, which may be another pool on the same database: a
// second replica.
func (e *renewEnv) newSweeper(db *store.DB) *worker.Sweeper {
	e.t.Helper()
	log := slog.New(slog.NewTextHandler(e.logs, nil))
	r, err := worker.NewRenewal(db, e.reg, worker.RenewalOptions{Now: e.clock.Now, Logger: log})
	if err != nil {
		e.t.Fatalf("NewRenewal: %v", err)
	}
	s, err := worker.NewSweeper(db, "renewal", store.SweepRenewal, r.Pass, worker.SweepOptions{Logger: log})
	if err != nil {
		e.t.Fatalf("NewSweeper: %v", err)
	}
	return s
}

// connect registers through r and stores what it returned, the way the operator API completes a
// connection.
func (e *renewEnv) connect(r provider.Registrar, t tenancy.ID, cred provider.Credential) []provider.Subscription {
	e.t.Helper()
	got, err := r.Register(e.ctx, t, cred, nil)
	if err != nil {
		e.t.Fatalf("Register: %v", err)
	}
	out := make([]provider.Subscription, 0, len(got))
	for _, s := range got {
		stored, err := e.subs.Register(e.ctx, s)
		if err != nil {
			e.t.Fatalf("store the subscription: %v", err)
		}
		out = append(out, stored)
	}
	return out
}

func (e *renewEnv) once() {
	e.t.Helper()
	ran, err := e.sweep.Once(e.ctx)
	if err != nil || !ran {
		e.t.Fatalf("the sweep: ran %v, %v", ran, err)
	}
}

// subRow is a subscription row as the superuser reads it, so that nothing is hidden.
type subRow struct {
	ID, Tenant, External string
	Secret               []byte
	Expires, RenewAt     *time.Time
	Failures             int
}

func (e *renewEnv) rows() []subRow {
	e.t.Helper()
	q, err := e.admin.Query(e.ctx, `SELECT id, tenant_id, external_id, secret, expires_at, renew_at, renewal_failures
	                               FROM lawang.subscriptions ORDER BY tenant_id, resource`)
	if err != nil {
		e.t.Fatalf("read the subscriptions: %v", err)
	}
	got, err := pgx.CollectRows(q, func(row pgx.CollectableRow) (subRow, error) {
		var r subRow
		err := row.Scan(&r.ID, &r.Tenant, &r.External, &r.Secret, &r.Expires, &r.RenewAt, &r.Failures)
		return r, err
	})
	if err != nil {
		e.t.Fatalf("read the subscriptions: %v", err)
	}
	return got
}

// TestAnExpiringSubscriptionRenewsBeforeItLapses is B19's first "Done when". A registration that
// lasts an hour, due for renewal fifteen minutes before it lapses, is swept every five minutes of a
// fast-forwarded clock for two days: it is renewed every time it falls due, it is never seen
// lapsed, and the registration is the same one at the end (a lapse would have forced a new id).
func TestAnExpiringSubscriptionRenewsBeforeItLapses(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := newLeasing(c, 15*time.Minute)
	e := setupRenewal(t, c, l)
	first := e.connect(l, tenantA, nil)[0]

	for step := 0; step < 2*24*12; step++ {
		c.advance(5 * time.Minute)
		e.once()
		rows := e.rows()
		if len(rows) != 1 {
			t.Fatalf("step %d: %d rows, want 1", step, len(rows))
		}
		r := rows[0]
		if r.Expires == nil || !r.Expires.After(c.Now()) {
			t.Fatalf("step %d: the subscription expires at %v, at or before now (%v): it lapsed", step, r.Expires, c.Now())
		}
		if r.RenewAt == nil || !r.RenewAt.Before(*r.Expires) {
			t.Fatalf("step %d: renew at %v, not before the expiry %v", step, r.RenewAt, r.Expires)
		}
	}
	renewals, _, lapsed := l.snapshot()
	if lapsed != 0 {
		t.Errorf("%d renewals came after the registration had lapsed", lapsed)
	}
	// An hour's registration renewed 15 minutes early lasts 45 minutes a renewal: 64 in 48 hours.
	if n := len(renewals); n != 64 {
		t.Errorf("%d renewals in two days, want 64, one every 45 minutes", n)
	}
	if got := e.rows()[0]; got.External != first.External || got.ID != first.ID || got.Failures != 0 {
		t.Errorf("after two days the row is %+v, want the registration %s it started with", got, first.External)
	}
	for _, r := range renewals {
		if r != string(tenantA)+"/"+first.External {
			t.Fatalf("a renewal of %s, want only tenant A's %s", r, first.External)
		}
	}
}

// Nothing is renewed before it is due, and a registration that does not lapse and has no recheck
// (a Slack workspace's row) is never handed to the sweep at all.
// A row that was renewed, or registered again, after Due found it is not renewed a second time:
// the sweep reads the row again under the connection's lock and leaves one that is no longer due.
// That is the overlap a lost sweep lock allows (store.WithSweepLock), and an operator's
// re-registration allows at any time. Here the first renewal of the pass moves the second row on,
// the way a second sweeper or a completion would.
func TestARowRenewedSinceItWasFoundDueIsNotRenewedAgain(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := newLeasing(c, 15*time.Minute)
	e := setupRenewal(t, c, l)
	first := e.connect(l, tenantA, nil)[0]
	c.advance(time.Minute)
	second := e.connect(l, tenantA, nil)[0]
	var once sync.Once
	l.mu.Lock()
	l.onRenew = func(s provider.Subscription) {
		if s.ID == first.ID {
			once.Do(func() {
				testdb.Exec(t, e.tdb.AdminURL, "UPDATE lawang.subscriptions SET renew_at = renew_at + interval '1 day' WHERE id = '"+second.ID+"'")
			})
		}
	}
	l.mu.Unlock()

	c.advance(46 * time.Minute) // both are due, the first one first
	e.once()
	renewals, _, _ := l.snapshot()
	if len(renewals) != 1 || renewals[0] != string(tenantA)+"/"+first.External {
		t.Errorf("renewed %v, want only the first: the second was moved on after it was found due", renewals)
	}
}

func TestNothingIsRenewedBeforeItIsDue(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := newLeasing(c, 15*time.Minute)
	e := setupRenewal(t, c, l)
	e.connect(l, tenantA, nil)
	never := provider.Subscription{Tenant: tenantB, Provider: fake.DefaultKey, Resource: "R9", Workspace: "W9", Secret: []byte("s")}
	if _, err := e.subs.Register(e.ctx, never); err != nil {
		t.Fatal(err)
	}

	c.advance(44 * time.Minute)
	e.once()
	if renewals, _, _ := l.snapshot(); len(renewals) != 0 {
		t.Fatalf("renewed %v 44 minutes into a registration due at 45", renewals)
	}
	c.advance(time.Minute)
	e.once()
	c.advance(30 * 24 * time.Hour)
	e.once()
	renewals, _, _ := l.snapshot()
	for _, r := range renewals {
		if strings.HasPrefix(r, string(tenantB)+"/") {
			t.Fatalf("the sweep renewed a registration that has nothing to renew: %v", renewals)
		}
	}
	if len(renewals) != 2 {
		t.Errorf("renewals %v, want tenant A's at 45 minutes and once more a month later", renewals)
	}
}

// B19's second "Done when", with the leasing double: a registration the provider no longer has is
// registered again by Renew, and the sweep writes the new one over the row, which keeps its id.
func TestARenewalThatFindsTheRegistrationGoneRegistersItAgain(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := newLeasing(c, 15*time.Minute)
	e := setupRenewal(t, c, l)
	first := e.connect(l, tenantA, nil)[0]
	l.mu.Lock()
	l.gone = true
	l.mu.Unlock()

	c.advance(46 * time.Minute)
	e.once()
	got := e.rows()[0]
	if got.ID != first.ID || got.External == first.External || got.Failures != 0 {
		t.Fatalf("the row is %+v, want the same row recording a new registration", got)
	}
	if string(got.Secret) != "secret-of-"+got.External {
		t.Errorf("the row's secret is not the new registration's")
	}
	if !strings.Contains(e.logs.String(), "registered again") {
		t.Errorf("the recovery was not logged: %s", e.logs.String())
	}
}

// B19's second "Done when", against the strict fake ClickUp: somebody deletes the webhook in
// ClickUp, the renewal's update is answered 404, a new webhook is created for the workspace, the
// row records it, and a delivery ClickUp signs for the new webhook reaches the tenant.
func TestA404OnRenewRegistersTheClickUpWebhookAgain(t *testing.T) {
	t.Parallel()
	c := newClock()
	cu, fakeCU, _ := newClickUp(t, c, map[tenancy.ID]string{tenantA: "pk_a"}, map[string][]string{"pk_a": {"9001"}})
	e := setupRenewal(t, c, cu)
	first := e.connect(cu, tenantA, token(t, "pk_a"))[0]
	fakeCU.Forget(first.External)

	c.advance(clickup.DefaultRecheckEvery + time.Minute)
	e.once()

	hooks := fakeCU.Webhooks()
	if len(hooks) != 1 || hooks[0].ID == first.External || hooks[0].Team != "9001" {
		t.Fatalf("ClickUp holds %v, want one new webhook on the workspace", hooks)
	}
	got := e.rows()[0]
	if got.ID != first.ID || got.External != hooks[0].ID || string(got.Secret) != hooks[0].Secret {
		t.Fatalf("the row is %+v, want the same row recording ClickUp's new webhook and its secret", got)
	}
	if got.RenewAt == nil || !got.RenewAt.After(c.Now()) {
		t.Errorf("the next recheck is %v, want it after now", got.RenewAt)
	}

	h, err := hub.New(e.db, e.reg, hub.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := e.reg.Lookup(clickup.Key)
	body := []byte(`{"event":"taskUpdated","webhook_id":"` + hooks[0].ID + `","task_id":"t1","history_items":[{"id":"h1","date":"1764406800000"}]}`)
	mac := hmac.New(sha256.New, []byte(hooks[0].Secret))
	mac.Write(body)
	hdr := http.Header{}
	hdr.Set("X-Signature", hex.EncodeToString(mac.Sum(nil)))
	verdict, err := h.Accept(e.ctx, entry, provider.Request{Method: http.MethodPost, Header: provider.NewHeader(hdr), Body: body, ReceivedAt: c.Now()})
	if err != nil || verdict != ingress.Stored {
		t.Errorf("a delivery for the new webhook: %s, %v, want stored", verdict, err)
	}
}

// The ClickUp double for these tests: a strict fake ClickUp holding one account per token, a
// provider pointed at it with the test's clock, and the tokens each tenant's vault entry holds.
func newClickUp(t *testing.T, c *clock, tokens map[tenancy.ID]string, accounts map[string][]string) (*clickup.Provider, *clickuptest.Server, *tenantTokens) {
	t.Helper()
	var fakeCU *clickuptest.Server
	for tok, teams := range accounts {
		if fakeCU == nil {
			fakeCU = clickuptest.New(tok, teams...)
		} else {
			fakeCU.AddAccount(tok, teams...)
		}
	}
	srv := httptest.NewServer(fakeCU)
	t.Cleanup(srv.Close)
	tt := &tenantTokens{tokens: tokens}
	cu, err := clickup.New(clickup.Options{
		Tokens: tt, BaseURL: srv.URL, Now: c.Now,
		WebhookEndpoint: "https://lawang.example.test/ingress/clickup",
	})
	if err != nil {
		t.Fatal(err)
	}
	return cu, fakeCU, tt
}

// tenantTokens hands out each tenant's own token, and records whose was asked for: a registrar
// that read another tenant's credential would show here.
type tenantTokens struct {
	mu     sync.Mutex
	tokens map[tenancy.ID]string
	asked  []tenancy.ID
}

func (tt *tenantTokens) Token(_ context.Context, t tenancy.ID) (string, error) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	tt.asked = append(tt.asked, t)
	tok, ok := tt.tokens[t]
	if !ok {
		return "", clickup.ErrNoToken
	}
	return tok, nil
}

func token(t *testing.T, tok string) vault.Credential {
	t.Helper()
	c, err := vault.NewCredential(map[string]string{clickup.TokenField: tok})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Tenant isolation in the sweep: two tenants, each with its own ClickUp token and workspace, are
// renewed in one pass, and each renewal reads its own tenant's token and no other. The fake ClickUp
// updates a webhook only for the token that created it, so a renewal made with the other tenant's
// token would be a 404 there and a second webhook here.
func TestEachSubscriptionIsRenewedWithItsOwnTenantsCredential(t *testing.T) {
	t.Parallel()
	c := newClock()
	tokens := map[tenancy.ID]string{tenantA: "pk_a", tenantB: "pk_b"}
	cu, fakeCU, tt := newClickUp(t, c, tokens, map[string][]string{"pk_a": {"9001"}, "pk_b": {"9002"}})
	e := setupRenewal(t, c, cu)
	a := e.connect(cu, tenantA, token(t, "pk_a"))[0]
	b := e.connect(cu, tenantB, token(t, "pk_b"))[0]
	tt.mu.Lock()
	tt.asked = nil
	tt.mu.Unlock()

	c.advance(clickup.DefaultRecheckEvery + time.Minute)
	e.once()

	tt.mu.Lock()
	asked := slices.Clone(tt.asked)
	tt.mu.Unlock()
	slices.Sort(asked)
	if !slices.Equal(asked, []tenancy.ID{tenantA, tenantB}) {
		t.Errorf("the sweep read the tokens of %v, want tenant A's once and tenant B's once", asked)
	}
	hooks := fakeCU.Webhooks()
	if len(hooks) != 2 || hooks[0].ID != a.External || hooks[1].ID != b.External {
		t.Errorf("ClickUp holds %v after the renewal, want the two webhooks it had", hooks)
	}
	for _, r := range e.rows() {
		if r.Failures != 0 || r.RenewAt == nil || !r.RenewAt.After(c.Now()) {
			t.Errorf("the row %+v was not renewed", r)
		}
	}
	if fakeCU.Count(http.MethodPost, "/api/v2/team/") != 2 {
		t.Errorf("a renewal created a webhook: %v", fakeCU.Calls())
	}
}

// A renewal that races a deletion never brings the connection back: the operator API deletes the
// row while the sweep is asking ClickUp, the renewal (which had to create a new webhook) finds no
// row to write to, and the webhook it created is removed again, so ClickUp is left with nothing
// posting deliveries no row records.
func TestARenewalRacingADeletionLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	c := newClock()
	cu, fakeCU, _ := newClickUp(t, c, map[tenancy.ID]string{tenantA: "pk_a"}, map[string][]string{"pk_a": {"9001"}})
	e := setupRenewal(t, c, cu)
	first := e.connect(cu, tenantA, token(t, "pk_a"))[0]
	fakeCU.Forget(first.External)
	var once sync.Once
	fakeCU.OnRequest(func(call string) {
		if strings.HasPrefix(call, http.MethodPost+" ") {
			once.Do(func() {
				if err := e.subs.Delete(context.Background(), tenantA, first.ID); err != nil {
					t.Errorf("delete the row: %v", err)
				}
			})
		}
	})

	c.advance(clickup.DefaultRecheckEvery + time.Minute)
	e.once()
	if rows := e.rows(); len(rows) != 0 {
		t.Fatalf("the renewal brought a deleted row back: %+v", rows)
	}
	if hooks := fakeCU.Webhooks(); len(hooks) != 0 {
		t.Fatalf("ClickUp holds %v, want nothing: the renewal's webhook belongs to no row", hooks)
	}
}

// A renewal that fails is counted and retried later, the wait doubling from a minute up to an
// hour, and the registration is never removed for failing. Once the provider answers again the
// count goes back to zero.
func TestAFailedRenewalIsRetriedLaterAndNeverRemoved(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := newLeasing(c, 15*time.Minute)
	e := setupRenewal(t, c, l)
	first := e.connect(l, tenantA, nil)[0]
	l.mu.Lock()
	l.fail = errors.New("leasing: the provider is down")
	l.mu.Unlock()

	c.advance(45 * time.Minute)
	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour} {
		e.once()
		r := e.rows()[0]
		if r.Failures != i+1 || r.RenewAt == nil || !r.RenewAt.Equal(c.Now().Add(wait)) {
			t.Fatalf("failure %d: the row is %+v, want %d failures and the next attempt in %s", i+1, r, i+1, wait)
		}
		// Not due again before the wait is over.
		c.advance(wait - time.Second)
		e.once()
		if got := e.rows()[0]; got.Failures != i+1 {
			t.Fatalf("failure %d: retried before the wait was over", i+1)
		}
		c.advance(time.Second)
	}
	if !strings.Contains(e.logs.String(), "lapsed=true") {
		t.Errorf("a registration that lapsed while failing was not said to have lapsed: %s", e.logs.String())
	}
	l.mu.Lock()
	l.fail = nil
	l.mu.Unlock()
	e.once()
	got := e.rows()[0]
	if got.Failures != 0 || got.ID != first.ID || got.Expires == nil || !got.Expires.After(c.Now()) {
		t.Errorf("after the provider came back the row is %+v, want it renewed and the count cleared", got)
	}
}

// A renewal must move the next renewal forward, or the row would be due again at every pass and
// the provider asked once a minute for ever. One that does not is a failure, and is not written.
func TestARenewalThatDoesNotMoveForwardIsAFailure(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := &stuck{leasing: newLeasing(c, 15*time.Minute)}
	e := setupRenewal(t, c, l)
	first := e.connect(l, tenantA, nil)[0]

	c.advance(46 * time.Minute)
	e.once()
	got := e.rows()[0]
	if got.Failures != 1 || got.RenewAt == nil || !got.RenewAt.Equal(c.Now().Add(worker.DefaultRenewalRetry)) {
		t.Errorf("the row is %+v, want one failure and the next attempt after the first retry", got)
	}
	if got.Expires == nil || !got.Expires.Equal(first.Expires) {
		t.Errorf("the renewal was written: expires %v, want the %v it had", got.Expires, first.Expires)
	}
}

// stuck renews and answers with a next renewal that is already due.
type stuck struct{ *leasing }

func (s *stuck) Renew(ctx context.Context, sub provider.Subscription) (provider.Subscription, error) {
	r, err := s.leasing.Renew(ctx, sub)
	r.RenewAt = s.clock.Now()
	return r, err
}

// What a registrar returns is not trusted to name the right row: a renewal labelled with another
// tenant is refused, nothing is written, and what it created is deregistered as the
// subscription's own tenant, never as the label says.
func TestARenewalForAnotherTenantIsRefusedAndUndoneAsTheRowsOwn(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := &mislabelling{leasing: newLeasing(c, 15*time.Minute)}
	e := setupRenewal(t, c, l)
	first := e.connect(l, tenantA, nil)[0]

	c.advance(46 * time.Minute)
	e.once()
	got := e.rows()[0]
	if got.External != first.External || got.Failures != 1 {
		t.Fatalf("the row is %+v, want it unchanged but for one failure", got)
	}
	_, removed, _ := l.snapshot()
	if len(removed) != 1 || !strings.HasPrefix(removed[0], string(tenantA)+"/") || strings.HasSuffix(removed[0], "/"+first.External) {
		t.Errorf("deregistered %v, want the mislabelled registration, as tenant A", removed)
	}
}

// mislabelling renews by making a new registration and labelling it with tenant B.
type mislabelling struct{ *leasing }

func (m *mislabelling) Renew(ctx context.Context, s provider.Subscription) (provider.Subscription, error) {
	m.mu.Lock()
	m.gone = true
	m.mu.Unlock()
	r, err := m.leasing.Renew(ctx, s)
	r.Tenant = tenantB
	return r, err
}

// B19's third "Done when" at the worker: two replicas, each with its own pool and its own
// sweeper, are told to sweep at the same moment, again and again, and the registrar is never in
// two renewals at once. Each due registration is renewed exactly once per turn.
func TestTwoWorkersNeverRunTheRenewalSweepAtOnce(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := newLeasing(c, 15*time.Minute)
	e := setupRenewal(t, c, l)
	for range 3 {
		e.connect(l, tenantA, nil)
	}
	second, err := store.Open(e.ctx, e.tdb.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	sweepers := []*worker.Sweeper{e.sweep, e.newSweeper(second)}

	for turn := range 8 {
		c.advance(46 * time.Minute)
		var wg sync.WaitGroup
		start := make(chan struct{})
		var ran atomic.Int32
		for _, s := range sweepers {
			wg.Go(func() {
				<-start
				ok, err := s.Once(e.ctx)
				if err != nil {
					t.Errorf("Once: %v", err)
				}
				if ok {
					ran.Add(1)
				}
			})
		}
		close(start)
		wg.Wait()
		if ran.Load() == 0 {
			t.Fatalf("turn %d: neither replica ran the sweep", turn)
		}
	}
	if m := l.mostAtOne.Load(); m != 1 {
		t.Fatalf("the registrar was in %d renewals at once, want 1", m)
	}
	renewals, _, lapsed := l.snapshot()
	if lapsed != 0 || len(renewals) != 8*3 {
		t.Errorf("%d renewals (%d after a lapse) in 8 turns of 3 registrations, want 24 and none late", len(renewals), lapsed)
	}
}

// A pass stops between two subscriptions when its context is done, which is what a shutdown and a
// lost lock both look like to it, and never in the middle of one: the one in flight is finished
// and written.
func TestAPassStopsBetweenSubscriptionsAndFinishesTheOneInFlight(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := newLeasing(c, 15*time.Minute)
	e := setupRenewal(t, c, l)
	for range 3 {
		e.connect(l, tenantA, nil)
	}
	block := make(chan struct{})
	l.mu.Lock()
	l.block = block
	l.mu.Unlock()
	c.advance(46 * time.Minute)

	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		_, err := e.sweep.Once(ctx)
		done <- err
	}()
	for l.inRenew.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	close(block)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("the pass returned %v, want the cancellation", err)
	}
	renewed := 0
	for _, r := range e.rows() {
		if r.RenewAt != nil && r.RenewAt.After(c.Now()) {
			renewed++
		}
	}
	if renewals, _, _ := l.snapshot(); len(renewals) != 1 || renewed != 1 {
		t.Errorf("%d renewals and %d rows renewed, want the one in flight finished and written, and no other started", len(renewals), renewed)
	}
}

// Run sweeps at once and then on its own ticker, until it is stopped. A panic in a pass does not
// stop it, and is logged.
func TestRunSweepsOnItsOwnTickerUntilStopped(t *testing.T) {
	t.Parallel()
	c := newClock()
	l := newLeasing(c, 15*time.Minute)
	e := setupRenewal(t, c, l)
	var passes atomic.Int32
	s, err := worker.NewSweeper(e.db, "test", store.SweepRenewal+100, func(context.Context, *store.Session) error {
		if passes.Add(1) == 2 {
			panic("in the second pass")
		}
		return nil
	}, worker.SweepOptions{Every: 10 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(e.logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	for passes.Load() < 5 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
	if !strings.Contains(e.logs.String(), "panicked") {
		t.Errorf("the panic was not logged: %s", e.logs.String())
	}
}

// A subscription nobody here can renew (its provider is not served by this deployment, is served
// without a registrar, or has a registrar that panics) is a failure like any other: counted and
// put off, never renewed by nobody in silence and never retried at every pass.
func TestASubscriptionNobodyCanRenewIsAFailureAndNotASpin(t *testing.T) {
	t.Parallel()
	c := newClock()
	p := &panicking{leasing: newLeasing(c, 15*time.Minute)}
	e := setupRenewal(t, c, p, fake.New("plain"))
	e.connect(p, tenantA, nil)
	due := c.Now().Add(time.Minute)
	for _, key := range []string{"unserved", "plain"} {
		if _, err := e.subs.Register(e.ctx, provider.Subscription{Tenant: tenantB, Provider: key, Resource: "R-" + key,
			Workspace: "W", Secret: []byte("s"), RenewAt: due}); err != nil {
			t.Fatal(err)
		}
	}

	c.advance(46 * time.Minute)
	e.once()
	for _, r := range e.rows() {
		if r.Failures != 1 || r.RenewAt == nil || !r.RenewAt.Equal(c.Now().Add(worker.DefaultRenewalRetry)) {
			t.Errorf("the row %+v was not counted as a failure and put off", r)
		}
	}
	for _, said := range []string{"does not serve the subscription's provider", "cannot renew a registration", "the registrar panicked"} {
		if !strings.Contains(e.logs.String(), said) {
			t.Errorf("the log does not say %q: %s", said, e.logs.String())
		}
	}
}

// panicking is a registrar whose Renew panics.
type panicking struct{ *leasing }

func (*panicking) Renew(context.Context, provider.Subscription) (provider.Subscription, error) {
	panic("in Renew")
}

func TestNewRenewalAndNewSweeperRefuseWhatCannotWork(t *testing.T) {
	t.Parallel()
	c := newClock()
	e := setupRenewal(t, c, newLeasing(c, time.Minute))
	for name, opts := range map[string]worker.RenewalOptions{
		"a negative batch":            {Batch: -1},
		"a batch over a listing":      {Batch: hub.MaxListed + 1},
		"a negative timeout":          {Timeout: -time.Second},
		"a first retry over the most": {Retry: 2 * time.Hour, MaxRetry: time.Hour},
	} {
		if _, err := worker.NewRenewal(e.db, e.reg, opts); err == nil {
			t.Errorf("%s: NewRenewal accepted it", name)
		}
	}
	if _, err := worker.NewRenewal(nil, e.reg, worker.RenewalOptions{}); err == nil {
		t.Error("NewRenewal accepted no database")
	}
	pass := func(context.Context, *store.Session) error { return nil }
	if _, err := worker.NewSweeper(e.db, "", store.SweepRenewal, pass, worker.SweepOptions{}); err == nil {
		t.Error("NewSweeper accepted no name")
	}
	if _, err := worker.NewSweeper(e.db, "x", store.SweepRenewal, nil, worker.SweepOptions{}); err == nil {
		t.Error("NewSweeper accepted no pass")
	}
	if _, err := worker.NewSweeper(e.db, "x", store.SweepRenewal, pass, worker.SweepOptions{Every: -time.Second}); err == nil {
		t.Error("NewSweeper accepted a negative interval")
	}
}
