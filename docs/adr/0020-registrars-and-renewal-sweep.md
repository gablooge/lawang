# 20. Registrars and the renewal sweep: the sweep runs in the worker, elects by a session advisory lock in the two-key space, and a renewal that finds its registration gone registers it again

Status: accepted, 2026-11-29 (backlog item B19).

## Context

B19 is the second registrar (Slack's; ClickUp's landed with B14) and the framework every
cluster-wide sweep runs on: its own ticker, one runner per cluster elected by a Postgres advisory
lock that a crashed holder releases, renewal of a subscription before it lapses, recovery when the
provider has deleted it, and an injectable clock. Its "Done when" is three tests: under a
fast-forwarded clock an expiring subscription renews before it lapses; a 404 on renew re-registers;
two workers never run the same sweep at once. The 2026-10-03 scope cut left ClickUp and Slack in
v0.1.0, and Outlook, Teams and HubSpot (the providers whose registrations really expire) out.

Issue #19 carries three requirements from earlier reviews: the Slack registrar proves the team id
from Slack itself, never from operator input, and refuses a team id another tenant holds (the
review of #83, note N5); a stale comment in `slack/subscription.go`; and a stale item reference in
`config.go`. Issue #75 records that completing a connection is serialized only within one process.

Two facts shape everything below, and both were checked against the providers' documentation
rather than assumed:

- **Neither provider in v0.1.0 has a registration that expires.** A ClickUp webhook has no expiry.
  It can be deleted in ClickUp by a person, and ClickUp suspends one after deliveries to it fail,
  and either way the workspace's changes stop arriving with nothing to show for it. A Slack app's
  Events API subscription (its request URL and the events it receives) is configuration of the app
  in Slack's dashboard, and installing the app in a workspace is what makes the workspace send
  events. Lawang registers nothing per workspace at Slack, so there is nothing there to renew,
  lapse or delete; it stops only when the app is uninstalled, which also revokes the token.
- **The renewal machinery is still needed, and still testable.** Microsoft Graph subscriptions
  last days at most (B16, B17, deferred), and the framework has to be right before they arrive.
  A strict double that lapses its registrations, in `internal/worker`'s tests, is what the
  fast-forwarded-clock test runs against.

## Decision

### 1. A subscription carries when it lapses and when it is next renewed, and the registrar sets both

`provider.Subscription` gains `Expires` (when the provider lapses it; zero for never) and `RenewAt`
(when the sweep next calls `Renew`; zero for never). Migration 00009 adds `expires_at`, `renew_at`
and `renewal_failures` to `subscriptions`. A registration that lapses must have a renewal, and
before it lapses: `hub.Subscriptions.Register` refuses anything else as `ErrInvalidSubscription`,
and the table refuses an expiry with no renewal time by a CHECK. Registering again resets both
times to what the registrar said and the failure count to zero.

The registrar sets them because only it knows its provider. A provider whose registrations lapse
sets `Expires` and a `RenewAt` before it. **ClickUp sets no expiry and a recheck**:
`RenewAt` is `clickup.Options.RecheckEvery` (a day by default) after the registration, which is not
a renewal deadline but how long a deleted or suspended webhook goes unnoticed. **Slack sets
neither**, so the sweep never touches a Slack row. Inventing a renewal for Slack was considered and
refused: calling `auth.test` every so often would detect an uninstalled app, but nothing a renewal
can do repairs one, and reporting it is B20's subscription health, not B19's.

### 2. The sweep runs in the worker, on its own ticker, beside the drain

`lawang worker` runs the drain and a `worker.Sweeper` over `worker.Renewal.Pass` as independent
goroutines under one context. Every worker replica ticks (a minute by default) and the one that
takes the lock runs the pass. This is where architecture section 2 already put renewal, and the
alternatives cost more:

- **serve** would put provider API calls and a long-lived lock connection into the stateless HTTP
  role, whose scaling story is "verification and accept need only Postgres".
- **a role of its own** (`lawang sweep`) would be one more service in every deployment and in the
  compose stack, for work that needs exactly what the worker already builds: the registry, the
  vault under the same key, and a database pool.

The compose stack needs no change for it: its worker service runs the sweep, and `make
compose-smoke` checks that the worker says so. ClickUp rows registered there are due a day later,
so `make compose-acceptance` never meets a renewal.

### 3. Election is a session advisory lock in Postgres's two-key space, on a connection of its own

`store.DB.WithSweepLock` takes `pg_try_advisory_lock(int4, int4)`: a class that spells "LWSW",
and the sweep's own number (`store.SweepRenewal` is 1). A replica that does not get it skips its
turn. The lock is held on a connection taken out of the pool (`Hijack`) for the length of the pass
and closed afterwards, so:

- **a crashed holder releases it**, because Postgres releases a session's locks when the session
  ends, and a killed process or a terminated backend ends it at once. **A partitioned holder** (the
  socket stays open, no packet arrives) does not end its session by itself: the server would keep
  it, and the lock, until its own TCP keepalive gave up, which on Linux defaults is about two hours.
  So the lock's session is given an `idle_session_timeout` of three lock checks (15 seconds by
  default), and the holder pings it every check: a holder the server stops hearing from loses the
  lock within three checks (added in round 1 of the review of #95);
- **no transaction is open across the pass**, so a long pass holds no snapshot and no vacuum back
  (principle 6), and the per-subscription work runs in short transactions of its own;
- **a session lock never returns to the pool**, where whatever borrowed that connection next would
  hold it unseen.

**The two-key form, on purpose.** The outbox and the pipeline split the one-key (bigint) space
between them by its high bit (architecture 3.2, ADR 12 decision 1), and goose takes its migration
lock there too. Postgres keeps the one-key and two-key forms in spaces that do not overlap, so no
sweep can wait for, or be waited for by, an ordering-key lock, an entity lock or a migration,
whatever the values. `TestASweepLockNeverMeetsAOneKeyLock` takes a one-key lock on exactly the 64
bits of the sweep's two keys and shows both run.

**A lock can be lost while its pass runs** (the connection dies, or goes quiet, and another
replica takes the lock). The holder pings its lock connection every check (five seconds), gives
each ping one check to answer, and cancels its pass with `store.ErrSweepLockLost` when a ping fails
or does not answer, so it finds out within two checks (ten seconds), or three when the session hangs inside a connection lock's query, which is bounded by one check too. The pass stops between two
subscriptions and never in the middle of one. That narrows the overlap to one subscription's work
and does not close it, so every step of a renewal is safe to do twice (decision 4).
`TestAPartitionedHolderIsToldAndItsLockReleased` holds both bounds with a proxy that stops
forwarding.

### 4. A renewal holds its connection's lock, is read and written under its own tenant, and is written only over what it renewed

The pass finds what is due across tenants as `lawang_worker`, which migration 00009 lets read
four columns of `subscriptions` (`id`, `tenant_id`, `provider`, `renew_at`) and nothing else:
never the secret, the resource or the delivery keys. Each subscription is then read bound to its tenant,
handed to its provider's `Renew`, and written back bound to that tenant. **`Renew` reads the
credential of the tenant on the row it was handed, and nothing in the sweep reads a credential
itself.** `TestEachSubscriptionIsRenewedWithItsOwnTenantsCredential` holds that with two tenants
and a fake ClickUp that updates a webhook only for the token that created it.

**While the lock's session lives, a renewal and a deletion of one connection never interleave.** The operator API deletes a
connection by deregistering each webhook at the provider and then deleting its row, so a renewal
that ran between the two (as the first version of this item allowed) found the webhook gone,
created a new one, and recorded it on a row the deletion then deleted, leaving a webhook posting
with no row and, once the credential was revoked, no way to deregister it. The round 1 review of
#95 reproduced it. So both sides take one lock per connection, a two-key advisory lock keyed by
the tenant and the provider (class "LWCN", `store.ConnectionKey`): the deletion waits for it
(`store.DB.WithConnectionLock`, around the whole of `DELETE /v1/connections/{provider}`), and the
sweep tries it on its own lock's session before it reads the row and skips the subscription,
leaving it due, when a deletion holds it (`store.Session.TryConnectionLock`). A renewal in flight
is therefore written before the deletion reads what to deregister, and the deletion deregisters
what the renewal wrote; a renewal does not start while a deletion runs. Both orders are tests in
`internal/operator` (`TestARenewalDuringADeletionWaitsAndNothingIsLeftAtClickUp`,
`TestADeletionDuringARenewalWaitsAndRemovesWhatTheRenewalMade`), through the API and the sweep
over one database and the strict fake ClickUp, on one clock.

**The lock lives as long as the renewal it covers, a shutdown included.** A renewal in flight is
finished on a context of its own when the worker is told to stop, so the lock session's pings go
on until the pass returns, not until it is cancelled; otherwise the server would end the idle
session after three checks and free the connection lock under the renewal (the round 2 review of
#95, probe P2). `TestAShutdownInTheMiddleOfARenewalKeepsTheConnectionLocked` holds it.

**The guarantee has the same edge as decision 3's, from either side.** If either side's lock
session is lost while both are at work (its backend terminated, or a partition longer than three
lock checks), the server frees the connection lock while the work goes on, and a renewal and a
deletion can then overlap and leave one webhook that no row records and Lawang can no longer
remove. It leaks a webhook and no data, because its deliveries are parked as unowned.

- **The sweep's session is lost during a renewal** (the round 2 review of #95, probe P1): a
  deletion runs under the renewal. The sweep reports the lost lock, so an operator who sees that
  report should check the provider's webhook list.
- **The deletion's own session is lost** (the round 3 review, probe P3). The deletion learns of it
  only when a ping notices, up to two checks later (ten seconds at the default). If it notices
  before its work returns, the work is cut off and the answer is 503, "run the request again"
  (`store.ErrConnectionLockLost`), and running it again is safe, because a row whose delete did
  not happen still records its webhook. **If the work returns first, the answer is 200**: in that
  window the sweep can take the freed lock, find the webhook gone, create a new one and write it
  over the row, and the deletion then deletes the row by its id and revokes the credential. The
  new webhook is left with no row, repeating the DELETE finds no connection and cannot remove it,
  and nothing is logged, because neither side saw an error.

Closing both needs a fence the deletion checks in the database; both cases are recorded on #75,
where it lands. Logging the lost lock when the deletion's work returns would be a small change:
`holdSessionLock` already runs `pg_advisory_unlock_all()` on the lock's session after `fn`
returns and ignores its error, and on a session that is gone that statement fails, so checking
it would tell the loss apart. It would still answer 200, so it is left for the same item.

A deletion that waits for a slow renewal
(a renewal may take a minute, a request is given 25 seconds) is the same 503 and is repeated the
same way, and each deletion waiting for the lock holds one database connection beyond
`pool_max_conns` (one per tenant and provider per replica, because of the in-process lock).

The write (`hub.Subscriptions.Renewed`) also matches only while the row still records the
registration that was renewed (its `external_id`), which covers what the lock does not: a
completion that registered the row again meanwhile (see "What this item deliberately does not
do"). Such a row is left as it is, and a registration the renewal created is deregistered again,
as the row's tenant and provider whatever the registrar labelled it (ADR 17's rule for the undo).
A renewal labelled with another tenant, provider or resource is refused and undone the same way.

### 5. A renewal that finds its registration gone registers it again, inside Renew

`provider.Registrar.Renew`'s contract now says so: a registration the provider no longer has (a
404) is created anew for the row's resource and returned with its new id and secret, and the sweep
writes it over the row, which keeps its id, so the ordering key of its deliveries does not move.
ClickUp's `Renew` updates the webhook in place (`PUT /webhook/{id}` with status active, which also
revives a suspended one) and creates it again on a 404. The recovery is the registrar's because
only the provider's API can do it, and putting it there keeps the sweep provider-agnostic.

