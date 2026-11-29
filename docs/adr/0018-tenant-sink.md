# 18. A tenant's sink is an http sink in the vault, set through /v1, and the compose stack tests M1 against its own doubles

Status: accepted, 2026-11-29 (backlog item B27, second half).

## Context

`lawang worker` exited "not built yet" from B10 to B14, because a drain needs a sink per tenant
(`worker.Sinks`) and nothing configured one. ADR 17 left the configuration and the wiring to B27,
whose "Done when" is the M1 acceptance test running against the compose stack with only Docker
installed. That needs four things the stack did not have: a sink an operator can give a tenant, a
worker that reads it, a fake ClickUp that both registers webhooks and counts calls (the nginx fake
could do neither), and a sink the suite can observe from outside the worker's process.

The notes carried onto issue #27 from the reviews of #72 and #73 asked for the smallest design,
extending `/v1` and the existing tables rather than adding mechanisms, and for the fake to stay as
strict as the Go fake and unreachable from the host.

## Decision

### 1. A tenant's sink is one vault entry, under a key the provider registry refuses

The sink is an `http` sink (the frozen wire protocol of architecture section 7): an endpoint and
the bearer token that establishes the tenant at the receiver. Both are stored as **one vault
credential, fields `endpoint` and `token`, under the vault key `sink`** (`provider.SinkKey`). No
table and no migration are added: `vault_credentials` is already keyed by tenant and a provider-key
string, sealed with AES-256-GCM under `LAWANG_VAULT_KEY`, authenticated with the tenant and the key,
and isolated by row-level security.

The endpoint is sealed too, and not a plain column, because a receiver may take its API key in the
query string (`sink.HTTPConfig.Endpoint` says so), and a plain column would put that key in every
backup.

**`provider.NewRegistry` refuses `sink` as a provider key** (`ErrReservedKey`), because the vault's
key is the provider key: a provider of that name would be handed the sink's endpoint and token as
its credential, and deleting its connection would revoke the sink.

### 2. `/v1/sink` sets it, and `lawang sink` is its client

| Method and path | What it does |
|---|---|
| `PUT /v1/sink` `{"endpoint": ..., "token": ...}` | checks both, stores them, 200 with `{"kind":"http","origin":...}`; a second PUT replaces the sink |
| `GET /v1/sink` | 200 with the kind and the endpoint's origin (scheme and host), 404, or 409 when what is stored under the key is not a sink's by the worker's rule (`tenantsink.Read`, under serve's switch) |
| `DELETE /v1/sink` | revokes the entry, 200, or 404 |

The three operations are in the API's spec, `docs/api/openapi.yaml`, with walkthrough steps in
`docs/api/README.md` that `internal/operator` runs against the API (added when #82 merged into this
branch). The tenant is the operator credential's, as everywhere in `/v1`; a body that names one is refused
as an unknown field. **No answer carries the path, the query or the token.** A refusal names the
field or the variable and never the value.

The endpoint is an absolute `http` or `https` URL with a host, no user information and no
fragment. **Plain `http` needs `LAWANG_INSECURE_SINKS=true`**, a variable of its own beside
`LAWANG_INSECURE_PROVIDER_APIS` (ADR 17 decision 3 says why such a switch names what it costs), so
that relaxing one does not relax the other. The rule is applied when the entry is stored and again
when the worker builds the sink, so a worker started without the switch refuses an entry stored
while it was on, and both `serve` and the worker warn at start while it is set.

`lawang sink` reads `LAWANG_API_URL` and `LAWANG_OPERATOR_TOKEN` as `lawang connect` does, and the
sink from `LAWANG_SINK_ENDPOINT` and `LAWANG_SINK_TOKEN`, never from an argument. It shares
`connect`'s client: plain http to a loopback address only, and no redirect followed.

### 3. The worker reads the entry on every delivery and keeps one sink per tenant

`tenantsink.Read` is the one rule for whether a stored entry is a sink's configuration (both
fields, and the endpoint rule under the switch). The worker builds a sink from nothing it refuses,
and `GET /v1/sink` answers 200 for nothing it refuses, so an operator is never shown a working
sink for a tenant the worker halts (round 3 of the review of #85, where GET judged the endpoint's
host alone and answered 200 for three entries the worker refused).

