package operator_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/worker"
)

// raceEnv is the operator API and the renewal sweep over one database and one strict fake
// ClickUp, the way serve and the worker share them in a deployment. gate, when set, is called
// at the start of every request the fake gets, and may block it.
type raceEnv struct {
	*env
	fake   *clickuptest.Server
	sweep  *worker.Sweeper
	token  string
	mu     sync.Mutex
	gate   func(call string)
	future time.Time
}

func setupRace(t *testing.T) *raceEnv {
	t.Helper()
	e := openEnv(t)
	fake := clickuptest.New("pk_race", "9001")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	cu, err := clickup.New(clickup.Options{Tokens: clickup.VaultTokens(e.v), BaseURL: srv.URL,
		WebhookEndpoint: "https://lawang.example.test/ingress/clickup"})
	if err != nil {
		t.Fatal(err)
	}
	e.pr, err = provider.NewRegistry(cu)
	if err != nil {
		t.Fatal(err)
	}
	e.handler = e.handlerWith(e.v)
	r := &raceEnv{env: e, fake: fake, future: time.Now().Add(clickup.DefaultRecheckEvery + time.Hour)}
	fake.OnRequest(func(call string) {
		r.mu.Lock()
		gate := r.gate
		r.mu.Unlock()
		if gate != nil {
			gate(call)
		}
	})
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	renewal, err := worker.NewRenewal(e.db, e.pr, worker.RenewalOptions{Now: func() time.Time { return r.future }, Logger: discard})
	if err != nil {
		t.Fatal(err)
	}
	r.sweep, err = worker.NewSweeper(e.db, "renewal", store.SweepRenewal, renewal.Pass, worker.SweepOptions{Logger: discard})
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
	return r
}

func (r *raceEnv) setGate(g func(call string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gate = g
}

// The race from the round 1 review of #95, in the order the API really runs it: the deletion has
// begun (it is in the middle of deregistering the webhook at ClickUp) when the renewal sweep
// comes round. The renewal must not run then: had it, its update would be a 404, it would create
// a new webhook and record it on the row the deletion is about to delete, and that webhook would
// post for ever with no row and no credential. With the connection's lock the sweep skips the
// subscription, the deletion finishes, and ClickUp is left with nothing.
func TestARenewalDuringADeletionWaitsAndNothingIsLeftAtClickUp(t *testing.T) {
	t.Parallel()
	r := setupRace(t)
	// ClickUp has deleted the webhook and the deletion is waiting for its answer: the moment
	// between the deregistration and the row's delete, where a renewal would find a 404.
	inDelete, release := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	var once sync.Once
	r.setGate(func(call string) {
		if id, ok := strings.CutPrefix(call, http.MethodDelete+" /api/v2/webhook/"); ok {
			r.fake.Forget(id)
			once.Do(func() { close(inDelete) })
			<-release
		}
	})
	deleted := make(chan response, 1)
	go func() { deleted <- r.do(r.token, http.MethodDelete, "/v1/connections/clickup", nil) }()
	<-inDelete

	ran, err := r.sweep.Once(r.ctx)
	if err != nil || !ran {
		t.Fatalf("the sweep: ran %v, %v", ran, err)
	}
	free()
	if got := <-deleted; got.status != http.StatusOK {
		t.Fatalf("the deletion: status %d: %s", got.status, got.body)
	}
	if hooks := r.fake.Webhooks(); len(hooks) != 0 {
		t.Fatalf("ClickUp holds %v after the deletion, want nothing", hooks)
	}
	if n := r.fake.Count(http.MethodPost, "/api/v2/team/"); n != 1 {
		t.Errorf("%d webhooks were created, want only the connection's own: the renewal ran during the deletion", n)
	}
	if n := r.subscriptionCount(tenantA); n != 0 {
		t.Errorf("%d rows left after the deletion, want 0", n)
	}
}

// The other order: the renewal has begun (ClickUp no longer has the webhook, so it is creating a
// new one) when the deletion is asked for. The deletion waits for the renewal to be written, then
// reads the row, which now records the new webhook, and deregisters that one.
func TestADeletionDuringARenewalWaitsAndRemovesWhatTheRenewalMade(t *testing.T) {
	t.Parallel()
	r := setupRace(t)
	r.fake.Forget(r.fake.Webhooks()[0].ID)
	inCreate, release := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	var once sync.Once
	r.setGate(func(call string) {
		if strings.HasPrefix(call, http.MethodPost+" ") {
			once.Do(func() { close(inCreate) })
			<-release
		}
	})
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
	if n := r.fake.Count(http.MethodDelete, "/api/v2/webhook/"); n != 0 {
		t.Fatalf("the deletion deregistered %d webhooks while the renewal was in flight", n)
	}
	free()
	if err := <-swept; err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	if got := <-deleted; got.status != http.StatusOK {
		t.Fatalf("the deletion: status %d: %s", got.status, got.body)
	}
	if hooks := r.fake.Webhooks(); len(hooks) != 0 {
		t.Fatalf("ClickUp holds %v after the deletion, want nothing: the renewal's webhook was left behind", hooks)
	}
	if n := r.subscriptionCount(tenantA); n != 0 {
		t.Errorf("%d rows left after the deletion, want 0", n)
	}
}
