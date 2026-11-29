package operator_test

import (
	"context"
	"errors"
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

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/worker"
)

// raceCheck is the lock check of both sides in these tests, so that a session nobody pings is
// ended by the server within 600 ms (three checks) and a test can wait past that.
const raceCheck = 200 * time.Millisecond

// raceEnv is the operator API and the renewal sweep over one database and one strict fake
// ClickUp, the way serve and the worker share them in a deployment, on one clock: ClickUp's
// provider and the sweep both read clock, which a test moves a day on once the connection is
// made, so a renewal is a real one and is written (the round 2 review of #95 found that with
// ClickUp on the wall clock the renewal refused its own result, and the race tests never reached
// what they were named for). gate, when set, is called at the start of every request the fake
// gets, and may block it.
type raceEnv struct {
	*env
	fake  *clickuptest.Server
	sweep *worker.Sweeper
	token string
	clock atomic.Pointer[time.Time]
	mu    sync.Mutex
	gate  func(call string)
	calls []string
}

func (r *raceEnv) now() time.Time { return *r.clock.Load() }

func setupRace(t *testing.T) *raceEnv {
	t.Helper()
	e := openEnv(t)
	e.lockCheck = raceCheck
	fake := clickuptest.New("pk_race", "9001")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	r := &raceEnv{env: e, fake: fake}
	start := time.Now()
	r.clock.Store(&start)
	cu, err := clickup.New(clickup.Options{Tokens: clickup.VaultTokens(e.v), BaseURL: srv.URL, Now: r.now,
		WebhookEndpoint: "https://lawang.example.test/ingress/clickup"})
	if err != nil {
		t.Fatal(err)
	}
	e.pr, err = provider.NewRegistry(cu)
	if err != nil {
		t.Fatal(err)
	}
	e.handler = e.handlerWith(e.v)
	fake.OnRequest(func(call string) {
		r.mu.Lock()
		r.calls = append(r.calls, call)
		gate := r.gate
		r.mu.Unlock()
		if gate != nil {
			gate(call)
		}
	})
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	renewal, err := worker.NewRenewal(e.db, e.pr, worker.RenewalOptions{Now: r.now, Logger: discard})
	if err != nil {
		t.Fatal(err)
	}
	r.sweep, err = worker.NewSweeper(e.db, "renewal", store.SweepRenewal, renewal.Pass,
		worker.SweepOptions{LockCheck: raceCheck, Logger: discard})
	if err != nil {
		t.Fatal(err)
	}

	r.token = e.issue(tenantA)
	e.want(e.do(r.token, http.MethodPost, "/v1/connections", map[string]string{"provider": clickup.Key}), http.StatusCreated, "create")
	e.want(e.do(r.token, http.MethodPost, "/v1/connections/clickup/complete",
		map[string]any{"credential": map[string]string{"token": "pk_race"}}), http.StatusOK, "complete")
	if n := len(fake.Webhooks()); n != 1 {
		t.Fatalf("the fake holds %d webhooks after connecting, want 1", n)
	}
	// A day and an hour on: the recheck is due, for the sweep and for ClickUp's provider alike.
	later := start.Add(clickup.DefaultRecheckEvery + time.Hour)
	r.clock.Store(&later)
	r.mu.Lock()
	r.calls = nil
	r.mu.Unlock()
	return r
}

