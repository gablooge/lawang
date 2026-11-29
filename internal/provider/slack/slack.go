// Package slack is the Slack provider: the Events API's URL challenge, its v0 signature with the
// replay window, the parse of a message event, the direct API client that hydrates one, and the
// normalizer that turns it into a record (docs/architecture.md, section 7, and
// docs/adr/0019-slack-provider.md).
//
// What it implements, and what it deliberately does not:
//
//   - provider.Provider and provider.WebhookSource. The Events API is the only way changes arrive
//     in v0.1; the reconciler is B22.
//   - provider.Registrar (B19), which registers nothing at Slack: it proves which workspace a
//     tenant's bot token is for, with auth.test, and records that workspace (registrar.go).
//   - provider.Degrader, unlike ClickUp. A Slack message event carries the channel the message
//     is in, and the channel is all the scope is made of, so a record built from the body alone
//     derives the same scope through the same function as a hydrated one (ADR 4, decision 7).
//   - provider.Ignorer, for message_deleted, which carries the deleted text and is never stored.
//   - NOT provider.URLSigner. Slack v0 signs a timestamp header and the body, and not the URL.
//
// # Everything here is hostile input
//
// A delivery arrives from the public internet, signed or not, and Handshake, Verify, DeliveryKeys
// and Parse all run on bytes nobody has vouched for. So no error in this package quotes the
// delivery, every identifier read out of one is held to a grammar before it is used, and nothing
// is built out of a field this package has not checked.
//
// # Fixtures
//
// Every payload under testdata is synthesized from Slack's published documentation and not
// recorded from a live workspace (testdata/README.md says what a recording replaces and what to
// look at).
package slack

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/tenancy"
)

// Key is the internal provider key, the first segment of every Slack scope id and external id and
// part of every Slack record id. ADR 3 freezes its grammar and record.ValidProviderKey owns the
// rule; the registry checks this string against it at start-up.
const Key = "slack"

// SignatureHeader carries "v0=" and the hex HMAC-SHA256 of the base string, and TimestampHeader
// carries the epoch seconds that base string begins with
// (https://docs.slack.dev/authentication/verifying-requests-from-slack/).
const (
	SignatureHeader = "X-Slack-Signature"
	TimestampHeader = "X-Slack-Request-Timestamp"
)

// signatureVersion is the only scheme version this package knows. It is the prefix of the
// signature header and the first field of the base string.
const signatureVersion = "v0"

// ReplayWindow is how far X-Slack-Request-Timestamp may be from the moment the delivery was
// received, in either direction, and still verify. It is Slack's own figure: "reject requests
// whose timestamp differs from local time by more than five minutes". A delivery exactly five
// minutes off is inside it, and one second more is not.
//
// It is the bound on replay, and nothing else: within it a captured delivery re-sent verbatim
// verifies again, and the outbox's delivery id is what makes that a no-op rather than a second
// record.
const ReplayWindow = 5 * time.Minute

// ContainerKindChannel is the one container kind this provider mints, for every conversation:
// a public or a private channel, a direct message, a group direct message. See scopeFor for why a
// direct message is not a kind of its own.
const ContainerKindChannel = "channel"

// ErrNoToken reports a tenant with no Slack bot token. It is a refusal and never a default:
// hydration without a credential would reach Slack as an anonymous request and be refused, and
// the delivery would walk the retry ladder with nothing to say.
var ErrNoToken = errors.New("slack: no bot token for this tenant")

// Tokens hands out one tenant's Slack bot token. It is the seam the vault fills (B13): a
// Credential is opaque at the provider interface, and this package needs exactly one string from
// it, so it asks for that and nothing else.
//
// What it returns is secret material. It never reaches a log line, an error, a record or a
// metric label, and this package puts it in one place only, the Authorization header of a request
// to Slack.
type Tokens interface {
	Token(ctx context.Context, t tenancy.ID) (string, error)
}

// Options configure a Provider. Everything but Tokens has a default.
type Options struct {
	// Tokens is required. A provider that cannot fetch a credential can hydrate nothing, so New
	// refuses a nil one rather than failing on every delivery.
	Tokens Tokens
	// SigningSecret is the Slack app's signing secret, used for one thing: checking the URL
	// challenge Slack sends when the request URL is configured, which arrives before any
	// subscription row exists and so cannot be checked against one. Empty means the challenge is
	// answered unchecked, which is what a deployment that has not configured its app yet can do
	// (docs/roadmap.md, M3: "signature-checked when a signing secret is set"). Deliveries are
	// never checked against it: they are checked against their subscription's own secret.
	SigningSecret []byte
	// BaseURL is where the Web API is, without a trailing slash. Empty means DefaultBaseURL.
	BaseURL string
	// HTTPClient talks to the API. Nil means a client of this package's own, with a timeout and
	// redirects turned off.
	HTTPClient *http.Client
	// PerMinute is what the rate limiter allows. Zero means DefaultPerMinute.
	PerMinute int
	// Burst is how many requests may be made back to back. Zero means DefaultBurst.
	Burst int
	// Now is the clock the rate limiter reads. Nil means time.Now. Deliveries and challenges are
	// judged by the edge's receive time (provider.Request.ReceivedAt, and Handshake's receivedAt),
	// and never by this one.
	Now func() time.Time
}

