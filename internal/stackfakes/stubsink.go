package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/gablooge/lawang/internal/record"
	"github.com/gablooge/lawang/internal/sink"
	"github.com/gablooge/lawang/internal/tenancy"
)

// recordsPath is the one path the stub sink takes records on.
const recordsPath = "/records"

// maxRequestBytes bounds a request. It is above sink.DefaultMaxRequestBytes, which is the most the
// http sink sends in one request, so that a request the sink considers well within bounds is never
// refused here for its size.
const maxRequestBytes = sink.DefaultMaxRequestBytes + 1<<20

// stubSink is the strict stub sink of internal/sink behind the http sink's wire protocol v1.
//
// What it refuses, in the order it looks:
//
//	a path other than /records                      404
//	a method other than POST                        405
//	no Authorization, two, another scheme, or a
//	token no tenant was registered with             401, which halts the drain (architecture 11)
//	a Content-Type other than application/json      415
//	a body over maxRequestBytes                     413
//	a body that is not {"v":1,"records":[...]}     400, and 426 for a "v" that is not 1
//	a record with no readable id                    400: nothing can be said about which one
//
// and then each record goes through sink.Stub.Accept, and one it refuses is in the answer's
// "rejected" list with the stub's own code.
type stubSink struct {
	stub *sink.Stub

	mu      sync.Mutex
	tokens  map[string]tenancy.ID
	tenants map[tenancy.ID]*sinkTenant
}

// sinkTenant is what the stub sink knows about one tenant's deliveries, besides the documents the
// stub holds.
type sinkTenant struct {
	calls    int
	batches  [][]string
	rejected []rejection
	// hold arms the next request to be held and then dropped; held is closed by the test's
	// release, and dropped is closed once the held request's connection is gone. acceptFirst
	// says whether the held request's records are stored before it is held.
	hold, acceptFirst bool
	held, dropped     chan struct{}
}

type rejection struct {
	ID   string `json:"id"`
	Code string `json:"code"`
}

func newStubSink() (*stubSink, error) {
	stub, err := sink.NewStub(sink.StubConfig{})
	if err != nil {
		return nil, err
	}
	return &stubSink{stub: stub, tokens: map[string]tenancy.ID{}, tenants: map[tenancy.ID]*sinkTenant{}}, nil
}

// tenantOf is the tenant of a request's bearer token, or false.
func (s *stubSink) tenantOf(r *http.Request) (tenancy.ID, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	token, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok || token == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[token]
	return t, ok
}