func (r *raceEnv) setGate(g func(call string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gate = g
}

func (r *raceEnv) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// holdOn blocks every request of the fake whose "METHOD path" starts with prefix, once the first
// has arrived, until the returned free is called (which a cleanup does too, so a failing test
// does not hang on a handler it left blocked). first is closed when the first such request
// arrives, and before is called with it before it blocks.
func (r *raceEnv) holdOn(t *testing.T, prefix string, before func(call string)) (first <-chan struct{}, free func()) {
	t.Helper()
	arrived, release := make(chan struct{}), make(chan struct{})
	free = sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	var once sync.Once
	r.setGate(func(call string) {
		if strings.HasPrefix(call, prefix) {
			if before != nil {
				before(call)
			}
			once.Do(func() { close(arrived) })
			<-release
		}
	})
	return arrived, free
}

// assertNothingLeft is the end state every test here wants: the deletion answered 200, no row is
// left, and ClickUp holds no webhook, so nothing posts the deleted tenant's changes anywhere.
func (r *raceEnv) assertNothingLeft(t *testing.T, got response) {
	t.Helper()
	if got.status != http.StatusOK {
		t.Fatalf("the deletion: status %d: %s", got.status, got.body)
	}
	if hooks := r.fake.Webhooks(); len(hooks) != 0 {
		t.Fatalf("ClickUp holds %v after the deletion, want nothing: an orphaned webhook (calls %v)", hooks, r.seen())
	}
	if n := r.subscriptionCount(tenantA); n != 0 {
		t.Errorf("%d rows left after the deletion, want 0", n)
	}
}

// The race from the round 1 review of #95, in the order the API really runs it: the deletion has
// begun (ClickUp has deleted the webhook and the deletion is waiting for the answer) when the
// renewal sweep comes round. The renewal must not run then: had it, its update would be a 404, it
// would create a new webhook and record it on the row the deletion is about to delete, and that
// webhook would post for ever with no row and no credential. With the connection's lock the sweep
// skips the subscription, the deletion finishes, and ClickUp is left with nothing.
func TestARenewalDuringADeletionWaitsAndNothingIsLeftAtClickUp(t *testing.T) {
	t.Parallel()
	r := setupRace(t)
	inDelete, free := r.holdOn(t, http.MethodDelete+" /api/v2/webhook/", func(call string) {
		r.fake.Forget(strings.TrimPrefix(call, http.MethodDelete+" /api/v2/webhook/"))
	})
	deleted := make(chan response, 1)
	go func() { deleted <- r.do(r.token, http.MethodDelete, "/v1/connections/clickup", nil) }()
	<-inDelete

	ran, err := r.sweep.Once(r.ctx)
	if err != nil || !ran {
		t.Fatalf("the sweep: ran %v, %v", ran, err)
	}
	free()
	r.assertNothingLeft(t, <-deleted)
	for _, call := range r.seen() {
		if strings.HasPrefix(call, http.MethodPut+" ") || strings.HasPrefix(call, http.MethodPost+" ") {
			t.Errorf("the renewal reached ClickUp (%s) while the deletion held the connection", call)
		}
	}
}

// The other order: the renewal has begun (ClickUp no longer has the webhook, so it is creating a
// new one) when the deletion is asked for. The deletion waits for the renewal to be written, then
// reads the row, which now records the new webhook, and deregisters that one: the deletion's own
// DELETE names the webhook the renewal made.
func TestADeletionDuringARenewalWaitsAndRemovesWhatTheRenewalMade(t *testing.T) {
	t.Parallel()
	r := setupRace(t)
	old := r.fake.Webhooks()[0].ID
	r.fake.Forget(old)
	inCreate, free := r.holdOn(t, http.MethodPost+" ", nil)
	swept := make(chan error, 1)
	go func() {
		_, err := r.sweep.Once(context.Background())
		swept <- err
	}()
	<-inCreate

	deleted := make(chan response, 1)
	go func() { deleted <- r.do(r.token, http.MethodDelete, "/v1/connections/clickup", nil) }()
	select {
	case got := <-deleted:
		t.Fatalf("the deletion finished (status %d) while a renewal of its connection was in flight", got.status)
	case <-time.After(300 * time.Millisecond):
	}
	free()
	if err := <-swept; err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	r.assertNothingLeft(t, <-deleted)
	assertTheDeletionRemovedTheRenewalsWebhook(t, r.seen(), old)
}

// assertTheDeletionRemovedTheRenewalsWebhook: the calls are the renewal's update of old (a 404),
// its create, and then exactly one DELETE, the deletion's, of a webhook that is not old. Had the
// renewal undone itself, or the deletion read the row before the renewal wrote it, the DELETE
// would name another webhook or there would be two.
func assertTheDeletionRemovedTheRenewalsWebhook(t *testing.T, calls []string, old string) {
	t.Helper()
	var deletes []string
	for _, c := range calls {
		if strings.HasPrefix(c, http.MethodDelete+" ") {
			deletes = append(deletes, c)
		}
	}
	if len(deletes) != 1 || strings.HasSuffix(deletes[0], "/"+old) {
		t.Errorf("ClickUp saw the deletes %v (all calls %v), want one, of the webhook the renewal made and the row recorded", deletes, calls)
	}
}

// A shutdown in the middle of a renewal (the round 2 review of #95, probe P2): the pass is
// cancelled while the renewal waits on ClickUp's create, and the renewal carries on, as it must.
// Its lock session must carry on with it. Were the pings to stop with the pass, the server would
// end the session after three checks, the connection lock would be free, and a deletion would
// run under the renewal and leave the webhook it then created behind. So after waiting well past
// three checks the deletion still waits, and once the renewal is written it removes its webhook.
func TestAShutdownInTheMiddleOfARenewalKeepsTheConnectionLocked(t *testing.T) {
	t.Parallel()
	r := setupRace(t)
	old := r.fake.Webhooks()[0].ID
	r.fake.Forget(old)
	inCreate, free := r.holdOn(t, http.MethodPost+" ", nil)
	ctx, shutdown := context.WithCancel(context.Background())
	swept := make(chan error, 1)
	go func() {
		_, err := r.sweep.Once(ctx)
		swept <- err
	}()
	<-inCreate
	shutdown()
	time.Sleep(6 * raceCheck) // twice the server's idle bound

	deleted := make(chan response, 1)
	go func() { deleted <- r.do(r.token, http.MethodDelete, "/v1/connections/clickup", nil) }()
	select {
	case got := <-deleted:
		t.Fatalf("the deletion finished (status %d) under a renewal a shutdown had not stopped", got.status)
	case <-time.After(3 * raceCheck):
	}
	free()
	if err := <-swept; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("the sweep: %v", err)
	}
	r.assertNothingLeft(t, <-deleted)
	assertTheDeletionRemovedTheRenewalsWebhook(t, r.seen(), old)
}

