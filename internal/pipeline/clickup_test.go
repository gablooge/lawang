package pipeline_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gablooge/lawang/internal/pipeline"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/tenancy"
)

type clickupToken struct{}

func (clickupToken) Token(_ context.Context, t tenancy.ID) (string, error) {
	if t == "" {
		return "", errors.New("no tenant")
	}
	return "pk_placeholder", nil
}

// TestAClickUpRateLimitIsRetriedLikeAnyOtherFailure is ADR 18 decision 9 for ClickUp, through the
// real pipeline: ClickUp's own 429 carries provider.ErrRateLimited, as Slack's does, and what the
// pipeline does with it is what it did before the 429 carried it. ClickUp is not a Degrader, so a
// 429 and an outage are both a retryable failure, neither is a dead letter, and only the 429 says
// it was a rate limit.
func TestAClickUpRateLimitIsRetriedLikeAnyOtherFailure(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile("../provider/clickup/testdata/webhook_task_updated.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		status      int
		rateLimited bool
	}{
		{"clickup's own rate limit", http.StatusTooManyRequests, true},
		{"the control, an outage", http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(srv.Close)
			prov, err := clickup.New(clickup.Options{Tokens: clickupToken{}, BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := any(prov).(provider.Degrader); ok {
				t.Fatal("ClickUp is a Degrader now: this test's premise, that a rate limit changes nothing for it, needs rethinking")
			}
			p := newPipeline(t, pipeline.Options{}, prov)
			n, err := p.Normalize(context.Background(), pipeline.Delivery{
				Tenant: tenantA, Provider: clickup.Key, ID: "01JDELIVERY0000000000000000", Body: body,
			})
			if err == nil {
				t.Fatalf("a %d was normalized into %d records", tc.status, len(pipeline.RecordsOf(n)))
			}
			if errors.Is(err, pipeline.ErrDeadLetter) {
				t.Fatalf("a %d is a dead letter, not a retry: %v", tc.status, err)
			}
			if !errors.Is(err, clickup.ErrAPI) {
				t.Fatalf("a %d: %v, want clickup.ErrAPI", tc.status, err)
			}
			if got := errors.Is(err, provider.ErrRateLimited); got != tc.rateLimited {
				t.Fatalf("a %d: %v carries provider.ErrRateLimited = %t, want %t", tc.status, err, got, tc.rateLimited)
			}
			if n.Degraded != 0 || len(pipeline.RecordsOf(n)) != 0 {
				t.Fatalf("a %d degraded %d records and kept %d", tc.status, n.Degraded, len(pipeline.RecordsOf(n)))
			}
		})
	}
}
