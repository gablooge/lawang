package slack_test

import (
	"strings"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
)

// The documentation's own example verifies, received the moment it was signed. This is the
// premise beside every negative case below: without it, they could all be passing because the
// scheme is wrong rather than because the delivery is bad.
//
// The secret, the timestamp, the body and the signature are the published example at
// https://docs.slack.dev/authentication/verifying-requests-from-slack/. The secret is Slack's
// documentation value and belongs to no app.
func TestVerifyAcceptsTheDocumentedExample(t *testing.T) {
	key := []byte("8f742231b10e8888abcd99yyyzzz85a5")
	body := []byte("token=xyzz0WbapA4vBCDEFasx0q6G&team_id=T1DC2JH3J&team_domain=testteamnow&channel_id=G8PSS9T3V&channel_name=foobar&user_id=U2CERLKJA&user_name=roadrunner&command=%2Fwebhook-collect&text=&response_url=https%3A%2F%2Fhooks.slack.com%2Fcommands%2FT1DC2JH3J%2F397700885554%2F96rGlfmibIGlgcZRskXaIFfN&trigger_id=398738663015.47445629121.803a0bc887a14d10d2c447fce8b6703c")
	const stamp = "1531420618"
	const want = "v0=a2114d57b48eac39b9ad189dd8316235a7b4a8d21a10bd27519666489c69b503"
	if got := sign(key, stamp, body); got != want {
		t.Fatalf("the test's own signer does not reproduce the documented signature: %s", got)
	}
	req := request(body, time.Unix(1531420618, 0), []string{stamp}, []string{want})
	if !newProvider(t).Verify(req, key) {
		t.Fatal("the documented example does not verify")
	}
}

// Every way a delivery can fail to be signed is a plain false, never an error and never a panic
// (architecture principle 1, and the contract on provider.WebhookSource.Verify). This is the
// signature-negative line of B15's Done when.
func TestVerifyRefuses(t *testing.T) {
	p := newProvider(t)
	body := []byte(`{"type":"event_callback","team_id":"T0PLACEHOLD"}`)
	stamp := stampOf(signedAt)
	good := sign(testSecret, stamp, body)

	// The acceptances beside the refusals, so that a Verify which always answered false fails
	// this test rather than passes it. The uppercase digest is the same bytes, as in ClickUp.
	for _, sig := range []string{good, "v0=" + strings.ToUpper(strings.TrimPrefix(good, "v0="))} {
		if !p.Verify(request(body, signedAt, []string{stamp}, []string{sig}), testSecret) {
			t.Fatalf("a correctly signed delivery does not verify: %s", sig)
		}
	}

	other := sign([]byte("another-secret"), stamp, body)
	digest := strings.TrimPrefix(good, "v0=")
	for _, tc := range []struct {
		name   string
		req    provider.Request
		secret []byte
	}{
		{"no secret", request(body, signedAt, []string{stamp}, []string{good}), nil},
		{"empty secret", request(body, signedAt, []string{stamp}, []string{good}), []byte{}},
		// HMAC with an empty key is a perfectly good MAC, so without the guard a row whose
		// secret was somehow empty would verify whatever a sender signed with the empty key.
		{"a signature made with the empty secret", request(body, signedAt, []string{stamp}, []string{sign(nil, stamp, body)}), nil},
		{"no receive time", request(body, time.Time{}, []string{stamp}, []string{good}), testSecret},
		{"no signature header", request(body, signedAt, []string{stamp}, nil), testSecret},
		{"no timestamp header", request(body, signedAt, nil, []string{good}), testSecret},
		{"two signature headers", request(body, signedAt, []string{stamp}, []string{good, good}), testSecret},
		{"two signature headers, one right", request(body, signedAt, []string{stamp}, []string{other, good}), testSecret},
		{"two timestamp headers", request(body, signedAt, []string{stamp, stamp}, []string{good}), testSecret},
		{"empty signature", request(body, signedAt, []string{stamp}, []string{""}), testSecret},
		{"the digest without its version", request(body, signedAt, []string{stamp}, []string{digest}), testSecret},
		{"another version", request(body, signedAt, []string{stamp}, []string{"v1=" + digest}), testSecret},
		{"an uppercase version", request(body, signedAt, []string{stamp}, []string{"V0=" + digest}), testSecret},
		{"not hex", request(body, signedAt, []string{stamp}, []string{"v0=" + strings.Repeat("z", 64)}), testSecret},
		{"odd length hex", request(body, signedAt, []string{stamp}, []string{good[:len(good)-1]}), testSecret},
		{"short digest", request(body, signedAt, []string{stamp}, []string{good[:len(good)-2]}), testSecret},
		{"long digest", request(body, signedAt, []string{stamp}, []string{good + "00"}), testSecret},
		// hex.DecodeString returns the bytes it decoded before the error, so a correct digest
		// with trailing junk decodes to exactly the right 32 bytes. This case is the only one
		// here that the comparison does not refuse on its own.
		{"a correct digest with trailing characters that are not hex", request(body, signedAt, []string{stamp}, []string{good + "zz"}), testSecret},
		{"another secret's signature", request(body, signedAt, []string{stamp}, []string{other}), testSecret},
		{"one byte changed in the body", request(append([]byte{' '}, body...), signedAt, []string{stamp}, []string{good}), testSecret},
		{"the signature of another timestamp", request(body, signedAt, []string{stamp}, []string{sign(testSecret, stampOf(signedAt.Add(time.Second)), body)}), testSecret},
		{"a timestamp that is not digits", request(body, signedAt, []string{" " + stamp}, []string{sign(testSecret, " "+stamp, body)}), testSecret},
		// strconv.ParseInt reads a leading plus sign, so without the digit rule a sender could
		// spell one timestamp two ways. This is the case that holds the rule, since every other
		// malformed stamp here is refused by ParseInt or by the window as well.
		{"a timestamp with a plus sign", request(body, signedAt, []string{"+" + stamp}, []string{sign(testSecret, "+"+stamp, body)}), testSecret},
		{"a timestamp zero-padded to twenty digits", request(body, signedAt, []string{"0000000000" + stamp}, []string{sign(testSecret, "0000000000"+stamp, body)}), testSecret},
		{"a negative timestamp", request(body, signedAt, []string{"-" + stamp}, []string{sign(testSecret, "-"+stamp, body)}), testSecret},
		{"an empty timestamp", request(body, signedAt, []string{""}, []string{sign(testSecret, "", body)}), testSecret},
		{"a timestamp too long to be a time", request(body, signedAt, []string{strings.Repeat("9", 20)}, []string{sign(testSecret, strings.Repeat("9", 20), body)}), testSecret},
		{"no body", request(nil, signedAt, []string{stamp}, []string{good}), testSecret},
	} {
		if p.Verify(tc.req, tc.secret) {
			t.Errorf("%s: verified", tc.name)
		}
	}
}

