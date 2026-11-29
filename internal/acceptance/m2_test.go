package acceptance

// The M2 acceptance suite, on ClickUp (docs/roadmap.md, milestone M2, and backlog item B14): a
// connection created, completed and deleted through /v1, deleting it deregistering the webhook at
// ClickUp, re-registering never duplicating a subscription, and no table holding token material
// after a full connect.
//
// What is real: the edge and its routing table, the operator API, the local vault under a key,
// the hub, the ClickUp provider and its registrar, Postgres as the application role, and a real
// socket. What is fake: ClickUp's API, which is internal/provider/clickup/clickuptest, a strict
// double that refuses a request without the token and a second webhook for one endpoint.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/testdb"
	lvault "github.com/gablooge/lawang/internal/vault"
)

// The markers of the M2 suite. Each is a throwaway string of this file's own.
const (
	m2Tenant      = tenancy.ID("m2_tenant")
	m2ClickUpAuth = "pk_lawang_m2_marker_7d41c09e2b"
	m2Endpoint    = "https://lawang.example.com/ingress/clickup"
)

// m2VaultKey is a throwaway vault master key, 32 bytes of this file's own.
var m2VaultKey = []byte("lawang-m2-acceptance-vault-key!!")

type m2env struct {
	t        *testing.T
	ctx      context.Context
	tdb      testdb.Database
	db       *store.DB
	clickup  *clickuptest.Server
	server   *httptest.Server
	operator string // the operator token
	team     string
}

