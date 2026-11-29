package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/ratelimit"
)

// DefaultBaseURL is where Slack's Web API is. A test points a Provider at a fake server instead.
const DefaultBaseURL = "https://slack.com/api"

// DefaultPerMinute is what the rate limiter allows each workspace. Slack's limits are per method,
// per workspace, per app (https://docs.slack.dev/apis/web-api/rate-limits/), so the limiter keeps
// one bucket per team id (internal/provider/ratelimit.Keyed) and one workspace's traffic never
// spends another's. Fifty is the floor of Slack's Tier 3, which is what conversations.info is in
// (users.info is Tier 4, which is higher), and the bucket covers both methods together, so a
// deployment that leaves it alone stays inside both for each workspace's hydration traffic.
//
// Neither method is one of the two Slack restricted in 2025 for commercially distributed apps
// outside the Marketplace (conversations.history and conversations.replies, issue #38), and this
// package calls neither: the message text comes from the event, which Slack signed, and not from
// the history.
const DefaultPerMinute = 50

// DefaultBurst is how many requests may be made back to back before the limiter starts pacing.
const DefaultBurst = 10

// DefaultTimeout bounds one request to Slack, from dialling to the last byte.
const DefaultTimeout = 30 * time.Second

// maxResponseBytes bounds what this package reads from Slack. A user or a conversation object is
// a few kilobytes; one megabyte is generous, and it exists because a response is a remote
// system's to size.
const maxResponseBytes = 1 << 20

// ErrRateLimited reports a request that was not made, or not answered, because of a rate limit:
// this package's own limiter would not make it, or Slack answered 429 or ok false with
// "ratelimited". It wraps provider.ErrRateLimited, so internal/pipeline neither dead-letters it
// nor degrades it: the delivery goes back on the retry ladder, which is what paces the drain, and
// is hydrated, with its author's name, once the workspace's limit allows.
var ErrRateLimited = fmt.Errorf("slack: rate limited: %w", provider.ErrRateLimited)

// ErrAPI reports a call to Slack that did not come back with what was asked for. Its message
// carries the status, Slack's error code when it is one of the short codes Slack documents, and
// this package's own words, never the response body and never the request URL: an error reaches
// a log line and the outbox's last_error column, and a remote system's text does not belong in
// either.
var ErrAPI = errors.New("slack: the API call failed")

// ErrNotFound reports a user or a conversation the API does not have, or will not show this token.
// It is separate from ErrAPI because an operator reads it differently.
var ErrNotFound = errors.New("slack: the API does not have it")

// notFound is every error code Slack answers for "no such object" on the two methods called here
// (https://docs.slack.dev/reference/methods/users.info/,
// https://docs.slack.dev/reference/methods/conversations.info/).
var notFound = map[string]bool{
	"user_not_found":    true,
	"user_not_visible":  true,
	"channel_not_found": true,
}

// api is the direct Slack client: one HTTP client, one rate limiter keyed by workspace, and the
// base URL.
type api struct {
	base    string
	client  *http.Client
	tokens  Tokens
	limiter *ratelimit.Keyed
}

func newAPI(opts Options) (*api, error) {
	if opts.Tokens == nil {
		// Fail closed at construction. A provider with no way to fetch a credential would accept
		// every delivery and fail every hydration.
		return nil, errors.New("slack: New needs a Tokens")
	}
	base := opts.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	base = strings.TrimSuffix(base, "/")
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" ||
		u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		// The base URL is the prefix of every request this package makes, and a tenant's token
		// goes on every one of them.
		return nil, errors.New("slack: BaseURL must be an absolute http or https URL with no query, fragment or userinfo")
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: DefaultTimeout,
			// A redirect would be followed with the Authorization header still on the request when
			// it stays on one host. A 3xx comes back as itself instead.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	perMinute := opts.PerMinute
	if perMinute == 0 {
		perMinute = DefaultPerMinute
	}
	burst := opts.Burst
	if burst == 0 {
		burst = DefaultBurst
	}
	lim, err := ratelimit.NewKeyed(perMinute, burst, opts.Now)
	if err != nil {
		return nil, fmt.Errorf("slack: PerMinute and Burst: %w", err)
	}
	return &api{base: base, client: client, tokens: opts.Tokens, limiter: lim}, nil
}

