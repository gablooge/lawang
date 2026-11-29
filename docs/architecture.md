# Architecture

This is the target design for Lawang v0.1. It is a Go rewrite and generalization of a Python
connector service that ran against real Slack, Microsoft Teams, Outlook, ClickUp and HubSpot
tenants. The shape carries over because it held up; the places where it did not are called out in
[section 10](#10-design-principles-learned-the-hard-way), and each one changed the design below.

Build order and open decisions live in [roadmap.md](roadmap.md).

---

## 1. Goals and non-goals

**Goals**

1. Ingest changes from SaaS tools with webhooks as the primary path and reconciliation as the
   safety net.
2. Stamp every record with its visibility (a scope) from the provider's own sharing signals, and
   sync each scope's members separately, under the same scope id
   ([section 3.4](#34-access-sync)).
3. Deliver each change to a sink exactly once, surviving provider re-sends, worker crashes and
   backfill overlaps.
4. Isolate tenants at the database level, failing closed.
5. Run as a single binary against a single Postgres, with no third-party account required for a
   local setup.

**Non-goals for v0.1**

- Acting on providers (posting messages, creating tasks). The design leaves room for a tool-calling
  facade later; v0.1 is ingestion only.
- Bulk analytics replication. That is a different problem with different tools.
- Hosting OAuth consent screens. Lawang can delegate that to Nango.

---

## 2. Shape

One binary, two roles, one database.

| Role | Command | What it does | Scaling |
|---|---|---|---|
| **serve** | `lawang serve` | Operator API under `/v1` and the webhook edge under `/ingress/{provider}` | Horizontal and stateless: verification and accept need only Postgres |
| **worker** | `lawang worker` | Drains the outbox, renews subscriptions, reconciles, syncs access, sweeps retention | Horizontal: rows are claimed with `FOR UPDATE SKIP LOCKED`; cluster-wide sweeps elect a single runner with an advisory lock |

Other subcommands: `migrate`, `operator issue|revoke <tenant>`, `connect <provider>`, `sink`,
`reconcile <tenant> <provider>`, `version`.

**`lawang worker` runs the drain** (since B27) **and the renewal sweep** (since B19,
[ADR 20](adr/0020-registrars-and-renewal-sweep.md)), as independent goroutines: every replica
ticks, and the one that takes the sweep's advisory lock renews what is due (section 9). The
reconciliation, access-sync and retention sweeps are later items. It builds the same provider registry as `serve`
and the same `local` vault under the same key, and each tenant's sink is the one its operator
configured through `/v1/sink` ([ADR 18](adr/0018-tenant-sink.md)): an `http` sink, whose endpoint
and bearer token are one vault entry under the reserved key `sink`, read on every delivery, so
a change reaches the next delivery without a restart. A tenant with no sink has its rows halted
(section 11), never dead-lettered. This table describes the role the command will have, and
everything else in this document describes the drain as it is built.

**The image and the local stack** (B27). The `Dockerfile` builds the binary with
`CGO_ENABLED=0` and the Makefile's flags and version, and copies it alone onto distroless
`static`, as the non-root user 65532: no shell, no libc, nothing to run but `lawang`.
`compose.yaml` runs Postgres (bootstrapped by its init hook from `migrations/bootstrap`, so the
service itself never connects as a superuser), `migrate` once, `serve`, the worker, and two test
doubles from `internal/stackfakes`, built into an image of their own that is never the Lawang
one: a fake ClickUp (clickuptest's registration endpoints, the acceptance suite's two hydration
endpoints answered from the ClickUp fixtures, and every call counted per account) and the strict
stub sink behind the `http` sink's wire protocol. Each has the double on port 8080, as strict as
the system it stands for, and a control port on 9090 where a test sets it up and reads it back;
no port of either is published. Every secret is generated into an ignored `.env` and none is
written in the file. It runs with `LAWANG_ENV=production`, and every Lawang service shares one
`LAWANG_VAULT_KEY`, because the local vault is a table and a key, and a credential sealed by one
process must open in another. `serve` and the worker reach ClickUp at the fake through
`LAWANG_CLICKUP_API_URL`, over plain http with `LAWANG_INSECURE_PROVIDER_APIS=true`, and a
tenant's sink is the stub sink over plain http with `LAWANG_INSECURE_SINKS=true`; both warn at
start while either is set. `make compose-acceptance` runs the M1 acceptance suite
(`internal/acceptance`, build tag `compose`) in a Go container on the stack's network, against a
throwaway copy of the stack, after setting a tenant up with `lawang operator issue`, `lawang sink`
and `lawang connect clickup` inside it.

There is **no message broker**. The only queue is the `outbox` table. Retries and the dead-letter
queue are row states, not topics, so replaying a dead letter is an `UPDATE`, not a re-publish.

---

## 3. Data flows

### 3.1 Accept path (inside `serve`, target under 200 ms)

```mermaid
sequenceDiagram
  participant P as Provider
  participant E as /ingress/{provider}
  participant DB as Postgres
  P->>E: POST (signed, often a thin body)
  E->>E: registered provider? 404 if not, before anything is read
  E->>E: capture the raw body under the size cap
  E->>E: handshake? answer and stop
  E->>E: an event the provider never stores? then nothing below is written, and it is a 200
  E->>DB: candidate subscriptions for the delivery keys (resolver role)
  E->>E: verify signature over the EXACT raw bytes, per candidate
  alt no candidate verifies
    E-->>P: 401
  else exactly one owner verifies
    E->>DB: INSERT outbox row (tenant from the owned row) ON CONFLICT DO NOTHING
    E-->>P: 202
  else unknown workspace or ambiguous owner
    E->>DB: INSERT outbox row parked as dead-letter under a sentinel tenant
    E-->>P: 200 (never make a provider retry-storm)
  end
```

Response codes are part of the contract: **401 only for a signature failure**, 2xx for everything
else including poison, because providers retry non-2xx responses and a retry storm helps nobody.
The full table, which `internal/ingress` implements:

| Status | When |
|---|---|
| 202 | stored |
| 200 | a re-send of something already stored, a delivery nobody owns, poison that was parked, or an event the provider never stores (`provider.Ignorer`), which is written nowhere |
| 401 | **only** a signature that did not verify |
| 404 | no such provider, or a path that is not already canonical, answered before anything is read or stored |
| 413 | the body is over the cap |
| 400 | the body could not be read: a `Content-Length` that lies, a connection that stopped |
| 503 | the accept path did not finish in time, for example a saturated connection pool |
| 500 | a bug or an outage on our side |

**The 404 is the one deliberate exception** to "2xx for everything else", and it is safe because
nothing has happened by the time it is answered: no body read, no tenant resolved, nothing stored.
No provider can storm on it either, since a provider only ever posts to the URL Lawang gave it,
which names a registered provider. What reaches that branch is a scanner. The same answer covers a
registered provider that is not a `WebhookSource`, so a registered provider and an unregistered one
are indistinguishable from outside.

**The path segment is request text.** `net/http` percent-decodes it, so `/ingress/%00` arrives as a
NUL byte and a 500 byte segment arrives whole. The segment is used for exactly one thing, a lookup
in the provider registry, and everything downstream is handed **the registry's own key**, which is
a constant of the program: `outbox.Delivery.Provider` must never be text a sender chose
([section 5](#5-idempotency) hashes it into the delivery id, and `outbox.Accept` treats an
unstorable provider as a caller bug rather than as poison).

**A path that is not already canonical is refused, not redirected.** `net/http.ServeMux` cleans a
request path and answers 307 with a `Location` before any handler runs, so `//ingress/slack`,
`/ingress//slack` and `/ingress/slack/../slack` would each redirect to `/ingress/slack`. A 307
preserves the method and the body, so the provider re-POSTs, the edge signs the cleaned path and
the provider signed the original: every delivery would be a 401, which the table above reserves for
a forged signature. So `ingress.New` returns the handler the server serves, which is a mux this
package builds itself with a guard in front of it, and a path the mux would have cleaned gets the
same 404 an unknown provider gets. Nothing legitimate is refused, because a provider only ever
posts to the one URL Lawang gave it. The guard reads the request's **escaped** path, which is the
string the mux cleans, so a wildcard segment that carries an encoded slash still reaches its
handler. The Cloudflare Tunnel in front of a development machine already refuses these shapes;
this is the same rule for a deployment with no tunnel in front of it.

**The mux's other redirect is taken away from it, not guarded against.** `ServeMux` also answers
307 from `/x` to `/x/` when `/x/` is a registered pattern and `/x` is not, and that one runs after
any guard in front of the mux, because it depends on the routing table rather than on the request.
So the routing table is `ingress`'s: every other route the server answers (`/healthz` now, the
`/v1` operator API later) is given to `ingress.New` as a `Route`, and wherever the mux would
redirect from a slash-less path, `New` registers that path itself with the same 404. Whether it
would redirect is a property of the whole table and not of any one pattern, so `New` does not
predict it from the pattern strings: it builds the table, builds a second mux carrying the same
patterns and handlers that do nothing, and puts the question to that one. Predicting it was wrong
in both directions, burying a route the mux already answered exactly and refusing a table
`net/http` accepts. The question is put for one representative path per pattern, and a wildcard
segment is asked about as the text it is written as (`{x}`), which generalises to the whole family
only because nothing in the table can single that text out. A `Route` under the webhook endpoint's
own prefix (`/ingress/`) is refused at start, because such a route is more specific than the
webhook pattern and would answer deliveries in the edge's place. Both of those depend on a
`Route.Path` being spelled the way `net/http` stores it, so **a percent-escape in a `Route.Path`
is refused**: the pattern parser decodes a literal segment, so `/%69ngress/fake` is the pattern
`/ingress/fake` and `/a/%7Bx%7D` is the literal segment `{x}`, and a check that reads the written
string sees neither. No route this program wires needs one. No bare mux exists for a caller to
serve by mistake, which is what an earlier `Mount(mux)` shape allowed with nothing in `go build`,
`go vet` or `golangci-lint` to say so.

**A routing table `net/http` would accept can still be refused at start**, because the route `New`
adds to take a redirect away is a route like any other. It carries the method of the route that
needed it, so a `Route` with no `Method` gets a method-less guard, and in `net/http` a method-less
literal conflicts with a method-specific wildcard at the same depth: `{Path: "/v1/tenants/"}` plus
`{Method: "GET", Path: "/v1/{name}"}` is legal for a bare `ServeMux` and is refused here, with a
message naming the pattern `ingress` tried to add rather than one the caller wrote. Naming the
method on the subtree route makes the guard method-specific too and removes the conflict, so a
caller that gives every `Route` a `Method` never meets it. The `/v1` operator API (B08) is the
caller this applies to.

**The body is captured once, under a cap** (`ingress.DefaultMaxBody`, 1 MiB), by an
`http.MaxBytesReader` in front of everything that touches it, hashing included. Those exact bytes
go to the handshake hook, to verification, to the delivery id and into the outbox row. Nothing on
this path parses or re-serializes them (principle 1).

**The moment of receipt is the edge's, too.** Once the body is whole the edge reads its own clock
(`ingress.Options.Now`, `time.Now` by default) into `provider.Request.ReceivedAt`, and a scheme
with a replay window (Slack v0 now, HubSpot v3 later) judges its signed timestamp header against
that and nothing else: never a header, never a clock the provider reads for itself, which is what
lets a test put a delivery one second inside and one second outside the window. It is read after
the body and not when the handler starts, so a sender that trickles a captured body in is judged
by when it finished. A `Request` with no receive time is a refusal for a scheme that needs one.
The handshake is handed the same moment (`Handshake`'s `receivedAt`), so a signed challenge
(Slack's, when a signing secret is configured) is judged by this clock too.

**An event the provider never stores is written nowhere.** Some providers send an event a
deployment cannot opt out of and must not keep: Slack sends `message_deleted` for every deletion,
with the deleted text in the body. A provider that implements `provider.Ignorer` names such an
event, and the hub asks before it writes anything: the delivery is answered 200 and reaches neither
the outbox nor the parked rows, whatever the hub found out about its owner, because an unowned or
ambiguous delivery would otherwise be parked with its body. Verification still runs where there is
a candidate, so a forged one is still a 401. Each is counted in one log line that names the
provider, the event and what was known about the owner, and nothing of the body. An event a
provider merely does not understand is not ignored: it is stored and dead-letters in the worker.

**The URL a signature covers comes from configuration.** A provider that signs the request URL
(HubSpot v3 signs the method, the full request URI, the body and a timestamp) signed the **public**
URL, and behind a Cloudflare Tunnel or a reverse proxy that is not what the Go server sees. The
edge builds `provider.Request.URL` from `LAWANG_PUBLIC_BASE_URL` plus the request's own escaped
path and raw query, and **never** from `Host`, `X-Forwarded-Host` or `X-Forwarded-Proto`: all three
are written by whoever sent the request, and a sender that chooses part of its own signed input can
make a signature verify over content it picked, which is not a check at all. With the variable
unset the edge still serves and `provider.Request.URL` is the empty string; a scheme that needs it
returns `false` rather than guess, because a signature verified against a URL Lawang invented
proves nothing (see [section 4](#4-trust-model)); `ingress.New` says so once at warn level, naming
the variable, because otherwise the only sign of a missing variable is a 401 on a provider's own
dashboard. `config.NormalizePublicBaseURL` owns the spelling and `ingress.New` calls it rather than
carrying a copy, since the two strings end up compared byte for byte inside an HMAC. Normalizing
its own output returns it unchanged, which is a property test and not a table row: the same value
is normalized by `config.Load`, again by `ingress.New`, and registered with the provider by a
`Registrar`, so a rule that moved a string on the second pass would have the edge verify against
one spelling while the provider signed another.

**The handshake hook** (`WebhookSource.Handshake`) runs before any tenant exists to resolve,
because a challenge arrives before any subscription does. Its reply is bytes and a content type,
not JSON: Slack echoes a challenge inside a JSON object and Microsoft Graph echoes a
`validationToken` as `text/plain`. What a provider may answer with is bounded, because a handshake
echoes a stranger's text and a provider package must not be able to turn this origin into one that
serves content: the body is capped at 8 KiB; the status must be a 2xx or a 4xx, never a 3xx (which
would redirect whoever sent the challenge), never a 5xx (which asks for a retry of an answer that
will not change), and **never 401 or 403**, because the table above reserves 401 for a signature
failure and a handshake has nothing to verify (a challenge it cannot read is a 400); and the
content type must be `text/plain` or `application/json`, with no parameter but `charset=utf-8`.
`text/html` with an echoed `<script>` would be reflected script execution, and
`X-Content-Type-Options: nosniff` does not help, because nosniff stops a browser guessing a type
and not honouring the one that was sent. Anything outside those bounds is a bug in a provider
package: it is logged at error and answered 500, with none of the reply written.

**The accept is bounded** (`ingress.DefaultAcceptTimeout`, 2 seconds, an order of magnitude over
the 200 ms target). Every accept holds one pool connection for its resolve and its insert, and the
pool is `pgxpool`'s default of `max(4, NumCPU)` connections shared by every in-flight webhook, so
past that number the requests queue inside the pool. Without a bound they would queue until the
provider's own client gave up, and the provider would see a timeout, which many treat as an
outage. With it they get a 503 and a `Retry-After`, which is a retry instruction every provider
already understands. Four to eight concurrent accepts of a few milliseconds each are hundreds of
deliveries a second, which is far past what v0.1 needs; an operator who needs more raises
`pool_max_conns` in `LAWANG_DATABASE_URL` (see [section 4](#4-trust-model)).

**Resolving the owner is `internal/hub`, and it is two transactions.** The edge hands it the
registry entry and the delivery, and it does five things in order.

1. **Delivery keys.** `WebhookSource.DeliveryKeys` reads the provider's own identifiers out of the
   body: a workspace, team, portal or account id, and the id of the registration itself. They are
   parsed from unauthenticated bytes, before any tenant exists, so they are held to what a lookup
   can use (at most 256 bytes each, storable text) and used for nothing but narrowing. A delivery
   with no key at all is **not** looked up: finding its owner would mean verifying every
   subscription there is, which is work a stranger could ask for with an empty body, so it is
   parked.
2. **Candidates, under `lawang_resolver`, in a transaction that does nothing else.** One equality
   probe per key the delivery carries, each on its own index of the subscriptions table, for at
   most `hub.DefaultMaxCandidates` (32) rows plus one; the candidate set is the union of what they
   return. It is a union and not a choice between them because a subscription may be registered
   with a workspace id, with the registration's own id, or with both, and which of those a delivery
   carries is the provider's business: asking only the rows one key selects would leave a tenant
   with a claim on the delivery out of the set, and "exactly one verified" cannot be told from "the
   one we asked verified". Each probe also filters on the other key, so a key that both the
   delivery and the row carry must agree. That transaction commits before anything is verified: it
   is cross-tenant for its whole life, and a bind inside it would narrow nothing (see
   [section 4](#4-trust-model)).
3. **Verification, once per candidate.** Constant time, over the exact raw bytes, with the same
   `provider.Request` each time except that `Body` is copied per candidate, which turns that
   field's rule into a guarantee for 0.9 microseconds at 8 KiB. `Verify` is called inside a
   recover and under the accept path's own deadline: a provider that panics parks the delivery
   instead of dropping the connection, and one that does not return is given up on, so the sender
   gets the 503 the table above promises rather than nothing at all
   ([section 7](#7-extension-points)).
4. **The owner.** None verified is 401 and nothing stored. Exactly one is the tenant. **More than
   one is refused** (principle 2), and so is a candidate set larger than the hub will verify,
   because a set cut short could hide the second tenant that verifies.
5. **The accept**, in a second transaction, under `TenantTx` bound to that tenant:
   `outbox.Accept`, then 202, or 200 when the delivery id says this tenant already has it.

**A delivery nobody can be shown to own is parked under the sentinel tenant** `_parked`
(`tenancy.Sentinel`), which no tenant may have: the `tenants` table refuses that id, so no operator
credential is ever issued for it. `outbox.Park` takes no tenant from its caller at all, which is
what keeps a crafted delivery from reaching a real one. A parked row is stored `dead`, finished and
not the head of its key, so no worker ever claims it, and `dead_reason` says why it was parked, in
one of five fixed texts that B25 re-resolves by. A parked row keeps the delivery's own bytes for
the reasons a sweep can settle later, and a short note (its length and the delivery id the bytes
had) for the one it can never settle: a delivery whose keys the provider could not read is the
park a stranger produces at will, with no credential, and nothing will ever read those bytes
again. The details, and why the verification secret is a column of the subscription row rather
than a vault entry, are in [ADR 11](adr/0011-hub-resolution.md).

**An accepted delivery is ordered by the subscription it arrived on**, `{provider key}:{subscription
id}`, because the hub does not parse a delivery and so cannot name an entity. That is coarser than
one entity, which keeps the guarantee that two versions of one entity are never in flight together,
and it costs parallelism: one subscription's deliveries drain one at a time (ADR 11).

### 3.2 Drain path (inside `worker`)

1. Claim rows with `FOR UPDATE SKIP LOCKED`, only the **head** of each ordering key, so the
   versions of one entity deliver one at a time, in queue order, while different entities proceed
   in parallel.
2. Commit the claim, then open a **second transaction** as the application role, bound to the
   row's own tenant, before touching anything that belongs to a tenant. The claim runs as
   `lawang_worker`, and that transaction is cross-tenant for its whole life: Postgres ORs
   permissive policies together, so binding a tenant inside it would take nothing away (see
   [section 4](#4-trust-model)).
3. Parse the stored raw body into changes. One delivery can produce several records (a comment and
   its parent task, for example).
4. Hydrate each change into the full object. On failure, degrade to a minimal record built from the
   webhook body (`provider.Degrader`) rather than dropping the change. A degraded record derives
   its scope from the same inputs, through the same function, as the hydrated one would, or one
   version of one entity gets two ids; where the body does not carry what the scope is made of the
   change cannot be degraded at all, and waits for hydration
   ([ADR 4](adr/0004-record-format-v1.md) decision 7). **A hydration refused by a rate limit is
   never degraded**: the provider's error wraps `provider.ErrRateLimited`, and the delivery walks
   the retry ladder instead. A degraded record carries the hydrated record's id and version without
   what only hydration adds (an author's name), and the ledger skips an id it already holds, so
   degrading a merely busy API would lose that for the version for good
   ([ADR 19](adr/0019-slack-provider.md) decision 9).
5. Normalize, drop automation noise, compute the record id, check the record against the claimed
   row's tenant (`record.SealedFor`), skip ids already in the ledger, link the supersede chain
   forward only, mask PII.
6. Commit the ledger rows and the prepared records together. The prepared records are rows of
   their own (`outbox_record`, one per record of the delivery, holding the document the sink
   receives), because the ledger holds what was **prepared** and so a second attempt that
   derived the records again would skip every one of them
   ([ADR 14](adr/0014-prepared-records.md)). Then deliver to the sink, outside the transaction.
7. Commit the delivered state: the row `delivered`, every record the sink refused `dead` with
   its own cause, and every other record of the delivery `delivered`, in one transaction. A
   crash between steps 6 and 7 re-drains the prepared records, and the sink's idempotency turns
   the repeat into a no-op. A row that is already `prepared` is delivered from what step 6
   stored and is **not** prepared again: its ids are in the ledger, so re-deriving them would
   skip every one.

Steps 3 to 5 are `internal/pipeline` ([ADR 12](adr/0012-ledger-supersede-masking.md)), in two
calls, because step 4 talks to a provider's API and steps 5 and 6 hold a transaction, and those
must not be one span (see [section 10](#10-design-principles-learned-the-hard-way)). `Normalize`
does 3, 4 and the gate outside any transaction; `Prepare` does the rest inside the transaction the
worker opened in step 2, so the worker can commit the ledger rows with everything else it stores.
Everything `Prepare` refuses is classified once: an error that wraps `pipeline.ErrDeadLetter` is
one the same bytes will produce again, and anything else goes back on the retry ladder.

**Three outcomes, and a fourth that nobody writes.** A failed attempt is one of three things,
and the difference between them is what is destroyed. **Retry** puts the row on the backoff
ladder, which dead-letters it at the end of it: everything that may work next time. **Dead
letter** parks it at once: only what the same bytes will refuse again, which is
`pipeline.ErrDeadLetter`. **Halt** leaves the row exactly where it is, claimable again after a
pause, and does not walk the ladder: the sink refusing the request itself rather than its
contents (section 11), a tenant whose sink cannot be built, and any answer from a sink that its
own contract does not allow. The last of those is the fail-closed default, because an
unforeseen case must stall and not destroy, and a halt gives its attempt back so that it can
never walk a row to its dead letter by accident.

The fourth is a worker that dies or hangs: it writes nothing at all, so its lease expires and
the row is claimed again, forever, holding every later version of its entity behind it.
`attempts` is incremented by the claim and read by nothing else, so the drain compares it with
the ladder **before it does any work**, and parks a row that has been claimed past the end of
the ladder with no failure recorded (`dead_reason` "attempts exhausted without a recorded
failure"). That is the only trace such a worker leaves.

**Outbox row states.** `pending` to `prepared` (step 6) to `delivered` (step 7), or to `dead`. A
claim is a **lease** (`lease_until` plus a `lease_token`), not a held lock, because the work spans
two transactions and a sink call; a worker that dies lets its lease run out and another takes
over. Every transition is guarded by the lease token, so a slow worker that comes back after a
takeover changes nothing. The head of an ordering key is its row with the lowest `seq` that is
`pending` or `prepared`: while the head is leased or waiting out a backoff, nothing behind it is
claimable, so two versions of one entity are never in flight together. A `dead` row is finished
and does not hold back newer versions of its entity.

**The head is stored, not computed** ([ADR 10](adr/0010-outbox-head-marker.md)). Each row has an
`is_head` marker, true for exactly the head of its key, and the claim walks an index of heads in
the order they fall due (`due_at`, which is the later of the backoff and the lease) and stops at
its batch. A poll therefore costs what it returns. It never visits the rows waiting behind a head,
the heads waiting out a backoff, or the heads other workers hold, so a sink outage or a backfill
with a million rows waiting does not make finding work any dearer: a batch of 10 takes about 0.3
ms there, where a claim that worked the heads out on every poll took 4 seconds, and 0.4 seconds
to find that nothing was due.

The marker is kept by the writers, and guarded by the database. An accepted or replayed row is
the head if its key has nothing unfinished, and the transition that finishes a head
(`delivered` or `dead`) hands the marker to the next row of the key in the same transaction. A
unique index allows one head per key and a CHECK says a head is unfinished, so "never two
versions of one entity in flight" does not depend on every writer getting it right: a row that
reached the table any other way is simply not a head, and waits.

**Queue order.** `seq` is assigned when a row is inserted, not when its transaction commits. Left
alone, version 1 could be inserted first and commit last, and a claim in between would lease
version 2 and then version 1 alongside it. So every statement that assigns a `seq` first takes a
transaction-scoped advisory lock on a hash of (tenant, ordering key): within one key, accepts
commit in `seq` order, and a second accept of the same entity waits for the first to commit.
Different entities do not wait for each other (two keys that hash alike do, harmlessly). A
transaction that accepts several deliveries holds several of these locks until it commits, so it
should accept in a stable key order or be ready to retry a deadlock.

**One namespace, one order.** Postgres has a single advisory-lock namespace (a 64 bit key, with
no classid split), and two modules take locks in it: the outbox over (tenant, ordering key),
and `internal/pipeline` over (tenant, provider, external id) for the supersede chain. The rule
for any transaction that ever holds both is **take every advisory lock ascending by key**
([ADR 12](adr/0012-ledger-supersede-masking.md) decision 1). It is a total order with no
premise attached, because the namespace is split by construction: the outbox sets the high bit
of its key and the pipeline clears it, so an ordering-key value is always negative, an
entity-key value is always non-negative, and ascending order puts the ordering key first by
itself. Each module keeps 63 bits, and a collision within a module is a wait and not a
deadlock. **Sweeps are outside this namespace altogether** (B19, ADR 20 decision 3): their
election lock is the two-key form, `pg_try_advisory_lock(int4, int4)`, which Postgres keeps in a
key space that does not overlap the one-key form's, so a sweep can never wait for an ordering key
or an entity, whatever the values (nor can the connection lock a renewal and a deletion share,
which is in the same two-key space under a class of its own, ADR 20 decision 4). Nothing in the drain holds both today, since step 6 takes only entity locks and step
7 only the ordering key's, but the rule is written down because the two orders deadlock against
each other and nothing in either module would show it.

The same lock keeps the head marker. The transitions that finish a row take it too, before
anything else, so the writers of one key (accept, replay, delivered, dead) run strictly one
after the other. Without that, an accept and a finish of the same entity can miss each other: the
accept sees version 1 unfinished and stores version 2 as a non-head, while the finish of version 1
cannot yet see version 2 and hands the marker to nobody, and version 2 is never delivered. The
lock always comes before any row lock, and the claim takes no advisory lock and never waits for a
row (`SKIP LOCKED`), so nothing can deadlock on it. The price is that finishing a row waits for
an accept of the same entity that is still open, which is one more reason to keep accepting
transactions short.

Waiting is only half of it: the writer that waited must also see what the one before it
committed, and it does because its next statement takes a new snapshot. That is READ COMMITTED.
Under REPEATABLE READ the same writers wait and then decide on a snapshot from before the wait,
and version 2 is stranded exactly as above, silently. So the store begins every transaction
`ISOLATION LEVEL READ COMMITTED` by name, and a `default_transaction_isolation` set on the server,
the database or the role cannot change it (ADR 10).

**Replay goes to the back.** Replaying a dead letter gives the row a fresh `seq`, under the same
lock, as if it had just been accepted, and like an accepted row it is the head only if its entity
has nothing unfinished. While it was dead, newer versions of its entity were free to move, and one
may be in flight at the moment of the replay: a row that kept its old `seq` would be the earliest
unfinished row again, ahead of the version in flight. The replayed version is therefore
delivered after every version accepted before the replay, and the forward-only supersede chain
treats it like any other late arrival of an old version. A row that died after step 6 remembers
it (`prepared_at`) and is replayed as `prepared`, so it is delivered again but never prepared
again.

A **delivered** row is replayable too, and only while one of its records is a dead letter: that
is the other half of the per-record dead letter, since a delivery whose batch held one refusal
finished as delivered and the refused record would otherwise have nowhere to come back from.
The replay brings those records back and the row with them, and the records that landed stay
delivered and are not offered again. A delivered row with nothing dead in it is not replayable.

The claim picks its rows on its statement snapshot and leases each on its latest version, so it
re-checks on the locked row everything that can change in between: the marker, and `due_at` (the
lease and the backoff). Both are columns of the locked row itself, so the re-check never compares
against anything stale. The claim does not look at the state: the CHECK makes every head
unfinished, and a condition that repeats it misleads the planner into reading every waiting row
(ADR 10). The second line of defense is the unique index: whatever a writer does, a key cannot
have two heads, so it cannot have two rows in flight.

The claim runs as `lawang_worker`, which is granted only what it reads (`id`, `seq`,
`tenant_id`, `is_head`, `attempts`, `due_at`) and may update only the lease. It cannot read
`raw_body`, a row's state, or which entity a row belongs to, it writes `lease_token` without
being able to read one back, and it cannot write `is_head`, so it can lease a head but never make
one. Payloads are read afterwards, as the application role bound to the claimed row's tenant.

**What a failure leaves behind.** `last_error` and `dead_reason` are plain text that operators
read and every backup carries, so they never hold token material, a URL, or a sentence written
by a remote system. The outbox does not take an error string at all. A failure is recorded as an
`outbox.Cause`: one of the outbox's own classifications (section 11), the HTTP status, and the
remote system's error code if it looks like one (short, and nothing but letters, digits, `_`, `-`
and `.`), otherwise the word "withheld". The reason is the obvious call it rules out: the error
of an HTTP client quotes the request URL, and the query string is where many sinks and providers
carry their API key.

**The error code is the one exception, and it is deliberate.** It is chosen by the receiver, or
by a `Sink` implementation that is not one of this repository's, and `Cause.WithCode` is a shape
filter and not a trust boundary: 64 bytes of that alphabet is a shape a bot token, a base64url
run and a hex run all fit, so a caller that passes a secret as the code stores a secret. It is
kept because a dead letter with the receiver's own code in it is the one an operator can act on,
and nothing but the code is kept: a `Detail` is for a log line and never reaches a column, and a
worker checks a `Detail` it did not build against `sink.KnownDetail` before it even logs one. A
reader of this paragraph should not conclude that nothing a sink chose is written down. One
thing is, by name, and `internal/worker`'s marker test names the attribute and the two columns
it reaches.

### 3.3 Reconciliation

A per-tenant, per-provider cursor records the newest change already seen. A reconcile pass asks the
provider what changed since the cursor and replays each change **through the same accept path**
as a trusted synthesized delivery. There is no separate backfill pipeline: overlaps with the live
feed dedupe on the record id like any other repeat.

Passes commit in chunks and take their rate-limit pauses between chunks, never inside an open
transaction (see [section 10](#10-design-principles-learned-the-hard-way)).

### 3.4 Access sync

Per provider, a member source lists each container (channel, list, mailbox, portal) and its members.
Lawang maps members to person ids through an identity resolver, diffs against what it last sent,
and pushes grants and revocations to sinks that accept membership. A failed provider read aborts
the pass rather than being treated as an empty member list, because an outage must never look like
everybody leaving.

---

## 4. Trust model

Three roots of trust, and nothing else can establish a tenant:

| Surface | Trust root | Tenant comes from |
|---|---|---|
| `/v1` operator API | operator credential | the credential |
| `/ingress/{provider}` | provider signature over the raw bytes, and over the public URL where the scheme covers it | the owned subscription row that verified it |
| sink delivery | per-tenant sink credential | Lawang, from the outbox row |

**The operator credential** is a bearer token, `lwo_` and 32 random bytes, issued by
`lawang operator issue <tenant>` and printed once. The database keeps its SHA-256 and never the
token, and the lookup runs before any tenant is bound, so it is the resolver's: `lawang_resolver`
reads two columns of `operator_credentials` and nothing else there. A request without exactly one
well-formed, held credential is a 401 before anything else about it is read, and no path, query or
body of `/v1` can name a tenant. The sentinel tenant can hold none, by a foreign key to `tenants`,
which refuses it ([ADR 17](adr/0017-operator-api.md)). The endpoints, bodies, errors and status codes are specified
in [`docs/api/openapi.yaml`](api/openapi.yaml), with a reference and `curl` examples in
[`docs/api/README.md`](api/README.md); a test in `internal/operator` fails when the routes the API
mounts and the spec disagree.

**The sink credential** is the bearer token an operator stores with the tenant's sink endpoint
through `PUT /v1/sink`, so it is set by the tenant's own operator credential and by nothing a
delivery says. It is sealed in the vault with the endpoint, under the reserved key `sink`, which the
provider registry refuses as a provider key, and a tenant's sink sends that tenant's token and no
other: asked for another tenant's, it refuses, and the delivery is retried rather than sent. The
endpoint must be `https` unless `LAWANG_INSECURE_SINKS=true`, checked when it is stored and again
when the worker builds the sink ([ADR 18](adr/0018-tenant-sink.md)).

**Nothing a sender writes may reach a signature base string.** Some schemes sign more than the
body: HubSpot v3 signs the request method, the full public request URI, the body and a timestamp
header. The method, the body and the timestamp are the sender's and are supposed to be, because
the signature is what proves they were not changed. The **URL is different**: it is the one piece
of the base string the receiver has to supply, and the obvious sources for it (`Host`,
`X-Forwarded-Host`, `X-Forwarded-Proto`, `Forwarded`) are all written by whoever sent the request
and passed through unchanged by a tunnel. A receiver that built the signed URL from them would let
a sender choose part of what it is proving, and the check would pass over content the sender
picked. So the public base URL is **configuration**: `LAWANG_PUBLIC_BASE_URL`, validated at start
by `config.NormalizePublicBaseURL` (absolute, `http` or `https`, a host that names a machine and
is written in ASCII, no credentials, no query, no fragment, a clean path prefix written with no
percent-escape, no trailing slash) and refused
rather than guessed at. Host case and a default port are deliberately **kept**: the string has to
match the URL the operator registered with the provider, which they copied from its dashboard, so
lowercasing a host or dropping `:443` would create the mismatch rather than remove it. An
internationalized host is given in its punycode (`xn--`) form for the same reason, and the other
spelling is refused at start rather than turned into a 401 per delivery: `http://:8080`, which
names a port and no machine, is refused for that reason too.

**Unset is a refusal, not a default.** With no public base URL configured the edge still serves,
because most schemes never look at the URL, but `provider.Request.URL` is empty and a scheme that
signs the URL must return `false`. That answers 401 for every delivery of that provider, which is
loud and correct: the alternative is a signature checked against a URL Lawang made up, which
passes or fails for reasons nobody can reason about. The operator's fix is one variable, and
`ingress.New` names it in a warning at start so the fix is findable from the logs rather than only
from the provider's dashboard. **The hub refuses to start** when a registered provider's scheme
covers the URL and none is configured: it is handed the registry, so it knows which providers are
registered, and a scheme says so by implementing `provider.URLSigner`. A deployment that could not
accept one single delivery should not get as far as binding a socket.

**The vault's key is a refusal too, and a harder one.** `LAWANG_VAULT_KEY` is what provider
credentials are sealed with, and production refuses to produce a configuration at all without it,
so no role starts (`config.Load`, [ADR 16](adr/0016-vault-key-source.md)). Development, which has
to be asked for by name, generates one per process instead, and there is no backend selector in
front of that rule: the generating branch is reached only by naming development, so no other input
can reach it. The key is held by the process and never written to the database, which is what makes
a backup of the credential table worth nothing on its own; the same property means a lost key is
every tenant connecting its providers again, not a recovery.

**Row-level security.** Every tenant-scoped table has RLS enabled and forced, with the policy keyed
on a transaction-local setting. If the setting is missing, a query returns zero rows. Three roles:

| Role | Purpose |
|---|---|
| `lawang` | the application role; `NOSUPERUSER NOBYPASSRLS`, so RLS actually applies |
| `lawang_resolver` | reads only the delivery-resolution columns of subscriptions, and the token hash and tenant of operator_credentials, because it has to derive the tenant (of a delivery, of a `/v1` request) and so cannot be filtered by it |
| `lawang_worker` | claims outbox rows across tenants, in a transaction that does nothing else; the work on each row then runs in a second transaction, as `lawang`, bound to that row's tenant |

The resolver and worker roles are granted with `INHERIT FALSE` and entered explicitly with
`SET LOCAL ROLE`, so the application role does not silently pick up their wider policies.

The resolver's reach is written out, because it is the widest read in the program: `SELECT` on six
columns of one table (`id`, `tenant_id`, `provider`, `workspace_id`, `external_id`, `secret`), no
write of any kind, and nothing at all on any other table. It cannot read a subscription's
`resource` or when it was created, it cannot see the outbox, and it cannot see the tenants table.
The `secret` is the webhook verification secret, which is the one credential the accept path needs
and is deliberately not a vault entry: the vault is keyed by tenant, and this is the path that does
not know the tenant yet ([ADR 11](adr/0011-hub-resolution.md)). It is also still in a plain column
after B13: ADR 11 assigned encrypting it to that item, B13 did not do it, and
[ADR 16](adr/0016-vault-key-source.md) decision 6 says why and what the plain column costs. It
named B14, which declined it ([ADR 17](adr/0017-operator-api.md)); it is tracked as an issue of its
own.

**A helper-role transaction is cross-tenant until it ends.** Permissive policies are ORed together,
so once a helper role's policy applies (`TO lawang_worker USING (true)`, for example), binding a
tenant in the same transaction narrows nothing: every tenant's rows stay visible, and updatable
where the role may update. A bind could only add rows, on tables where the role has no policy of
its own. The rule is therefore two transactions: the cross-tenant step (resolve an owner, claim a
row) under the helper role, and everything that belongs to a tenant in a second transaction as the
application role bound to that tenant. The code enforces it: the transaction `store.RoleTx` hands
out refuses `tenancy.Bind`, savepoints included.

**Bootstrap and preflight.** The application role cannot create roles, so an administrator applies
a one-time bootstrap script (`lawang migrate bootstrap` prints it) that creates the three roles
and a `lawang` schema owned by the application role. The administrator is a superuser, or a
non-superuser with `CREATEROLE` and `CREATE` on the database, which is what managed Postgres
offers. The script is a single statement, so it applies completely or not at all, and it is safe
to run again, also as a different administrator. It leaves the administrator's own role
memberships exactly as it found them, and it refuses a database where a `lawang` schema already
exists under another owner. Migrations then run as the application role itself. Every connection sets `search_path` to that schema explicitly, because the default
`"$user"` entry follows `SET ROLE`.

On every start, `serve`, `worker` and `migrate` run a preflight and refuse to continue if:

- the login is `SUPERUSER` or `BYPASSRLS` (row-level security would silently not apply), or a
  helper role is;
- the login **inherits** a helper role, by any path. The preflight does not read membership rows,
  because there is one per grantor and inheritance also arrives through intermediate roles. It asks
  Postgres the effective question, `pg_has_role(helper, 'USAGE')`, which must be false: otherwise
  a plain transaction with no tenant bound would run under the helper role's cross-tenant
  policies;
- the login holds **`ADMIN OPTION`** on a helper role, by any path, inherited or not
  (`pg_has_role(helper, 'MEMBER WITH ADMIN OPTION')` must be false). That is the one membership
  state the application role could turn into inheritance by itself, by granting the helper role
  to itself `WITH INHERIT TRUE` while the process runs;
- the login cannot `SET ROLE` to a helper role (`pg_has_role(helper, 'SET')` must be true);
- the schema is missing (the bootstrap was not applied), or exists but is not owned by the login
  role (it is not the one the bootstrap creates, and migrations would fail in it with a misleading
  error), or the server is older than Postgres 16.

The preflight runs once per process, at start. It guards against misconfiguration, not against an
administrator: a membership or attribute changed while the process runs is not seen until the next
start, and anyone able to make that change could read the tables directly anyway.

**No part of the database URL reaches a log or an error**, not only the password. The driver and
the server both quote the connection target when a connection fails (user, database, host, port,
client address), so a failure to connect is reduced to its classification: the host name does not
resolve, connection refused, timed out, authentication failed or no such database (with the
SQLSTATE, and never the server's message), TLS failure, or other, always prefixed with
`LAWANG_DATABASE_URL`. The same holds for a connection that fails later, in the middle of a
transaction or a migration, while an error from a statement that ran (a constraint violation, a
failed migration) keeps the server's message. Preflight refusals say "the login role", not its
name. One connection attempt is bounded at 10 seconds unless the URL sets `connect_timeout` to 1
or more (seconds), so a host that silently drops packets is reported instead of holding the start
for the TCP timeout of the operating system. `connect_timeout=0`, which means "wait forever" to
libpq, does not lift the bound: the driver cannot tell it from a missing parameter, and a bounded
start is the safe reading of the two. An operator who needs a long wait writes a large number.

The replacement judges the error, not where it came from. A network error that a transaction
function returns is reduced in the same way, along with anything the function wrapped around it,
because a statement on a connection that has just died fails with exactly such an error. So a
transaction function does database work only: no provider call, no sink delivery, no lookup inside
it, which principle 6 of section 10 asks for anyway.

**Pool size.** The pool is `pgxpool`'s default, `max(4, NumCPU)` connections, shared by every
in-flight request of the process. An accept holds one for its resolve and its insert, a worker
holds one per claimed row for each of its two transactions. That is sized for v0.1: a few
milliseconds per accept over four to eight connections is hundreds of deliveries a second. An
operator who needs more sets `pool_max_conns` in `LAWANG_DATABASE_URL`, which `pgxpool` reads from
the URL, and the same URL takes `pool_min_conns` and `pool_max_conn_lifetime`. What must never
happen is a wait with no end, so every path that acquires a connection is under a deadline and
answers rather than hangs: the webhook edge answers 503 with a `Retry-After`
([section 3.1](#31-accept-path-inside-serve-target-under-200-ms)).

See [ADR 2](adr/0002-migrations-goose.md).

**Tenant ids** are 1 to 64 characters of `A-Z a-z 0-9 _ -`, enforced in Go and by a `tenant_id`
domain that every tenant column uses. The policy compares against `current_tenant()`, which maps
both an unset setting and the empty string to `NULL`: a transaction-local setting reads back as
`''` on a pooled connection after its transaction ends, and neither may match a row.

---

## 5. Idempotency

Three deterministic keys, minted in exactly one package (`internal/ids`) so the recipes cannot drift:

| Where | Key | Effect |
|---|---|---|
| accept | `delivery_id = blake3(provider, raw_body)`, unique per tenant | an identical re-send is an accept no-op |
| record | `id = "rec_" + blake3(provider, external_id, version, scope, tenant)[:32]` | worker re-drains, backfill overlaps and cosmetically different re-sends all collapse to one id |
| subscription | unique on `(tenant, provider, resource)` | re-registering updates in place, never duplicates, and the row keeps its id |
| subscription | unique on `(tenant, provider, external_id)` where the registration id is not empty | two rows of one tenant cannot carry one registration id, so the by-registration probe returns at most one row per tenant (ADR 15, decision 3) |
| subscription | unique on `(provider, workspace_id)` where the provider is `slack` | one Slack workspace is one tenant's across the deployment, because the one Slack app signs every workspace's deliveries with one secret and two tenants would park every delivery as ambiguous (`hub.ErrWorkspaceHeld`, ADR 20 decision 7). The only uniqueness that spans tenants, and Slack's alone |

Parts are joined with a `0x1F` separator so `("ab","c")` never collides with `("a","bc")`. A part
that is empty or itself contains `0x1F` is refused with an error rather than hashed: an empty tenant
must never mint an id, and a separator inside a part would bring the collision back. The raw body of
a delivery is exempt because it is the last part. Test vectors for both recipes are in
`internal/ids/testdata/golden.json`.

The delivery id is unique **per tenant**, not globally, for the same reason the record id is salted
(below): two tenants may connect one provider workspace, and reconciliation then synthesizes
byte-identical deliveries for both. A global constraint would drop the second tenant's.

The sentinel tenant that holds unattributable deliveries is a tenant for this key like any other,
so a provider that re-sends a delivery nobody owns parks it once and gets 200 for every repeat.

**What the registration-id index does and does not prevent.** It prevents exactly one state: two
rows of one tenant and provider that both carry the *same non-empty* registration id, which no
delivery naming that id could ever be resolved out of, because one registration has one secret and
both rows would verify. It does **not** bound the candidate set, and so it does not retire the
ambiguous-owner park. A delivery's candidates are the union of two probes
([ADR 11](adr/0011-hub-resolution.md), decision 4), and the by-workspace probe returns rows whose
registration id is empty, which is precisely what the index's predicate leaves out. One tenant can
therefore still present two candidates: one row carrying the named registration id and one carrying
only the workspace, or two rows carrying only the workspace. Both shapes are parked, and
`TestARegistrationIDOnOneOfTwoRowsIsStillAmbiguous` and
`TestTwoSubscriptionsOfOneTenantThatBothVerifyAreParked` in `internal/hub` hold them there. What
keeps a registrar out of those shapes is the registration design (at most one row per provider
workspace per tenant), not the table.

A subscription's id is what an accepted delivery's **ordering key** is built from, so it has to
outlive a re-registration: an updated row keeps its id, or the next delivery of that subscription
would join a new queue beside the one still in flight in the old one
([ADR 11](adr/0011-hub-resolution.md)).

The **tenant** is part of the record id on purpose: two tenants can legitimately connect the same
provider workspace, and without the salt the second tenant's records would dedupe away as
duplicates of the first. The tenant participates only in the hash.

The **scope** (the record's `visibility.scope`, [section 6](#6-the-record-format)) is part of the
record id as well ([ADR 4](adr/0004-record-format-v1.md)). An entity that moves to another scope,
a task to another list, is decided on different members from then on, and the provider's own
version does not have to change with the move. Without the scope in the hash the moved record
would keep its id, the ledger would skip it as already delivered, and the sink would go on
deciding access on the old scope, with no error anywhere. `record.Seal` is the only caller of the
recipe, and it hashes the scope the record carries. Both halves are enforced: a test fails when
anything outside `internal/record` refers to `ids.RecordID`, and a record whose id, external id,
version, scope, op or kind was changed after `Seal` cannot be marshalled. The tenant is in no
field, so `Seal` remembers it and the stage that delivers asks `Record.SealedFor(tenant)`.

One case the id cannot settle: an entity moved from scope A to B **and back to A**, with a
provider version that changed at neither move, produces the first record's id again. The ledger
(step 5 of [section 3.2](#32-drain-path-inside-worker)) must not skip it silently. An incoming id
that is already known, is not the head of its entity's supersede chain, and whose scope differs
from the head's scope is dead-lettered and counted (ADR 4, decision 7, which also says what an
operator does then). This was decided by default and is the maintainer's to overrule.

A **new version is a new record.** Edits never overwrite; the new record carries `supersedes`, the
id of the version it replaces. Supersede links only point forward, so a late-arriving old version
can never claim to replace a newer one.

What "forward" is decided by is [ADR 12](adr/0012-ledger-supersede-masking.md), and the short
version is that the **provider declares how it spells a version and the pipeline does only what
was declared**. ADR 4 calls `version` opaque to a sink, and the pipeline cannot read an order out
of an opaque string: two versions in any fixed width encoding are the same length, and base64 (a
Microsoft Graph `changeKey`, an Exchange ETag), a hash and a UUID are all fixed width and none of
them sorts by value in ASCII. So `provider.VersionOrder` is a required method, validated at
registration, and it is one of three: **decimal**, one run of digits ordered by the number it
spells; **lexical**, a fixed width whose byte order is its value order (a ULID, Crockford base32,
uppercase hex, an RFC 3339 timestamp in UTC); or **base64** of a fixed-width **big-endian** value,
ordered by the bytes it decodes to. Decoding proves the alphabet and the width and not the layout,
so base64 of a little-endian counter inverts the same way a misdeclared lexical version does; ADR
12 decision 3 states both residuals.
A version the declaration cannot read, and a provider that declares nothing, are **refused by
name**, because guessing is how an older record supersedes a newer one at the sink and takes the
scope access is decided on with it. For two records that carry the same version there is only
arrival order, and that decides nothing else. A record older than its entity's newest
is neither linked nor delivered: it is held back and counted, because the sink already has
something newer and an unlinked older record would leave it holding two live versions of one
entity.

The chain is kept in the **ledger** (`record_ledger`), one row per record id that has been prepared
for delivery, with exactly one row per `(tenant, provider, external_id)` marked as the entity's
head. It is keyed per entity and never per scope, so a record that moves supersedes what it was in
the old scope and the sink replaces it. A record that was skipped or held back is not written
there: a row means prepared, and a later legitimate arrival of that version must not be mistaken
for something already delivered.

---

## 6. The record format

This is the envelope a sink receives: format **v1**, settled in
[ADR 4](adr/0004-record-format-v1.md), with the scope id inside it settled in
[ADR 3](adr/0003-scope-id-format.md). It is a public contract from v0.1 on. The contract itself
is the JSON Schema (draft 2020-12),
[`internal/record/record.v1.schema.json`](../internal/record/record.v1.schema.json): that is the
file a sink author takes, and the binary embeds the same bytes. The Go types are in
`internal/record`.

```json
{
  "format": "lawang.record/v1",
  "id": "rec_bb4dc9bd2347887adae051e72346bec6",
  "op": "upsert",
  "source": "slack",
  "kind": "message",
  "external_id": "slack:C0GENERAL:1752064245.000200",
  "version": "1752064245.000200",
  "supersedes": null,
  "occurred_at": "2026-07-09T12:30:45Z",
  "title": "",
  "text": "Numbers are in, call me at [PHONE]",
  "author": { "id": "U0BEN", "display": "ben" },
  "container": { "kind": "channel", "id": "C0GENERAL" },
  "visibility": { "scope": "slack:channel:C0GENERAL", "audience": "group" },
  "origin": { "automation": false, "untrusted": false },
  "edges": { "reply_parent": null },
  "meta": { "delivery": "01JZXA8Q2K4M7N9P0R3S5T6V8W" }
}
```

A test keeps this example and the fixture the schema tests run on identical, so the example is
always a record the schema accepts and the Go types produce.

| Field | | What it is |
|---|---|---|
| `format` | required | `lawang.record/v1`, exactly. How a sink learns what it is reading, also from a file or a queue. |
| `id` | required | The idempotency key, `rec_` and 32 hex characters ([section 5](#5-idempotency)). One id is one version of one entity in one scope, for one tenant. |
| `op` | required | `upsert`, or `delete`: a tombstone with empty `title` and `text`. `delete` is part of v1 so that shipping deletions does not change the format; v0.1 never sends one. |
| `source` | required | The name the sink knows the source by. Sink configuration (principle 4), so it is in no id and need not match the first segment of the scope. |
| `kind` | required | `task`, `message`, `ticket`, `document` or `page`. A closed set. |
| `external_id` | required | The entity's identity, the same for every version, **unique within one tenant across all its sources**: it begins with the internal provider key and a colon, and `Seal` refuses one that does not. A sink keys an entity by tenant and `external_id`, never by `source`. Opaque beyond the prefix. |
| `version` | required | Names this version. Opaque to a sink: equal or not equal. The provider's normalizer promises it changes when the entity changes and never goes backwards for one `external_id`; the format cannot check that. |
| `supersedes` | required, may be null | The `id` of the record this one replaces. Forward only. |
| `occurred_at` | required | Source event time, never ingest time. RFC 3339, always UTC with `Z`, up to nine fractional digits. |
| `title`, `text` | required, may be empty | Already PII-masked. At most 1,024 and 1,048,576 characters (Unicode code points). `title` is one line: no control characters, no line or paragraph separator. `text` holds anything but NUL. Untrusted content by nature, whatever `origin` says, and not safe to display as it stands: both may hold bidirectional formatting. |
| `author` | required | `id` is the provider's own user id, as the provider spells it, and `display` a name to show. Either may be empty when the source does not say. Informational: **access is never decided on the author**, and `author.id` is not the person identifier that membership uses. `display` can neither break a line nor reorder the text around it (ADR 4, decision 9). |
| `container` | required | `kind` and `id` of where the entity lives at the source (the channel of a message, the task of a comment). Often what the scope is made of, and not always. |
| `visibility.scope` | required | **The one thing access is decided on.** A scope id (ADR 3), always built from the internal provider key. |
| `visibility.audience` | required | `direct` (named participants: a DM, a mailbox) or `group` (a shared space). Informational only: it grants and denies nothing. |
| `origin` | required | Signals, never clearances. `automation: true`: the source marks the author as a bot or an integration. `untrusted: true`: there is a positive signal that the author is outside the tenant. **`false` means no signal, never the opposite**, and never that the text is safe to follow. |
| `edges.reply_parent` | required, may be null | The `external_id` of the entity this one replies to. Relations come from fields, never from NLP. |
| `meta` | may be absent | Diagnostics (`delivery`: the accepted delivery the record was made from). Not part of the record's content. |

**Reading rules for a sink.** Refuse a `format` you do not know. Be idempotent on `id`. Decide
access on `visibility.scope` and nothing else, keyed by tenant and scope together, because the
tenant is deliberately not in the envelope or in the scope id: it arrives beside the records,
established by the per-tenant sink credential ([section 4](#4-trust-model)). Key an entity by
tenant and `external_id` together, never by `source`, which is a name that may change. Compare `id`,
`external_id`, `version` and `visibility.scope` for equality only, never parse them, and encode a
scope id once more wherever it enters a URL (it holds percent signs, ADR 3). Ignore fields
you do not know, **except inside `visibility`**, which is closed: an unknown field there could only
be one that must not be ignored, so it is a reason to refuse the record. Field names are lowercase
`a-z 0-9 _`, now and later, and a record with any other field name is refused (some decoders match
names without regard to case, and would read `ID` beside `id` as the same field).

Three rules of the format are beyond what a JSON Schema can state, so a sink that validates with
the schema alone checks them itself (the Go decoder does): **a record document is UTF-8 and
escapes no half of a surrogate pair** (checked on the bytes, before parsing, because parsers
refuse such a document, or silently replace the bad part, or keep it, and then two consumers
read two different records), no field name occurs twice in one object, and `supersedes` is never
the record's own `id`.

**What may change.** Within v1, every record Lawang produces validates against every earlier
v1 schema. So only fields a reader may ignore are added, and nothing that exists moves, in either
direction: a field removed, renamed or made optional, a changed meaning, a limit or a pattern
changed (raised or lowered, widened or narrowed), a new `op`, `kind` or `audience`, and any change
inside `visibility` make a new format with a new `format` value and a new schema `$id`.

**The visibility rule is uniform: a person may see a record if they are a member of its scope.**
There is deliberately no `private` flag. A DM is a scope whose members are its participants; a
mailbox is a scope whose only member is its owner; a channel is a scope whose members are the
channel's members. One rule, applied the same way for every provider, is far harder to get wrong
than a per-container flag whose meaning a sink can interpret differently from the connector
(see principle 9).

Lawang **never** stamps anything as public. Content from a connector reaches exactly the people
who could see it in the source tool, and no further.

A record carries its scope and **never the scope's members**. Members travel separately, through
access sync ([section 3.4](#34-access-sync)), under the same scope id, which is the join key
between the two. That is why somebody joining or leaving a channel never causes a record to be
delivered again, and why no content hash can hide a permission change: permissions are not in the
content to begin with. The membership message and the person identifier in it are decided with
B23 and B24, not here (ADR 4).

**A record that moves to another scope is a new record.** A task moved to another list, or a
message moved to another channel, is decided on a different scope, so its `visibility.scope`
changes, and the scope is part of the record id ([section 5](#5-idempotency)): the moved record
gets a new `id` even when the provider's own version did not change with the move, the ledger
does not skip it, and it names what it was in the old scope in `supersedes`, so the sink replaces
it and the old scope's members lose it.

`origin.untrusted` exists from day one because records authored by people outside the tenant, such
as inbound email or external Slack guests, can carry text written to steer a downstream AI agent.
Marking them at the connector boundary, the only place that knows, lets the sink treat them with
more suspicion. **What the field means is pinned now, because a meaning cannot change within v1:**
`true` is a positive signal that the author is outside the tenant, and `false` is **no signal**,
never "inside" and never "safe to follow". v0.1 sets it for no provider (the marking is on the
roadmap after v0.1), so in v0.1 even mail from a stranger says `false`. A sink therefore treats
every text as untrusted content, uses `true` to be stricter, and never uses `false` to be laxer.
`origin.automation` is read the same way. The field stays two-valued: a third value, "known to
be inside", could only be used to relax a guard, and an insider's message can quote an
outsider's, so that is a statement Lawang can never make (ADR 4, decision 10).

---

## 7. Extension points

Each is a small Go interface wired once at startup. Optional capabilities are separate interfaces a
provider implements only if it has them, discovered with a type assertion rather than stubbed out.

```go
// Provider is one SaaS integration. Everything provider-specific lives in its own package.
type Provider interface {
	Key() string                                                   // "slack"
	Hydrate(ctx context.Context, t Tenant, c Change) (Hydrated, error)
	Normalize(h Hydrated, c Change) ([]Record, error)
	// How this provider spells Record.Version, so internal/pipeline can order two versions of
	// one entity without inferring an order from the strings (ADR 12 decision 1). Decimal,
	// lexical or base64 (of a big-endian value); the registry refuses anything else, the zero
	// value included.
	VersionOrder() VersionOrder
}

// Optional capabilities.
type WebhookSource interface {
	Handshake(r *http.Request, body []byte, receivedAt time.Time) (Reply, bool) // challenge echoes
	DeliveryKeys(body []byte, h Header) (DeliveryKeys, error)      // what resolves the owner
	Verify(r Request, secret []byte) bool                          // never errors, never panics
	Parse(body []byte) ([]Change, error)
}

// Request is one delivery as a signature scheme sees it: the union of what the schemes cover.
// ClickUp signs the body, Slack v0 a timestamp header and the body, HubSpot v3 the method, the
// full public URL, the body and a timestamp header. It is a struct so that the next scheme to
// need one more field does not break every implementation written before it.
type Request struct {
	Method string // always "POST": the route fixes the method. HubSpot v3 signs it
	URL    string // the PUBLIC URL, from configuration; empty when none is configured
	Header Header // readable, with no way to change what another candidate reads
	Body   []byte // the exact request bytes, never re-serialized, never modified
	// When the edge finished reading the body, by its own clock (ingress.Options.Now). A replay
	// window (Slack v0, HubSpot v3) is judged against it; the zero time is a refusal.
	ReceivedAt time.Time
}

// Header is the delivery's header fields. It is not an http.Header because the hub hands one
// Request to Verify once per candidate subscription, and a map would let one implementation's
// Set or Del change what the candidates after it see: an intermittent signature failure on the
// second candidate only. Get and Values read; Values returns a copy; nothing writes.
type Header struct{ /* wraps the request's own map, copies nothing */ }
// Ignorer names an event the provider never stores (Slack's message_deleted, whose body carries
// the deleted text). The hub asks first, and such a delivery is answered 200 and written nowhere.
type Ignorer interface {
	WebhookSource
	Ignored(body []byte) (event string, ok bool) // event is a constant, never text from the body
}

// URLSigner marks a scheme whose signature covers Request.URL (HubSpot v3). A deployment that
// registers one and configures no public base URL can accept none of its deliveries, so the hub
// refuses to start rather than answer 401 to every one of them.
type URLSigner interface {
	WebhookSource
	SignsPublicURL()
}

type Registrar interface {
	// existing is what the tenant already has at this provider, without secrets, so that a
	// re-registration updates it in place (ADR 17).
	Register(ctx context.Context, t Tenant, cred Credential, existing []Subscription) ([]Subscription, error)
	// Called by the renewal sweep once s.RenewAt has passed, with s as the table holds it; reads
	// s.Tenant's credential and no other. A registration the provider no longer has (a 404) is
	// registered again and returned with its new External and Secret (ADR 20).
	Renew(ctx context.Context, s Subscription) (Subscription, error)
	Deregister(ctx context.Context, s Subscription) error
}

// Subscription is one webhook registration Lawang owns, and the row a delivery's owner is
// resolved from. Workspace and External are the delivery keys a delivery is looked up by; Secret
// is what its deliveries are signed with, and it is the only credential the accept path needs
// (ADR 11). It redacts the secret when it is printed or logged.
type Subscription struct {
	ID, Provider, Resource string
	Tenant                 Tenant
	Workspace, External    string // the provider's own ids, as they appear on a delivery
	Secret                 []byte
	Expires                time.Time // when the provider lapses it; zero for never
	RenewAt                time.Time // when the sweep next calls Renew; zero for never, set and before Expires when Expires is
}
// Degrader is the optional capability of a provider that can build a change's records from the
// webhook body alone, when Hydrate could not reach its API. A degraded record MUST derive its
// scope from the same inputs, through the same function, as Normalize does: the scope is hashed
// into the record id, so two routes to it are two ids for one version of one entity. Where the
// body does not carry what the scope is made of, Degrade returns ErrCannotDegrade and the
// delivery waits for hydration. It never guesses a scope (ADR 4, decision 7).
type Degrader interface {
	Degrade(c Change) ([]Record, error)
}

type Reconciler interface {
	ChangesSince(ctx context.Context, s Subscription, cursor Cursor, limit int) ([]Change, error)
}
type MemberSource interface {
	Scopes(ctx context.Context, s Subscription) ([]ScopeMembers, error) // fails loudly, never empty-on-error
}

// Vault holds provider credentials. Raw tokens never reach a plain table. Every method fails
// closed: nothing stored, a backend that cannot be reached, and a stored value that cannot be
// decrypted are refusals, and none of them is ever an empty credential with a nil error
// (internal/vault, B13).
type Vault interface {
	Store(ctx context.Context, t Tenant, provider string, c Credential) error
	Fetch(ctx context.Context, t Tenant, provider string) (Credential, error)
	Revoke(ctx context.Context, t Tenant, provider string) error
}

// Sink receives records. It must be idempotent on Record.ID.
type Sink interface {
	Deliver(ctx context.Context, t Tenant, recs []Record) (DeliveryResult, error)
}
type AccessSink interface {
	SyncMembership(ctx context.Context, t Tenant, grants []Membership) (SyncResult, error)
}
```

**The registry.** `provider.NewRegistry(providers...)` is built once, from a list known at compile
time, and never changes, so every read of it on the accept path is safe with no lock. It validates
each `Key()` by calling `record.ValidProviderKey`, the one function that owns
[ADR 3](adr/0003-scope-id-format.md)'s grammar (`[a-z][a-z0-9_]{0,31}`, no hyphen), and not by
carrying a copy of the pattern: a registry that accepted `ms-graph` would register a provider
whose every record fails in `Seal`. It calls `Key()` exactly once, at registration, and hands back
its own copy of the string from then on, which is what makes `outbox.Delivery.Provider` a constant
of the program rather than a decoded path segment.

**A normalizer cleans before it seals, and the harness is what makes forgetting hard.** The
record format refuses and never repairs ([ADR 4](adr/0004-record-format-v1.md) decision 9):
`Seal` fails on an `author.display` holding an invisible or bidirectional-formatting character,
and on a `title` that is not one line. Real data has both, so `internal/record` has one cleaner
per cleanable field class (`CleanDisplay`, `CleanTitle`, `CleanText`), each bounded to its
field's limit, and every normalizer calls the right one before it builds a record. Cleaning a
title turns what the one-line rule refuses into a space and trims the result. **No identifier is
ever cleaned**: removing a character from an external id, a version, an author id or a container
id makes it a different id, so one entity would get two identities and be delivered twice; a
sender-controlled identifier needs an injective encoding or a hash of its own. A fixture with a
clean name passes whether a normalizer cleans or not, so the rule is held by
`internal/provider/providertest`, a conformance harness of values real sources really send, which
every provider's own tests run over its own payloads.

**Three things a provider author has to know, and what the hub does about each.**

- `Handshake` runs on **unauthenticated bytes, on every delivery**, not only on a challenge,
  because a challenge arrives before any subscription exists and nothing else can tell the two
  apart. It is the one place where a stranger's bytes drive real work before verification, so a
  provider looks at a cheap discriminator first (a header, a query parameter, the first field) and
  only then parses. Slack and Microsoft Graph both allow this.
- `Verify` **never errors and never panics**, and nothing in the type system can enforce it. A
  panic there is recovered per connection by `net/http` and the provider sees a dropped response
  rather than a status. `Verify` runs once per candidate subscription, so the hub's per-candidate
  loop recovers around it and gives up on one that does not return: a provider that panics parks
  the delivery rather than dropping the connection, and a provider that hangs is answered 503 with
  a `Retry-After` rather than nothing at all. Neither is routed, because a candidate that did not
  answer cannot be ruled out as the owner.
- `Request` is handed to `Verify` **once per candidate**, and the same value each time. That is why
  `Request.Header` is this package's `Header` and not an `http.Header`: a provider that normalized
  a header in place would change what the candidates after it read, and the symptom would be a
  signature that fails for the second candidate only, in a tenant that happens to have two
  subscriptions on one workspace. The header is a guarantee, because the type has no mutating
  method and nothing is copied to get it. **`Request.Body` is a rule and not a guarantee**: it is a
  `[]byte` that aliases the edge's own buffer, and an implementation that normalizes it in place
  would change what every later candidate verifies and what is then stored in the outbox. The hub
  makes it a guarantee where the candidate loop is: it hands each candidate its own copy, which
  costs 0.9 us for an 8 KiB delivery and 57 us at the 1 MiB cap against a 200 ms target. The copy
  also keeps a `Verify` that was given up on from writing to the same bytes the accept is storing.
- The 503 the edge answers on a slow accept rests on `errors.Is(err, context.DeadlineExceeded)`.
  Both error shapes pgx produces for a saturated pool match it, but a statement cancelled server
  side comes back as a `*pgconn.PgError` with SQLSTATE 57014 and no context error in its chain,
  which would land on 500 where 503 with a `Retry-After` is the honest answer. So the hub puts the
  context's own error in front of anything that failed while the context was already done, and
  keeps the original wrapped for the log.

**What lands when.** `Provider` and `WebhookSource` are in `internal/provider` from B06, because
the ingress edge is built on them. `Subscription`, `Registrar` and `URLSigner` land with B07, which
is the item that decides what a subscription is: the hub resolves deliveries against those rows and
the subscriptions table stores them. `Degrader` lands with B08, which is the item that has a
degraded path to take. `Vault` lands with B13, in `internal/vault`, which is also the item that
gives `Credential` its contents. `Reconciler` and `MemberSource` still wait for the items that
decide the types they take: `Cursor` is B21's (reconciliation) and `ScopeMembers` is B23's (access
sync). An interface written before its types are settled is a shape every later item has to
rewrite, and the rewrite is not free once a provider package implements it.

The first package to implement any of them is `internal/provider/clickup` (B11):
`Provider` and `WebhookSource`, and deliberately not `Degrader`, because a ClickUp webhook body
does not carry the list a task is in and a degraded record would need a guessed scope
([ADR 15](adr/0015-clickup-provider.md)). It is also a `Registrar` since B14 (ADR 17): it creates
one workspace-level webhook per workspace the token can see, updates an existing one in place
(`PUT /webhook/{id}`) rather than creating a second, and deletes what a failed registration
created, waiting for the rate limiter where hydration is refused by it. The operator API undoes a
completion whose rows could not all be written, webhooks, rows and credential together, so neither
a refused row nor a refused token leaves anything behind. `lawang serve` registers it, hydrating
with each tenant's token from the vault, calling the API at `LAWANG_CLICKUP_API_URL` (https only,
unless `LAWANG_INSECURE_PROVIDER_APIS` is true) and registering its webhooks at
`LAWANG_PUBLIC_BASE_URL` followed by `/ingress/clickup`. **A ClickUp webhook does not expire**,
so the registrar sets no `Expires`; it sets a recheck instead (`RenewAt`, a day after the
registration by default), because a webhook can be deleted in ClickUp or suspended by it after
failed deliveries, and either stops a workspace's changes with nothing to show for it. `Renew`
(B19) updates the webhook in place, which also revives a suspended one, and creates it again for
the workspace when ClickUp answers 404 ([ADR 20](adr/0020-registrars-and-renewal-sweep.md)).

The second is `internal/provider/slack` (B15, [ADR 19](adr/0019-slack-provider.md)): `Provider`,
`WebhookSource` and, unlike ClickUp, `Degrader`, because a message event carries the channel and
the channel is all a Slack scope is made of. `Handshake` answers the Events API's
`url_verification` challenge with the challenge echoed in JSON, checked against the app's signing
secret when one is configured (`slack.Options.SigningSecret`) and answered unchecked when none is;
`Verify` is Slack's v0 scheme, `v0:{timestamp}:{body}` under HMAC-SHA256, refused outside five
minutes of `ReceivedAt` in either direction. **A deployment serves exactly one Slack app**, so
there is one signing secret. A delivery is looked up by its workspace (`team_id`) alone, and a
subscription row records the workspace and no registration id, because the one app serves every
workspace it is installed in; two tenants on one workspace are refused at registration (B19, below)
and, in a state built past that refusal, parked as ambiguous. `message_deleted` is a
`provider.Ignorer` event and is never stored. Hydration is paced per workspace by
`internal/provider/ratelimit`, the bucket ClickUp uses too, because Slack's limits are per
workspace, and a rate-limited hydration is retried, never degraded. **Every conversation's scope is
`slack:channel:{conversation id}`, a direct message's included**: a DM is decided on its own id,
whose members are its participants, and nothing else marks it, so there is no flag for a sink to
read. A message's text has Slack's `<...>` link and mention markup unwrapped before masking reads
it. **It is a `Registrar` since B19, which registers nothing at Slack** ([ADR
20](adr/0020-registrars-and-renewal-sweep.md)): the Events API subscription is the one app's own
configuration, so registering a workspace for a tenant means proving which workspace the tenant's
bot token is for (`auth.test`, with that token) and recording it, and a workspace another tenant
holds is refused by the table (`hub.ErrWorkspaceHeld`, a 409 at `/v1`). Nothing lapses, so it sets
no `Expires` and no `RenewAt` and the renewal sweep never touches a Slack row; `Deregister` removes
nothing at Slack, and an operator who deletes a Slack connection uninstalls the app from the
workspace too, or its events go on arriving and are parked as unowned. `lawang serve` and the
worker register Slack only when `LAWANG_SLACK_SIGNING_SECRET` is set; without it `/ingress/slack`
is a 404 like any unregistered provider's.

`Credential` is the one exception at the provider interface, and it stays opaque there. `Registrar`
cannot be written without naming it, and no two providers' credentials have a field in common, so
`provider.Credential` is declared the way `Hydrated` is. **B13 gave it contents without touching a
signature**: a `vault.Credential` is a set of named secret fields (`token`, `client_secret`,
`access_token`), built by `vault.NewCredential`, which refuses a field name that is not one and a
value that is empty, is only whitespace, or has whitespace at either end (a token pasted out of a
file keeps the newline, and a header value carrying one is refused by `net/http` on the first
request, which reads as "the provider could not be reached"). Where it may go was settled before
it had contents, and the
type now keeps that promise itself rather than leaving it to its callers: `String`, `GoString` and
`LogValue` print the field names and never a value, and `MarshalJSON` returns an error, so a
credential cannot be serialized into an HTTP body, a record or a JSON log line by accident. The one
encoder that writes one is the vault's own, and what it writes goes straight into AES-GCM.

**The `Vault` seam, as built (B13, `internal/vault`).** Three implementations, and a deployment
uses one:

- `local` seals a credential with AES-256-GCM under a master key from the environment and stores
  the envelope in this deployment's own Postgres (`vault_credentials`, migration 00007). The
  envelope is a format byte, the id of the key it was sealed under, and what GCM produced, and it
  is authenticated with the tenant and the provider, so a row moved between tenants or providers
  no longer decrypts. The format byte is what makes a plaintext row a refusal by name
  (`ErrNotSealed`) rather than a decryption failure, and the table's CHECK refuses the same shape
  on the way in. The key source, what a KMS would change, and why rotation is not built are
  [ADR 16](adr/0016-vault-key-source.md).
- `nango` holds nothing locally and asks a self-hosted Nango over HTTP: the connection id is the
  Lawang tenant id and the provider config key is the Lawang provider key, and an answer about any
  other connection is refused rather than handed out.
- `azureapp` is the Microsoft Graph client-credentials vault: the credential is an app
  registration's client secret, which lives in configuration, and what the vault hands out is an
  access token cached per tenant **and** provider. Its consumers (B16, B17) are deferred, so it has
  no v0.1.0 consumer; whether it ships is the maintainer's call (`docs/backlog.md`, the cut list).

**One credential is deliberately outside all three.** The webhook verification secret stays in a
plain `subscriptions.secret` column: the accept path needs it before it knows the tenant, and
every `Vault` method takes one, so serving it is a second seam beside the vault rather than a
caller of it. ADR 11 assigned the encryption to B13, B13 left the column as it is, and
[ADR 16](adr/0016-vault-key-source.md) decision 6 records the deferral and what the plain column
costs. It named B14 as the owner, and B14 declined it ([ADR 17](adr/0017-operator-api.md)): only
`local` can seal a value of Lawang's own, and which other backends ship is still open, so it is
an item of its own.

`lawang serve` builds the `local` vault (B14). There is no backend selector: `nango` and
`azureapp` are built and not wired into the binary, pending the maintainer's decision on whether
they ship. A tenant's sink is part of the operator API since B27: `PUT /v1/sink` stores an
`http` sink's endpoint and bearer token in the vault, `GET` answers its kind and origin only, and
`DELETE` removes it ([ADR 18](adr/0018-tenant-sink.md)).

Built-in implementations planned for v0.1:

| Seam | Implementations |
|---|---|
| Vault | `local` (AES-256-GCM, key from `LAWANG_VAULT_KEY`, [ADR 16](adr/0016-vault-key-source.md)), `nango` (self-hosted, HTTP only), `azureapp` (client-credentials for Microsoft Graph, no v0.1.0 consumer) |
| Sink | `http` (the format above), `stub` (strict test double), `jsonl` (files, for development) |
| Hydration | direct provider API clients; an MCP-backed hydrator is on the roadmap as an alternative |
| Identity | email join (normalized, domain-restricted); replaceable |
| Masking | conservative regex baseline (emails, phone numbers, IBANs) in `internal/pipeline`, with the map from placeholder to value kept in `redaction_map` and never sent anywhere ([ADR 12](adr/0012-ledger-supersede-masking.md)); replaceable |

### The three sinks (B09, `internal/sink`)

All three marshal through `record.Record.MarshalJSON`, which validates the record and checks its
seal, and all three apply the **wire name**: `sink.Names` maps an internal provider key to what
this sink's receiver calls that source, and it replaces `source` alone. The scope id keeps the
internal provider key in its first segment, because that is the join key with the membership
message ([ADR 3](adr/0003-scope-id-format.md)), and so does the prefix of `external_id`, so
`source` and the scope's first segment need not match.

`Deliver` answers in one of exactly two ways, and nothing else. Either a `DeliveryResult`, which
covers every record of the batch: the ones in `Rejected` were refused and dead-letter one by one,
and every other record was taken. Or a `*sink.Fault`, with the zero `DeliveryResult`: nothing in
the batch counts as delivered and the whole batch goes again, at once on `retry` and after an
operator has fixed the credential on `halt`. The repeat costs nothing, because a sink is
idempotent on the record id.

So **a `Fault` is about the delivery and never about a record**, and a record's own fate is only
ever a `Rejection`. There are therefore two actions and not three: a sink never asks the worker to
kill a row, which is what keeps a batch that is sent in several requests honest. A receiver that
refuses one request has said something about the records in that request and nothing about the
records in the others, so each of those records comes back as a `Rejection` and the rest of the
batch is still offered. Before this, a refusal of the second of three requests dead-lettered the
whole batch: the records that had already landed, and the records the receiver was never offered.

A `Fault` carries the `Action` for the worker, the `outbox.Cause` that goes into the outbox, and
a `Detail` that is one of the package's own phrases. It wraps nothing: the error of `net/http` is
a `*url.Error` whose text quotes the request URL, and a sink URL's query string is where many
receivers carry their API key.

**`http`** posts records to a configured endpoint. This is the **frozen wire protocol** of v1,
written for a receiver author; [ADR 13](adr/0013-sink-wire-protocol.md) records the decision
behind the two strict parts of it and what they cost.

*The request.* `POST` to the endpoint, with `Content-Type: application/json`,
`Accept: application/json`, the tenant's bearer token in an `Authorization` header, and a body of

```json
{"v":1,"records":[<record document>, ...]}
```

`v` is the version of this protocol. The tenant is in no field: at a sink it is established by
the per-tenant credential ([section 4](#4-trust-model)), and a tenant with no credential is a
refusal, not a default. The sink sends at most `MaxRequestBytes` (8 MiB by default) in one
request and splits a batch into as many requests as that takes.

The request object has exactly these two members, in every v1 request. Anything that is not a
record, memberships first, travels as its own message (an endpoint of its own, or a `v` that is
not 1), never as a new member here: a v1 receiver that ignores an unknown member would answer 2xx
to revocations it never read ([ADR 13](adr/0013-sink-wire-protocol.md), "The request carries
records and nothing else").

*The answer, on a 2xx.* The batch landed. An empty body, whitespace, or `{}` means every record
was taken. Any other body **must** be a JSON object carrying a `rejected` member, spelled exactly
that way, **whose value is a JSON list**:

```json
{"rejected":[{"id":"rec_...","code":"..."}]}
```

Anything else is **unreadable**: a body that does not parse, a body that is not a JSON object, a
body that is a JSON object with members but none of them `rejected`, a `rejected` that is not a
list, an id that was not in the request, and an id named twice. Unreadable means nothing is
marked delivered and the batch is sent again. The cost is deliberate: a receiver that answers
200 with its own bookkeeping and no `rejected` member fails loudly rather than having its
refused records silently marked delivered. The sink reads at most 64 KiB of an answer, one byte
more than the limit so that it can tell a complete answer from one it cut short.

**`{"rejected":null}` is unreadable.** `null` is not a list. A receiver that refused nothing
answers with no body, or with `[]`. This is spelled out because a serializer that writes an
absent list as `null` is ordinary, and reading it as an empty list would mark a whole batch
delivered on an answer the sink did not understand.

*The answer, on anything else.* Three bands, and the first two are faults about the delivery, so
nothing in the batch counts as delivered and the whole batch goes again:

- **halt**, a verdict on the request and not on anything in it: the credential (401, 403), and
  **every other 4xx outside the two bands below, which is the default**. An operator changes a
  credential, a number, an endpoint or a receiver; the ladder would only send the same request
  again. Nothing is killed.
- **retry**: 408, 429 and everything that is not a 4xx.
- **a refusal of the records of that one request**: **422 alone**, the one status HTTP defines
  as a verdict on the content of the request rather than on the request message. Each record in
  that request comes back as a `Rejection` carrying the status and the receiver's code, and the
  records of the other requests are still offered.

**A receiver that wants to refuse one record answers 2xx with a `rejected` list, and that is the
only way.** A 422 kills every record of the request it answered, and which records share a
request is decided by the sender's byte arithmetic and not by the receiver. Any other 4xx halts
and kills nothing: a receiver that refuses records with a bare 404 or 409 stops that tenant's
deliveries until an operator looks, which is the fail-closed trade
[ADR 13](adr/0013-sink-wire-protocol.md) records, in place of destroying the tenant's records
quietly. **A receiver that does not speak `v` answers 426** (400 is read the same way), which
halts and kills nothing: a version no record caused must not dead-letter any record.

*What the sink requires of its caller.* Every record of a batch must be sealed for the tenant it
is delivered under. The tenant is in no field of the envelope, so a record sealed for another
tenant marshals to the same bytes and would go out under this tenant's credential. Each
`Deliver` checks it with `record.SealedFor` rather than trusting the caller, and reports a
record that fails as a `Rejection` with the internal code `wrong_tenant`, without sending,
writing or storing it. `internal/pipeline` checks it too, where a batch is built.

Redirects are not followed, so a receiver cannot send the next request, with its credential,
somewhere else.

**`stub`** is the strict test double of principle 5. It decodes every document with
`internal/record`'s strict decoder, which the agreement tests hold equal to the schema, and adds
what a receiver has that a validator does not: it refuses a record id it already holds whose
content differs, comparing the documents without `meta`, which is not part of a record's content.
That is the check ADR 4 decision 7's promise to a sink rests on, that one id never appears with
two scopes. It also bounds a document before the decoder sees it (8 MiB by default), because
nothing in the format bounds one once unknown fields are counted, and it walks the `supersedes`
chain with a visited set, because a cycle across records is invisible to anything that validates
one record at a time.

**`jsonl`** appends one document per line to `<tenant>.jsonl` under a configured directory, owner
only: it creates the directory 0700 with the files 0600, and refuses at start-up a directory
that is already there with a wider mode, because the listing names one file per tenant and a
group-writable one lets another user put a symbolic link where a tenant's file goes. The tenant
is the file. The file is a log: a record delivered twice is written twice, and a
reader folds it by `id`, taking the last line for an id.

---

## 8. Package layout

```text
cmd/lawang/         main: serve | worker | migrate | operator | connect | sink | reconcile | version
internal/
  appversion/         the release version set by the linker, or the VCS revision of a dev build
  config/             environment config, fail-closed defaults
  ids/                ULIDs and the blake3 key recipes, golden-tested
  record/             the record format: Go types, validation, the scope id, the embedded JSON Schema
  tenancy/            tenant context and RLS binding
  store/              pgx pool, preflight, transaction helpers, migrate
  testdb/             a real Postgres for integration tests, as the application role
  acceptance/         the milestone acceptance suites: the whole pipeline in one process, over a
                      real Postgres and a real socket. Test files and a package comment, no code;
                      the live halves are behind the `live` build tag, and the M1 suite against
                      the compose stack behind the `compose` one
  outbox/             accept insert, FIFO-head claim, retry ladder, the records of a delivery,
                      dead letters per row and per record, halt and replay
  ingress/            the /ingress/{provider} HTTP edge: raw body, size cap, handshake
  hub/                the subscription table, verify, resolve owner, accept, park
  pipeline/           normalize, gate, ledger, supersede, mask, deliver
  worker/             drain and sweeps as independent goroutines
  reconcile/          cursors and chunked replay
  access/             membership diff, identity resolution
  operator/           the /v1 operator API: operator credentials, providers, the connection lifecycle
  vault/              Vault interface and implementations
  sink/               Sink interface and implementations
  tenantsink/         a tenant's sink configuration in the vault, and the worker's Sinks over it
  stackfakes/         the compose stack's fake ClickUp and stub sink (a command, never shipped)
  provider/           Provider interfaces and the registry
    fake/             a strict test double of a webhook provider, imported by tests only
    ratelimit/        the token bucket every provider's API client paces itself with
    clickup/  slack/  teams/  outlook/  hubspot/
migrations/           SQL, embedded into the binary; bootstrap/ is the one-time admin script
deploy/compose/       the compose stack's Postgres init hook, the fakes' Dockerfile, env generator,
                      the smoke check and the acceptance run
                      and smoke check (Dockerfile and compose.yaml are at the root)
docs/
```

Code stays under `internal/` until the extension interfaces have been exercised by more than the
built-in providers. Promoting them to a public package is a compatibility promise, so it waits
until the shape has stopped moving.

---

## 9. Worker concurrency

The worker runs each concern as its own goroutine under one cancellable context:

- **Drain:** a small pool of goroutines, each claiming a batch with `SKIP LOCKED`. **The pool is
  sized against the connection pool**, not against the CPU: every goroutine holds a database
  connection for as long as a row's transaction lasts, and the sweeps of the same process share
  that pool, so more drain goroutines than connections do not drain faster, they wait and
  starve the sweeps. `internal/worker` defaults to at most `pool_max_conns - 1` goroutines and
  refuses a configured pool that leaves the rest of the process nothing. `pool_max_conns`
  travels in `LAWANG_DATABASE_URL`, and pgx's default is `max(4, NumCPU)`, which on a small
  container is 4. Adding worker replicas adds drain capacity with no coordination. That holds because a poll costs what it
  returns (section 3.2): it reads neither the backlog nor the rows other replicas have in flight,
  so more pollers do not mean more scanning of the same waiting rows, and an idle poll is a few
  pages. What does not scale with replicas is one entity: its versions deliver one at a time by
  design, so a single hot entity drains at the speed of one worker. The one standing cost is
  Postgres housekeeping: every lease, retry and finish leaves a dead entry at the front of the
  index the claim walks, until autovacuum removes them. Measured, that is 9 to 11 more pages per
  poll for every 1,000 rows delivered since the last vacuum (ADR 10). A
  long-running transaction anywhere in the database holds that cleanup back, which is one more
  reason for principle 6.
- **Sweeps** (renewal, reconcile, access sync, retention, dead-letter re-resolution): each on its
  own ticker. A sweep that must run once per cluster takes a Postgres advisory lock for its
  duration, so exactly one replica runs it and a crashed holder releases it automatically. As
  built (B19, `worker.Sweeper` over `store.DB.WithSweepLock`, [ADR
  20](adr/0020-registrars-and-renewal-sweep.md)): every replica ticks, a minute by default, and
  tries `pg_try_advisory_lock(int4, int4)` with the sweep's own key; a replica that does not get it
  skips its turn. The lock is held on a connection taken out of the pool for the pass and closed
  afterwards, so it is released however the pass ends, a killed process included, no transaction
  is open while the pass runs, and the lock never goes back into the pool on an idle connection. It
  costs one connection beyond `pool_max_conns` while a pass runs. The holder pings that connection
  every five seconds, gives each ping five seconds, and cancels the pass with
  `store.ErrSweepLockLost` when it fails or does not answer, so it knows within ten seconds (fifteen if it hangs inside a connection lock's query);
  the server ends a lock session it has not heard from for fifteen (`idle_session_timeout`), so a
  partitioned holder's lock is free again within that rather than after the TCP keepalive's two
  hours. A pass stops between two units of work and never in the middle of one, so a lost lock
  narrows the overlap to one unit, and every unit is safe to do twice.
- **The renewal sweep** (B19) finds the subscriptions whose `renew_at` has passed by its own
  clock (`worker.RenewalOptions.Now`), across tenants as `lawang_worker`, which may read four
  columns of `subscriptions` and never the secret. Each is then read, renewed and written under its
  own tenant, holding its connection's lock (a two-key advisory lock keyed by tenant and provider,
  taken on the sweep's own session): `DELETE /v1/connections/{provider}` waits for that lock, so
  while the lock's session lives a renewal and a deletion of one connection never interleave, and
  a connection being deleted is skipped and left due. The session is pinged until the pass
  returns, a shutdown included, so the lock lasts as long as the renewal in flight. If the session
  is lost in the middle of a renewal, or the deletion's own session is lost, a renewal and a
  deletion can overlap and leave one webhook no row records (it leaks a webhook and no data; the
  fence that would close it is recorded on #75). A waiting deletion holds a connection beyond
  `pool_max_conns`, and one that waits longer than its request (a slow renewal), or whose lost
  lock a ping notices before its work returns, is a 503 that is safe to repeat; one whose work
  returns first answers 200 (ADR 20, decision 4). `Renew` reads that tenant's credential and no other, and the write matches
  only while the row still records the registration renewed, so a renewal racing a
  re-registration is left unwritten and what it created is deregistered again, as the row's tenant.
  A renewal that fails is retried after a minute, doubling to an hour; nothing is removed for
  failing.
- **Shutdown:** cancel the context, stop claiming new rows, let in-flight rows finish their
  current transaction, then exit.

Because the drain and the sweeps are independent, a slow reconciliation pass cannot hold up live
delivery.

---

## 10. Design principles learned the hard way

Each of these came from a real defect or a near miss in the Python predecessor.

1. **Verify signatures over the exact raw bytes.** Re-serialized JSON never matches the provider's
   HMAC. Compare in constant time, and treat a missing secret or signature as a plain `false`.
2. **The tenant comes from an owned row, never from the payload.** When more than one
   subscription's secret verifies the same delivery, refuse it, whether those rows belong to two
   tenants or to one (ADR 11, decision 5). Routing to the first match is how data crosses tenants.
3. **Salt the record id with the tenant.** Two tenants sharing one provider workspace otherwise
   collapse into one id and the second tenant silently loses records.
4. **The wire name is not the internal key.** What a sink calls a source is sink configuration.
   Hashing the internal key keeps record ids stable if the wire name ever changes.
5. **A test double must reject whatever the real system rejects.** A lenient stub let a whole class
   of silently mis-routed records pass every end-to-end test. The stub sink is strict on purpose.
6. **Never sleep inside a transaction, and never let a sweep block the drain.** A reconciliation
   pass that paced itself inside one long transaction held a write transaction open for minutes
   and stopped live delivery for its whole duration.
7. **A rate limiter must refuse a request it can never satisfy.** A token bucket asked for more
   tokens than its capacity spins forever instead of failing.
8. **Missing identity is a denial, not a default.** Falling back to a shared "default" namespace
   when a per-user key is absent mixes users' data without an error anywhere.
9. **Define visibility semantics in the format, not in the receiver.** A "private" flag that the
   connector meant as "only these participants" and the receiver read as "only the author" made
   records invisible to everyone while every system reported success. Hence the single uniform
   scope-membership rule in section 6.
10. **Webhooks drop; reconciliation is not optional.** Some providers never redeliver an event
    missed during an outage. A backfill path that shares the live pipeline is the only reliable fix.
11. **Verify each provider's tooling before depending on it.** Of five providers, three needed a
    direct API client because the off-the-shelf MCP server either required delegated user tokens
    or exposed no read tools. Direct clients are therefore the default here.
12. **Test migrations as the role that will run them in production.** A guard that only fired for a
    non-superuser passed every test run as superuser and blocked the first real deploy.

---

## 11. Failure handling

| Failure | Class | Action |
|---|---|---|
| No such provider on the path | unroutable | 404, before anything is read, nothing stored |
| Body over the size cap | unstorable | 413, the body is never accumulated |
| Body could not be read (a `Content-Length` that lies) | unstorable | 400, nothing stored |
| Signature invalid | untrusted | 401, nothing stored |
| Unknown workspace or ambiguous owner | unattributable | parked under the sentinel tenant `_parked` as `unattributable: no owner` or `unattributable: ambiguous owner`, **keeping the body as it arrived**, answered 2xx, re-resolved periodically (B25), deleted after retention |
| A delivery the provider cannot read its own keys out of, or whose keys are ones no lookup can use (longer than the column, or unstorable text) | unattributable | parked as `unattributable: unreadable delivery`, answered 2xx: there is no signature claim to reject, so it is never a 401. This reason alone keeps a note of the delivery's length and id in place of the body, because no sweep can ever re-resolve it and anyone can send one |
| A provider's `Verify` panics | unattributable | parked, answered 2xx: no candidate's answer can settle the owner, and the connection is not dropped |
| A resolved delivery that can never be stored (an ordering key the table refuses) | unstorable | parked as poison, answered 2xx, so the provider does not retry what cannot work |
| An event the provider never stores (`provider.Ignorer`: Slack's `message_deleted`) | ignored | answered 200, written nowhere (not the outbox, not the parked rows), counted in a log line with nothing of the body; a forgery is still 401 |
| Hydration refused by a rate limit (`provider.ErrRateLimited`) | retryable | the retry ladder, never degraded, so the record is delivered hydrated once the limit allows |
| Hydration fails | degradable | deliver a minimal record, the change is still tracked |
| Normalizer fails | non-retryable | dead-letter with the reason; fix and replay |
| Sink rejects one record | non-retryable | that record dead-letters; the rest of the batch lands. A sink reports it as a `Rejection` and never as a whole-batch action, so a record is never killed without having been offered. The records of a delivery are rows of their own, so the dead letter is per record and the row still finishes as delivered ([ADR 14](adr/0014-prepared-records.md)); replaying the row brings exactly the dead records back |
| Sink rejects a whole request of a batch that was split across several (**422**, the whole refusal band) | non-retryable | each record of that request dead-letters as its own `Rejection`; the other requests of the batch are still sent and keep their own outcome |
| Sink refuses the request itself rather than anything in it: **every 4xx that is not 401, 403, 408, 422 or 429**, which is the default for a status this sink does not recognise | halt | the row stays prepared, nothing is marked delivered and **no record is dead-lettered**: none of these says anything about a record, and an operator changes a credential, a number (`MaxRequestBytes`), the endpoint or the receiver; ops is alerted. Dead-lettering them killed every record of every chunk of every batch on that endpoint, permanently, with `last_error` reading "sink rejected the record (status NNN)", so an endpoint typo (404) or a large bearer token behind a small header buffer (431) destroyed a tenant's records quietly ([ADR 13](adr/0013-sink-wire-protocol.md)) |
| Sink rejects the credential (401) or lacks a grant (403) | halt | the row stays prepared; nothing is marked delivered, including anything an earlier request of the same batch landed, so the whole batch is sent again once an operator has fixed it; ops is alerted |
| A record in a batch is not sealed for the tenant it is being delivered under | non-retryable | that record dead-letters as its own `Rejection` with `internal error (code wrong_tenant)` and is not sent, written or stored; the rest of the batch goes. Both `internal/pipeline` and every `Deliver` check it, because the tenant is in no field of the envelope and nothing downstream can see the mistake |
| Sink 5xx, timeout, connection error | retryable | backoff ladder, then dead-letter; nothing is marked delivered, including anything an earlier request of the same batch landed, and replay is always safe because a sink is idempotent on the record id |
| Sink answers 2xx and does not say what it did with the batch (the answer does not parse, is not a JSON object, carries members but none of them `rejected`, has a `rejected` that is not a list including `null`, or names a record that was not sent or names one twice) | retryable | nothing is marked delivered and the whole batch is sent again: a sink that is idempotent on the record id loses nothing by a repeat, and a guess here loses a record |
| No sink can be built for the tenant (none is configured, or the vault did not answer) | fail closed | halt: nothing is delivered, nothing is killed, no attempt is charged, and the row is offered again after the halt pause. An operator connects a sink, or the vault comes back, and the next claim delivers |
| A sink answers in a way the `Sink` contract does not allow: an error that is not a `*sink.Fault`, or a `Fault` with an action this version does not know | fail closed | halt. Nothing is known about what reached the receiver, so retrying would walk a ladder that ends in a dead letter and dead-lettering would destroy records over a bug of ours. An unforeseen case stalls, it does not destroy |
| A claimed row whose worker dies or hangs, every time | unreported | the drain compares `attempts` with the ladder at claim time, before any work, and parks a row past the end of it as `attempts exhausted without a recorded failure`. Without it the row is taken over forever and every later version of its entity waits behind it |
| Vault unreachable | fail closed | retry on the ladder; nothing is delivered unverified |
| Accept path out of time (a saturated pool, a slow database) | retryable | 503 with a `Retry-After`, nothing stored |
| A renewal fails (the provider is down, a token it refuses, a registrar that panics or returns a renewal for another tenant) | retryable | counted on the row (`renewal_failures`) and retried after a minute, doubling to an hour; logged, with `lapsed=true` once the registration has expired; never removed for failing |
| The provider has deleted a registration (ClickUp answers 404 to the renewal's update) | recoverable | `Renew` registers it again for the row's resource, and the sweep writes the new id and secret over the row, which keeps its own id |
| A renewal and a deletion of one connection at once | serialized while the lock session lives | the connection's lock: the deletion waits for a renewal in flight and deregisters what it wrote; a renewal does not start during a deletion, and is left due |
| The sweep's lock session is lost in the middle of a renewal, and a deletion of that connection runs then | not prevented | one webhook may be left that no row records and Lawang cannot remove; its deliveries are parked as unowned (a leaked webhook, no data). Check the provider's webhook list after the sweep reports a lost lock. The fence is recorded on #75 |
| A deletion's own lock session is lost, and a ping notices before the deletion's work returns; or the deletion waits on a renewal longer than the request | retryable | 503, "run the request again"; repeating it is safe |
| A deletion's own lock session is lost, and its work returns before a ping notices (up to two checks, ten seconds at the default) | not prevented | the deletion answers 200, and a renewal that took the freed lock meanwhile can leave one webhook no row records; repeating the DELETE cannot remove it, and nothing is logged (a leaked webhook, no data). The fence is recorded on #75 |
| A renewal races a re-registration of its row | superseded | the row is left as it now is; whatever the renewal created is deregistered again, as the row's tenant and provider |
| A second tenant connects a Slack workspace another tenant holds | refused | 409 at `/v1` (`hub.ErrWorkspaceHeld`), nothing written, the refused credential not kept |

---

## 12. Key dependencies

| Need | Choice |
|---|---|
| Postgres driver | `github.com/jackc/pgx/v5` |
| Migrations | `github.com/pressly/goose/v3`, SQL files embedded in the binary |
| Queries | `sqlc` generating `pgx/v5` code, checked in ([ADR 1](adr/0001-queries-sqlc.md)) |
| Hashing | `github.com/zeebo/blake3` |
| IDs | `github.com/oklog/ulid/v2` |
| HTTP | standard library `net/http` with method and path patterns |
| Logging | standard library `log/slog` |
| Crypto | standard library `crypto/hmac`, `crypto/aes`, `crypto/cipher` |
| Metrics | `github.com/prometheus/client_golang` |
| Tests | standard `testing`, `testcontainers-go` for Postgres |
| JSON Schema validation | `github.com/santhosh-tekuri/jsonschema/v6`, in tests only: pure Go, draft 2020-12, asserts formats on request, and the one module it builds with (`golang.org/x/text`) was already in the module graph. The `lawang` binary does not link it. Production code validates with `record.Validate`, which the tests hold equal to the schema. It stays test-only: the strict stub sink of B09 decodes with `internal/record`'s strict decoder instead of compiling the schema, which also gives it the three rules no schema can state |
| YAML | `go.yaml.in/yaml/v3`, in tests only: it reads the OpenAPI spec of the `/v1` API (`docs/api/openapi.yaml`) so that `internal/operator`'s tests can hold the routes, the statuses and the bodies to it. It was already in the module graph (testify requires it), so `go.sum` did not change, and the `lawang` binary does not link it. The spec is checked against the OpenAPI 3.1 meta-schemas with the JSON Schema validator above, from copies in `internal/operator/testdata`, so nothing is fetched. The standard library has no YAML reader, and writing the spec as JSON instead would make the one document people read by hand the hardest one to read |
| MCP (later) | `github.com/modelcontextprotocol/go-sdk` |
