package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/record"
	"github.com/gablooge/lawang/internal/sink"
	"github.com/gablooge/lawang/internal/tenancy"
)

const fixtures = "../provider/clickup/testdata"

func do(t *testing.T, h http.Handler, method, path, body string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://fake.test"+path, strings.NewReader(body))
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func auth(values ...string) http.Header {
	h := http.Header{}
	for _, v := range values {
		h.Add("Authorization", v)
	}
	return h
}

func newClickUp(t *testing.T) (*fakeClickUp, http.Handler) {
	t.Helper()
	f, err := newFakeClickUp(fixtures)
	if err != nil {
		t.Fatal(err)
	}
	ctl := f.control()
	if rec := do(t, ctl, http.MethodPost, "/accounts", `{"name":"a","token":"token-a","teams":["100"]}`, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /accounts: %d %s", rec.Code, rec.Body)
	}
	return f, ctl
}

func calls(t *testing.T, ctl http.Handler, name string) []string {
	t.Helper()
	rec := do(t, ctl, http.MethodGet, "/accounts/"+name+"/calls", "", nil)
	var out struct {
		Calls []string `json:"calls"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("calls: %v: %s", err, rec.Body)
	}
	return out.Calls
}

// TestTheFakeClickUpIsAsStrictAsTheSuitesFake. It answers the fixtures' task and its comments to a
// token it holds, and refuses, before anything else, a request without exactly one such token;
// then a near-miss path, another task and a method the provider does not use. Every request is
// counted under the account whose token made it, which is what the M1 suite counts.
func TestTheFakeClickUpIsAsStrictAsTheSuitesFake(t *testing.T) {
	t.Parallel()
	f, ctl := newClickUp(t)
	task, err := os.ReadFile(filepath.Join(fixtures, "api_task.json"))
	if err != nil {
		t.Fatal(err)
	}
	comments, err := os.ReadFile(filepath.Join(fixtures, "api_comments.json"))
	if err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string][]byte{f.taskPath: task, f.commentsPath: comments} {
		rec := do(t, f, http.MethodGet, path, "", auth("token-a"))
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) {
			t.Errorf("GET %s with the token: %d, want 200 and the fixture", path, rec.Code)
		}
		for name, h := range map[string]http.Header{
			"no token":      nil,
			"another token": auth("token-z"),
			"two headers":   auth("token-a", "token-a"),
		} {
			if rec := do(t, f, http.MethodGet, path, "", h); rec.Code != http.StatusUnauthorized {
				t.Errorf("GET %s with %s: %d, want 401", path, name, rec.Code)
			}
		}
		if rec := do(t, f, http.MethodPost, path, "{}", auth("token-a")); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d, want 405", path, rec.Code)
		}
	}
	for _, path := range []string{
		"/api/v2/task/0000", f.taskPath + "x", f.taskPath + "/", f.taskPath + "/attachment",
		f.commentsPath + "/x", f.commentsPath + "x", "/api/v2/task", "/api/v2/task/",
	} {
		if rec := do(t, f, http.MethodGet, path, "", auth("token-a")); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, rec.Code)
		}
		if rec := do(t, f, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with no token: %d, want 401 before the 404", path, rec.Code)
		}
	}

	// The registration endpoints are clickuptest's: the account sees its own workspace.
	rec := do(t, f, http.MethodGet, "/api/v2/team", "", auth("token-a"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"100"`) {
		t.Errorf("GET /api/v2/team: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, f, http.MethodPost, "/api/v2/team/100/webhook",
		`{"endpoint":"http://serve:8080/ingress/clickup","events":["taskCommentPosted"]}`, auth("token-a"))
	if rec.Code != http.StatusOK {
		t.Fatalf("create a webhook: %d %s", rec.Code, rec.Body)
	}
	listed := do(t, ctl, http.MethodGet, "/webhooks", "", nil)
	var hooks struct {
		Webhooks []webhook `json:"webhooks"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &hooks); err != nil || len(hooks.Webhooks) != 1 ||
		hooks.Webhooks[0].Secret == "" || hooks.Webhooks[0].Team != "100" {
		t.Errorf("GET /webhooks: %s", listed.Body)
	}

	got := calls(t, ctl, "a")
	if !slices.Contains(got, "GET "+f.taskPath) || !slices.Contains(got, "GET "+f.commentsPath) || !slices.Contains(got, "POST /api/v2/team/100/webhook") {
		t.Errorf("account a's calls are %v", got)
	}
	for _, c := range calls(t, ctl, unattributed) {
		if !strings.HasPrefix(c, "GET ") && !strings.HasPrefix(c, "POST ") {
			t.Errorf("an unattributed call %q", c)
		}
	}
	if len(calls(t, ctl, unattributed)) == 0 {
		t.Error("the requests with no token or another token were not counted anywhere")
	}
}

// TestTheFakeClickUpsControlRefusesAnIncompleteAccount. A test that forgets a field must find out
// at once, not when its token is refused later.
func TestTheFakeClickUpsControlRefusesAnIncompleteAccount(t *testing.T) {
	t.Parallel()
	_, ctl := newClickUp(t)
	for _, body := range []string{
		`{"name":"b","token":"token-b"}`, `{"name":"","token":"token-b","teams":["1"]}`,
		`{"name":"b","token":"","teams":["1"]}`, `{"name":"_unattributed","token":"t","teams":["1"]}`, `{"name":"b","token":"t","teams":["1"],"x":1}`, `{`,
	} {
		if rec := do(t, ctl, http.MethodPost, "/accounts", body, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("POST /accounts %s: %d, want 400", body, rec.Code)
		}
	}
	if rec := do(t, ctl, http.MethodPost, "/accounts", `{"name":"a","token":"token-other","teams":["1"]}`, nil); rec.Code != http.StatusConflict {
		t.Errorf("a name that is another token's: %d, want 409", rec.Code)
	}
}

func TestNewFakeClickUpNeedsTheFixtures(t *testing.T) {
	t.Parallel()
	if _, err := newFakeClickUp(t.TempDir()); err == nil {
		t.Error("an empty directory was accepted as the fixtures")
	}
}

// --- the stub sink ---

const theTenant = tenancy.ID("t_sink")

func newSink(t *testing.T) (*httptest.Server, http.Handler) {
	t.Helper()
	s, err := newStubSink()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	ctl := s.control()
	if rec := do(t, ctl, http.MethodPost, "/tenants", `{"tenant":"t_sink","token":"sink-token"}`, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /tenants: %d %s", rec.Code, rec.Body)
	}
	return srv, ctl
}

func httpSink(t *testing.T, endpoint, token string) *sink.HTTP {
	t.Helper()
	s, err := sink.NewHTTP(sink.HTTPConfig{
		Endpoint: endpoint,
		Token:    func(context.Context, tenancy.ID) (string, error) { return token, nil },
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func rec(t *testing.T, tenant tenancy.ID, title string) record.Record {
	t.Helper()
	scope, err := record.ScopeID("clickup", "list", "901")
	if err != nil {
		t.Fatal(err)
	}
	r := record.Record{
		Op: record.OpUpsert, Kind: record.KindTask, ExternalID: "clickup:task:86a1", Version: "1",
		OccurredAt: time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC), Title: title, Text: "x",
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

func state(t *testing.T, ctl http.Handler) sinkState {
	t.Helper()
	r := do(t, ctl, http.MethodGet, "/tenants/"+theTenant.String(), "", nil)
	var st sinkState
	if err := json.Unmarshal(r.Body.Bytes(), &st); err != nil {
		t.Fatalf("state: %v: %s", err, r.Body)
	}
	return st
}

// TestTheStubSinkSpeaksTheWireProtocolAndIsStrict. Driven by the real http sink, so what is proven
// is that the drain's sink and this receiver agree: records land under the tenant of the token, a
// repeat with other content is refused per record, and an unknown token halts.
func TestTheStubSinkSpeaksTheWireProtocolAndIsStrict(t *testing.T) {
	t.Parallel()
	srv, ctl := newSink(t)
	ctx := context.Background()
	good := httpSink(t, srv.URL+recordsPath, "sink-token")

	first := rec(t, theTenant, "first")
	res, err := good.Deliver(ctx, theTenant, []record.Record{first})
	if err != nil || len(res.Rejected) != 0 {
		t.Fatalf("Deliver: %+v, %v", res, err)
	}
	// The same id with other content: ADR 4 decision 7's promise, held by the strict stub.
	changed := first
	changed.Title = "changed"
	res, err = good.Deliver(ctx, theTenant, []record.Record{changed})
	if err != nil || len(res.Rejected) != 1 || res.Rejected[0].ID != first.ID {
		t.Errorf("a repeat with other content: %+v, %v, want one rejection", res, err)
	}
	st := state(t, ctl)
	if st.Calls != 2 || len(st.Batches) != 2 || st.Batches[0][0] != first.ID || len(st.Documents) != 1 ||
		len(st.Rejected) != 1 || st.Rejected[0].Code != "repeat_differs" {
		t.Errorf("the state is %+v", st)
	}

	_, err = httpSink(t, srv.URL+recordsPath, "nobodys-token").Deliver(ctx, theTenant, []record.Record{first})
	var f *sink.Fault
	if !errors.As(err, &f) || f.Action != sink.ActionHalt {
		t.Errorf("an unknown token: %v, want a halting Fault", err)
	}
	if st := state(t, ctl); st.Calls != 2 {
		t.Errorf("a request with an unknown token was counted for the tenant: %d calls", st.Calls)
	}
}

// TestTheStubSinkRefusesWhatIsNotTheProtocol. Each refusal is a status the http sink halts on
// (or, for 426, the version one), so a sender that drifts from the protocol stalls rather than
// having its records taken.
func TestTheStubSinkRefusesWhatIsNotTheProtocol(t *testing.T) {
	t.Parallel()
	srv, ctl := newSink(t)
	h := srv.Config.Handler
	jsonAuth := auth("Bearer sink-token")
	jsonAuth.Set("Content-Type", "application/json")
	for _, tc := range []struct {
		name, method, path, body string
		header                   http.Header
		want                     int
	}{
		{"another path", http.MethodPost, "/records/x", `{"v":1,"records":[]}`, jsonAuth, 404},
		{"GET", http.MethodGet, recordsPath, "", jsonAuth, 405},
		{"no token", http.MethodPost, recordsPath, `{"v":1,"records":[]}`, http.Header{"Content-Type": {"application/json"}}, 401},
		{"another scheme", http.MethodPost, recordsPath, `{"v":1,"records":[]}`, http.Header{"Content-Type": {"application/json"}, "Authorization": {"Basic sink-token"}}, 401},
		{"two tokens", http.MethodPost, recordsPath, `{"v":1,"records":[]}`, http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer sink-token", "Bearer sink-token"}}, 401},
		{"not JSON", http.MethodPost, recordsPath, `{"v":1,"records":[]}`, auth("Bearer sink-token"), 415},
		{"version 2", http.MethodPost, recordsPath, `{"v":2,"records":[]}`, jsonAuth, 426},
		{"a third member", http.MethodPost, recordsPath, `{"v":1,"records":[],"memberships":[]}`, jsonAuth, 400},
		{"null records", http.MethodPost, recordsPath, `{"v":1,"records":null}`, jsonAuth, 400},
		{"no records", http.MethodPost, recordsPath, `{"v":1,"x":[]}`, jsonAuth, 400},
		{"a record with no id", http.MethodPost, recordsPath, `{"v":1,"records":[{"format":"lawang.record/v1"}]}`, jsonAuth, 400},
		{"trailing data", http.MethodPost, recordsPath, `{"v":1,"records":[]} {}`, jsonAuth, 400},
	} {
		if rec := do(t, h, tc.method, tc.path, tc.body, tc.header); rec.Code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
	if rec := do(t, h, http.MethodPost, recordsPath, `{"v":1,"records":[]}`, jsonAuth); rec.Code != http.StatusOK {
		t.Errorf("the control, an empty batch: %d, want 200", rec.Code)
	}
	// The scheme is checked, and not only the lookup: a token that happens to read like another
	// scheme's header value is still refused without "Bearer ".
	if rec := do(t, ctl, http.MethodPost, "/tenants", `{"tenant":"t_sink","token":"Basic odd-token"}`, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /tenants: %d", rec.Code)
	}
	odd := http.Header{"Content-Type": {"application/json"}, "Authorization": {"Basic odd-token"}}
	if rec := do(t, h, http.MethodPost, recordsPath, `{"v":1,"records":[]}`, odd); rec.Code != http.StatusUnauthorized {
		t.Errorf("a token sent without the Bearer scheme: %d, want 401", rec.Code)
	}
}

// TestAHeldRequestIsDroppedUnanswered. What the M1 crash test needs: the request reaches the
// receiver and is counted, nothing of it lands, and the sender sees a request that never came
// back, which the http sink retries and never reads as delivered.
func TestAHeldRequestIsDroppedUnanswered(t *testing.T) {
	t.Parallel()
	srv, ctl := newSink(t)
	if rec := do(t, ctl, http.MethodPost, "/tenants/t_sink/release", "", nil); rec.Code != http.StatusConflict {
		t.Errorf("release with nothing held: %d, want 409", rec.Code)
	}
	if rec := do(t, ctl, http.MethodPost, "/tenants/t_sink/hold", "", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("hold: %d", rec.Code)
	}
	if rec := do(t, ctl, http.MethodPost, "/tenants/t_sink/release", "", nil); rec.Code != http.StatusConflict {
		t.Errorf("release before any request came: %d, want 409", rec.Code)
	}
	snk := httpSink(t, srv.URL+recordsPath, "sink-token")
	done := make(chan error, 1)
	go func() {
		_, err := snk.Deliver(context.Background(), theTenant, []record.Record{rec(t, theTenant, "held")})
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for state(t, ctl).Calls != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the held request never arrived")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("the held request was answered before its release: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if rec := do(t, ctl, http.MethodPost, "/tenants/t_sink/release", "", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("release: %d", rec.Code)
	}
	var f *sink.Fault
	if err := <-done; !errors.As(err, &f) || f.Action != sink.ActionRetry {
		t.Errorf("the dropped request: %v, want a retrying Fault", err)
	}
	if st := state(t, ctl); len(st.Documents) != 0 || len(st.Batches) != 1 {
		t.Errorf("after the drop the state is %+v, want the batch counted and nothing held", st)
	}
	// Only the next request was held.
	if _, err := snk.Deliver(context.Background(), theTenant, []record.Record{rec(t, theTenant, "held")}); err != nil {
		t.Errorf("the request after the held one: %v", err)
	}
}

func TestTheStubSinksControlRefusesWhatIsNotATenant(t *testing.T) {
	t.Parallel()
	_, ctl := newSink(t)
	for _, body := range []string{`{"tenant":"","token":"x"}`, `{"tenant":"t/x","token":"x"}`, `{"tenant":"t_ok","token":""}`, `{`} {
		if rec := do(t, ctl, http.MethodPost, "/tenants", body, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("POST /tenants %s: %d, want 400", body, rec.Code)
		}
	}
	if rec := do(t, ctl, http.MethodPost, "/tenants", `{"tenant":"t_other","token":"sink-token"}`, nil); rec.Code != http.StatusConflict {
		t.Errorf("another tenant's token: %d, want 409", rec.Code)
	}
}

func TestRunRefusesAnUnknownFake(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"clickup"}, {"sink", "x"}, {"other"}} {
		if err := run(context.Background(), args, nil); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("run(%v) = %v, want the usage", args, err)
		}
	}
}
