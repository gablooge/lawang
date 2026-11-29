package slack_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/tenancy"
)

const testTenant = tenancy.ID("t_slack")

// testSecret is a constant of this test package and of nothing else. It is not a Slack signing
// secret, it never was one, and no file in testdata carries it.
var testSecret = []byte("not-a-real-slack-signing-secret")

// signedAt is the moment every signed test delivery claims, and the moment it is received at
// unless a test says otherwise.
var signedAt = time.Date(2025, 7, 9, 12, 30, 45, 0, time.UTC)

// sign is what Slack does: "v0=" and the hex of HMAC-SHA256 over "v0:{timestamp}:{body}"
// (https://docs.slack.dev/authentication/verifying-requests-from-slack/). It is written here,
// independently of the package, so that a change to the package's own verification cannot make
// the tests sign the new way too.
func sign(secret []byte, stamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("v0:" + stamp + ":"))
	mac.Write(body)
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

func stampOf(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

// signedRequest is a delivery signed with testSecret at signedAt and received at signedAt.
func signedRequest(body []byte) provider.Request {
	stamp := stampOf(signedAt)
	return request(body, signedAt, []string{stamp}, []string{sign(testSecret, stamp, body)})
}

// request builds a provider.Request with exactly the timestamp and signature headers given, as
// many of each as given.
func request(body []byte, receivedAt time.Time, stamps, sigs []string) provider.Request {
	h := http.Header{}
	for _, s := range stamps {
		h.Add(slack.TimestampHeader, s)
	}
	for _, s := range sigs {
		h.Add(slack.SignatureHeader, s)
	}
	return provider.Request{Method: http.MethodPost, Header: provider.NewHeader(h), Body: body, ReceivedAt: receivedAt}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fixedToken is the vault seam as a constant. A test double must refuse what the real one refuses,
// so the empty tenant gets a refusal here too.
type fixedToken string

func (f fixedToken) Token(_ context.Context, t tenancy.ID) (string, error) {
	if t == "" {
		return "", errors.New("no tenant")
	}
	return string(f), nil
}

// noToken stands for a tenant the vault has nothing for.
type noToken struct{}

func (noToken) Token(context.Context, tenancy.ID) (string, error) {
	return "", errors.New("nothing stored for this tenant")
}

// emptyToken is the other way a vault can say nothing: an empty string with no error, which the
// Tokens contract does not rule out.
type emptyToken struct{}

func (emptyToken) Token(context.Context, tenancy.ID) (string, error) { return "", nil }

// newProvider is a provider whose API nobody answers, for the tests that never hydrate.
func newProvider(t *testing.T, opts ...func(*slack.Options)) *slack.Provider {
	t.Helper()
	o := slack.Options{Tokens: fixedToken("xoxb-placeholder"), BaseURL: "http://127.0.0.1:1"}
	for _, f := range opts {
		f(&o)
	}
	p, err := slack.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeAPI is Slack's Web API for the two methods this package calls. It refuses what Slack
// refuses: a request with no bearer token is ok false with not_authed, which Slack answers with a
// 200, and a method it does not know is a 404.
type fakeAPI struct {
	mu            sync.Mutex
	t             *testing.T
	usersBody     []byte
	conversations []byte
	status        int // when not 0, every answer is this status with an empty body
	requests      []*http.Request
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Clone(context.Background()))
	users, convs, status := f.usersBody, f.conversations, f.status
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer xoxb-placeholder" {
		_, _ = w.Write([]byte(`{"ok":false,"error":"not_authed"}`))
		return
	}
	switch r.URL.Path {
	case "/api/users.info":
		// The fixture is one user, answered for whoever is asked about, as Slack would answer
		// with that user's own id. A test that wants a mismatched answer takes the placeholder
		// id out of the body.
		asked := r.URL.Query().Get("user")
		if asked == "" {
			_, _ = w.Write([]byte(`{"ok":false,"error":"user_not_found"}`))
			return
		}
		_, _ = w.Write(bytes.ReplaceAll(users, []byte("U0PLACEBEN"), []byte(asked)))
	case "/api/conversations.info":
		_, _ = w.Write(convs)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeAPI) seen() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.requests...)
}

func (f *fakeAPI) set(fn func(*fakeAPI)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// newHydrating is a provider pointed at a fake API that answers with the fixtures.
func newHydrating(t *testing.T, opts ...func(*slack.Options)) (*slack.Provider, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{
		t:             t,
		usersBody:     fixture(t, "api_users_info.json"),
		conversations: fixture(t, "api_conversations_info.json"),
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	o := slack.Options{Tokens: fixedToken("xoxb-placeholder"), BaseURL: srv.URL + "/api"}
	for _, f := range opts {
		f(&o)
	}
	p, err := slack.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return p, api
}

// parseOne is Parse with the premise that the delivery is one change.
func parseOne(t *testing.T, p *slack.Provider, body []byte) provider.Change {
	t.Helper()
	changes, err := p.Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("got %d changes, want 1", len(changes))
	}
	return changes[0]
}

// hydrate is the two steps a drain takes before it normalizes.
func hydrate(t *testing.T, p *slack.Provider, body []byte) (provider.Change, provider.Hydrated) {
	t.Helper()
	c := parseOne(t, p, body)
	h, err := p.Hydrate(context.Background(), testTenant, c)
	if err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	return c, h
}
