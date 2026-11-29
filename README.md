# Lawang

**Permission-aware SaaS connectors for AI memory.**

*Lawang* is Javanese for door or gate: the thing every change passes through, and where it is
decided who may see it.

Lawang connects a workspace's SaaS tools (ClickUp and Slack in v0.1.0, with Microsoft Teams,
Outlook and HubSpot after it), receives their webhooks directly, and turns every change into a
clean, permission-stamped record delivered exactly once to your memory, search, or RAG system.

> **Status: pre-alpha.** The foundations are built (M0: configuration, id recipes, Postgres with
> row-level security, the outbox), the record format is settled
> ([schema](internal/record/record.v1.schema.json)), and the accept path is now whole: the webhook
> edge, and the hub behind it that resolves which tenant a delivery belongs to, verifies the exact
> bytes against that tenant's own subscription, and writes the outbox row. `lawang serve` wires
> both, so a signed delivery for a registered subscription is stored, a forged one is a 401 that
> stores nothing, and one nobody can be shown to own is parked rather than routed. The pipeline
> that turns a stored delivery into records exists too: it hydrates, normalizes, drops automation
> noise, checks every record against the tenant of the row being drained, keeps the supersede chain
> forward only (under the version spelling each provider declares, refusing what it cannot order
> rather than guessing), and masks addresses, telephone numbers and bank accounts with the map from
> placeholder to value kept locally. The three sinks are built as well: `http`, a strict `stub`
> that refuses whatever the format refuses and remembers what it holds, and `jsonl` files for
> development. The worker drain joins them up: it claims outbox rows across tenants, works each
> one under its own tenant, commits the ledger rows and the records it prepared together,
> delivers them, and records what came back, down to the single record a sink refused while the
> rest of the batch landed. A crash between its two commits re-delivers what the first one
> stored instead of losing it, a failing sink walks the retry ladder and parks, a sink that
> refuses the request itself stalls without killing anything, and a replay brings a dead letter
> back. The first provider package is here: **ClickUp** verifies its
> `X-Signature`, parses a delivery, hydrates a task (and a comment's parent task) through a rate
> limiter that refuses rather than waits, and normalizes a comment into the comment and its
> parent, against payloads built from ClickUp's published documentation until B12 records real
> ones. `lawang serve` registers it, so a signed delivery for a connected workspace is stored, and
> `lawang worker` drains it into the sink the tenant's operator configured through `/v1`.
> **Slack** is the second provider package: it answers the Events API's URL challenge,
> verifies the v0 signature inside Slack's five-minute replay window by the edge's own clock, and
> turns a message into a record whose scope is its conversation, a direct message's included,
> with Slack's link markup unwrapped before masking reads the text. Its fixtures come from Slack's
> documentation too. A deployment that sets `LAWANG_SLACK_SIGNING_SECRET` serves it, and `/v1`
> connects a workspace by asking Slack which workspace the tenant's bot token is for, never by
> taking the operator's word; a workspace another tenant holds is refused. **Registrations are
> kept alive**: `lawang worker` runs a renewal sweep beside the drain, on one replica at a time
> (elected by a Postgres advisory lock that a crashed holder releases), which renews what is due
> under each subscription's own tenant and registers again a webhook somebody deleted at the
> provider. Neither ClickUp nor Slack lapses a registration, so ClickUp's are rechecked daily and
> Slack's need nothing; the sweep is tested under a fast-forwarded clock against registrations
> that do lapse. **All of it is
> demonstrated together**: [`internal/acceptance`](internal/acceptance) composes the edge,
> the hub, the ClickUp provider, the pipeline, the drain and the strict sink over a real Postgres
> and a real socket, with a fake ClickUp API behind the provider, and every line of M1's acceptance
> criteria has a test there that runs in CI. The one half that cannot run in CI is the live one,
> against a real workspace through a tunnel, which is what proves the signature check agrees with
> ClickUp rather than with a fixture the tests signed themselves. It is built, behind the `live`
> build tag, and it has not been run yet. **The vault is built too**, which is where those API
> tokens will come from: a credential is sealed with AES-256-GCM under a key from the environment
> and stored as an envelope that names its format and its key, so a database backup without the key
> is worth nothing, a row moved between tenants no longer decrypts, and a plaintext row is refused
> by name rather than handed out. A deployment that already runs Nango can point at that instead,
> and Microsoft Graph's client credentials have an implementation of their own. Production refuses
> to start without a key. **The operator API is built too**: `lawang operator issue <tenant>`
> prints a bearer token whose tenant is the only one its requests can touch, and through `/v1` a
> connection to a provider is created, completed with a credential (sealed into the vault, and
> ClickUp's webhooks registered, updated in place on a second completion) and deleted (every
> webhook deregistered at the provider first). `lawang connect clickup` does the first two from
> the environment, never from an argument, and `lawang sink` sets the tenant's sink (an endpoint
> and a bearer token, sealed into the vault like a provider credential). The API is specified in
> [docs/api/openapi.yaml](docs/api/openapi.yaml), with a `curl` walkthrough in
> [docs/api/README.md](docs/api/README.md). **A compose stack runs it locally with nothing but
> Docker**: `make compose-up` generates the passwords and the vault key, builds the static image,
> and starts Postgres (bootstrapped as the non-superuser role), the migrations, `serve`, the
> worker, a fake ClickUp and the strict stub sink, and `make compose-acceptance` runs the M1
> acceptance suite against a throwaway copy of it. The design
> is written down in [docs/architecture.md](docs/architecture.md), the build order in
> [docs/roadmap.md](docs/roadmap.md),
> and day-to-day progress in [docs/backlog.md](docs/backlog.md). The first release, v0.1.0, is the
> point where it runs end to end against real ClickUp and Slack workspaces.

