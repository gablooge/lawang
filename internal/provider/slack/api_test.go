package slack_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/tenancy"
)

// Hydration asks Slack for exactly what the event does not carry, with the tenant's bot token on
// the request: the author always, and the conversation only when the event does not say what
// kind it is. The text is never fetched (issue #38: conversations.history is the method Slack
// restricts).
func TestHydrateCallsOnlyWhatTheEventLacks(t *testing.T) {
	for _, tc := range []struct {
		file  string
		calls []string
	}{
		{"webhook_message_channel.json", []string{"/api/users.info?user=U0PLACEBEN"}},
		{"webhook_message_im.json", []string{"/api/users.info?user=U0PLACEBEN"}},
		{"webhook_message_changed.json", []string{"/api/users.info?user=U0PLACEBEN", "/api/conversations.info?channel=C0GENERAL"}},
		{"webhook_bot_message.json", nil}, // no user, and the event says its kind
	} {
		t.Run(tc.file, func(t *testing.T) {
			p, api := newHydrating(t)
			hydrate(t, p, fixture(t, tc.file))
			seen := api.seen()
			if len(seen) != len(tc.calls) {
				t.Fatalf("made %d requests, want %d", len(seen), len(tc.calls))
			}
			for i, want := range tc.calls {
				if got := seen[i].URL.RequestURI(); got != want {
					t.Errorf("request %d went to %q, want %q", i, got, want)
				}
				if got := seen[i].Header.Get("Authorization"); got != "Bearer xoxb-placeholder" {
					t.Errorf("request %d carried Authorization %q", i, got)
				}
				if seen[i].Method != http.MethodGet {
					t.Errorf("request %d was a %s", i, seen[i].Method)
				}
			}
		})
	}
}

// The kind the API reports is mapped to the same vocabulary the event uses, so both routes end at
// one audience.
func TestTheConversationsKindDecidesTheAudienceOfAnEdit(t *testing.T) {
	for _, tc := range []struct {
		name, conv string
		want       string
	}{
		{"a public channel", `"is_channel": true`, "group"},
		{"a private channel", `"is_channel": true, "is_private": true`, "group"},
		{"a legacy private channel", `"is_group": true`, "group"},
		{"a direct message", `"is_im": true`, "direct"},
		{"a group direct message", `"is_mpim": true, "is_group": true`, "direct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, api := newHydrating(t)
			api.set(func(f *fakeAPI) {
				f.conversations = []byte(`{"ok":true,"channel":{"id":"C0GENERAL",` + tc.conv + `}}`)
			})
			r := normalized(t, p, fixture(t, "webhook_message_changed.json"))[0]
			if string(r.Visibility.Audience) != tc.want {
				t.Fatalf("audience %q, want %q", r.Visibility.Audience, tc.want)
			}
			// The scope does not move with the kind: it is the conversation's id either way.
			if r.Visibility.Scope != "slack:channel:C0GENERAL" {
				t.Fatalf("scope %q", r.Visibility.Scope)
			}
		})
	}
}

