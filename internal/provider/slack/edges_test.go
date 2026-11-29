package slack_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/record"
)

// A request that never completes says so, and keeps the context's own error when that is why, so
// that the worker's shutdown is told apart from an outage. Neither quotes the URL.
func TestARequestThatDoesNotCompleteIsAnAPIError(t *testing.T) {
	p := newProvider(t) // its base URL is a port nobody listens on
	c := parseOne(t, p, fixture(t, "webhook_message_channel.json"))
	_, err := p.Hydrate(context.Background(), testTenant, c)
	if !errors.Is(err, slack.ErrAPI) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("an unreachable API: %v", err)
	}

	hp, _ := newHydrating(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = hp.Hydrate(ctx, testTenant, c)
	if !errors.Is(err, slack.ErrAPI) || !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled hydration: %v, want ErrAPI wrapping context.Canceled", err)
	}
}

// The name shown is the one the user chose to be shown by, then their real name, then their
// handle, and nothing when Slack has none of them.
func TestTheDisplayNameFallsBack(t *testing.T) {
	for _, tc := range []struct{ user, want string }{
		{`{"id":"U0PLACEBEN","name":"handle","profile":{"display_name":"shown","real_name":"real"}}`, "shown"},
		{`{"id":"U0PLACEBEN","name":"handle","profile":{"display_name":"","real_name":"real"}}`, "real"},
		{`{"id":"U0PLACEBEN","name":"handle","profile":{}}`, "handle"},
		{`{"id":"U0PLACEBEN"}`, ""},
	} {
		p, api := newHydrating(t)
		api.set(func(f *fakeAPI) { f.usersBody = []byte(`{"ok":true,"user":` + tc.user + `}`) })
		if got := normalized(t, p, fixture(t, "webhook_message_channel.json"))[0].Author.Display; got != tc.want {
			t.Errorf("%s: display %q, want %q", tc.user, got, tc.want)
		}
	}
}

// A message that names no user and no bot has no author, which the format allows, and nothing is
// fetched for it.
func TestAMessageWithNoAuthorHasNone(t *testing.T) {
	p, api := newHydrating(t)
	body := messageEvent(`{"type":"message","channel":"C0GENERAL","text":"x","ts":"1752064245.000200","channel_type":"channel"}`)
	r := normalized(t, p, body)[0]
	if r.Author != (record.Author{}) {
		t.Errorf("author %+v, want none", r.Author)
	}
	if n := len(api.seen()); n != 0 {
		t.Errorf("made %d requests for a message with no author and a known kind", n)
	}
}

// Degrade reads the change's own payload, and refuses one that is not this change's, or one Parse
// would have refused, rather than building a record from it.
func TestDegradeRefusesAPayloadThatIsNotTheChanges(t *testing.T) {
	p := newProvider(t)
	c := parseOne(t, p, fixture(t, "webhook_message_channel.json"))
	other := c
	other.ExternalID = "slack:C0GENERAL:1752064246.000200"
	if _, err := p.Degrade(other); !errors.Is(err, slack.ErrBadObject) {
		t.Errorf("another change's payload: %v", err)
	}
	ignoredOne := c
	ignoredOne.Payload = messageEvent(`{"type":"message","subtype":"channel_join","channel":"C0GENERAL","ts":"1752064245.000200"}`)
	if _, err := p.Degrade(ignoredOne); !errors.Is(err, slack.ErrBadObject) {
		t.Errorf("a payload Parse would have ignored: %v", err)
	}
	bad := c
	bad.Payload = []byte("not json")
	if _, err := p.Degrade(bad); !errors.Is(err, slack.ErrBadDelivery) {
		t.Errorf("a payload that is not a delivery: %v", err)
	}
}

// A stamp of nineteen digits is inside the length bound and still not a time an int64 holds, so
// the parse refuses it rather than wrapping.
func TestVerifyRefusesAStampLargerThanAnInt64(t *testing.T) {
	body := []byte(`{"team_id":"T0PLACEHOLD"}`)
	stamp := strings.Repeat("9", 19)
	req := request(body, signedAt, []string{stamp}, []string{sign(testSecret, stamp, body)})
	if newProvider(t).Verify(req, testSecret) {
		t.Fatal("a stamp larger than an int64 verified")
	}
}