func setupM2(t *testing.T) *m2env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	tdb := testdb.New(t)
	db, err := store.Open(ctx, tdb.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if _, err := db.Migrate(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	v, err := lvault.NewLocal(db, lvault.LocalOptions{Key: m2VaultKey})
	if err != nil {
		t.Fatal(err)
	}
	team := fixtureWorkspace(t)
	fake := clickuptest.New(m2ClickUpAuth, team)
	api := httptest.NewServer(fake)
	t.Cleanup(api.Close)

	cu, err := clickup.New(clickup.Options{Tokens: clickup.VaultTokens(v), BaseURL: api.URL, WebhookEndpoint: m2Endpoint})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := provider.NewRegistry(cu)
	if err != nil {
		t.Fatal(err)
	}
	h, err := hub.New(db, reg, hub.Options{Logger: discard()})
	if err != nil {
		t.Fatal(err)
	}
	ops, err := operator.New(operator.Options{DB: db, Registry: reg, Vault: v, Logger: discard()})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := ingress.New(reg, h, ingress.Options{Logger: discard(), Routes: ops.Routes()})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	tok, err := operator.IssueCredential(ctx, db, m2Tenant.String())
	if err != nil {
		t.Fatal(err)
	}
	return &m2env{t: t, ctx: ctx, tdb: tdb, db: db, clickup: fake, server: srv, operator: tok, team: team}
}

// call sends one /v1 request over the socket and returns the status and the body.
func (e *m2env) call(method, path string, body any) (int, []byte) {
	e.t.Helper()
	var rd io.Reader = http.NoBody
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(e.ctx, method, e.server.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.operator)
	resp, err := e.server.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.StatusCode, b
}

func (e *m2env) mustCall(method, path string, body any, want int) []byte {
	e.t.Helper()
	status, b := e.call(method, path, body)
	if status != want {
		e.t.Fatalf("%s %s: status %d, want %d: %s", method, path, status, want, b)
	}
	return b
}

// connect is the whole of "lawang connect clickup": create, then complete with the API token.
func (e *m2env) connect() operator.Connection {
	e.t.Helper()
	status, b := e.call(http.MethodPost, "/v1/connections", operator.CreateRequest{Provider: clickup.Key})
	if status != http.StatusCreated && status != http.StatusOK {
		e.t.Fatalf("create: status %d: %s", status, b)
	}
	b = e.mustCall(http.MethodPost, "/v1/connections/clickup/complete",
		operator.CompleteRequest{Credential: map[string]string{clickup.TokenField: m2ClickUpAuth}}, http.StatusOK)
	var c operator.Connection
	if err := json.Unmarshal(b, &c); err != nil {
		e.t.Fatal(err)
	}
	return c
}

type m2row struct{ ID, Resource, External string }

// rows reads the tenant's subscription rows as the superuser, so row-level security hides none.
func (e *m2env) rows() []m2row {
	e.t.Helper()
	conn, err := pgx.Connect(e.ctx, e.tdb.AdminURL)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = conn.Close(e.ctx) }()
	rs, err := conn.Query(e.ctx, `SELECT id, resource, external_id FROM lawang.subscriptions ORDER BY id`)
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rs, func(r pgx.CollectableRow) (m2row, error) {
		var x m2row
		return x, r.Scan(&x.ID, &x.Resource, &x.External)
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

// TestM2AConnectionIsCreatedCompletedAndDeletedThroughV1 is M2's first two lines: a connection
// created, completed and deleted through /v1, and deleting it deregisters the webhook at ClickUp.
func TestM2AConnectionIsCreatedCompletedAndDeletedThroughV1(t *testing.T) {
	t.Parallel()
	e := setupM2(t)

	c := e.connect()
	hooks := e.clickup.Webhooks()
	if c.State != operator.StateActive || len(c.Subscriptions) != 1 || len(hooks) != 1 {
		t.Fatalf("connected %+v with webhooks %v, want one active subscription and one webhook", c, hooks)
	}
	if hooks[0].Team != e.team || hooks[0].Endpoint != m2Endpoint {
		t.Errorf("the webhook is %+v, want workspace %s posting to %s", hooks[0], e.team, m2Endpoint)
	}
	rows := e.rows()
	if len(rows) != 1 || rows[0].External != hooks[0].ID || rows[0].Resource != e.team {
		t.Fatalf("rows %+v, want one recording webhook %s on workspace %s", rows, hooks[0].ID, e.team)
	}

	e.mustCall(http.MethodDelete, "/v1/connections/clickup", nil, http.StatusOK)
	// Asserted against the fake server: ClickUp was asked to delete exactly that webhook, and holds
	// nothing afterwards.
	if n := e.clickup.Count(http.MethodDelete, "/api/v2/webhook/"+hooks[0].ID); n != 1 {
		t.Errorf("ClickUp was asked %d times to delete %s, want once; calls: %v", n, hooks[0].ID, e.clickup.Calls())
	}
	if left := e.clickup.Webhooks(); len(left) != 0 {
		t.Errorf("ClickUp still holds %v after the connection was deleted", left)
	}
	if rows := e.rows(); len(rows) != 0 {
		t.Errorf("rows %+v are left after the connection was deleted", rows)
	}
	e.mustCall(http.MethodGet, "/v1/connections/clickup", nil, http.StatusNotFound)
}

// TestM2ReRegisteringDoesNotDuplicateTheSubscription is M2's third line, on both sides: one row in
// the table, one webhook at ClickUp, and the same ids before and after.
func TestM2ReRegisteringDoesNotDuplicateTheSubscription(t *testing.T) {
	t.Parallel()
	e := setupM2(t)
	first := e.connect()
	before := e.rows()
	second := e.connect()
	after := e.rows()

	if len(after) != 1 || len(before) != 1 || after[0] != before[0] {
		t.Errorf("rows went from %+v to %+v, want the one row unchanged", before, after)
	}
	if first.Subscriptions[0] != second.Subscriptions[0] {
		t.Errorf("the subscription went from %+v to %+v", first.Subscriptions[0], second.Subscriptions[0])
	}
	if n := e.clickup.Count(http.MethodPost, "/api/v2/team/"); n != 1 {
		t.Errorf("%d webhooks were created at ClickUp, want 1", n)
	}
	if n := e.clickup.Count(http.MethodPut, "/api/v2/webhook/"); n != 1 {
		t.Errorf("the webhook was updated %d times, want once, in place", n)
	}
	if len(e.clickup.Webhooks()) != 1 {
		t.Errorf("ClickUp holds %v, want one webhook", e.clickup.Webhooks())
	}
}

// TestM2ARegistrationTheTableRefusesLeavesNoWebhookAtClickUp. ClickUp has created the webhook by
// the time its row is written, so a row the table refuses must take the webhook with it: one left
// behind posts deliveries that no row records, and against this fake (as possibly against ClickUp)
// it also refuses the retry as a duplicate.
//
// The refusal is a CHECK added for the test, which refuses the row of this workspace and nothing
// else. A conflict on the registration id would not do: the id it collides on is one another row
// records, and the undo leaves such a webhook alone (TestAnUpdatedRowIsNotUndone).
func TestM2ARegistrationTheTableRefusesLeavesNoWebhookAtClickUp(t *testing.T) {
	t.Parallel()
	e := setupM2(t)
	conn, err := pgx.Connect(e.ctx, e.tdb.AdminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(e.ctx) }()
	if _, err := conn.Exec(e.ctx, `ALTER TABLE lawang.subscriptions ADD CONSTRAINT m2_refuses_this_workspace CHECK (resource <> '`+e.team+`')`); err != nil {
		t.Fatal(err)
	}
	e.mustCall(http.MethodPost, "/v1/connections", operator.CreateRequest{Provider: clickup.Key}, http.StatusCreated)
	status, _ := e.call(http.MethodPost, "/v1/connections/clickup/complete",
		operator.CompleteRequest{Credential: map[string]string{clickup.TokenField: m2ClickUpAuth}})
	if status < 400 {
		t.Fatalf("the completion answered %d with its row refused", status)
	}
	if hooks := e.clickup.Webhooks(); len(hooks) != 0 {
		t.Errorf("ClickUp holds %v, and no row records them", hooks)
	}
	if n := e.clickup.Count(http.MethodDelete, "/api/v2/webhook/wh-0001"); n != 1 {
		t.Errorf("the created webhook was deleted %d times, want once", n)
	}

	// Once the refusal is gone the retry completes, and ClickUp holds exactly the webhook a row
	// records.
	if _, err := conn.Exec(e.ctx, `ALTER TABLE lawang.subscriptions DROP CONSTRAINT m2_refuses_this_workspace`); err != nil {
		t.Fatal(err)
	}
	e.connect()
	hooks, rows := e.clickup.Webhooks(), e.rows()
	if len(hooks) != 1 || len(rows) != 1 || rows[0].External != hooks[0].ID {
		t.Errorf("after the retry ClickUp holds %v and the table %v, want one webhook its row records", hooks, rows)
	}
}

// TestM2AMistypedTokenLeavesTheConnectionWorking. Re-running "lawang connect" with a token ClickUp
// refuses is answered 400 and changes nothing: the vault keeps the token that works, so the
// connection can still be deleted, and deleting it still reaches ClickUp.
func TestM2AMistypedTokenLeavesTheConnectionWorking(t *testing.T) {
	t.Parallel()
	e := setupM2(t)
	e.connect()
	e.mustCall(http.MethodPost, "/v1/connections/clickup/complete",
		operator.CompleteRequest{Credential: map[string]string{clickup.TokenField: "pk_mistyped"}}, http.StatusBadRequest)
	e.mustCall(http.MethodDelete, "/v1/connections/clickup", nil, http.StatusOK)
	if hooks := e.clickup.Webhooks(); len(hooks) != 0 {
		t.Errorf("ClickUp still holds %v after the connection was deleted", hooks)
	}
}

// TestM2ADeliveryForTheRegisteredWebhookIsStored closes the loop the registrar exists for: the row
// it wrote carries the webhook id a delivery names and the secret ClickUp signs with, so a signed
// delivery is stored for the tenant and a forged one is not.
func TestM2ADeliveryForTheRegisteredWebhookIsStored(t *testing.T) {
	t.Parallel()
	e := setupM2(t)
	e.connect()
	hook := e.clickup.Webhooks()[0]
	body := bytes.ReplaceAll(fixture(t, "webhook_comment_posted.json"), []byte(fixtureWebhook(t)), []byte(hook.ID))

	post := func(signature string) int {
		req, err := http.NewRequestWithContext(e.ctx, http.MethodPost, e.server.URL+"/ingress/clickup", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(clickup.SignatureHeader, signature)
		resp, err := e.server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := post(sign([]byte("not the webhook secret"), body)); got != http.StatusUnauthorized {
		t.Errorf("a forged delivery: status %d, want 401", got)
	}
	if got := post(sign([]byte(hook.Secret), body)); got != http.StatusAccepted {
		t.Fatalf("the signed delivery: status %d, want 202", got)
	}
	conn, err := pgx.Connect(e.ctx, e.tdb.AdminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(e.ctx) }()
	var n int
	if err := conn.QueryRow(e.ctx, `SELECT count(*) FROM lawang.outbox WHERE tenant_id = $1`, m2Tenant.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d outbox rows for the tenant, want the one delivery", n)
	}
}

// TestM2NoTableContainsTokenMaterialAfterAFullConnect is M2's "no table contains token material
// (checked by a test that scans the database after a full connect)", from docs/roadmap.md.
//
// It looks for the two tokens a connect handles, in every column of every table: the ClickUp API
// token (sealed into vault_credentials) and the operator token (stored as its hash). The webhook
// signing secret is the control, and also the one known exception: it is in subscriptions.secret
// in the clear, on purpose and on the record (ADR 16 decision 6, ADR 17). A scan that did not find
// it would be a scan that cannot see, and its clean answer about the other two would mean nothing.
func TestM2NoTableContainsTokenMaterialAfterAFullConnect(t *testing.T) {
	t.Parallel()
	e := setupM2(t)
	e.connect()
	secret := e.clickup.Webhooks()[0].Secret

	conn, err := pgx.Connect(e.ctx, e.tdb.AdminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(e.ctx) }()
	rs, err := conn.Query(e.ctx, `SELECT table_name, column_name, data_type FROM information_schema.columns
		WHERE table_schema = 'lawang' ORDER BY table_name, column_name`)
	if err != nil {
		t.Fatal(err)
	}
	type column struct{ table, name, typ string }
	cols, err := pgx.CollectRows(rs, func(r pgx.CollectableRow) (column, error) {
		var c column
		return c, r.Scan(&c.table, &c.name, &c.typ)
	})
	if err != nil {
		t.Fatal(err)
	}
	found := func(needle string) []string {
		var where []string
		for _, c := range cols {
			table, name := pgx.Identifier{c.table}.Sanitize(), pgx.Identifier{c.name}.Sanitize()
			var q string
			switch c.typ {
			case "bytea":
				q = fmt.Sprintf("SELECT count(*) FROM lawang.%s WHERE position(convert_to($1, 'UTF8') in %s) > 0", table, name)
			case "text", "integer", "bigint", "boolean", "timestamp with time zone", "timestamp without time zone":
				q = fmt.Sprintf("SELECT count(*) FROM lawang.%s WHERE position($1 in %s::text) > 0", table, name)
			default:
				// A type this scan does not know how to search would be reported clean whatever it
				// held (internal/vault's scan says why at length), so it fails instead.
				t.Fatalf("lawang.%s.%s is of type %q, which this scan does not know how to search", c.table, c.name, c.typ)
			}
			var n int
			if err := conn.QueryRow(e.ctx, q, needle).Scan(&n); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			if n > 0 {
				where = append(where, c.table+"."+c.name)
			}
		}
		return where
	}
	if where := found(m2ClickUpAuth); len(where) != 0 {
		t.Errorf("the ClickUp API token is in %v", where)
	}
	if where := found(e.operator); len(where) != 0 {
		t.Errorf("the operator token is in %v", where)
	}
	if where := found(secret); len(where) != 1 || where[0] != "subscriptions.secret" {
		t.Errorf("the control: the webhook secret was found in %v, want subscriptions.secret alone "+
			"(the column ADR 16 decision 6 leaves plain); a scan that cannot find it cannot find anything", where)
	}
}