// Every way hydration can fail is an error, and none of them is a record built from a guess.
func TestHydrateRefuses(t *testing.T) {
	body := fixture(t, "webhook_message_changed.json")
	for _, tc := range []struct {
		name  string
		setup func(*fakeAPI)
		opts  func(*slack.Options)
		want  error
	}{
		{"no token for the tenant", nil, func(o *slack.Options) { o.Tokens = noToken{} }, slack.ErrNoToken},
		{"an empty token", nil, func(o *slack.Options) { o.Tokens = emptyToken{} }, slack.ErrNoToken},
		{"a token Slack does not take", nil, func(o *slack.Options) { o.Tokens = fixedToken("xoxb-wrong") }, slack.ErrAPI},
		{"a user Slack does not have", func(f *fakeAPI) { f.usersBody = []byte(`{"ok":false,"error":"user_not_found"}`) }, nil, slack.ErrNotFound},
		{"a conversation Slack does not have", func(f *fakeAPI) { f.conversations = []byte(`{"ok":false,"error":"channel_not_found"}`) }, nil, slack.ErrNotFound},
		{"Slack's own rate limit, as a status", func(f *fakeAPI) { f.status = http.StatusTooManyRequests }, nil, slack.ErrRateLimited},
		{"Slack's own rate limit, as an error code", func(f *fakeAPI) { f.usersBody = []byte(`{"ok":false,"error":"ratelimited"}`) }, nil, slack.ErrRateLimited},
		{"a server error", func(f *fakeAPI) { f.status = http.StatusBadGateway }, nil, slack.ErrAPI},
		{"a redirect with no Location", func(f *fakeAPI) { f.status = http.StatusFound }, nil, slack.ErrAPI},
		{"an answer that is not JSON", func(f *fakeAPI) { f.usersBody = []byte(`<html>`) }, nil, slack.ErrAPI},
		{"an answer of the wrong shape", func(f *fakeAPI) { f.usersBody = []byte(`{"ok":true,"user":"U0PLACEBEN"}`) }, nil, slack.ErrAPI},
		// A whole, valid answer one byte over the bound. Truncating it would make it invalid JSON
		// and refused anyway, so the answer is sized to be read in full by the bounded reader:
		// only the bound itself can refuse it.
		{"an answer one byte over the bound", func(f *fakeAPI) { f.usersBody = answerOfSize(1<<20 + 1) }, nil, slack.ErrAPI},
		{"a conversation of no kind", func(f *fakeAPI) { f.conversations = []byte(`{"ok":true,"channel":{"id":"C0GENERAL"}}`) }, nil, slack.ErrBadObject},
		{"another conversation", func(f *fakeAPI) {
			f.conversations = []byte(`{"ok":true,"channel":{"id":"C0OTHER","is_channel":true}}`)
		}, nil, slack.ErrBadObject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, api := newHydrating(t, func(o *slack.Options) {
				if tc.opts != nil {
					tc.opts(o)
				}
			})
			if tc.setup != nil {
				api.set(tc.setup)
			}
			c := parseOne(t, p, body)
			h, err := p.Hydrate(context.Background(), testTenant, c)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if h != nil {
				t.Fatalf("a failed hydration returned %v", h)
			}
			// No error quotes what Slack or the vault said beyond the codes this package knows,
			// and none carries the token.
			if strings.Contains(err.Error(), "xoxb") {
				t.Fatalf("the error carries the token: %v", err)
			}
		})
	}
}

// answerOfSize is a users.info answer about U0PLACEBEN that is exactly n bytes long.
func answerOfSize(n int) []byte {
	head := []byte(`{"ok":true,"user":{"id":"U0PLACEBEN","name":"x"},"pad":"`)
	tail := []byte(`"}`)
	return append(append(head, bytes.Repeat([]byte("a"), n-len(head)-len(tail))...), tail...)
}

// The bound is the bound: an answer of exactly that size is read, so the refusal one byte over it
// is the bound's and not the decoder's.
func TestAnAnswerAtTheBoundIsRead(t *testing.T) {
	p, api := newHydrating(t)
	api.set(func(f *fakeAPI) { f.usersBody = answerOfSize(1 << 20) })
	if _, err := p.Hydrate(context.Background(), testTenant, parseOne(t, p, fixture(t, "webhook_message_channel.json"))); err != nil {
		t.Fatalf("an answer of exactly the bound: %v", err)
	}
}

// A refusal Slack explains with one of its own short codes keeps the code, because it says what
// to fix; anything else Slack says is dropped, because it is a remote system's text.
func TestAnAPIRefusalKeepsOnlySlacksOwnCode(t *testing.T) {
	for _, tc := range []struct{ answer, want, never string }{
		{`{"ok":false,"error":"missing_scope"}`, "missing_scope", ""},
		{`{"ok":false,"error":"Bearer xoxb-leaked said no"}`, "Slack refused the call", "xoxb-leaked"},
		{`{"ok":false}`, "Slack refused the call", ""},
	} {
		p, api := newHydrating(t)
		api.set(func(f *fakeAPI) { f.usersBody = []byte(tc.answer) })
		_, err := p.Hydrate(context.Background(), testTenant, parseOne(t, p, fixture(t, "webhook_message_channel.json")))
		if !errors.Is(err, slack.ErrAPI) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want ErrAPI saying %q", tc.answer, err, tc.want)
		}
		if tc.never != "" && strings.Contains(err.Error(), tc.never) {
			t.Errorf("%s: the error quotes Slack: %v", tc.answer, err)
		}
	}
}