### 6. A renewal that fails is retried, doubling, and nothing is removed for failing

A failed renewal counts one failure and puts the next attempt off by a minute, doubling per
failure in a row up to an hour. A registration that lapses while its renewals fail is logged as
lapsed and retried, and the retry is what recovers it, through decision 5. A renewal must move its
next renewal into the future, or it would be due again at every pass; one that does not is a
failure. The sweep's clock is `worker.RenewalOptions.Now`, ClickUp's is `clickup.Options.Now`, and
every test drives both from one fake clock.

### 7. Slack's registrar proves the workspace and the table holds a workspace to one tenant

`slack.Provider.Register` calls `auth.test` with the tenant's own bot token and records the
workspace Slack names. A token Slack refuses (`invalid_auth`, `token_revoked`, and the rest of the
documented credential codes) is `provider.ErrBadCredential`; a deployment with no signing secret is
`provider.ErrNotConfigured`; an org-wide Enterprise Grid install is refused as unsupported, because
its events name each workspace's own team id. `Renew` returns the row; `Deregister` removes
nothing at Slack, so an operator who deletes a Slack connection uninstalls the app from that
workspace too, or its events go on arriving and are parked as unowned.

**The team id another tenant holds is refused by the table**, by a unique index on
`(provider, workspace_id) WHERE provider = 'slack'` (migration 00009), mapped to
`hub.ErrWorkspaceHeld`, which wraps `ErrSubscriptionConflict` so the operator API answers 409. It
says the workspace is held and not by whom. It is the one uniqueness in the table that spans
tenants, and it is Slack's alone, because with one app per deployment (ADR 19 decision 2) every
Slack row carries the same secret; for every other provider two tenants on one workspace is
designed behaviour. Because the registrar takes the team id from Slack's answer to the tenant's own
token, a tenant can only ever name a workspace it holds a working token for, so the refusal cannot
be used to block a workspace from outside it.

