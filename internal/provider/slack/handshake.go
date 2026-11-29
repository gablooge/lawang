package slack

import (
	"bytes"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gablooge/lawang/internal/provider"
)

// maxChallengeBody bounds what Handshake will decode. Slack's url_verification body is three short
// fields, a little over a hundred bytes; four kilobytes is far above that, and keeps a stranger's
// one-megabyte body that happens to contain the word from being parsed twice on the accept path.
const maxChallengeBody = 4 << 10

// maxChallenge bounds the challenge that is echoed. Slack's is a few dozen characters.
const maxChallenge = 256

// challengeMarker is the cheap discriminator Handshake looks for before it parses anything.
var challengeMarker = []byte(`"url_verification"`)

// challengeBody is the url_verification request
// (https://docs.slack.dev/reference/events/url_verification/). Its token field is Slack's
// deprecated verification token, and it is deliberately not read: it authenticates nothing that
// the signature does not, and it is a credential this package would then be holding.
type challengeBody struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
}

// challengeReply is the answer Slack accepts in JSON: the challenge, echoed.
type challengeReply struct {
	Challenge string `json:"challenge"`
}

// Handshake answers Slack's URL challenge, the url_verification request Slack sends when an app's
// request URL is set, and reports false for everything else.
//
// It runs on every delivery before anything is verified, so it is cheap first: a body over
// maxChallengeBody, or one that does not contain the quoted word url_verification, is not a
// challenge and costs one bounded search. Only then is the body decoded, and only a JSON object
// whose type is exactly url_verification is answered. Anything else, a message whose text quotes
// the word included, goes on down the accept path.
//
// When the provider was given a signing secret, the challenge must carry a v0 signature under it,
// received within ReplayWindow of receivedAt, the edge's receive time, or it is answered 400 and
// not echoed. It is the clock a delivery is judged by, and never one this provider reads. A
// handshake has no subscription to check against, which is why this is the app's secret from
// configuration and not a row's. Without one, the challenge is echoed unchecked, which proves
// only that this endpoint echoes. 401 is not an option for the refusal: the status table keeps it
// for a delivery whose signature failed, and the edge refuses it from a handshake.
//
// The echo is a stranger's text, so it is held to Slack's own alphabet first (letters, digits,
// '-' and '_'), and the reply is application/json written by encoding/json, never text spliced
// into a document.
func (p *Provider) Handshake(r *http.Request, body []byte, receivedAt time.Time) (provider.Reply, bool) {
	if len(body) > maxChallengeBody || !bytes.Contains(body, challengeMarker) {
		return provider.Reply{}, false
	}
	var c challengeBody
	if err := decode(body, &c); err != nil || c.Type != "url_verification" {
		return provider.Reply{}, false
	}
	if len(p.signingSecret) > 0 {
		var h provider.Header
		if r != nil {
			h = provider.NewHeader(r.Header)
		}
		if !verifyV0(h, body, receivedAt, p.signingSecret) {
			return refusedChallenge(), true
		}
	}
	if !validChallenge(c.Challenge) {
		return refusedChallenge(), true
	}
	out, err := json.Marshal(challengeReply{Challenge: c.Challenge})
	if err != nil {
		return refusedChallenge(), true // unreachable: a struct of one checked string marshals
	}
	return provider.Reply{Status: http.StatusOK, ContentType: "application/json", Body: out}, true
}

// refusedChallenge is the one answer to a challenge this provider will not echo. It says nothing
// about why, because the sender is a stranger until proven otherwise.
func refusedChallenge() provider.Reply {
	return provider.Reply{Status: http.StatusBadRequest, Body: []byte("bad challenge\n")}
}

// validChallenge reports whether s is a challenge this provider will echo: 1 to maxChallenge of
// A-Z a-z 0-9 '-' and '_'. Slack's own challenges are alphanumeric; the two punctuation marks are
// the URL-safe ones, in case the alphabet ever widens to base64url.
func validChallenge(s string) bool {
	if s == "" || len(s) > maxChallenge {
		return false
	}
	for i := range len(s) {
		c := s[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}