// Hydrate refuses a change with no tenant before it asks the vault anything, and a payload that
// is not the change's.
func TestHydrateRefusesWhatIsNotItsToHydrate(t *testing.T) {
	p, api := newHydrating(t)
	c := parseOne(t, p, fixture(t, "webhook_message_channel.json"))
	if _, err := p.Hydrate(context.Background(), tenancy.ID(""), c); !errors.Is(err, slack.ErrBadObject) {
		t.Errorf("no tenant: %v", err)
	}
	other := c
	other.ExternalID = "slack:C0GENERAL:1752064246.000200"
	if _, err := p.Hydrate(context.Background(), testTenant, other); !errors.Is(err, slack.ErrBadObject) {
		t.Errorf("another change's payload: %v", err)
	}
	if n := len(api.seen()); n != 0 {
		t.Errorf("made %d requests for changes it refused", n)
	}
}

// The limiter refuses rather than waits, as the ClickUp one does, and refills with time.
func TestTheRateLimiterRefusesAboveItsCapacity(t *testing.T) {
	var mu sync.Mutex
	now := signedAt
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	p, api := newHydrating(t, func(o *slack.Options) {
		o.PerMinute, o.Burst, o.Now = 60, 2, clock
	})
	c := parseOne(t, p, fixture(t, "webhook_message_channel.json"))
	for i := range 2 {
		if _, err := p.Hydrate(context.Background(), testTenant, c); err != nil {
			t.Fatalf("hydration %d within the burst: %v", i, err)
		}
	}
	_, err := p.Hydrate(context.Background(), testTenant, c)
	if !errors.Is(err, slack.ErrRateLimited) {
		t.Fatalf("the third hydration in one instant: %v, want ErrRateLimited", err)
	}
	// The pipeline tells a rate limit from every other hydration failure by the provider's
	// sentinel, and retries it instead of degrading it.
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("the refusal %v does not wrap provider.ErrRateLimited", err)
	}
	if n := len(api.seen()); n != 2 {
		t.Fatalf("Slack saw %d requests, want the 2 the limiter allowed", n)
	}
	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	if _, err := p.Hydrate(context.Background(), testTenant, c); err != nil {
		t.Fatalf("a second later: %v", err)
	}
}

// Slack's limits are per workspace, so the limiter is too: a workspace that has spent its burst
// does not hold back another workspace's hydration.
func TestTheRateLimiterIsPerWorkspace(t *testing.T) {
	frozen := signedAt
	p, api := newHydrating(t, func(o *slack.Options) {
		o.PerMinute, o.Burst, o.Now = 60, 1, func() time.Time { return frozen }
	})
	body := fixture(t, "webhook_message_channel.json")
	first := parseOne(t, p, body)
	other := parseOne(t, p, bytes.ReplaceAll(body, []byte("T0PLACEHOLD"), []byte("T0PLACEOTHER")))
	if _, err := p.Hydrate(context.Background(), testTenant, first); err != nil {
		t.Fatalf("the first workspace's first hydration: %v", err)
	}
	if _, err := p.Hydrate(context.Background(), testTenant, first); !errors.Is(err, slack.ErrRateLimited) {
		t.Fatalf("the first workspace's second hydration: %v, want ErrRateLimited", err)
	}
	if _, err := p.Hydrate(context.Background(), testTenant, other); err != nil {
		t.Fatalf("another workspace was held back by the first one's limit: %v", err)
	}
	if n := len(api.seen()); n != 2 {
		t.Fatalf("Slack saw %d requests, want 2", n)
	}
}

