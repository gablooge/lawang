package operator_test

import (
	"net/http"
	"testing"
)

// TestTheSpecPromisesTheSinkIsNeverEchoed. The API's answers are held to the spec, but a spec that
// is looser than the API accepts every correct answer too, so the promise itself is pinned here:
// what the spec lets GET and PUT /v1/sink answer has no room for the token, and the origin has no
// room for the endpoint's path or query, where a receiver may carry its key.
func TestTheSpecPromisesTheSinkIsNeverEchoed(t *testing.T) {
	t.Parallel()
	s := spec(t)
	for _, pattern := range []string{"GET /v1/sink", "PUT /v1/sink"} {
		op := s.ops[pattern]
		if op == nil {
			t.Fatalf("the spec has no %s", pattern)
		}
		ok := op.responses[http.StatusOK].schema
		if err := validateJSON(ok, []byte(`{"kind":"http","origin":"https://receiver.example.com:8443"}`)); err != nil {
			t.Errorf("%s: the spec refuses the answer the API gives: %v", pattern, err)
		}
		for _, body := range []string{
			`{"kind":"http","origin":"https://receiver.example.com","token":"sink_x"}`,
			`{"kind":"http","origin":"https://receiver.example.com","endpoint":"https://receiver.example.com/records"}`,
			`{"kind":"http","origin":"https://receiver.example.com/records"}`,
			`{"kind":"http","origin":"https://receiver.example.com?key=x"}`,
			`{"kind":"stub","origin":"https://receiver.example.com"}`,
		} {
			if validateJSON(ok, []byte(body)) == nil {
				t.Errorf("%s: the spec lets the API answer %s", pattern, body)
			}
		}
	}
}
