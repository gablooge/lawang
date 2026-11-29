package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gablooge/lawang/internal/pipeline"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/tenancy"
)

// The Slack provider through the real pipeline: its normalizer's output read by the real masker,
// and its rate-limit refusals by the real degrade rule. Every id, name, address and number here is
// a placeholder.

type slackToken struct{}

func (slackToken) Token(_ context.Context, t tenancy.ID) (string, error) {
	if t == "" {
		return "", errors.New("no tenant")
	}
	return "xoxb-placeholder", nil
}

// slackAPI answers users.info about whoever it is asked about, or every request with status when
// status is not zero.
func slackAPI(t *testing.T, status *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s := status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		if r.URL.Path != "/api/users.info" || r.Header.Get("Authorization") != "Bearer xoxb-placeholder" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		out, err := json.Marshal(map[string]any{"ok": true, "user": map[string]any{
			"id": r.URL.Query().Get("user"), "name": "placeholder-handle",
			"profile": map[string]string{"display_name": "Placeholder Display"},
		}})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/api"
}

func newSlack(t *testing.T, status *atomic.Int32) *slack.Provider {
	t.Helper()
	p, err := slack.New(slack.Options{Tokens: slackToken{}, BaseURL: slackAPI(t, status)})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// slackMessage is one channel message event whose text is text, as Slack's wire form spells it.
func slackMessage(t *testing.T, text string) []byte {
	t.Helper()
	quoted, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(`{"type":"event_callback","team_id":"T0PLACEHOLD","api_app_id":"A0PLACEHOLD","event":` +
		`{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":` + string(quoted) + `,` +
		`"ts":"1752064245.000200","event_ts":"1752064245.000200","channel_type":"channel"}}`)
}

func normalizeSlack(t *testing.T, p *pipeline.Pipeline, body []byte) (pipeline.Normalized, error) {
	t.Helper()
	return p.Normalize(context.Background(), pipeline.Delivery{
		Tenant: tenantA, Provider: slack.Key, ID: "01JDELIVERY0000000000000000", Body: body,
	})
}

// TestSlacksLinksAreMaskedOnceUnwrapped is the claim ADR 18 decision 7 makes, proved through the
// masker rather than at the normalizer's output: an address or a number that Slack's mrkdwn hid
// in a link target, an escape or a bare telephone link reaches the sink as a placeholder, and the
// one spelling the masker cannot recognize (a bare national number) never reaches it at all.
func TestSlacksLinksAreMaskedOnceUnwrapped(t *testing.T) {
	t.Parallel()
	var status atomic.Int32
	e := setup(t, pipeline.Options{}, newSlack(t, &status))
	text := "Call <tel:5550101234|555-010-1234> or <tel:+15550109876>, " +
		"write to <mailto:ben@example.com|ben@example.com> or &lt;ana@example.com&gt;, " +
		"not <tel:5550104321>."

	n, err := normalizeSlack(t, e.p, slackMessage(t, text))
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	out, err := e.prepare(tenantA, n)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(out.Records) != 1 {
		t.Fatalf("prepared %d records, want 1", len(out.Records))
	}
	got := out.Records[0].Text
	for _, never := range []string{
		"555-010-1234", "5550101234", "+15550109876", "15550109876",
		"ben@example.com", "ana@example.com", "5550104321", "mailto:", "tel:",
	} {
		if strings.Contains(got, never) {
			t.Errorf("%q reached the sink in the clear: %q", never, got)
		}
	}
	if !strings.Contains(got, "[phone]") {
		t.Errorf("the bare national number is not dropped to [phone]: %q", got)
	}
	kinds := map[string][]string{}
	for _, row := range e.redactionRows() {
		kinds[row.kind] = append(kinds[row.kind], row.value)
	}
	if len(kinds["phone"]) != 2 || len(kinds["email"]) != 2 {
		t.Fatalf("the redaction map holds %v, want two numbers and two addresses", kinds)
	}
}

// TestARateLimitedSlackHydrationIsNeverDeliveredWithoutItsAuthor is the rate-limit rule with the
// provider it was written for. Slack is a Degrader, so before the rule a 429 delivered the message
// at once with no author name, under the id the hydrated record would have had.
func TestARateLimitedSlackHydrationIsNeverDeliveredWithoutItsAuthor(t *testing.T) {
	t.Parallel()
	var status atomic.Int32
	p := newPipeline(t, pipeline.Options{}, newSlack(t, &status))
	body := slackMessage(t, "hello")

	status.Store(http.StatusTooManyRequests)
	n, err := normalizeSlack(t, p, body)
	if err == nil || errors.Is(err, pipeline.ErrDeadLetter) || !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("a 429: err = %v, want a retryable rate limit", err)
	}
	if n.Degraded != 0 || len(pipeline.RecordsOf(n)) != 0 {
		t.Fatalf("a 429 degraded %d records and kept %d", n.Degraded, len(pipeline.RecordsOf(n)))
	}

	// The control: an outage still degrades, and the degraded record has no display name.
	status.Store(http.StatusBadGateway)
	n, err = normalizeSlack(t, p, body)
	if err != nil {
		t.Fatalf("a 502 was not degraded: %v", err)
	}
	recs := pipeline.RecordsOf(n)
	if n.Degraded != 1 || len(recs) != 1 || recs[0].Author.Display == "Placeholder Display" {
		t.Fatalf("a 502: degraded %d, records %+v", n.Degraded, recs)
	}

	// And once Slack answers, the same delivery is hydrated, with its author.
	status.Store(0)
	n, err = normalizeSlack(t, p, body)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if recs := pipeline.RecordsOf(n); n.Degraded != 0 || len(recs) != 1 || recs[0].Author.Display != "Placeholder Display" {
		t.Fatalf("the hydrated delivery: degraded %d, records %+v", n.Degraded, recs)
	}
}
