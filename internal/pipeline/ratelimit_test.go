package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/gablooge/lawang/internal/pipeline"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/fake"
	"github.com/gablooge/lawang/internal/tenancy"
)

// errFakeRateLimited is what a provider's own rate-limit error looks like to the pipeline: the
// provider's sentinel, wrapped once, as slack.ErrRateLimited and clickup.ErrRateLimited are.
var errFakeRateLimited = fmt.Errorf("fake: the API is busy: %w", provider.ErrRateLimited)

// rateLimited is the fake provider, a Degrader, whose failing hydrations are refused by a rate
// limit instead of an outage. It embeds the fake, so Degrade is promoted: the provider CAN
// degrade, which is the whole point of the test.
type rateLimited struct{ *fake.Provider }

func (r rateLimited) Hydrate(ctx context.Context, t tenancy.ID, c provider.Change) (provider.Hydrated, error) {
	h, err := r.Provider.Hydrate(ctx, t, c)
	if errors.Is(err, fake.ErrHydrateUnavailable) {
		return nil, errFakeRateLimited
	}
	return h, err
}

func normalizeOne(t *testing.T, p *pipeline.Pipeline, e fake.Event) (pipeline.Normalized, error) {
	t.Helper()
	return p.Normalize(context.Background(), pipeline.Delivery{
		Tenant: tenantA, Provider: fake.DefaultKey, ID: "01JDELIVERY0000000000000000", Body: body(t, e),
	})
}

// TestARateLimitedHydrationIsRetriedAndNeverDegraded is the maintainer's rule of 2026-11-29 for
// every provider: a rate limit means "later", so the delivery walks the retry ladder. Degrading it
// would deliver the hydrated record's id and version without what only hydration adds (the
// author's name), and since the ledger skips an id it already holds, nothing would ever replace
// it.
func TestARateLimitedHydrationIsRetriedAndNeverDegraded(t *testing.T) {
	t.Parallel()
	p := newPipeline(t, pipeline.Options{}, rateLimited{fake.New(fake.DefaultKey)})
	limited := ev(entity, "1", listA)
	limited.Author = "U1"
	limited.Hydrate = fake.HydrateFail

	n, err := normalizeOne(t, p, limited)
	if err == nil {
		t.Fatalf("a rate-limited hydration produced %d records, degraded %d", len(pipeline.RecordsOf(n)), n.Degraded)
	}
	if errors.Is(err, pipeline.ErrDeadLetter) {
		t.Fatalf("a rate limit was treated as a dead letter: %v", err)
	}
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("the error does not carry the rate limit, so the caller cannot tell it apart: %v", err)
	}
	if n.Degraded != 0 || len(pipeline.RecordsOf(n)) != 0 {
		t.Fatalf("a rate-limited delivery degraded %d records and kept %d", n.Degraded, len(pipeline.RecordsOf(n)))
	}
}

// The control case: the same provider, the same event, a hydration that fails for any other
// reason, still degrades, exactly as before the rule.
func TestAHydrationThatFailsForAnotherReasonStillDegrades(t *testing.T) {
	t.Parallel()
	p := newPipeline(t, pipeline.Options{}, fake.New(fake.DefaultKey))
	down := ev(entity, "1", listA)
	down.Hydrate = fake.HydrateFail

	n, err := normalizeOne(t, p, down)
	if err != nil {
		t.Fatalf("an unreachable API was not degraded: %v", err)
	}
	if n.Degraded != 1 || len(pipeline.RecordsOf(n)) != 1 {
		t.Fatalf("degraded %d records and kept %d, want 1 and 1", n.Degraded, len(pipeline.RecordsOf(n)))
	}
}
