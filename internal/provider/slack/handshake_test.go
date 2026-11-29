package slack_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
)

const documentedChallenge = "3eZbrw1aBm2rZgRNFdxV2595E9CY3gmdALWMmHkvFXO7tYXAYM8P"

func challengeRequest(t *testing.T, h http.Header) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/ingress/slack", http.NoBody)
	for k, vs := range h {
		for _, v := range vs {
			r.Header.Add(k, v)
		}
	}
	return r
}

func signedHeaders(secret []byte, at time.Time, body []byte) http.Header {
	stamp := stampOf(at)
	h := http.Header{}
	h.Set(slack.TimestampHeader, stamp)
	h.Set(slack.SignatureHeader, sign(secret, stamp, body))
	return h
}

// The URL challenge is answered with the challenge echoed in a JSON object, which is one of the
// three answers Slack accepts (https://docs.slack.dev/reference/events/url_verification/). This is
// the challenge line of B15's Done when, unsigned: a provider with no signing secret configured.
func TestHandshakeEchoesTheChallenge(t *testing.T) {
	p := newProvider(t)
	body := fixture(t, "webhook_url_verification.json")
	reply, ok := p.Handshake(challengeRequest(t, nil), body, signedAt)
	if !ok {
		t.Fatal("the documented challenge was not taken as a handshake")
	}
	if reply.Status != http.StatusOK || reply.ContentType != "application/json" {
		t.Fatalf("answered %d %q", reply.Status, reply.ContentType)
	}
	var got map[string]string
	if err := json.Unmarshal(reply.Body, &got); err != nil {
		t.Fatalf("the answer is not JSON: %v", err)
	}
	if len(got) != 1 || got["challenge"] != documentedChallenge {
		t.Fatalf("answered %s, want the challenge alone", reply.Body)
	}
	// The deprecated verification token is a credential, and it is never echoed.
	if bytes.Contains(reply.Body, []byte("PLACEHOLDERVERIFICATIONTOKEN")) {
		t.Fatal("the verification token was echoed")
	}
}

// With a signing secret configured, the challenge is checked like a delivery: signed, and inside
// the replay window of the edge's receive time, which Handshake is handed. Anything else is a 400
// that echoes nothing.
func TestHandshakeChecksTheSignatureWhenASecretIsSet(t *testing.T) {
	body := fixture(t, "webhook_url_verification.json")
	p := newProvider(t, func(o *slack.Options) {
		o.SigningSecret = testSecret
		// The provider's own clock is a year away, so a check that read it would refuse every
		// challenge below: the window is the receive time's, and only the receive time's.
		o.Now = func() time.Time { return signedAt.AddDate(1, 0, 0) }
	})
	reply, ok := p.Handshake(challengeRequest(t, signedHeaders(testSecret, signedAt, body)), body, signedAt)
	if !ok || reply.Status != http.StatusOK || !bytes.Contains(reply.Body, []byte(documentedChallenge)) {
		t.Fatalf("a signed challenge was not echoed: %v %d %s", ok, reply.Status, reply.Body)
	}

	for name, h := range map[string]http.Header{
		"unsigned":                   nil,
		"signed with another secret": signedHeaders([]byte("another-secret"), signedAt, body),
		"signed six minutes before":  signedHeaders(testSecret, signedAt.Add(-6*time.Minute), body),
		"signed six minutes after":   signedHeaders(testSecret, signedAt.Add(6*time.Minute), body),
		"signed over another body":   signedHeaders(testSecret, signedAt, append([]byte(" "), body...)),
	} {
		t.Run(name, func(t *testing.T) {
			reply, ok := p.Handshake(challengeRequest(t, h), body, signedAt)
			if !ok {
				t.Fatal("a challenge with a bad signature went on down the accept path")
			}
			if reply.Status != http.StatusBadRequest {
				t.Fatalf("answered %d, want 400", reply.Status)
			}
			if bytes.Contains(reply.Body, []byte(documentedChallenge)) {
				t.Fatal("a challenge that did not verify was echoed")
			}
		})
	}

	// The window is judged by the receive time: the same signed challenge, received six minutes
	// after it was signed, is refused, and one received exactly five minutes after is not.
	signed := challengeRequest(t, signedHeaders(testSecret, signedAt, body))
	if reply, _ := p.Handshake(signed, body, signedAt.Add(6*time.Minute)); reply.Status != http.StatusBadRequest {
		t.Fatalf("a challenge received six minutes after it was signed answered %d", reply.Status)
	}
	if reply, _ := p.Handshake(signed, body, signedAt.Add(slack.ReplayWindow)); reply.Status != http.StatusOK {
		t.Fatalf("a challenge received at the edge of the window answered %d", reply.Status)
	}
	// No receive time is no window, and a refusal rather than "now".
	if reply, _ := p.Handshake(signed, body, time.Time{}); reply.Status != http.StatusBadRequest {
		t.Fatalf("a challenge with no receive time answered %d", reply.Status)
	}

	// A nil request has no headers, which is unsigned, and is a refusal rather than a panic.
	if reply, ok := p.Handshake(nil, body, signedAt); !ok || reply.Status != http.StatusBadRequest {
		t.Fatalf("a challenge with no request: %v %d", ok, reply.Status)
	}
}

