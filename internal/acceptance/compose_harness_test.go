//go:build compose

package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
)

// This file is the harness of the M1 suite against the compose stack (backlog item B27,
// [compose_m1_test.go]). It is behind the `compose` build tag, because it needs the running stack,
// and it runs in the stack's own "acceptance" container (make compose-acceptance), which reaches
// every service by name on the stack's network.
//
// What differs from the in-process harness, and why each difference is not a loosening:
//
//   - Nothing is wired here. serve, the worker, the fake ClickUp and the stub sink are the stack's
//     own processes, configured by compose.yaml. A tenant is set up the way an operator sets one
//     up: an operator credential (operator.IssueCredential, which is "lawang operator issue"), a
//     sink through PUT /v1/sink, and a ClickUp connection created and completed through /v1,
//     whose registration goes to the fake and is what makes the subscription. Its secret is the
//     one the fake issued, as ClickUp's would be.
//   - The sink is the strict stub behind the http sink's wire protocol (internal/stackfakes), so
//     what the worker delivers crosses the protocol before the stub sees it. Its calls, the record
//     ids of each batch and the documents are read back on its control port.
//   - The API calls are counted by the fake per account, and each tenant has an account of its
//     own, so a count is the tenant's alone. The registration's calls are taken off as a baseline.
//   - The crash is a held request: the stub sink keeps the delivery open and the worker that sent
//     it never comes back, which is what the outbox sees of a worker killed between prepare and
//     deliver. It is then dropped unanswered.
//   - One stack serves every test, so each test makes tenants of its own with a fresh suffix, and
//     reads only rows of its own tenants (and parked rows that arrived after it started).
//
// The rows, the ledger, the prepared records and the redaction map are read as the superuser, as
// the in-process harness reads them, so that row-level security cannot hide a row from an
// assertion that says there is none.

const (
	stackServe          = "http://serve:8080"
	stackClickUpControl = "http://fake-clickup:9090"
	stackSinkEndpoint   = "http://stub-sink:8080/records"
	stackSinkControl    = "http://stub-sink:9090"
)

// stackTenant is one tenant of one test, connected through /v1.
type stackTenant struct {
	id        tenancy.ID
	operator  string
	webhook   string
	secret    []byte
	apiBefore int
}

// stack is one test's view of the running stack.
type stack struct {
	t       *testing.T
	ctx     context.Context
	db      *store.DB
	adm     *adminDB
	client  *http.Client
	suffix  string
	seqBase int64
	tenants []*stackTenant
}

