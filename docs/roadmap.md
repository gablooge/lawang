# Roadmap

This is **sequence, not schedule**: the order milestones land in and what "done" means for each.
Dates are deliberately absent, because a design document that carries dates starts lying the week
they slip. The design itself is in [architecture.md](architecture.md). The dated, item-by-item
working plan is kept apart in [backlog.md](backlog.md), where slipping is cheap.

The repository was private until 2026-09-20, on the reasoning that the first thing anyone sees
should be something that runs. It is public earlier than that, from the record format onward,
because the work itself is worth reading before it is worth running. The README says plainly what
runs today, so nobody is misled.

---

## Milestones

Sizes are relative effort: **S** is a few days, **M** about a week, **L** more than a week.

### M0 · Foundations (S)

The skeleton everything else hangs on.

- `cmd/lawang` with the `serve`, `worker`, `migrate` and `version` subcommands
- environment config with fail-closed defaults (production unless development is explicit)
- `internal/ids`: ULIDs and the three blake3 key recipes, with golden test vectors
- Postgres via pgx, goose migrations embedded in the binary, the three roles
- `internal/tenancy`: RLS binding with a transaction-local setting
- the outbox table and its FIFO-head claim with `SKIP LOCKED`
- CI: `go vet`, `golangci-lint`, unit tests with `-race`, integration tests against Postgres

**Done when:** CI is green; an integration test proves a query with no tenant bound returns zero
rows; migrations run and are re-runnable as the **non-superuser** application role, not only as
superuser; two concurrent claimers never receive the same row, and a second version of an entity is
not claimable while the first is in flight.

### M1 · One provider end to end: ClickUp (M)

The whole pipeline, proven on the simplest provider.

- the `/ingress/{provider}` edge: raw-body capture, a body-size cap, handshake hook
- the hub: delivery keys, candidate subscriptions under the resolver role, per-candidate signature
  verification, owner resolution, accept with `delivery_id` dedupe, sentinel parking
- the worker drain: hydrate, normalize, gate, ledger, forward-only supersede, mask, deliver, and the
  two-transaction commit
- retry ladder, dead-letter state, and replay
- sinks: `http`, a **strict** `stub` that rejects anything the real format forbids, and `jsonl`
- the record format as a JSON Schema, enforced in CI against real normalizer output
- ClickUp: webhook verification, the registrar (update in place), direct-API hydration, the
  normalizer (a comment yields the comment and its re-hydrated parent task)

**Done when:** a comment on a real ClickUp task produces exactly two records at the sink; re-sending
the same webhook produces no new records; a crash between prepare and deliver re-drains into
"already delivered" rather than a duplicate; a forged signature gets 401 and stores nothing; a
webhook for an unknown workspace is parked, never routed.

### M2 · Credentials and connecting (S)

- the `Vault` interface; `local` (AES-GCM, key from the environment, refuses to store plaintext);
  `nango` (self-hosted, HTTP only); `azureapp` (client credentials for Microsoft Graph)
- `lawang connect <provider>`, reading secrets from the environment, never from arguments
- `/v1` operator API: providers, the connection lifecycle, capabilities, health
- `docker compose up` for local development with the stub sink and the local vault, needing no
  third-party accounts (moved here from M5 on 2026-11-29)

**Done when:** a connection can be created, completed and deleted through `/v1`; deleting it
deregisters the provider-side webhook; no table contains token material (checked by a test that
scans the database after a full connect); the local vault refuses to start in production without a
key; the compose stack runs the M1 acceptance test locally with nothing but Docker installed.

### M3 · Slack, the second provider (M)