// answer is the part of every Web API response this package reads first: Slack answers 200 to a
// call it refused, with ok false and a short error code.
type answer struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// call makes one GET request to a Web API method on behalf of one workspace, and decodes its
// body into out.
//
// team is the workspace the request spends the allowance of: Slack counts a bot token's calls
// against the workspace it was issued in. It is the delivery's team id, which parseDelivery held
// to validID. The limiter refuses rather than waits, because hydration runs on a drain goroutine
// holding a claimed row on a lease (internal/provider/ratelimit says why).
//
// method is a constant of this package and query comes from url.Values, so nothing a delivery
// carries can reach the URL as anything but one parameter value.
func (a *api) call(ctx context.Context, team, token, method string, query url.Values, out any) error {
	if !a.limiter.Allow(team) {
		return ErrRateLimited
	}
	u := a.base + "/" + method + "?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return fmt.Errorf("%w: the request could not be built", ErrAPI)
	}
	// A bot token goes in the Authorization header as a bearer token
	// (https://docs.slack.dev/authentication/tokens/). This is the only place in the program a
	// Slack token is written anywhere.
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	// G704 (SSRF) is answered by construction: every byte of u comes from a.base, which newAPI
	// held to an absolute http or https origin with no query, fragment or userinfo, from a method
	// name that is a constant of this package, and from url.Values, which escapes what it
	// encodes. Nothing a delivery or an API answer carries can add a segment, a host or a scheme.
	resp, err := a.client.Do(req) //nolint:gosec // G704: see above
	if err != nil {
		// Never the error itself: an *url.Error quotes the request URL. The context's own error
		// is kept, because the worker's shutdown is told apart by it.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%w: %w", ErrAPI, ctxErr)
		}
		return fmt.Errorf("%w: the request did not complete", ErrAPI)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		return ErrRateLimited
	default:
		return fmt.Errorf("%w: status %d", ErrAPI, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("%w: the response could not be read", ErrAPI)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("%w: the response is over %d bytes", ErrAPI, maxResponseBytes)
	}
	var head answer
	if err := json.Unmarshal(body, &head); err != nil {
		// The decoder's message quotes the body.
		return fmt.Errorf("%w: the response is not the JSON this call expects", ErrAPI)
	}
	if !head.OK {
		switch {
		case notFound[head.Error]:
			return ErrNotFound
		case head.Error == "ratelimited":
			return ErrRateLimited
		case errorCode(head.Error):
			// A short code from Slack's own documented vocabulary ("invalid_auth",
			// "missing_scope") says what to fix, and it cannot carry a secret or a stranger's
			// sentence, so it is the one piece of the answer that is kept. It is kept as an
			// errorCodeErr, so that a caller can act on the code without matching text.
			return fmt.Errorf("%w: %w", ErrAPI, errorCodeErr(head.Error))
		default:
			return fmt.Errorf("%w: Slack refused the call", ErrAPI)
		}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%w: the response is not the JSON this call expects", ErrAPI)
	}
	return nil
}

// errorCodeErr is one of Slack's error codes, as an error. Only call makes one, and only from a
// string errorCode has accepted.
type errorCodeErr string

func (e errorCodeErr) Error() string { return string(e) }

// errorCode reports whether s has the shape of one of Slack's error codes: 1 to 64 of a-z and
// underscore.
func errorCode(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < 'a' || c > 'z') && c != '_' {
			return false
		}
	}
	return true
}

// user fetches one user (https://docs.slack.dev/reference/methods/users.info/).
func (a *api) user(ctx context.Context, team, token, userID string) (user, error) {
	var out struct {
		User user `json:"user"`
	}
	err := a.call(ctx, team, token, "users.info", url.Values{"user": {userID}}, &out)
	return out.User, err
}

// conversation fetches one conversation
// (https://docs.slack.dev/reference/methods/conversations.info/).
func (a *api) conversation(ctx context.Context, team, token, channelID string) (conversation, error) {
	var out struct {
		Channel conversation `json:"channel"`
	}
	err := a.call(ctx, team, token, "conversations.info", url.Values{"channel": {channelID}}, &out)
	return out.Channel, err
}
