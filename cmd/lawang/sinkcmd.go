package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/gablooge/lawang/internal/operator"
)

// The variables "lawang sink" reads, besides LAWANG_API_URL and LAWANG_OPERATOR_TOKEN.
const (
	envSinkEndpoint = "LAWANG_SINK_ENDPOINT"
	envSinkToken    = "LAWANG_SINK_TOKEN" //nolint:gosec // G101: the name of a variable, not a credential
)

const sinkUsage = `
Configuring a tenant's sink (lawang sink):
  A client of a running serve, like connect, reading LAWANG_API_URL and LAWANG_OPERATOR_TOKEN as
  connect does, and the sink from:
  LAWANG_SINK_ENDPOINT
      Where the worker posts the tenant's records (the http sink's wire protocol, v1): https://...,
      or plain http when serve and the worker run with LAWANG_INSECURE_SINKS=true.
  LAWANG_SINK_TOKEN
      The bearer token the receiver knows the tenant by.
  Running it again replaces the sink. DELETE /v1/sink removes it.
`

// configureSink stores the tenant's sink through PUT /v1/sink, with the endpoint and token from the
// environment, and prints what the API answered: the kind and the endpoint's origin.
func configureSink(ctx context.Context, getenv func(string) string, stdout io.Writer) error {
	base, err := apiBase(getenv(envAPIURL))
	if err != nil {
		return err
	}
	token := getenv(envOperatorToken)
	if token == "" {
		return connectError(envOperatorToken + " is not set")
	}
	req := operator.SinkRequest{Endpoint: getenv(envSinkEndpoint), Token: getenv(envSinkToken)}
	if req.Endpoint == "" {
		return connectError(envSinkEndpoint + " is not set")
	}
	if req.Token == "" {
		return connectError(envSinkToken + " is not set")
	}

	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	c := &client{
		base:  base,
		token: token,
		http: &http.Client{
			// A redirect would carry the operator token, and the sink's, somewhere this command was
			// not pointed at.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	body, err := c.call(ctx, http.MethodPut, "/v1/sink", req)
	if err != nil {
		return err
	}
	var got operator.Sink
	if err := json.Unmarshal(body, &got); err != nil || got.Kind == "" {
		return connectError("the API answered with something that is not a sink")
	}
	fmt.Fprintf(stdout, "sink configured: %s at %s\n", got.Kind, got.Origin)
	return nil
}