v0.1.0 ships two providers. Outlook, Teams and HubSpot were cut from this release on 2026-10-03,
to hold the release date rather than for any reason of design, and they are the first entry under
[After v0.1](#after-v01).

- **Slack:** Events API, the URL challenge (signature-checked when a signing secret is set), the
  replay window, channels and DMs as scopes, mrkdwn links unwrapped before masking
- registrars for the two providers, and the renewal sweep, including recovery when a provider has
  deleted the subscription
- `/v1/subscriptions/health`

**Done when:** ClickUp and Slack each land a real event at the sink from a real tenant, and Slack
has signature-negative, handshake and normalizer golden-file tests; an expiring subscription
renews before it lapses under a fast-forwarded clock.

### M4 · Reconciliation and access sync (M)

- cursors, chunked reconcile passes with pacing between chunks and never inside a transaction
- reconcilers for ClickUp and Slack
- member sources for ClickUp and Slack; the identity resolver (email join, domain-restricted)
- membership diff against a local record of what was sent, pushed to sinks that accept it
- provider read failures abort the pass instead of reading as "no members"

**Done when:** a gap created by stopping the webhook is filled by the next reconcile pass, with the
overlap dedupe proven by record id; the drain keeps delivering live events while a large
reconciliation runs; revoking someone from a channel produces exactly one revocation, and a
provider outage produces none.

### M5 · Hardening and operations (M)

- dead-letter re-resolution for parked rows, and retention for rows that never resolve
- Prometheus metrics: outbox depth by stage, oldest undelivered age, delivery and hydration errors
  by provider, sweep durations; `/readyz` next to `/healthz`
- the isolation suite: two tenants on the same provider, forged tenant attempts, cross-tenant claim
  checks, and a grep test that no log line contains token material

**Done when:** the isolation suite is green in CI.

### M6 · v0.1.0, public (S)

- a quickstart that works from a fresh clone
- setup guides per provider
- a container image published to GHCR, a tagged release, a changelog
- `CONTRIBUTING.md` and a provider-authoring guide
- the community files a public repository needs: a code of conduct, issue and pull request
  templates, and real first issues (the repository itself went public on 2026-09-20)

**Done when:** someone who has never seen the project can follow the quickstart to a record at the
stub sink.

---

## Parity with the Python predecessor

What carries over, what changes, and what is intentionally left behind.

| Capability | Milestone | Status in the rewrite |
|---|---|---|
| Five providers with webhook ingest | M1, M3 | **changed:** v0.1.0 ships ClickUp and Slack; Outlook, Teams and HubSpot are after v0.1 |
| Constant-time signature checks over raw bytes; handshakes | M1, M3 | same |
| Tenant from the owned row; ambiguous owner refused | M1 | same |
| Outbox accept with delivery dedupe; 202 before any provider I/O | M1 | same |
| FIFO per entity, retry ladder, dead letters as a row state, replay | M0, M1 | same |
| Degrade to a minimal record when hydration fails | M1 | same |
| Ledger idempotency; forward-only supersede chain | M1 | same |
| PII masking with the redaction map kept locally, never sent | M1 | same |
| Strict stub sink; record format enforced in CI | M1 | same, and the stub is strict from day one |
| Wire name separate from the internal key | M1 | same, now sink configuration |
| Local, Nango and Azure-app vaults; connect CLI | M2 | same |
| Registrars and renewal with deleted-subscription recovery | M3 | same, for the two providers v0.1.0 ships |
| Reconciliation for ClickUp, Slack and HubSpot | M4 | **changed:** chunked commits, pacing outside transactions, and HubSpot after v0.1 |
| Membership sync with a shadow diff and email identity join | M4 | **generalized** into access sync for any sink that accepts membership |
| DMs made private through a flag | M1, M3 | **changed:** one uniform scope-membership rule, no private flag |
| Worker as a single sequential loop | M0 | **changed:** independent goroutines; sweeps elected by advisory lock |
| Hydration through MCP server containers | later | **changed:** direct API clients by default; MCP becomes an optional hydrator |
| Idle container reaping | none | **dropped:** no per-tenant containers in the default deployment |
| Dead-letter re-resolution and retention | M5 | same |
| Operator API and health surfaces | M2, M5 | same, plus Prometheus metrics |

---

## After v0.1

Roughly in priority order.

- **Outlook, Teams and HubSpot.** Cut from v0.1.0 on 2026-10-03, when M1 had slipped and the
  remaining items no longer fitted the release date. They are deferred, not dropped: the design
  below them (the shared Graph client, the per-mailbox and per-channel subscription model, the
  reconcile-only HubSpot path) is still in [architecture.md](architecture.md), and they are
  tracked as B16, B17 and B18 under the `Post v0.1.0` milestone. Teams is the cheapest of the
  three to add once the Graph client exists, because it shares it with Outlook.
- **Deletions.** Providers that report deletes, and reconciliation that notices absences, emit
  `op: "delete"` records. Format v1 already defines them, so shipping this does not change the
  format ([ADR 4](adr/0004-record-format-v1.md)).
- **Untrusted-origin marking** populated per provider (inbound mail, external guests). The format
  already carries `origin.untrusted`, and defines `false` as "no signal", never as "safe", so
  that every v0.1 record can say `false` and populating the marking later changes no meaning
  ([ADR 4](adr/0004-record-format-v1.md), decision 10).
- **An MCP-backed hydrator** and a tool-calling facade for acting on providers.
- **More providers:** Gmail, Google Drive, Notion, Asana, Jira, GitHub.
- **More sinks:** pgvector, webhook fan-out, S3.
- **Kubernetes:** a Helm chart and a guide to running workers as a deployment.
- **OAuth consent flows** through Nango's connect UI for providers that need user consent.

---

## Open decisions

Each becomes a short decision record under `docs/adr/` when it is settled.

| # | Question | Leaning | Why it matters |
|---|---|---|---|
| 1 | Typed queries with `sqlc`, or hand-written pgx | **settled:** `sqlc`, see [ADR 1](adr/0001-queries-sqlc.md) | Most bugs in the predecessor's data layer were query-shape mistakes a generator catches at build time |
| 2 | Migration tool | **settled:** `goose`, embedded, see [ADR 2](adr/0002-migrations-goose.md) | Plain SQL files, runs inside the binary, no separate install |
| 3 | Scope id format | **settled:** `{provider}:{container_kind}:{container_id}` with the internal provider key, a percent-escaped container id and one canonical spelling, see [ADR 3](adr/0003-scope-id-format.md) | Readable and deterministic; the tenant travels separately. It is the join key between a record and the membership of its scope |
| 4 | Final field names in the record format | **settled:** format v1, see [ADR 4](adr/0004-record-format-v1.md). The proposal's names are kept, a `format` version field is added, `meta.raw_ref` is dropped, and the scope is hashed into the record id | This is a public contract once v0.1 ships, so it should settle before M1 finishes |
| 5 | Default hydration path | direct API clients | Three of five providers needed them anyway |
| 6 | One binary with modes, or two binaries | one binary | Simpler releases; roles are just subcommands |
| 7 | Vault encryption key source | **settled:** an environment master key (`LAWANG_VAULT_KEY`, 32 bytes of base64) for v0.1, a KMS interface later, see [ADR 16](adr/0016-vault-key-source.md). Production refuses to start without one and development generates one per process; every envelope names the format and the key it was sealed under, so a KMS is additive; rotation is named as something the `Vault` interface cannot express yet | Keeps the local setup dependency-free, and keeps a database backup worth nothing on its own |
| 8 | Configuration | environment only for v0.1 | Twelve-factor, container-friendly; a file format can come later |
| 9 | License | Apache 2.0 | Patent grant, standard for Go infrastructure projects |
| 10 | How the outbox claim finds the head of each ordering key | **settled:** a stored marker kept under the key's lock, see [ADR 10](adr/0010-outbox-head-marker.md) | Working the heads out on every poll cost 4 seconds at a million waiting rows, on a path that runs every second |
| 11 | Where the webhook verification secret lives, what an unattributable delivery becomes, and what an accepted delivery is ordered by | **settled:** a subscription column, a parked row under the sentinel tenant, and the subscription it arrived on, see [ADR 11](adr/0011-hub-resolution.md) | The accept path derives the tenant from the secret, so a vault keyed by tenant cannot serve it; and routing a delivery two tenants could claim is how data crossed tenants in the predecessor |
| 12 | What orders the supersede chain, what the ledger holds, and what a masked value's placeholder is | **settled:** the provider declares how it spells a version (`provider.VersionOrder`: decimal, lexical or base64, refused at registration when absent) and the pipeline orders only under that declaration, refusing by name what it cannot read, then arrival order for two records that carry the same version; one row per record PREPARED, keyed per entity; and a random placeholder with the map kept locally, see [ADR 12](adr/0012-ledger-supersede-masking.md) | ADR 4 left "monotonic version" undefined for an opaque string, and a chain that can point backwards replaces a newer record at the sink together with the scope access is decided on |
| 13 | What a 2xx body whose members the `http` sink does not know should mean, and whether the request carries a protocol version | **settled:** both, see [ADR 13](adr/0013-sink-wire-protocol.md). A non-empty 2xx body must carry a member the sink knows (`rejected`) or it is unreadable, the request carries `{"v":1,...}`, the `rejected` member must be a list (`null` is unreadable), and a receiver refusing the version answers 426 or 400, which halt and kill no record; round 3 inverted the 4xx default, so an unrecognised 4xx halts and 422 is the whole per-record refusal band | A receiver that misspelled the member, or wrote it for a later version, had every record of the batch marked delivered and the refused one lost with nothing in `last_error`; and the protocol freezes with v0.1, so a version cannot be added later without being a change |
| 14 | Where a per-record dead letter lives, when every outbox transition takes one row and one delivery | **settled:** the records of a delivery are rows of their own (`outbox_record`), see [ADR 14](adr/0014-prepared-records.md). That table is also what the drain's first commit stores, which it had to have anyway: the ledger holds what was prepared, so a worker that died between the two commits could not derive its records again | `sink.DeliveryResult.Rejected` had nothing behind it, so a batch with one refusal in it could only be marked delivered (losing the refused record) or killed (losing the records that landed), and architecture section 11 has promised the per-record dead letter since before B04 |
| 15 | What a ClickUp delivery identifies, what shape a ClickUp registration takes (ADR 11 decision 5 left this to B11 and B14), and how a ClickUp version is spelled | **settled:** see [ADR 15](adr/0015-clickup-provider.md). A delivery carries the webhook id and no workspace id, so a subscription records the webhook id in `external_id` and the workspace in `resource`, which is what the upsert keys on: one row per workspace per tenant. The unique-index question ADR 11 left open is closed with a per-tenant partial unique index on the REGISTRATION id (migration 00006), which refuses the two rows of one tenant that would park a delivery for ever and leaves Microsoft Graph's several rows of one tenant on one workspace alone, since each carries its own subscription id. The version is decimal epoch milliseconds, the later of the entity's own timestamp and the delivery's event time, so a move between lists always moves it | A registration shape that records no webhook id parks every delivery of a workspace for ever, and a version that does not move on a move leaves ADR 4 decision 7's A to B and back to A case for the ledger to dead-letter |