`internal/tenantsink.Sinks` is the worker's `worker.Sinks`. Each call fetches the tenant's entry
(one tenant-bound primary-key read and one AES-GCM open per delivery), so a change through the API
reaches the next delivery with no restart and no cache lifetime to reason about. It builds a sink
only when the tenant has none or its endpoint or token changed, as `worker.Sinks` asks, and calls
`CloseIdleConnections` on the sink it replaces (added to `sink.HTTP` for this). A tenant's sink
hands out that tenant's token only: asked for another tenant's it refuses, so a sink given the wrong
tenant's records sends nothing. **A tenant whose entry is gone or no longer a sink's has its sink
dropped by the read that finds it so**, its idle connections closed (added in the round 1 review
of #85). A vault that did not answer is not a removal and leaves the sink in place.

The read is outside the lock, so one tenant's slow read never holds up another's delivery. That
leaves an accepted race: a goroutine that read the entry just before a change can take the lock
after one that read it just after, rebuild the previous sink and close the new one's connections.
The next read builds the new one again; the cost is a rebuild and at most one delivery with the
previous endpoint and token, which a delivery in flight at the moment of the change has anyway.
The race covers a removal as well: a goroutine that read the entry before a DELETE can rebuild
the removed sink once after it was dropped and make its one delivery, and that sink and its token
then stay in the worker's memory until the tenant's next delivery attempt, which drops them again
without delivering.

A tenant with no entry is `ErrNotConfigured` and an entry that is not a sink's is `ErrInvalid`;
both halt the row, as architecture section 11 says of "no sink can be built for the tenant", and
nothing is dead-lettered, so configuring a sink later delivers what waited.

`lawang worker` builds the same provider registry as `serve` (one function, `newRegistry`, for
both, which is also where both announce `LAWANG_INSECURE_SINKS`) and the same `local` vault under the same key, then `pipeline.New`, `tenantsink.New` and
`worker.NewDrain` with the default options, and runs until SIGINT or SIGTERM. The maintenance
sweeps are later items. In the compose stack it has no profile and restarts unless stopped.

### 4. The kind is not configurable

`http` is the only kind a deployment worker builds. **The strict stub is not offered as a tenant's
sink**, although the issue lists "the stub sink" in the stack: it keeps what it receives in the
memory of the process running it, so a worker delivering to it would mark records delivered that
are gone at the next restart, in a stack that runs as production. The stack gets the stub another
way (decision 5). `jsonl` writes under a directory, which is a property of the worker's machine
rather than of a tenant. Both stay `internal/sink`'s, for tests and for development.

### 5. The stack's doubles are Go programs of their own, with a control port

`internal/stackfakes` is a command built into its own image (`deploy/compose/fakes.Dockerfile`,
with an allow-list `.dockerignore` of its own that admits the two ClickUp fixtures and no other test
data), never the Lawang image. It runs twice:

- **`fake-clickup`**: `clickuptest`'s registration endpoints (create, update, delete a webhook,
  list workspaces), now holding one account per token (`clickuptest.Server.AddAccount`: each
  token sees its own workspaces and changes only its own webhooks, and webhook ids and the
  duplicate rule span accounts, as at ClickUp), with the acceptance suite's two hydration
  endpoints in front, answered from the fixtures for the fixtures' task alone, and every call
  recorded under the account whose token made it. A request without exactly one known token is a
  401 before anything else, whatever the path.
- **`stub-sink`**: `sink.Stub` behind the wire protocol v1. The bearer token decides the tenant,
  each document goes through `Stub.Accept`, and a refused record comes back in `rejected`. It
  refuses another path (404), another method (405), no or an unknown token (401), another content
  type (415), a malformed body or a third member (400) and a `v` it does not speak (426), each a
  status the http sink halts on.

**Each has the double on port 8080 and a control on port 9090**: an account or a sink tenant is
added there, and the calls, the batches' record ids, the refusals and the documents are read back
there. Keeping the control off 8080 is what keeps the double exactly as strict as the system it
stands for: no test path exists on the port the program talks to. **No port of either is
published.**

The stub sink can be told to hold a tenant's next request and then drop it unanswered, either
before it stores anything or (`?after=accept`) after it has stored every record. Those are the two
sides of the M1 crash: the worker's request never comes back, the row stays prepared under a lease,
the suite expires the lease, another drain goroutine re-delivers what was stored, and the dropped
attempt's own transition is refused for its stale lease ("the lease was lost before the failure
was recorded"). In the second case the re-delivery offers records the receiver already holds, and
the suite asserts that the sink's idempotency makes it a no-op. A real process kill is not used:
the suite's container has no Docker socket, and giving it one would hand a test container the
host's Docker. The outbox cannot tell the two apart, because what it sees of either is a lease
that runs out with the row prepared.

### 6. The M1 suite drives the stack from a container on its network

`internal/acceptance/compose_*_test.go`, behind the `compose` build tag, is the five clauses of
`m1_test.go` against the running stack. It runs in the stack's `acceptance` service (profile
`acceptance`): `golang` with `go.mod`, `go.sum`, `internal/` and `migrations/` mounted read-only,
because `.dockerignore` keeps tests out of the image (and not the whole tree, which holds the
developer's `.env`), every write on a tmpfs, no capabilities, read-only root, uid 65532. It sets
tenants up as an operator does (an operator credential with `operator.IssueCredential`, which is
`lawang operator issue`; then `PUT /v1/sink` and the ClickUp connection through `/v1`), signs with
the secret the fake issued, and reads the database as the superuser, as the in-process suite does.
Each test makes tenants of its own, so the five share one stack.

`make compose-acceptance` (`deploy/compose/acceptance.sh`) brings up a throwaway stack like
`make compose-smoke`, sets one tenant up with the commands themselves (`lawang operator issue`
through `docker compose run`, then `lawang sink` and `lawang connect clickup` from serve's network
namespace, since both send the operator token over plain http only to loopback), checks that no
token reached a log, runs the suite, refuses a run in which any clause skipped, and removes the
stack.

## Consequences

- A tenant has one sink. Fanning one tenant out to several receivers is a later design, and the
  entry would then need a name.
- Every delivery costs one vault read more than it did in the in-process suite. It is one
  primary-key probe on a table with a row per tenant and provider.
- The stack is a test stack: it runs with `LAWANG_INSECURE_PROVIDER_APIS`, `LAWANG_INSECURE_SINKS`
  and `LAWANG_PUBLIC_BASE_URL=http://serve:8080`. A deployment sets none of the switches.
- The compose suite needs the network once per run to download the modules. "Only Docker
  installed" holds; "offline" does not.
- `internal/stackfakes` is test tooling outside `_test.go`, like `clickuptest`: a command the stack
  builds and nothing the program imports.