// The provider keeps its own copy of the signing secret, so a caller that reuses its buffer
// cannot change what challenges are checked against.
func TestHandshakeKeepsItsOwnCopyOfTheSecret(t *testing.T) {
	body := fixture(t, "webhook_url_verification.json")
	secret := append([]byte(nil), testSecret...)
	p := newProvider(t, func(o *slack.Options) { o.SigningSecret = secret })
	for i := range secret {
		secret[i] = 'x'
	}
	if reply, _ := p.Handshake(challengeRequest(t, signedHeaders(testSecret, signedAt, body)), body, signedAt); reply.Status != http.StatusOK {
		t.Fatalf("after the caller reused its buffer the challenge answered %d", reply.Status)
	}
}

// A challenge is a stranger's text echoed at this origin, so it is held to Slack's own alphabet
// before it is echoed, and a body that is not a challenge is not answered at all.
func TestHandshakeAnswersOnlyAChallenge(t *testing.T) {
	p := newProvider(t)
	r := challengeRequest(t, nil)

	for name, body := range map[string]string{
		"a challenge with a quote":            `{"type":"url_verification","challenge":"a\"b"}`,
		"a challenge with markup":             `{"type":"url_verification","challenge":"<script>alert(1)</script>"}`,
		"a challenge with a space":            `{"type":"url_verification","challenge":"a b"}`,
		"an empty challenge":                  `{"type":"url_verification","challenge":""}`,
		"no challenge":                        `{"type":"url_verification"}`,
		"a challenge over the bound":          `{"type":"url_verification","challenge":"` + strings.Repeat("a", 257) + `"}`,
		"a challenge that is not a string":    `{"type":"url_verification","challenge":42}`,
		"a challenge with a non-ASCII letter": `{"type":"url_verification","challenge":"café"}`,
	} {
		t.Run(name, func(t *testing.T) {
			reply, ok := p.Handshake(r, []byte(body), signedAt)
			if strings.Contains(name, "not a string") {
				// A body the decoder refuses is not a challenge, and goes on down the accept
				// path, where it is parked as unreadable.
				if ok {
					t.Fatalf("answered %d for a body that is not a challenge", reply.Status)
				}
				return
			}
			if !ok || reply.Status != http.StatusBadRequest {
				t.Fatalf("answered %v %d, want a 400", ok, reply.Status)
			}
		})
	}

	// At the bound, the challenge is echoed: the refusal above is the bound and not something else.
	atBound := strings.Repeat("a", 256)
	if reply, ok := p.Handshake(r, []byte(`{"type":"url_verification","challenge":"`+atBound+`"}`), signedAt); !ok || reply.Status != http.StatusOK {
		t.Fatalf("a challenge of 256 characters: %v %d", ok, reply.Status)
	}

	for name, body := range map[string][]byte{
		"a message event":                   fixture(t, "webhook_message_channel.json"),
		"a message that quotes the word":    []byte(`{"type":"event_callback","team_id":"T1","event":{"type":"message","text":"\"url_verification\""}}`),
		"the word as another type's value":  []byte(`{"type":"event_callback","challenge":"x","note":"url_verification"}`),
		"the word unquoted":                 []byte(`{"type":"url_verification ","challenge":"x"}`),
		"a challenge inside a larger body":  append([]byte(`{"type":"url_verification","challenge":"x","pad":"`), append(bytes.Repeat([]byte("a"), 5000), '"', '}')...),
		"two documents":                     []byte(`{"type":"url_verification","challenge":"x"}{}`),
		"not JSON":                          []byte(`"url_verification"`),
		"nothing":                           nil,
		"bytes that are not UTF-8":          []byte("{\"type\":\"url_verification\",\"challenge\":\"\xff\"}"),
		"the type in another letter case":   []byte(`{"type":"URL_VERIFICATION","challenge":"x"}`),
		"the type with a trailing new line": []byte(`{"type":"url_verification\n","challenge":"x"}`),
	} {
		t.Run(name, func(t *testing.T) {
			if reply, ok := p.Handshake(r, body, signedAt); ok {
				t.Fatalf("answered %d %s for something that is not a challenge", reply.Status, reply.Body)
			}
		})
	}
}