// The replay window is five minutes either side of the moment the delivery was received, by the
// edge's clock, inclusive at five minutes and refused one second past it. This is the
// stale-timestamp line of B15's Done when, at both edges and in both directions: a window that
// was off by one second, or that only looked backwards, fails here.
func TestVerifyRefusesAStaleOrFutureTimestamp(t *testing.T) {
	p := newProvider(t)
	body := []byte(`{"type":"event_callback","team_id":"T0PLACEHOLD"}`)
	for _, tc := range []struct {
		name   string
		offset time.Duration // how long after it was signed the delivery is received
		want   bool
	}{
		{"received the moment it was signed", 0, true},
		{"received five minutes later", slack.ReplayWindow, true},
		{"received five minutes and one second later", slack.ReplayWindow + time.Second, false},
		{"received an hour later", time.Hour, false},
		{"received five minutes earlier", -slack.ReplayWindow, true},
		{"received five minutes and one second earlier", -slack.ReplayWindow - time.Second, false},
		{"received a day earlier", -24 * time.Hour, false},
		// The header carries whole seconds, so the moment of receipt is judged by its second:
		// 999 milliseconds past the edge is still the edge.
		{"received five minutes and a fraction later", slack.ReplayWindow + 999*time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stamp := stampOf(signedAt)
			req := request(body, signedAt.Add(tc.offset), []string{stamp}, []string{sign(testSecret, stamp, body)})
			if got := p.Verify(req, testSecret); got != tc.want {
				t.Fatalf("Verify = %v, want %v", got, tc.want)
			}
		})
	}
}

// The window is judged against Request.ReceivedAt and nothing else. A provider that read its own
// clock instead would pass every case above only if the machine running the test happened to be
// in 2025, so this pins that the provider's clock is not what a delivery is judged by: the
// provider's clock is set far from the delivery, and the delivery still verifies.
func TestVerifyJudgesByTheReceiveTimeAndNotTheProvidersClock(t *testing.T) {
	far := signedAt.Add(1000 * time.Hour)
	p := newProvider(t, func(o *slack.Options) { o.Now = func() time.Time { return far } })
	body := []byte(`{"type":"event_callback","team_id":"T0PLACEHOLD"}`)
	if !p.Verify(signedRequest(body), testSecret) {
		t.Fatal("a fresh delivery was refused because the provider's own clock disagreed")
	}
}

// Slack does not sign the URL, so a delivery verifies whatever the deployment's public URL is,
// and the provider must not claim to sign it: hub.New refuses to start when a URL-signing
// provider is registered with no public base URL.
func TestVerifyIgnoresTheURLAndTheMethod(t *testing.T) {
	p := newProvider(t)
	req := signedRequest([]byte(`{"team_id":"T0PLACEHOLD"}`))
	for _, url := range []string{"", "https://example.invalid/ingress/slack", "nonsense"} {
		req.URL = url
		req.Method = "NOT-POST"
		if !p.Verify(req, testSecret) {
			t.Errorf("URL %q: did not verify", url)
		}
	}
	if _, ok := any(p).(provider.URLSigner); ok {
		t.Error("the Slack provider claims to sign the public URL")
	}
}

// Verify is handed the same Request once per candidate subscription, and the bytes it is handed
// are the bytes the outbox stores.
func TestVerifyDoesNotTouchWhatItIsHanded(t *testing.T) {
	p := newProvider(t)
	body := []byte("  {\"team_id\":\"T0PLACEHOLD\"}\n")
	before := string(body)
	req := signedRequest(body)
	if !p.Verify(req, testSecret) {
		t.Fatal("a signed delivery with surrounding whitespace did not verify, so the bytes were not taken as they are")
	}
	if string(body) != before {
		t.Errorf("Verify changed the body it was handed: %q", body)
	}
	if req.Header.Get(slack.SignatureHeader) == "" || req.Header.Get(slack.TimestampHeader) == "" {
		t.Error("Verify removed a header")
	}
}

// Verification does not parse: a signed body Slack would never send still verifies, because a
// signature check that depended on the content would answer 401 to what is really poison to park.
func TestVerifyDoesNotParse(t *testing.T) {
	p := newProvider(t)
	for _, body := range [][]byte{[]byte("not json at all"), {0xff, 0xfe, 0x00}, []byte("{")} {
		if !p.Verify(signedRequest(body), testSecret) {
			t.Errorf("a signed body of %d bytes did not verify", len(body))
		}
	}
}