### 8. `lawang serve` and the worker serve Slack only when its signing secret is set

`LAWANG_SLACK_SIGNING_SECRET` (16 to 256 ASCII letters and digits, never printed) is the one app's
signing secret. With it, both roles register the Slack provider and `/v1` can connect a workspace;
without it, Slack is not served and `/ingress/slack` is a 404. ADR 19 decision 5's unchecked
challenge mode is still in the package and is no longer reachable from the binary, because a
deployment with no signing secret can register no Slack workspace anyway.

## What this item deliberately does not do

- **No renewal for Slack**, for the reason in decision 1.
- **Completing and renewing are not serialized across processes.** Deleting is (decision 4), and
  the sweep's conditional write keeps a renewal from overwriting a newer registration, but a
  renewal and a completion that both create a ClickUp webhook for one workspace at the same moment
  can still leave one of the two unrecorded. That webhook's deliveries fail verification against
  the row's secret, so it leaks a webhook and no data. It is the same class of race as #75 (two
  completions on two replicas), and taking the connection lock of decision 4 around a completion
  as well is the natural fix there.
- **No health endpoint.** `renewal_failures` and `expires_at` are what B20's
  `/v1/subscriptions/health` reports from.
- **Existing ClickUp rows have no recheck** until their connection is completed again, because the
  migration does not invent a `renew_at` for them; nothing is released, so no deployment has any.
  Likewise the Slack index would refuse to build over two tenants on one Slack workspace, and no
  deployment can have that, because no binary registered Slack before this item.

## Consequences

- `lawang_worker` reads a second table, four columns of it, and the design tests name the grant
  and the policy.
- The worker reads `LAWANG_PUBLIC_BASE_URL` too, and refuses to start without it, because the
  ClickUp recheck points every webhook at it; it must be serve's value exactly, or the recheck
  repoints the webhooks.
- A sweep pass costs one database connection beyond `pool_max_conns` while it runs.
- The next cluster-wide sweep (reconciliation, retention, dead-letter re-resolution) is a
  `store.SweepLock` constant and a pass function.
- Outlook and Teams (B16, B17) set `Expires` and `RenewAt` in their registrars and get renewal,
  recovery and election for nothing.
