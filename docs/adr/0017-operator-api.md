# 17. The operator API: a bearer credential decides the tenant, and a connection is created, completed and deleted

Status: accepted, 2026-11-29 (backlog item B14).

## Context

Architecture section 4 names three roots of trust, and the first is "the `/v1` operator API:
operator credential, and the tenant comes from the credential". Nothing defined what an operator
credential is, how one is issued, or what "a connection" is beyond M2's "Done when": created,
completed and deleted through `/v1`, deleting it deregistering the provider-side webhook, and
re-registering never duplicating the subscription.

Several items left decisions here on purpose, in the comments of issue #14:

- B07 (#48): `hub.Subscriptions.Register` takes a caller-supplied id and `subscriptions.id` is a
  global key, so the API has to decide whether an operator may choose one; and the stored
  subscription carries a secret the API must not echo.
- B06 (#47): the `/v1` mount, and what `/v1` without a slash answers.
- B11 (#57) and ADR 15: the registrar builds its rows with `clickup.SubscriptionFor`, deregisters
  what it replaces, and has to handle `hub.ErrSubscriptionConflict` rather than log it.
- B13 (#63) and ADR 16 decision 6: `subscriptions.secret` is still plain, and this item was named
  its owner, together with the question of a vault backend selector.

## Decision

### 1. An operator credential is a random bearer token, stored as its SHA-256, and looked up as the resolver

`lawang operator issue <tenant>` creates the tenant's row if it is not there and prints a new
token, once: `lwo_` followed by 32 random bytes in unpadded URL-safe base64, 47 characters. The
prefix makes a pasted token recognisable to a person and to a secret scanner, and lets a value that
is plainly not a token be refused before it is hashed. `lawang operator revoke <tenant>` removes
every credential of the tenant. A tenant may hold several at once, so one can be rotated without a
gap.

What the database keeps is `sha256(token)` in `operator_credentials` (migration 00008), never the
token. A fast hash is enough because the token is 32 random bytes and not something a person chose:
there is nothing a slow hash would protect, and the lookup on every request stays one primary-key
probe.

**The lookup runs as `lawang_resolver`.** It has to happen before any tenant is bound, which is
exactly the resolver's job on the accept path, so the role gets a second narrow grant, `SELECT
(token_hash, tenant_id)` on the new table and a `USING (true)` read policy for itself alone, rather
than a new role (which would need the one-time bootstrap script run again on every deployment).
`TestHelperRolesHoldOnlyTheGrantsTheDesignNames` and `TestEveryPolicySaysWhatTheDesignSaysItSays`
name both.

**The sentinel tenant can never hold one**, by the database's own rule and not only by
`IssueCredential`'s: the table has a foreign key to `tenants`, and `tenants` refuses `_parked`
with a CHECK (migration 00003). A credential for the sentinel would hand its holder every parked
delivery of every workspace that ever pointed at the deployment.

A request with no credential, two `Authorization` headers, another scheme, a malformed token or one
nobody holds is one answer, 401 with a `Bearer` challenge, before anything else about the request
is read. The tenant is never in a path, a query or a body: a body that names one is refused as an
unknown field.

### 2. A connection is one row per tenant and provider, with two states

`connections` (migration 00008) is keyed like `vault_credentials`, because a vault holds one
credential per tenant and provider. Its state is `pending` (created, waiting for a credential) or
`active` (completed). The endpoints:

| Method and path | What it does |
|---|---|
| `GET /v1/health` | 200 with the tenant the credential belongs to |
| `GET /v1/providers`, `GET /v1/providers/{provider}` | what this deployment serves, and each provider's capabilities: `webhook`, `signs_public_url`, `registrar`, `degrader`, discovered the way the program discovers them |
| `POST /v1/connections` `{"provider": ...}` | creates a pending connection, 201; one that exists is returned as it stands, 200, so running `connect` again is safe |
| `GET /v1/connections`, `GET /v1/connections/{provider}` | the tenant's connections; one connection with its subscriptions |
| `POST /v1/connections/{provider}/complete` `{"credential": {...}}` | stores the credential in the vault, runs the provider's registrar, writes its subscriptions and marks the connection active |
| `DELETE /v1/connections/{provider}` | deregisters every subscription at the provider, deletes each row after its webhook, revokes the credential, deletes the connection |

**Completing is in that order and holds no transaction across the provider's API.** The
credential is checked (`vault.NewCredential`), the one already stored is kept aside, and the new
one is stored, so that the registrar and its `Deregister` read the credential being registered
with. The registrar is handed what is registered already and returns what should be. Every
returned subscription is written through `hub.Subscriptions.Register`, which updates in place on
(tenant, provider, resource). An existing subscription whose resource the registrar no longer
returned (a workspace the token can no longer see) is deregistered at the provider and then its row
deleted. Then the connection becomes active.

**A completion that fails before its rows are all written is undone** (added in the round 1 review
of #73, which found the two ways the first version broke a connection). Every webhook the registrar
created in this call is deregistered and the row written for it deleted, so a row the table refuses
(`ErrSubscriptionConflict`, a database error, the request's deadline) never leaves a webhook
posting deliveries no row records, and the retry does not meet it as a duplicate. The credential
kept aside is put back, or the new one revoked when there was none, so **a token the provider
refuses never replaces one that works**: re-running `lawang connect` with a mistyped token is a
400 that leaves the connection, its hydration and its deletion as they were.

What the undo deregisters is decided from what Lawang already knows, not from what the registrar
labelled (round 2 of the review). **A webhook any existing row records is never deregistered**:
one that came back as an unchanged update is that row's, and so is one the registrar returned for a
new workspace while another row already carries it, which is exactly the case
`ErrSubscriptionConflict` reports; deleting it would disconnect a working workspace while its row
still reads active. It is left, and the error says so. **Everything else is deregistered as this
call's tenant and provider**, whatever the registrar labelled it, because it was all made with this
call's credential; undoing a subscription mislabelled with tenant B as tenant B would read B's
credential on a request authenticated as A, on the very path the tenant guard exists for. The undo
runs on a context of its own (60 seconds), because the request's deadline is its commonest cause,
and says so in the error if any of it could not be done.

**"Never" has one gap: a crash.** Between storing the new credential and putting the old one back,
the vault holds the one being tried. A process that dies in that window leaves a refused token in
place with the connection still active, and DELETE answers 400 until `lawang connect` is run again
with the token that works, which is the recovery. Storing only after the registrar succeeds was
considered and is worse: its crash window leaves webhooks at the provider with no credential that
can deregister them. Once every row is written the new
registration is the connection's: a failure in the stale-workspace step or the activation is
answered as an error and not undone, and completing again finishes it.

**Deleting stops at the first deregistration the provider refuses**, with everything not yet
removed left in place, including the credential the next attempt needs. A row is never deleted
before its webhook: a webhook with no row goes on posting deliveries that are parked as unowned.

**The answers, and what an operator does with each.** 400 for a body or a credential the
operator has to fix (a missing field, a token with a newline, a token the provider refuses). 404
for a provider this deployment does not serve or a connection the tenant does not have (another
tenant's is invisible under row-level security and gets the same answer). 409 for
`hub.ErrInvalidSubscription` and `hub.ErrSubscriptionConflict`, which is what the provider issued
not fitting what the tenant already has, the case ADR 15 decision 3 asked this item to answer
rather than log. 502 when the provider's API did not complete the call for another reason, with a
fixed message and the cause in the log. 503 for a deployment that cannot register at all
(`provider.ErrNotConfigured`: no `LAWANG_PUBLIC_BASE_URL`) and for a request that ran out of time.
Every refusal message is passed through as it stands, because every refusal in the program names a
field and never a value; anything else is logged and answered `internal error`.

### 3. The registrar updates in place, and is handed what exists

`provider.Registrar.Register` gained a parameter: the subscriptions the tenant already has at that
provider, as `hub.Subscriptions.List` returns them, with no secret. This is a change to the
interface architecture section 7 wrote before any registrar existed, and it is the smallest one
that lets "update in place" mean what the roadmap says: **ClickUp's registrar updates the existing
webhook (`PUT /webhook/{id}`) instead of creating a second one**, so the webhook id, and with it the
subscription row, stay what they were, and nothing is left posting for an id no row records. Only
a webhook ClickUp no longer has (404) is created again. Both answers carry the webhook's secret,
which ClickUp documents for create and for update; an answer without one is refused rather than
stored, because an empty secret verifies nothing.

A registration that fails part of the way (one request per workspace) deletes the webhooks that
call created before it returns the error, on a context of its own bounded at 60 seconds (`clickup.Options.CleanupTimeout`) for the
whole cleanup (it runs under the per-connection lock, so a provider that hangs must not hold the
lock for one timeout per webhook), and says so if it could not. A
webhook it only updated is left, because its row still records it.

**The registrar waits for the rate limiter; hydration does not.** The ClickUp client's token bucket
(100 a minute, a burst of 10) refuses hydration at once when it is empty, because a waiting
hydration would sit on a claimed row's lease (ADR 15). The first version of the registrar took the
same refusal, so a token with more than ten workspaces could not be connected and the cleanup
deletes were refused too, leaving webhooks behind. Registration and its cleanup now wait for a
token, bounded by their context, and spend the same budget, so ClickUp's per-token limit still
holds. What that leaves: with an empty bucket a registration costs about 0.6 seconds a request,
so one covering more than about 45 workspaces does not finish inside the API's 25 second request
deadline. It then fails and its cleanup removes what it created; it does not leave anything behind.

**The ClickUp API URL is configuration** (`LAWANG_CLICKUP_API_URL`, default
`https://api.clickup.com`), so that a test stack (B27) can point `serve` at a fake ClickUp. It is
held to an origin and to https, because it receives every tenant's ClickUp token. Plain http is
accepted only with `LAWANG_INSECURE_PROVIDER_APIS=true`, in any environment, and `serve` logs a
warning at start while it is set. It is a variable of its own rather than tied to
`LAWANG_ENV=development` because the compose stack runs in production mode, and a switch that names
what it costs is harder to set by accident than an environment that relaxes several things at once.

**The subscription id is always Lawang's.** The operator API takes none from a request and clears
any a registrar sets, so `hub.Subscriptions.Register` mints one or keeps the existing row's. That
settles #48's question: `subscriptions.id` is a global key, and an id a caller could choose would
tell it, by colliding, that another tenant holds that id.

**No secret is echoed.** The API's `Connection` and `Subscription` types have no field that could
hold one, and `hub.Subscriptions.List` does not read the column: the accept path's two candidate
queries stay its only readers.

`ErrBadCredential` and `ErrNotConfigured` are new sentinels in `internal/provider`, so the API can
tell an operator's mistake and a deployment's from a provider's outage without knowing which
provider it is talking to.

### 4. `lawang connect <provider>` is a client of `/v1`, and takes every secret from the environment

It reads `LAWANG_API_URL`, `LAWANG_OPERATOR_TOKEN` and the credential's fields from
`LAWANG_CONNECT_TOKEN`, `LAWANG_CONNECT_CLIENT_ID` and `LAWANG_CONNECT_CLIENT_SECRET`, never from an
argument, creates the connection and completes it. It is a client rather than a second code path
into the database, so the API is the one place the lifecycle is implemented and tested. It refuses
`http://` to anything but a loopback address, because the operator token travels with every
request, and it follows no redirect, which would carry the token somewhere it was not pointed at.

### 5. The `/v1` mount answers its own 404, at `/v1` too

Every endpoint is one `ingress.Route` with a method. A method-less `/v1/` route and a `/v1` route
answer every other path under the prefix with the API's own 404 (`api: no such endpoint`), after
the credential is checked, so an unauthenticated caller learns nothing about which paths exist.
This is option 1 of #47: with `/v1` registered by the API itself, `ingress.New` adds no guard of
its own, and an operator who forgot a slash is not told `no such provider`.

## What this item deliberately does not do

**`subscriptions.secret` stays plain. B14 declines the column ADR 16 decision 6 handed it, and the
work is an item of its own.** The reasons are decision 6's own reason 2, now sharper: the only
backend that can seal a value of Lawang's own is `local`, and whether `nango` and `azureapp` ship
in v0.1.0 at all is the maintainer's open question (the cut list in `docs/backlog.md`). Designing a
second sealing seam on the accept path, on a 200 ms budget over up to 32 candidates, before that
question is answered would be designing for a set of backends nobody has chosen. The cost of the
plain column is unchanged and is stated in ADR 16 decision 6. The M2 scan test
(`TestM2NoTableContainsTokenMaterialAfterAFullConnect`) finds neither the provider's API token nor
the operator token in any table after a full connect, and uses the webhook secret in
`subscriptions.secret` as its control, which is the same fact said from the other side. **M2 should
not be closed while this is open**; that is the maintainer's call.

**No vault backend selector.** `serve` builds the `local` vault, under `LAWANG_VAULT_KEY`, which
production already refuses to start without. `nango` and `azureapp` are built and tested in
`internal/vault` and are not wired into the binary, which neither drops nor narrows them: wiring one
needs the answer to the cut-list question, and ADR 16 decision 2 says what a selector must not do
to the key rule when it comes.

**`lawang worker` is still not wired.** Issue #14 records the proposal that this item own it. It
and the per-tenant sink configuration it needs are B27's second half (#27), because B27's "Done
when" cannot be met without them. `serve` now registers ClickUp, so a signed delivery for a connected
workspace is stored in the outbox, and it waits there until the drain is wired, which is what the
outbox is for.

**Not checked here, and recorded on #14 by earlier items:** that a hydrated ClickUp task belongs
to the workspace its subscription covers (ADR 15's consequences); the dead-letter listing and
replay endpoints the review of #32 asked for, which are not in this item's description; and
serializing two completions of one connection across replicas. Within one process the API holds
a lock per (tenant, provider) for the length of a completion or a deletion. Two replicas
completing the same connection at the same moment could each create a webhook for a workspace
that had none, and the second row write would replace the first, leaving one webhook no row
records. It needs two operators racing on one tenant, and the fix (an advisory lock, or a
`registering` state) belongs with the item that makes the API multi-replica in practice.

## Consequences

- An operator credential is a new kind of secret, and it is the one that decides the tenant. It
  is printed once, by a command, on stdout; it is never logged, and the database cannot give it
  back.
- `lawang_resolver` now reads two tables. Both grants are column-level and read-only, and every
  column either helper role can reach is named in `TestHelperRolesReachOnlyTheColumnsTheDesignNames`,
  which fails on any other (added in review: the table-level test alone let a table-wide grant pass).
- `clickuptest` refuses a second webhook for one endpoint on one workspace whatever the tenant. If
  ClickUp does the same, two tenants of one deployment cannot both connect one workspace, because
  both would register the same `/ingress/clickup` endpoint. That is a question for the live check.
- A registrar implementation has the existing rows to work from, so B19's Slack registrar and the
  renewal sweep start from the same shape.
- `serve` needs `LAWANG_VAULT_KEY` for the reason it always has, and now uses it.
