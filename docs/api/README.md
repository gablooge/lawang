# The `/v1` operator API

`lawang serve` answers the operator API under `/v1`, next to the webhook edge. Through it an
operator sees what the deployment serves, connects a tenant to a provider (creates the
connection, completes it with the provider credential, so that Lawang registers the provider's
webhooks, reads it and deletes it), and sets where the worker delivers the tenant's records: its
sink.

- **The spec** is [`openapi.yaml`](openapi.yaml), OpenAPI 3.1: every endpoint, body, error and
  status code. A test in `internal/operator` fails when a route is mounted without a spec entry or
  the spec lists one the API does not mount, and checks every answer the package's tests get
  against it.
- **This walkthrough is tested too**: `internal/operator` runs every `curl` step below against the
  API, with ClickUp served by a fake, and compares each answer with the one shown here (only the
  timestamps, the ids and ClickUp's webhook ids differ from run to run).
- **The design** is [ADR 17](../adr/0017-operator-api.md), and for the sink
  [ADR 18](../adr/0018-tenant-sink.md).
- **`lawang connect <provider>`** does the create and the complete below in one command, reading
  every secret from the environment, and **`lawang sink`** sets the sink the same way. Use them
  unless you are writing a client of your own.

Lawang is pre-alpha: this API may still change before v0.1.0.

## Before you start

**Never put a token on a command line.** Arguments are visible to every process on the machine,
so the examples keep the operator token in an environment variable and hand it to `curl` through a
header file, and pipe the provider credential in on standard input. `printf` is a shell builtin,
so neither value appears in a process list.

Issue an operator credential for a tenant. It runs against the database directly, with the same
environment as `serve` (`LAWANG_DATABASE_URL` among it), and prints the token once; only its
SHA-256 is stored, so it cannot be shown again. Issuing another leaves the first valid, and
`lawang operator revoke <tenant>` revokes every credential of the tenant.

```sh
export LAWANG_OPERATOR_TOKEN="$(lawang operator issue acme)"
# In the compose stack (make compose-up), the same command runs in the serve image:
#   export LAWANG_OPERATOR_TOKEN="$(docker compose run --rm --no-deps -T serve operator issue acme)"

export LAWANG_API_URL=http://localhost:8080
umask 077
LAWANG_AUTH="$(mktemp)"
printf 'Authorization: Bearer %s\n' "$LAWANG_OPERATOR_TOKEN" > "$LAWANG_AUTH"
```

The token decides the tenant. No path, query or body names one, and a body that tries is refused.
Remove the header file when you are done (`rm "$LAWANG_AUTH"`).

## Check the credential

```sh
curl -sS -H @"$LAWANG_AUTH" "$LAWANG_API_URL/v1/health"
```

<!-- response: GET /v1/health 200 -->
```json
{"status":"ok","tenant":"acme"}
```

Without a credential, or with one that is malformed, revoked or unknown, every endpoint answers
the same 401 with a `WWW-Authenticate: Bearer realm="lawang"` challenge:

```sh
curl -sS "$LAWANG_API_URL/v1/health"
```

<!-- response: GET /v1/health 401 -->
```json
{"error":"api: an operator credential is required"}
```

## See what this deployment serves

```sh
curl -sS -H @"$LAWANG_AUTH" "$LAWANG_API_URL/v1/providers"
```

<!-- response: GET /v1/providers 200 -->
```json
{"providers":[{"key":"clickup","capabilities":["webhook","registrar"]}]}
```

`registrar` means completing a connection registers the provider's webhooks for you. One provider
on its own:

```sh
curl -sS -H @"$LAWANG_AUTH" "$LAWANG_API_URL/v1/providers/clickup"
```

<!-- response: GET /v1/providers/{provider} 200 -->
```json
{"key":"clickup","capabilities":["webhook","registrar"]}
```

## Create a connection

```sh
curl -sS -H @"$LAWANG_AUTH" -H 'Content-Type: application/json' \
  --data '{"provider":"clickup"}' "$LAWANG_API_URL/v1/connections"
```

<!-- response: POST /v1/connections 201 -->
```json
{"provider":"clickup","state":"pending","created_at":"2026-11-29T09:00:00.412337Z","updated_at":"2026-11-29T09:00:00.412337Z","subscriptions":[]}
```

A provider this deployment does not serve is a 404. So, today, is a body with no `provider`,
where a 400 is meant: that is a known defect, tracked in
[#84](https://github.com/gablooge/lawang/issues/84), so treat the two alike for now.

Creating it again is safe: the existing connection comes back unchanged, with 200 instead of 201.

```sh
curl -sS -H @"$LAWANG_AUTH" -H 'Content-Type: application/json' \
  --data '{"provider":"clickup"}' "$LAWANG_API_URL/v1/connections"
```

<!-- response: POST /v1/connections 200 -->
```json
{"provider":"clickup","state":"pending","created_at":"2026-11-29T09:00:00.412337Z","updated_at":"2026-11-29T09:00:00.412337Z","subscriptions":[]}
```

## Complete it with the provider credential

The body is the credential's named fields; ClickUp takes `token`, a personal API token. It is
sealed into the vault and never comes back in any answer. Lawang then registers one webhook per
workspace the token can see, which needs `LAWANG_PUBLIC_BASE_URL` set on `serve` (503 without it).

```sh
printf '{"credential":{"token":"%s"}}' "$CLICKUP_TOKEN" |
  curl -sS -H @"$LAWANG_AUTH" -H 'Content-Type: application/json' \
    --data-binary @- "$LAWANG_API_URL/v1/connections/clickup/complete"
```

<!-- response: POST /v1/connections/{provider}/complete 200 -->
```json
{"provider":"clickup","state":"active","created_at":"2026-11-29T09:00:00.412337Z","updated_at":"2026-11-29T09:00:02.090183Z","subscriptions":[{"id":"01JDQ6B3Z8V4K2M9N5P7R1S3T6","resource":"9012345","external":"4b6c0a2e-1f3d-4e5a-9b8c-7d6e5f4a3b2c"}]}
```

Completing again re-registers in place: the webhooks are updated rather than created, the
subscriptions keep their ids, and nothing is duplicated. A workspace the token can no longer see
is deregistered. A token the provider refuses is a 400, and leaves the connection, and the
credential stored before, exactly as they were:

```sh
printf '{"credential":{"token":"%s"}}' "$WRONG_TOKEN" |
  curl -sS -H @"$LAWANG_AUTH" -H 'Content-Type: application/json' \
    --data-binary @- "$LAWANG_API_URL/v1/connections/clickup/complete"
```

<!-- response: POST /v1/connections/{provider}/complete 400 -->
```json
{"error":"provider: the credential was refused: clickup: the API call failed: the token was refused (status 401)"}
```

## Read it

One connection, with its subscriptions (never their webhook secrets):

```sh
curl -sS -H @"$LAWANG_AUTH" "$LAWANG_API_URL/v1/connections/clickup"
```

<!-- response: GET /v1/connections/{provider} 200 -->
```json
{"provider":"clickup","state":"active","created_at":"2026-11-29T09:00:00.412337Z","updated_at":"2026-11-29T09:00:02.090183Z","subscriptions":[{"id":"01JDQ6B3Z8V4K2M9N5P7R1S3T6","resource":"9012345","external":"4b6c0a2e-1f3d-4e5a-9b8c-7d6e5f4a3b2c"}]}
```

Every connection of the tenant. **A listing carries no subscriptions**: the array is always empty
here, so read the connection itself to see them.

```sh
curl -sS -H @"$LAWANG_AUTH" "$LAWANG_API_URL/v1/connections"
```

<!-- response: GET /v1/connections 200 -->
```json
{"connections":[{"provider":"clickup","state":"active","created_at":"2026-11-29T09:00:00.412337Z","updated_at":"2026-11-29T09:00:02.090183Z","subscriptions":[]}]}
```

## Delete it

Every webhook is deregistered at the provider first, each subscription row deleted after its
webhook, then the credential is revoked and the connection deleted. If the provider refuses a
deregistration, the deletion stops there with everything not yet removed left in place, and the
same request can be repeated (400: complete the connection again with a token that works first;
502: the provider did not answer as it should). A deletion waits for a renewal of the
connection's subscriptions that is in flight, and deregisters what that renewal wrote, as long as
the renewal's lock session lives; if the worker loses it in the middle of a renewal, one webhook
can be left at the provider that no row records, so check the provider's webhook list after the
worker reports a lost sweep lock. A 503 means the deletion waited longer than the request for a
slow renewal, or that its own lock was lost and the loss was noticed before it finished ("run the
request again"): repeat it. A deletion whose lock is lost and that finishes before the loss is
noticed (up to ten seconds) answers 200, and a renewal running in that window can leave one
webhook that no row records and that repeating the request cannot remove; the fence for that is
issue #75's.

**For Slack, uninstall the app from the workspace as well.** Lawang registers nothing per
workspace at Slack, so a deletion deregisters nothing there, and the deployment's Slack app keeps
sending the workspace's events, each of them parked as unowned, until it is uninstalled.

```sh
curl -sS -H @"$LAWANG_AUTH" -X DELETE "$LAWANG_API_URL/v1/connections/clickup"
```

<!-- response: DELETE /v1/connections/{provider} 200 -->
```json
{"deleted":"clickup"}
```

After that, the connection is gone, and so is any connection of another tenant, which the API
never shows:

```sh
curl -sS -H @"$LAWANG_AUTH" "$LAWANG_API_URL/v1/connections/clickup"
```

<!-- response: GET /v1/connections/{provider} 404 -->
```json
{"error":"api: no connection to this provider"}
```

## Set the tenant's sink

The worker posts the tenant's records to one endpoint, with a bearer token that tells the receiver
whose they are (the `http` sink's wire protocol, in [the architecture](../architecture.md)). Both
are sealed into the vault, and the token is piped in on standard input like a provider credential.
The endpoint must be `https`; plain `http` needs `LAWANG_INSECURE_SINKS=true` on `serve` and the
worker, which the compose stack sets for its stub sink. The worker reads the sink on its next
delivery, and rows that waited for one are delivered.

```sh
printf '{"endpoint":"https://receiver.example.com/records","token":"%s"}' "$LAWANG_SINK_TOKEN" |
  curl -sS -H @"$LAWANG_AUTH" -H 'Content-Type: application/json' -X PUT \
    --data-binary @- "$LAWANG_API_URL/v1/sink"
```

<!-- response: PUT /v1/sink 200 -->
```json
{"kind":"http","origin":"https://receiver.example.com"}
```

Putting it again replaces it. A plain `http` endpoint without the switch is refused, naming it:

```sh
printf '{"endpoint":"http://receiver.example.com/records","token":"%s"}' "$LAWANG_SINK_TOKEN" |
  curl -sS -H @"$LAWANG_AUTH" -H 'Content-Type: application/json' -X PUT \
    --data-binary @- "$LAWANG_API_URL/v1/sink"
```

<!-- response: PUT /v1/sink 400 -->
```json
{"error":"tenantsink: invalid sink configuration: endpoint must be https: it receives every record of the tenant and its token, and plain http is allowed only with LAWANG_INSECURE_SINKS=true"}
```

Reading it shows the kind and the endpoint's origin, never its path, its query or the token:

```sh
curl -sS -H @"$LAWANG_AUTH" "$LAWANG_API_URL/v1/sink"
```

<!-- response: GET /v1/sink 200 -->
```json
{"kind":"http","origin":"https://receiver.example.com"}
```

Removing it halts the tenant's deliveries, and dead-letters nothing: setting a sink again delivers
what waited.

```sh
curl -sS -H @"$LAWANG_AUTH" -X DELETE "$LAWANG_API_URL/v1/sink"
```

<!-- response: DELETE /v1/sink 200 -->
```json
{"deleted":"sink"}
```

```sh
curl -sS -H @"$LAWANG_AUTH" "$LAWANG_API_URL/v1/sink"
```

<!-- response: GET /v1/sink 404 -->
```json
{"error":"api: no sink is configured for this tenant"}
```

## Errors

Every error is `{"error": "..."}`. What each status asks of you:

| Status | Meaning | What to do |
|---|---|---|
| 400 | The body, or the credential, is wrong: not exactly one JSON object with the fields the endpoint takes, an empty field, whitespace at either end of a value, or a token the provider refused | Fix the request; the message names the field, never the value |
| 401 | No operator credential, or one that is malformed, revoked or unknown | Issue a credential and send it in one `Authorization: Bearer` header |
| 404 | A provider this deployment does not serve, a connection or a sink the tenant does not have, or a path that is no endpoint (`/v1` itself and any method a path does not take included) | Check the provider key and the path |
| 409 | What the provider issued does not fit what the tenant already has, another tenant already holds the Slack workspace the token belongs to, or what is stored as the tenant's sink is not a sink's configuration | Look at the tenant's subscriptions, or put the sink again; repeating does not help |
| 500 | Something unexpected; the cause is in `serve`'s log | Read the log |
| 502 | The provider's API did not complete the call; the cause is in `serve`'s log | Repeat later |
| 503 | The deployment cannot register webhooks (`LAWANG_PUBLIC_BASE_URL` unset), the request ran out of time (25 seconds by default), or the vault did not answer | Fix the configuration, or repeat |

The status codes each endpoint can return are listed in [`openapi.yaml`](openapi.yaml).