// recordingHub is the hub as the edge sees it: it records what it was handed and stores nothing.
type recordingHub struct {
	mu   sync.Mutex
	reqs []provider.Request
}

func (h *recordingHub) Accept(_ context.Context, _ provider.Entry, req provider.Request) (ingress.Verdict, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reqs = append(h.reqs, req)
	return ingress.Stored, nil
}

// Through the real edge: the challenge is answered by the edge with the provider's reply, which
// the edge's own bounds on a handshake reply accept, and it never reaches the hub; a delivery goes
// to the hub with the edge's receive time on it, which is what the replay window is judged by.
func TestTheEdgeAnswersTheChallengeAndStampsADelivery(t *testing.T) {
	reg, err := provider.NewRegistry(newProvider(t))
	if err != nil {
		t.Fatal(err)
	}
	hub := &recordingHub{}
	at := signedAt.Add(2 * time.Minute)
	served, err := ingress.New(reg, hub, ingress.Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return at },
	})
	if err != nil {
		t.Fatal(err)
	}

	challenge := fixture(t, "webhook_url_verification.json")
	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/ingress/slack", bytes.NewReader(challenge)))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" ||
		!strings.Contains(rec.Body.String(), documentedChallenge) {
		t.Fatalf("the edge answered %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}

	body := fixture(t, "webhook_message_channel.json")
	r := httptest.NewRequest(http.MethodPost, "/ingress/slack", bytes.NewReader(body))
	for k, v := range signedHeaders(testSecret, signedAt, body) {
		r.Header[k] = v
	}
	rec = httptest.NewRecorder()
	served.ServeHTTP(rec, r)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("a delivery was answered %d", rec.Code)
	}

	hub.mu.Lock()
	defer hub.mu.Unlock()
	if len(hub.reqs) != 1 {
		t.Fatalf("the hub was handed %d requests, want only the delivery", len(hub.reqs))
	}
	req := hub.reqs[0]
	if !req.ReceivedAt.Equal(at) {
		t.Fatalf("ReceivedAt = %v, want the edge's clock %v", req.ReceivedAt, at)
	}
	// What the hub does with it: the provider verifies it, two minutes after it was signed.
	if !newProvider(t).Verify(req, testSecret) {
		t.Fatal("the delivery the edge handed on does not verify")
	}
}

// Through the real edge, a signed challenge is judged by the edge's own clock, the one that stamps
// every delivery, and not by the provider's: architecture 3.1's "never a clock the provider reads
// for itself" holds for the challenge too.
func TestTheEdgeJudgesASignedChallengeByItsOwnClock(t *testing.T) {
	challenge := fixture(t, "webhook_url_verification.json")
	for _, tc := range []struct {
		name     string
		received time.Time
		want     int
	}{
		{"received two minutes after it was signed", signedAt.Add(2 * time.Minute), http.StatusOK},
		{"received six minutes after it was signed", signedAt.Add(6 * time.Minute), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newProvider(t, func(o *slack.Options) {
				o.SigningSecret = testSecret
				// The provider's clock says the challenge is fresh in both cases. Only the edge's
				// decides.
				o.Now = func() time.Time { return signedAt }
			})
			reg, err := provider.NewRegistry(p)
			if err != nil {
				t.Fatal(err)
			}
			served, err := ingress.New(reg, &recordingHub{}, ingress.Options{
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				Now:    func() time.Time { return tc.received },
			})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/ingress/slack", bytes.NewReader(challenge))
			for k, v := range signedHeaders(testSecret, signedAt, challenge) {
				r.Header[k] = v
			}
			rec := httptest.NewRecorder()
			served.ServeHTTP(rec, r)
			if rec.Code != tc.want {
				t.Fatalf("the edge answered %d, want %d", rec.Code, tc.want)
			}
		})
	}
}
