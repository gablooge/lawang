package operator_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The controls for checkAgainstSpec (openapi_test.go) and for its wiring into env.serve.

// validConnection is a Connection the spec takes.
const validConnection = `{"provider":"fakereg","state":"pending","created_at":"2026-11-29T09:00:00Z",` +
	`"updated_at":"2026-11-29T09:00:00Z","subscriptions":[]}`

// TestEveryAnswerIsCheckedAgainstTheSpec is the control for checkAgainstSpec: an answer the spec
// does not allow is reported, so the silence of every other test means something. The first case
// is the control of the control: an answer the spec does allow is not reported.
func TestEveryAnswerIsCheckedAgainstTheSpec(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		method, target string
		reqBody        string
		r              response
		reported       bool
	}{
		{"an answer the spec allows", http.MethodPost, "/v1/connections", `{"provider":"fakereg"}`,
			response{status: http.StatusCreated, body: []byte(validConnection)}, false},
		{"a status the spec does not list", http.MethodGet, "/v1/health", "",
			response{status: http.StatusTeapot, body: []byte(`{"error":"x"}`)}, true},
		{"a field the schema does not have", http.MethodGet, "/v1/health", "",
			response{status: http.StatusOK, body: []byte(`{"status":"ok","tenant":"t","secret":"x"}`)}, true},
		{"a 401 without its challenge", http.MethodGet, "/v1/connections", "",
			response{status: http.StatusUnauthorized, header: http.Header{}, body: []byte(`{"error":"x"}`)}, true},
		{"the rest of /v1 answering 200", http.MethodGet, "/v1/nothing", "",
			response{status: http.StatusOK, body: []byte(`{"error":"x"}`)}, true},
		{"a success for a body the request schema refuses", http.MethodPost, "/v1/connections", `{"provider":"No-Such"}`,
			response{status: http.StatusCreated, body: []byte(validConnection)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := &recordingTB{TB: t}
			checkAgainstSpec(rec, tc.method, tc.target, []byte(tc.reqBody), tc.r)
			if rec.failed != tc.reported {
				t.Errorf("reported %v, want %v", rec.failed, tc.reported)
			}
		})
	}
}

// TestEveryRequestATestSendsIsCheckedAgainstTheSpec is the control for the wiring: an answer the
// spec does not allow, served through env.do and through env.serve, is reported. Without it,
// removing the check from env.serve would leave every other test green.
func TestEveryRequestATestSendsIsCheckedAgainstTheSpec(t *testing.T) {
	t.Parallel()
	teapot := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(`{"error":"x"}`))
	})
	rec := &recordingTB{TB: t}
	e := &env{t: rec, ctx: context.Background(), handler: teapot}
	e.do("", http.MethodGet, "/v1/health", nil)
	if !rec.failed {
		t.Error("env.do served a 418 the spec does not list, and nothing was reported")
	}
	rec.failed = false
	e.serve(teapot, httptest.NewRequest(http.MethodGet, "http://lawang.test/v1/providers", nil), nil)
	if !rec.failed {
		t.Error("env.serve served a 418 the spec does not list, and nothing was reported")
	}
}

// recordingTB records a failure instead of failing, for the controls above.
type recordingTB struct {
	testing.TB
	failed bool
}

func (r *recordingTB) Errorf(string, ...any) { r.failed = true }
func (r *recordingTB) Helper()               {}