// Provider is the Slack integration. Build one with New and register it like any other provider.
// It is safe for concurrent use: everything in it is either immutable or, in the rate limiter's
// case, guarded by its own mutex.
type Provider struct {
	api           *api
	signingSecret []byte
}

// New returns a Slack provider. It refuses an Options with no Tokens, and a BaseURL that is not an
// absolute http or https URL without a query or a fragment, because that string is the prefix of
// every request this package makes.
func New(opts Options) (*Provider, error) {
	a, err := newAPI(opts)
	if err != nil {
		return nil, err
	}
	return &Provider{
		api: a,
		// A copy, so that a caller who reuses its buffer cannot change what challenges are
		// checked against.
		signingSecret: append([]byte(nil), opts.SigningSecret...),
	}, nil
}

// Key is the provider key.
func (p *Provider) Key() string { return Key }

// Verify reports whether the delivery is signed with secret under Slack's v0 scheme, and was
// received within ReplayWindow of the time it was signed.
//
// The base string is "v0:" + the X-Slack-Request-Timestamp header as it was sent + ":" + the exact
// request bytes, and the signature is "v0=" and the lowercase hex of its HMAC-SHA256, compared in
// constant time. The timestamp is compared against r.ReceivedAt, the edge's own clock, and a
// Request that carries no receive time is refused rather than assumed fresh.
//
// It never errors and never panics. A missing secret, a missing receive time, a missing or
// repeated header, a timestamp that is not a run of digits, one outside the window, a signature
// of another version, one that is not hex and one of the wrong length are all a plain false
// (architecture principle 1). It reads r and writes to nothing: the hub hands the same Request to
// every candidate subscription.
//
// Slack does not sign the URL, so r.Method and r.URL are not read, which is why this provider is
// not a provider.URLSigner.
func (p *Provider) Verify(r provider.Request, secret []byte) bool {
	return verifyV0(r.Header, r.Body, r.ReceivedAt, secret)
}

// verifyV0 is the scheme, shared by Verify and by the challenge check, so that the two cannot
// disagree about what a signature is.
func verifyV0(h provider.Header, body []byte, receivedAt time.Time, secret []byte) bool {
	if len(secret) == 0 {
		return false // fail closed: a missing secret verifies nothing
	}
	if receivedAt.IsZero() {
		// Fail closed: a window with no "now" is no window. The window below would refuse the
		// zero time on its own, since its second is in the year 1 and no ten-digit stamp is
		// within five minutes of it, so this arm changes no answer today and a mutation that
		// removes it survives. It is the refusal written down by name, for the caller who
		// forgot to stamp the request, rather than left to an arithmetic accident.
		return false
	}
	stamps, sigs := h.Values(TimestampHeader), h.Values(SignatureHeader)
	if len(stamps) != 1 || len(sigs) != 1 {
		// Two headers are two claims where the scheme allows one, and picking either is how a
		// smuggled second value gets its chance.
		return false
	}
	stamp := stamps[0]
	if !fresh(stamp, receivedAt) {
		return false
	}
	hexDigest, ok := strings.CutPrefix(sigs[0], signatureVersion+"=")
	if !ok {
		return false
	}
	// The err arm matters for the same reason it does in the ClickUp provider: hex.DecodeString
	// returns the bytes it decoded before an error, so a correct digest followed by something
	// that is not hex would otherwise decode to exactly the right 32 bytes and verify.
	want, err := hex.DecodeString(hexDigest)
	if err != nil || len(want) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(signatureVersion + ":" + stamp + ":"))
	_, _ = mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

// fresh reports whether stamp is epoch seconds within ReplayWindow of receivedAt, in either
// direction. A timestamp from the future is refused like one from the past: Slack's own check is
// on the absolute difference, and a clock that is far ahead is as much a replay risk as one that
// is far behind, since a delivery signed for later stays inside the window for longer.
//
// The comparison is on whole seconds, which is what the header carries, so receivedAt is
// truncated to its second first. Neither subtraction can overflow: the stamp is a non-negative
// int64 of at most maxStampDigits digits, and receivedAt's Unix seconds are positive for any
// clock this program runs under.
func fresh(stamp string, receivedAt time.Time) bool {
	if stamp == "" || len(stamp) > maxStampDigits || !digits(stamp) {
		return false
	}
	sent, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return false
	}
	now := receivedAt.Unix()
	window := int64(ReplayWindow / time.Second)
	return sent >= now-window && sent <= now+window
}

// maxStampDigits bounds the timestamp header. Epoch seconds are ten digits until the year 2286,
// and nineteen is what an int64 holds; a longer run is refused before it is parsed. Like the
// ClickUp provider's maxDigits it refuses a zero-padded run that ParseInt would read happily:
// without it, a stamp padded to twenty digits and signed as padded would verify, which is a second
// spelling of one signed moment. TestVerifyRefuses has that case.
const maxStampDigits = 19

// badDelivery is every refusal of a body, and it never quotes one. what says which part of the
// delivery was wrong, in this package's own words.
func badDelivery(what string) error { return fmt.Errorf("%w: %s", ErrBadDelivery, what) }