// Every way Slack itself says "rate limited" is the provider's sentinel too, and nothing else is.
func TestOnlyARateLimitIsReportedAsOne(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*fakeAPI)
		limited bool
	}{
		{"429", func(f *fakeAPI) { f.status = http.StatusTooManyRequests }, true},
		{"ratelimited", func(f *fakeAPI) { f.usersBody = []byte(`{"ok":false,"error":"ratelimited"}`) }, true},
		{"a server error", func(f *fakeAPI) { f.status = http.StatusBadGateway }, false},
		{"another code", func(f *fakeAPI) { f.usersBody = []byte(`{"ok":false,"error":"invalid_auth"}`) }, false},
		{"a user Slack does not have", func(f *fakeAPI) { f.usersBody = []byte(`{"ok":false,"error":"user_not_found"}`) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, api := newHydrating(t)
			api.set(tc.setup)
			_, err := p.Hydrate(context.Background(), testTenant, parseOne(t, p, fixture(t, "webhook_message_channel.json")))
			if err == nil {
				t.Fatal("Hydrate succeeded")
			}
			if got := errors.Is(err, provider.ErrRateLimited); got != tc.limited {
				t.Fatalf("errors.Is(%v, provider.ErrRateLimited) = %v, want %v", err, got, tc.limited)
			}
		})
	}
}

// The default client does not follow a redirect. Go's client keeps the Authorization header on a
// redirect to the same host, so a followed 302 would send the tenant's bot token to wherever the
// Location points, and the error would describe the second hop instead of the 302.
func TestHydrateDoesNotFollowARedirect(t *testing.T) {
	users := fixture(t, "api_users_info.json")
	var mu sync.Mutex
	var paths, auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		auth = append(auth, r.Header.Get("Authorization"))
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/moved") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(users) // where a followed redirect would land, and must not
			return
		}
		w.Header().Set("Location", "/moved")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	// No HTTPClient: the package's own default client is what is under test.
	p, err := slack.New(slack.Options{Tokens: fixedToken("xoxb-placeholder"), BaseURL: srv.URL + "/api"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Hydrate(context.Background(), testTenant, parseOne(t, p, fixture(t, "webhook_message_channel.json")))
	if !errors.Is(err, slack.ErrAPI) {
		t.Fatalf("Hydrate: %v, want ErrAPI: a redirect is an answer this package reports, not one it follows", err)
	}
	if !strings.Contains(err.Error(), "302") {
		t.Errorf("the error does not name the status an operator has to act on: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, path := range paths {
		if strings.HasSuffix(path, "/moved") && auth[i] != "" {
			t.Errorf("the bot token was sent to the redirect target")
		}
	}
	if len(paths) != 1 {
		t.Fatalf("the redirect was followed: the server saw %v, want one request", paths)
	}
}

// New refuses what would send a tenant's token somewhere unintended, and a provider with no way
// to fetch one.
func TestNewRefuses(t *testing.T) {
	for name, o := range map[string]slack.Options{
		"no tokens":             {BaseURL: "https://slack.example"},
		"a relative base URL":   {Tokens: fixedToken("x"), BaseURL: "/api"},
		"another scheme":        {Tokens: fixedToken("x"), BaseURL: "ftp://slack.example/api"},
		"a query":               {Tokens: fixedToken("x"), BaseURL: "https://slack.example/api?x=1"},
		"a fragment":            {Tokens: fixedToken("x"), BaseURL: "https://slack.example/api#x"},
		"userinfo":              {Tokens: fixedToken("x"), BaseURL: "https://u:p@slack.example/api"},
		"a negative per minute": {Tokens: fixedToken("x"), PerMinute: -1},
		"a negative burst":      {Tokens: fixedToken("x"), Burst: -1},
	} {
		if _, err := slack.New(o); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
	if _, err := slack.New(slack.Options{Tokens: fixedToken("x")}); err != nil {
		t.Errorf("the defaults: %v", err)
	}
}