func randomHex(t testing.TB, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// setupStack opens the test's view of the stack. Without LAWANG_COMPOSE_ACCEPTANCE it skips,
// because there is no stack to drive: "make compose-acceptance" is what sets it.
func setupStack(t *testing.T) *stack {
	t.Helper()
	if os.Getenv("LAWANG_COMPOSE_ACCEPTANCE") != "1" {
		t.Skip("LAWANG_COMPOSE_ACCEPTANCE is not 1: this suite drives the compose stack, run it with make compose-acceptance")
	}
	fixtureIDs(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	for _, name := range []string{"LAWANG_ACCEPTANCE_DATABASE_URL", "LAWANG_ACCEPTANCE_ADMIN_URL"} {
		if os.Getenv(name) == "" {
			t.Fatalf("%s is not set", name)
		}
	}
	db, err := store.Open(ctx, os.Getenv("LAWANG_ACCEPTANCE_DATABASE_URL"))
	if err != nil {
		t.Fatalf("open the database as the application role: %v", err)
	}
	t.Cleanup(db.Close)
	s := &stack{
		t: t, ctx: ctx, db: db, adm: newAdminDB(ctx, t, os.Getenv("LAWANG_ACCEPTANCE_ADMIN_URL")),
		client: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		suffix: randomHex(t, 4),
	}
	s.waitForServe()
	if err := s.adm.at(ctx).QueryRow(ctx, `SELECT coalesce(max(seq), 0) FROM lawang.outbox`).Scan(&s.seqBase); err != nil {
		t.Fatalf("read the outbox's last seq: %v", err)
	}
	return s
}

// waitForServe retries /healthz, because compose reports serve up as soon as its process runs.
func (s *stack) waitForServe() {
	s.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, _ := s.call(http.MethodGet, stackServe+"/healthz", "", nil)
		if status == http.StatusOK {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatal("serve never answered /healthz")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// call makes one request and returns the status and the body; a transport failure is status 0.
func (s *stack) call(method, url, bearer string, body any) (int, []byte) {
	s.t.Helper()
	var rd io.Reader = http.NoBody
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			s.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(s.ctx, method, url, rd)
	if err != nil {
		s.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, b
}

func (s *stack) must(what string, status int, body []byte, want ...int) {
	s.t.Helper()
	if !slices.Contains(want, status) {
		s.t.Fatalf("%s: status %d, want %v: %s", what, status, want, body)
	}
}

// connect makes a tenant the way an operator does, against the stack: an operator credential, an
// account at the fake ClickUp that sees one workspace of its own, a sink at the stub sink, and the
// ClickUp connection through /v1, which registers the one webhook the tenant's deliveries arrive
// on.
func (s *stack) connect(name string) *stackTenant {
	s.t.Helper()
	id := tenancy.ID("t_" + name + "_" + s.suffix)
	op, err := operator.IssueCredential(s.ctx, s.db, id.String())
	if err != nil {
		s.t.Fatalf("issue the operator credential of %s: %v", id, err)
	}
	clickupToken := "pk_" + randomHex(s.t, 16)
	team := "77" + randomHex(s.t, 4)
	status, body := s.call(http.MethodPost, stackClickUpControl+"/accounts", "",
		map[string]any{"name": id.String(), "token": clickupToken, "teams": []string{team}})
	s.must("add the ClickUp account", status, body, http.StatusNoContent)
	sinkToken := "sink_" + randomHex(s.t, 16)
	status, body = s.call(http.MethodPost, stackSinkControl+"/tenants", "",
		map[string]string{"tenant": id.String(), "token": sinkToken})
	s.must("add the sink tenant", status, body, http.StatusNoContent)

	status, body = s.call(http.MethodPut, stackServe+"/v1/sink", op,
		operator.SinkRequest{Endpoint: stackSinkEndpoint, Token: sinkToken})
	s.must("PUT /v1/sink", status, body, http.StatusOK)
	status, body = s.call(http.MethodPost, stackServe+"/v1/connections", op, operator.CreateRequest{Provider: clickup.Key})
	s.must("POST /v1/connections", status, body, http.StatusCreated)
	status, body = s.call(http.MethodPost, stackServe+"/v1/connections/"+clickup.Key+"/complete", op,
		operator.CompleteRequest{Credential: map[string]string{clickup.TokenField: clickupToken}})
	s.must("complete the connection", status, body, http.StatusOK)
	var conn operator.Connection
	if err := json.Unmarshal(body, &conn); err != nil || conn.State != operator.StateActive ||
		len(conn.Subscriptions) != 1 || conn.Subscriptions[0].External == "" {
		s.t.Fatalf("the completed connection is %s, want one active subscription", body)
	}

	tn := &stackTenant{id: id, operator: op, webhook: conn.Subscriptions[0].External}
	tn.secret = s.webhookSecret(tn.webhook, team)
	tn.apiBefore = len(s.apiPaths(tn))
	s.tenants = append(s.tenants, tn)
	return tn
}

// webhookSecret is the secret the fake ClickUp issued for a webhook, which is what ClickUp signs
// that webhook's deliveries with.
func (s *stack) webhookSecret(id, team string) []byte {
	s.t.Helper()
	status, body := s.call(http.MethodGet, stackClickUpControl+"/webhooks", "", nil)
	s.must("list the fake's webhooks", status, body, http.StatusOK)
	var out struct {
		Webhooks []struct {
			ID, Team, Endpoint, Secret string
		} `json:"webhooks"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		s.t.Fatal(err)
	}
	for _, w := range out.Webhooks {
		if w.ID == id {
			if w.Team != team || w.Endpoint != stackServe+"/ingress/"+clickup.Key || w.Secret == "" {
				s.t.Fatalf("the webhook is %+v, want one on workspace %s posting to serve", w, team)
			}
			return []byte(w.Secret)
		}
	}
	s.t.Fatalf("the fake ClickUp holds no webhook %s", id)
	return nil
}

// bodyFor is the fixture's comment delivery as it arrives for a tenant's webhook.
func (s *stack) bodyFor(tn *stackTenant) []byte {
	s.t.Helper()
	b := fixture(s.t, "webhook_comment_posted.json")
	out := bytes.ReplaceAll(b, []byte(fixtureWebhook(s.t)), []byte(tn.webhook))
	if bytes.Equal(out, b) {
		s.t.Fatal("the delivery for the tenant's webhook is the fixture's, so it would not reach the tenant")
	}
	return out
}

// deliver posts a body to serve's webhook edge with the signature headers given.
func (s *stack) deliver(body []byte, signatures ...string) int {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, stackServe+"/ingress/"+clickup.Key, bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for _, sig := range signatures {
		req.Header.Add(clickup.SignatureHeader, sig)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.t.Fatalf("post the delivery: %v", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	return resp.StatusCode
}

func (s *stack) deliverSigned(body, secret []byte) int {
	s.t.Helper()
	return s.deliver(body, sign(secret, body))
}

// apiPaths is every call the tenant's ClickUp token was used for, in order.
func (s *stack) apiPaths(tn *stackTenant) []string {
	s.t.Helper()
	status, body := s.call(http.MethodGet, stackClickUpControl+"/accounts/"+tn.id.String()+"/calls", "", nil)
	s.must("read the account's calls", status, body, http.StatusOK)
	var out struct {
		Calls []string `json:"calls"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		s.t.Fatal(err)
	}
	return out.Calls
}

// apiCalls is how many calls the tenant's token made since it was connected: hydration's.
func (s *stack) apiCalls(tn *stackTenant) int {
	s.t.Helper()
	return len(s.apiPaths(tn)) - tn.apiBefore
}

// sinkState is what the stub sink holds and was offered for a tenant.
type stackSinkState struct {
	Calls     int               `json:"calls"`
	Batches   [][]string        `json:"batches"`
	Rejected  []json.RawMessage `json:"rejected"`
	Documents []json.RawMessage `json:"documents"`
}

func (s *stack) sink(t tenancy.ID) stackSinkState {
	s.t.Helper()
	status, body := s.call(http.MethodGet, stackSinkControl+"/tenants/"+t.String(), "", nil)
	s.must("read the stub sink", status, body, http.StatusOK)
	var st stackSinkState
	if err := json.Unmarshal(body, &st); err != nil {
		s.t.Fatal(err)
	}
	return st
}

// strict fails the test if the strict stub refused anything a tenant of this test was sent: the
// records this suite delivers are ones the stub must take, and a refusal would otherwise look like
// a record that did not arrive.
func (s *stack) strict() {
	s.t.Helper()
	for _, tn := range s.tenants {
		if st := s.sink(tn.id); len(st.Rejected) != 0 {
			s.t.Errorf("the strict stub refused records of %s: %s", tn.id, st.Rejected)
		}
	}
}

func (s *stack) docsAt(t tenancy.ID) []doc {
	s.t.Helper()
	var out []doc
	for i, raw := range s.sink(t).Documents {
		var d doc
		if err := json.Unmarshal(raw, &d); err != nil {
			s.t.Fatalf("document %d at the sink is not readable: %v", i, err)
		}
		out = append(out, d)
	}
	return out
}

// hold makes the stub sink hold the tenant's next request and then drop it unanswered, before it
// stores anything of it.
func (s *stack) hold(t tenancy.ID) {
	s.t.Helper()
	status, body := s.call(http.MethodPost, stackSinkControl+"/tenants/"+t.String()+"/hold", "", nil)
	s.must("hold the next request", status, body, http.StatusNoContent)
}

// holdAfterAccept is hold, with the request's records stored first: only the answer is lost.
func (s *stack) holdAfterAccept(t tenancy.ID) {
	s.t.Helper()
	status, body := s.call(http.MethodPost, stackSinkControl+"/tenants/"+t.String()+"/hold?after=accept", "", nil)
	s.must("hold the next request after storing it", status, body, http.StatusNoContent)
}

func (s *stack) release(t tenancy.ID) {
	s.t.Helper()
	status, body := s.call(http.MethodPost, stackSinkControl+"/tenants/"+t.String()+"/release", "", nil)
	s.must("drop the held request", status, body, http.StatusNoContent)
}

// ids is the tenant ids of this test, the sentinel included, for the SQL below.
func (s *stack) ids() []string {
	out := []string{tenancy.Sentinel.String()}
	for _, tn := range s.tenants {
		out = append(out, tn.id.String())
	}
	return out
}

// outboxRows is every row of this test's tenants, and every parked row that arrived after the test
// started, in queue order.
func (s *stack) outboxRows() []outboxRow {
	s.t.Helper()
	rows, err := s.adm.at(s.ctx).Query(s.ctx,
		`SELECT tenant_id, provider, state, is_head, attempts, lease_token IS NOT NULL, dead_reason, ordering_key
		   FROM lawang.outbox WHERE seq > $1 AND tenant_id = ANY($2) ORDER BY seq`, s.seqBase, s.ids())
	if err != nil {
		s.t.Fatalf("query: %v", err)
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (outboxRow, error) {
		var o outboxRow
		err := r.Scan(&o.Tenant, &o.Provider, &o.State, &o.IsHead, &o.Attempts, &o.Leased, &o.DeadReason, &o.OrderingKey)
		return o, err
	})
	if err != nil {
		s.t.Fatalf("read the rows: %v", err)
	}
	return got
}

func (s *stack) count(sql string) int {
	s.t.Helper()
	var n int
	if err := s.adm.at(s.ctx).QueryRow(s.ctx, sql, s.ids()).Scan(&n); err != nil {
		s.t.Fatalf("count: %v", err)
	}
	return n
}

func (s *stack) ledgerCount() int {
	return s.count(`SELECT count(*) FROM lawang.record_ledger WHERE tenant_id = ANY($1)`)
}

func (s *stack) preparedRecordCount() int {
	return s.count(`SELECT count(*) FROM lawang.outbox_record r JOIN lawang.outbox o ON o.id = r.outbox_id
	                 WHERE o.tenant_id = ANY($1)`)
}

func (s *stack) redactionCount() int {
	return s.count(`SELECT count(*) FROM lawang.redaction_map WHERE tenant_id = ANY($1)`)
}

// leaseExpired is what a worker that died leaves behind, moved along: its lease has run out.
func (s *stack) leaseExpired(tn *stackTenant) {
	s.t.Helper()
	if _, err := s.adm.at(s.ctx).Exec(s.ctx,
		`UPDATE lawang.outbox SET lease_until = now() - interval '1 second'
		  WHERE lease_token IS NOT NULL AND tenant_id = $1 AND seq > $2`, tn.id.String(), s.seqBase); err != nil {
		s.t.Fatalf("expire the lease: %v", err)
	}
}

// register stores a subscription as the application role, the way the in-process suite's
// control in clause 5 does.
func (s *stack) register(tn *stackTenant, webhook string, secret []byte) {
	s.t.Helper()
	sub, err := clickup.SubscriptionFor(tn.id, fixtureWorkspace(s.t), webhook, secret)
	if err != nil {
		s.t.Fatalf("SubscriptionFor: %v", err)
	}
	if _, err := hub.NewSubscriptions(s.db).Register(s.ctx, sub); err != nil {
		s.t.Fatalf("Register: %v", err)
	}
}

func (s *stack) oneRowDone() bool {
	rows := s.outboxRows()
	if len(rows) != 1 {
		return len(rows) > 1
	}
	return done(rows[0])
}

func (s *stack) doneFor(t tenancy.ID) bool {
	for _, r := range s.outboxRows() {
		if r.Tenant == t.String() && done(r) {
			return true
		}
	}
	return false
}

// wait polls until cond holds. The bound is longer than the in-process suite's, because the
// stack's worker polls every second rather than every ten milliseconds.
func (s *stack) wait(what string, cond func() bool) {
	s.t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			s.t.Fatalf("waited for %s and it never happened.\n  outbox: %+v\n  ledger rows: %d", what, s.outboxRows(), s.ledgerCount())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// String names a tenant in a failure message.
func (tn *stackTenant) String() string { return fmt.Sprintf("%s (webhook %s)", tn.id, tn.webhook) }

// sleep is one step of a check that something stays as it is.
func (s *stack) sleep() { time.Sleep(100 * time.Millisecond) }
