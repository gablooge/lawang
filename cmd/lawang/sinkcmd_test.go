package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/operator"
)

const (
	sinkEndpointMarker = "https://receiver.example.test/records?key=sink-endpoint-marker-44a1"
	sinkTokenMarker    = "sink-token-marker-c09d"
)

// fakeSinkAPI is a strict stand-in for PUT /v1/sink: it refuses a request without the operator
// token, takes exactly the body the command sends, and records it.
type fakeSinkAPI struct {
	mu      sync.Mutex
	paths   []string
	got     operator.SinkRequest
	status  int
	message string
}

func (f *fakeSinkAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer "+connectOperatorToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method+" "+r.URL.Path != "PUT /v1/sink" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&f.got) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": f.message})
		return
	}
	_ = json.NewEncoder(w).Encode(operator.Sink{Kind: "http", Origin: "https://receiver.example.test"})
}

func sinkEnv(apiURL string, extra map[string]string) func(string) string {
	base := map[string]string{envSinkEndpoint: sinkEndpointMarker, envSinkToken: sinkTokenMarker}
	return func(k string) string {
		switch k {
		case envAPIURL:
			return apiURL
		case envOperatorToken:
			return connectOperatorToken
		}
		if v, ok := extra[k]; ok {
			return v
		}
		return base[k]
	}
}

func runSink(t *testing.T, getenv func(string) string, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	code := run(ctx, append([]string{"sink"}, args...), getenv, &out, &errOut)
	for _, marker := range []string{connectOperatorToken, sinkTokenMarker, "sink-endpoint-marker"} {
		if strings.Contains(out.String()+errOut.String(), marker) {
			t.Errorf("the output carries a secret: %s%s", out.String(), errOut.String())
		}
	}
	return code, out.String(), errOut.String()
}

func TestSinkPutsTheEnvironmentsSink(t *testing.T) {
	t.Parallel()
	api := &fakeSinkAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	code, out, errOut := runSink(t, sinkEnv(srv.URL, nil))
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if strings.Join(api.paths, ", ") != "PUT /v1/sink" {
		t.Errorf("requests %v, want one PUT /v1/sink", api.paths)
	}
	if api.got.Endpoint != sinkEndpointMarker || api.got.Token != sinkTokenMarker {
		t.Error("the request did not carry the endpoint and token from the environment")
	}
	if out != "sink configured: http at https://receiver.example.test\n" {
		t.Errorf("stdout = %q", out)
	}
}

func TestSinkSaysWhatTheAPIRefused(t *testing.T) {
	t.Parallel()
	api := &fakeSinkAPI{status: http.StatusBadRequest, message: "tenantsink: invalid sink configuration: endpoint must be https"}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	code, out, errOut := runSink(t, sinkEnv(srv.URL, nil))
	if code != 1 || out != "" || !strings.Contains(errOut, "status 400") || !strings.Contains(errOut, "must be https") {
		t.Errorf("exit = %d, stdout %q, stderr %q; want 1, nothing, and the API's message", code, out, errOut)
	}
}

func TestSinkDoesNotFollowARedirect(t *testing.T) {
	t.Parallel()
	elsewhere := &fakeSinkAPI{}
	other := httptest.NewServer(elsewhere)
	t.Cleanup(other.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	if code, _, _ := runSink(t, sinkEnv(redirect.URL, nil)); code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	elsewhere.mu.Lock()
	defer elsewhere.mu.Unlock()
	if len(elsewhere.paths) != 0 {
		t.Errorf("the redirect was followed, carrying the tokens to %v", elsewhere.paths)
	}
}

func TestSinkRefusesItsConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		getenv func(string) string
		args   []string
		code   int
		says   string
	}{
		{"an argument", sinkEnv("https://lawang.example.com", nil), []string{sinkTokenMarker}, 2, "sink takes no arguments"},
		{"no API URL", sinkEnv("", nil), nil, 1, envAPIURL + " is not set"},
		{"http to another machine", sinkEnv("http://lawang.example.com", nil), nil, 1, "loopback"},
		{"no endpoint", sinkEnv("https://lawang.example.com", map[string]string{envSinkEndpoint: ""}), nil, 1, envSinkEndpoint + " is not set"},
		{"no token", sinkEnv("https://lawang.example.com", map[string]string{envSinkToken: ""}), nil, 1, envSinkToken + " is not set"},
		{"no operator token", func(k string) string {
			if k == envOperatorToken {
				return ""
			}
			return sinkEnv("https://lawang.example.com", nil)(k)
		}, nil, 1, envOperatorToken + " is not set"},
		{"an API that is not there", sinkEnv("http://127.0.0.1:1", nil), nil, 1, "could not be reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, out, errOut := runSink(t, tc.getenv, tc.args...)
			if code != tc.code || !strings.Contains(errOut, tc.says) || out != "" {
				t.Errorf("exit = %d, stdout %q, stderr %.200q; want %d saying %q", code, out, errOut, tc.code, tc.says)
			}
		})
	}
}