func (s *stubSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != recordsPath {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	t, ok := s.tenantOf(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="stub-sink"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		http.Error(w, "the body must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := readAllLimited(r.Body, maxRequestBytes)
	if err != nil {
		http.Error(w, "the body is too large", http.StatusRequestEntityTooLarge)
		return
	}
	docs, status := parseRequest(body)
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	ids := make([]string, 0, len(docs))
	for _, d := range docs {
		var head struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(d, &head) != nil || head.ID == "" {
			http.Error(w, "a record has no id", http.StatusBadRequest)
			return
		}
		ids = append(ids, head.ID)
	}

	s.mu.Lock()
	st := s.tenant(t)
	st.calls++
	st.batches = append(st.batches, ids)
	hold, acceptFirst := st.hold, st.acceptFirst
	held, dropped := st.held, st.dropped
	st.hold, st.acceptFirst = false, false
	s.mu.Unlock()

	if hold {
		// Held, and then dropped unanswered: what the drain sees of a worker killed between its
		// two commits is a request that never came back. Either nothing of it landed, or (with
		// acceptFirst) all of it did and only the answer was lost, which is the crash after the
		// receiver stored the batch and before the worker recorded it.
		if acceptFirst {
			s.accept(t, st, docs, ids)
		}
		select {
		case <-held:
		case <-r.Context().Done():
		}
		defer close(dropped)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		panic(http.ErrAbortHandler)
	}

	refused := s.accept(t, st, docs, ids)
	if len(refused) == 0 {
		// An empty 2xx: every record was taken.
		w.WriteHeader(http.StatusOK)
		return
	}
	writeJSON(w, map[string][]rejection{"rejected": refused})
}

// accept hands each document to the stub and records, and returns, the ones it refused.
func (s *stubSink) accept(t tenancy.ID, st *sinkTenant, docs []json.RawMessage, ids []string) []rejection {
	var refused []rejection
	for i, d := range docs {
		if err := s.stub.Accept(t, d); err != nil {
			refused = append(refused, rejection{ID: ids[i], Code: stubCode(err)})
		}
	}
	s.mu.Lock()
	st.rejected = append(st.rejected, refused...)
	s.mu.Unlock()
	return refused
}

// parseRequest reads {"v":1,"records":[...]}, exactly those two members, and returns the record
// documents, or the status a malformed request is answered with.
func parseRequest(body []byte) ([]json.RawMessage, int) {
	var members map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&members); err != nil || dec.More() || len(members) != 2 {
		return nil, http.StatusBadRequest
	}
	rawV, okV := members["v"]
	rawRecords, okR := members["records"]
	if !okV || !okR {
		return nil, http.StatusBadRequest
	}
	var v int
	if err := json.Unmarshal(rawV, &v); err != nil {
		return nil, http.StatusBadRequest
	}
	if v != sink.ProtocolVersion {
		return nil, http.StatusUpgradeRequired
	}
	var docs []json.RawMessage
	if err := json.Unmarshal(rawRecords, &docs); err != nil || docs == nil {
		return nil, http.StatusBadRequest
	}
	return docs, 0
}

// stubCode is the code a refused record is reported with. The stub's own sentinels, and the
// format's.
func stubCode(err error) string {
	switch {
	case errors.Is(err, sink.ErrTooLarge):
		return "too_large"
	case errors.Is(err, sink.ErrRepeatDiffers):
		return "repeat_differs"
	case errors.Is(err, sink.ErrSupersedeCycle):
		return "supersede_cycle"
	case errors.Is(err, record.ErrInvalid):
		return "invalid_record"
	default:
		return "refused"
	}
}

// tenant returns t's state, creating it. The caller holds s.mu.
func (s *stubSink) tenant(t tenancy.ID) *sinkTenant {
	st := s.tenants[t]
	if st == nil {
		st = &sinkTenant{}
		s.tenants[t] = st
	}
	return st
}

// sinkTenantBody is the body of POST /tenants.
type sinkTenantBody struct {
	Tenant string `json:"tenant"`
	Token  string `json:"token"` //nolint:gosec // G117: a test tenant's sink token, made up by the test
}

// sinkState is what GET /tenants/{tenant} answers.
type sinkState struct {
	Calls     int               `json:"calls"`
	Batches   [][]string        `json:"batches"`
	Rejected  []rejection       `json:"rejected"`
	Documents []json.RawMessage `json:"documents"`
}

// control is the port a test sets the stub sink up and reads it back on:
//
//	POST /tenants                     {"tenant":..., "token":...}: the token that tenant's sink sends, 204
//	GET  /tenants/{tenant}            the calls, the batches' record ids, the refusals, the documents
//	POST /tenants/{tenant}/hold       holds the tenant's next request, 204; with ?after=accept its
//	                                  records are stored first, and only the answer is lost
//	POST /tenants/{tenant}/release    lets the held request go, unanswered; 204 once its connection is closed
func (s *stubSink) control() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tenants", func(w http.ResponseWriter, r *http.Request) {
		var b sinkTenantBody
		if err := decodeStrict(r, &b); err != nil || b.Token == "" {
			http.Error(w, "a tenant needs an id and a token", http.StatusBadRequest)
			return
		}
		t, err := tenancy.Parse(b.Tenant)
		if err != nil {
			http.Error(w, "not a tenant id", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if other, taken := s.tokens[b.Token]; taken && other != t {
			http.Error(w, "that token is another tenant's", http.StatusConflict)
			return
		}
		s.tokens[b.Token] = t
		s.tenant(t)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /tenants/{tenant}", func(w http.ResponseWriter, r *http.Request) {
		t, err := tenancy.Parse(r.PathValue("tenant"))
		if err != nil {
			http.Error(w, "not a tenant id", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		st := s.tenant(t)
		out := sinkState{Calls: st.calls, Batches: [][]string{}, Rejected: slices.Clone(st.rejected), Documents: []json.RawMessage{}}
		for _, b := range st.batches {
			out.Batches = append(out.Batches, slices.Clone(b))
		}
		s.mu.Unlock()
		if out.Rejected == nil {
			out.Rejected = []rejection{}
		}
		for _, d := range s.stub.Documents(t) {
			out.Documents = append(out.Documents, d)
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("POST /tenants/{tenant}/hold", func(w http.ResponseWriter, r *http.Request) {
		t, err := tenancy.Parse(r.PathValue("tenant"))
		if err != nil {
			http.Error(w, "not a tenant id", http.StatusBadRequest)
			return
		}
		var acceptFirst bool
		switch r.URL.RawQuery {
		case "":
		case "after=accept":
			acceptFirst = true
		default:
			http.Error(w, "the only option is after=accept", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		st := s.tenant(t)
		st.hold, st.acceptFirst, st.held, st.dropped = true, acceptFirst, make(chan struct{}), make(chan struct{})
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /tenants/{tenant}/release", func(w http.ResponseWriter, r *http.Request) {
		t, err := tenancy.Parse(r.PathValue("tenant"))
		if err != nil {
			http.Error(w, "not a tenant id", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		st := s.tenant(t)
		held, dropped := st.held, st.dropped
		if held == nil || st.hold {
			s.mu.Unlock()
			// Nothing is held: either no hold was asked for, or no request has come to take it.
			http.Error(w, "no request of this tenant is held", http.StatusConflict)
			return
		}
		st.held, st.dropped = nil, nil
		s.mu.Unlock()
		close(held)
		select {
		case <-dropped:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	})
	return mux
}
