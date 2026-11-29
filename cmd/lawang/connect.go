package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/record"
)

// The variables "lawang connect" reads. It is a client of the /v1 API and not a role, so it does
// not read config.Load's variables and config.Load does not read these.
const (
	envAPIURL        = "LAWANG_API_URL"
	envOperatorToken = "LAWANG_OPERATOR_TOKEN"
	envConnectPrefix = "LAWANG_CONNECT_"
)

// connectFields are the credential fields "lawang connect" can carry, each read from
// LAWANG_CONNECT_ followed by the field name in upper case. They are vault.Credential field names;
// a provider takes the ones it needs and refuses a credential without them by name.
var connectFields = []string{"token", "client_id", "client_secret"}

// connectTimeout bounds the whole of one "lawang connect": two requests, the second of which waits
// for the provider's webhooks to be registered.
const connectTimeout = 60 * time.Second

const connectUsage = `
Connecting a provider (lawang connect <provider>):
  A client of a running serve. Every secret comes from the environment, never from an argument,
  because arguments are visible to every process on the machine.
  LAWANG_API_URL
      Where serve is: https://..., or http:// to a loopback address only, since the operator token
      travels with every request.
  LAWANG_OPERATOR_TOKEN
      The operator credential "lawang operator issue" printed. It decides the tenant.
  LAWANG_CONNECT_TOKEN, LAWANG_CONNECT_CLIENT_ID, LAWANG_CONNECT_CLIENT_SECRET
      The provider credential's fields; set the ones the provider needs (ClickUp: the token).
`

// connectError is a refusal "lawang connect" prints as it stands. Nothing in one quotes a value.
type connectError string

func (e connectError) Error() string { return string(e) }

// connect creates the tenant's connection to a provider through /v1 and completes it with the
// credential in the environment. Both calls are safe to repeat: creating an existing connection
// returns it, and completing an active one re-registers in place.
func connect(ctx context.Context, providerKey string, getenv func(string) string, stdout io.Writer) error {
	if !record.ValidProviderKey(providerKey) {
		return connectError("the provider is not a provider key (a lowercase letter, then lowercase letters, digits and underscores)")
	}
	base, err := apiBase(getenv(envAPIURL))
	if err != nil {
		return err
	}
	token := getenv(envOperatorToken)
	if token == "" {
		return connectError(envOperatorToken + " is not set")
	}
	fields := map[string]string{}
	for _, f := range connectFields {
		if v := getenv(envConnectPrefix + strings.ToUpper(f)); v != "" {
			fields[f] = v
		}
	}
	if len(fields) == 0 {
		return connectError("no credential field is set: set " + envConnectPrefix + "TOKEN, or the fields the provider needs")
	}

	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	c := &client{
		base:  base,
		token: token,
		http: &http.Client{
			// A redirect would carry the operator token somewhere this command was not pointed at.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if _, err := c.call(ctx, http.MethodPost, "/v1/connections", operator.CreateRequest{Provider: providerKey}); err != nil {
		return err
	}
	body, err := c.call(ctx, http.MethodPost, "/v1/connections/"+providerKey+"/complete",
		operator.CompleteRequest{Credential: fields})
	if err != nil {
		return err
	}
	var conn operator.Connection
	if err := json.Unmarshal(body, &conn); err != nil {
		return connectError("the API answered with something that is not a connection")
	}
	fmt.Fprintf(stdout, "connected %s: %s, %d subscriptions\n", conn.Provider, conn.State, len(conn.Subscriptions))
	for _, s := range conn.Subscriptions {
		fmt.Fprintf(stdout, "  %s covers %s\n", s.ID, s.Resource)
	}
	return nil
}

// apiBase validates LAWANG_API_URL. The error names the variable and never its value.
func apiBase(raw string) (string, error) {
	if raw == "" {
		return "", connectError(envAPIURL + " is not set")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") {
		return "", connectError(envAPIURL + " must be an absolute URL with a host and nothing after it")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !loopback(u.Hostname()) {
			return "", connectError(envAPIURL + " may be http only for a loopback address: the operator token would cross the network in the clear")
		}
	default:
		return "", connectError(envAPIURL + " must be an http or https URL")
	}
	return u.Scheme + "://" + u.Host, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type client struct {
	base, token string
	http        *http.Client
}

// maxAnswer bounds what is read of an answer.
const maxAnswer = 1 << 20

// call makes one request and returns the body of a 2xx answer. Any other answer is an error
// carrying the status and the API's own message, which never quotes a value.
func (c *client) call(ctx context.Context, method, path string, v any) ([]byte, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, connectError("the request could not be encoded")
	}
	// G704, here and at Do below: the URL is LAWANG_API_URL, which apiBase held to an origin,
	// followed by a constant path and a provider key held to its grammar.
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body)) //nolint:gosec // G704: see above
	if err != nil {
		return nil, connectError("the request could not be built")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req) //nolint:gosec // G704: see above
	if err != nil {
		// Not the error itself, which quotes the URL.
		if ctx.Err() != nil {
			return nil, fmt.Errorf("the API did not answer in time: %w", ctx.Err())
		}
		return nil, connectError("the API could not be reached at " + envAPIURL)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return nil, connectError("the API's answer could not be read")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return answer, nil
	}
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(answer, &e) != nil || e.Error == "" {
		return nil, fmt.Errorf("%w: status %d", errAPIRefused, resp.StatusCode)
	}
	return nil, fmt.Errorf("%w: status %d: %s", errAPIRefused, resp.StatusCode, e.Error)
}

var errAPIRefused = errors.New("the API refused the request")