// A deletion whose lock session is lost part of the way through (here its backend is terminated
// while it waits on ClickUp's answer) is cut off and answered 503 with a message that says to run
// it again, and running it again finishes the job: nothing is left at ClickUp or in the table.
func TestADeletionThatLosesItsLockIs503AndCanBeRepeated(t *testing.T) {
	t.Parallel()
	r := setupRace(t)
	inDelete, free := r.holdOn(t, http.MethodDelete+" /api/v2/webhook/", nil)
	deleted := make(chan response, 1)
	go func() { deleted <- r.do(r.token, http.MethodDelete, "/v1/connections/clickup", nil) }()
	<-inDelete

	admin, err := pgx.Connect(r.ctx, r.tdb.AdminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(r.ctx) }()
	var killed int
	err = admin.QueryRow(r.ctx, `SELECT count(pg_terminate_backend(pid)) FROM pg_locks
	                              WHERE locktype = 'advisory' AND objsubid = 2 AND granted
	                                AND classid = x'4c57434e'::int::oid
	                                AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&killed)
	if err != nil || killed != 1 {
		t.Fatalf("terminating the deletion's lock session: %d, %v", killed, err)
	}

	select {
	case got := <-deleted:
		if got.status != http.StatusServiceUnavailable || !strings.Contains(got.errorText(t), "run the request again") {
			t.Fatalf("the cut-off deletion: status %d: %s, want 503 saying to run it again", got.status, got.body)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the deletion was not cut off when its lock session was lost")
	}
	free()
	r.setGate(nil)
	r.assertNothingLeft(t, r.do(r.token, http.MethodDelete, "/v1/connections/clickup", nil))
}