---

## Why another connector project

Most connector tools move data. Lawang controls **what gets through and who may see it**, which
is the part that matters once the data lands in something an AI agent reads.

- **Permission-stamped at the source.** Every record carries a scope (the channel, list, mailbox or
  portal it came from), taken from the provider's own sharing signals. The scope's members are
  not in the record: they are synced separately, under the same scope id, so when somebody joins
  or leaves a channel no record has to be delivered again. Your retrieval layer enforces one rule:
  a person may see a record if they are a member of its scope. Lawang never guesses reach from
  content.
- **Exactly once, end to end.** Each change gets one deterministic id. A provider re-sending a
  webhook, a worker crashing mid-delivery, and a backfill overlapping the live feed all resolve to
  the same id, so all three are no-ops downstream.
- **Webhooks first, reconciliation always.** Live events give you freshness. Cursor-based
  reconciliation fills the gaps webhooks leave, because they always leave gaps: endpoints get
  disabled, subscriptions expire, and some providers never redeliver.
- **Tenant isolation by construction.** Postgres row-level security on every table, fail closed.
  An incoming webhook's tenant comes from a subscription row Lawang owns, never from the
  payload, and a delivery that more than one subscription row could claim is refused rather than
  routed.
- **No broker.** One Postgres, an outbox table, and a worker. The hand-off between accepting a
  webhook and delivering a record is a database row, so there is nothing else to run or lose.
- **Credentials held safely.** A local encrypted vault by default, or a self-hosted
  [Nango](https://github.com/NangoHQ/nango) instance. Raw tokens never sit in a plain table.

## How it works

```mermaid
flowchart LR
  P["Provider webhook"] --> V["/ingress/{provider}<br/>verify signature over the raw bytes"]
  V --> R["resolve tenant<br/>from an owned subscription"]
  R --> O[("outbox row<br/>one transaction, then 202")]
  O --> W["worker claims it<br/>FIFO per entity"]
  W --> H["hydrate the full object"]
  H --> N["normalize, drop noise,<br/>dedupe, supersede, mask PII"]
  N --> S["sink<br/>exactly once"]
  RC["reconcile sweep<br/>cursor-based backfill"] --> O
```

The accept path is fast and does no provider I/O: verify, resolve, insert, respond. Everything
slow (fetching the full object, normalizing, delivering) happens in the worker, where a failure
retries on a backoff ladder and eventually parks as a replayable dead-letter state instead of
getting lost.

## Providers

v0.1.0 ships two of these. The other three were cut from the release on 2026-10-03 so that the
date would hold, not because the design changed: they are designed for throughout
[docs/architecture.md](docs/architecture.md) and are the first entry under
[After v0.1](docs/roadmap.md#after-v01).

| Provider | In | Ingest | Where visibility comes from |
|---|---|---|---|
| ClickUp | v0.1.0 | webhook (one per workspace) | list members |
| Slack | v0.1.0 | Events API | channel members; DM participants |
| Microsoft Teams | after v0.1 | Graph subscription, renewed hourly | channel members |
| Outlook | after v0.1 | Graph subscription per mailbox, renewed | the mailbox owner |
| HubSpot | after v0.1 | reconcile-only by default, webhooks optional | portal owners |

Adding a provider means adding one Go package that implements a small set of interfaces. See
[docs/architecture.md](docs/architecture.md#extension-points).

## What Lawang is not

- **Not a general ETL tool.** For bulk analytics pipelines use something like Airbyte. Lawang is
  built for change-by-change ingestion where permissions travel with the data.
- **Not an auth product.** It can use Nango for OAuth and token refresh rather than reinventing it.
- **Not a vector database.** It delivers records to whatever you index them in.

## Why Go

A connector service is mostly a webhook edge and a set of long-running workers. Go fits that
shape: one static binary, small container images, strong standard-library HTTP and crypto
(constant-time HMAC comparison included), and goroutines that let the drain loop and each
maintenance sweep run independently. That last point is a lesson from the Python predecessor,
where a long reconciliation pass in a single sequential loop blocked live delivery.

## Documentation

- [Architecture](docs/architecture.md): the target design, trust model, record format, and
  extension points
- [Roadmap](docs/roadmap.md): milestones, acceptance criteria, and open decisions
- [Backlog](docs/backlog.md): the milestones cut into work items, with the current 58-day plan

## License

[Apache License 2.0](LICENSE)
