-- name: CandidatesByWorkspace :many
-- The candidate subscriptions a delivery's workspace id could belong to, under the resolver role,
-- across tenants. It reads and returns only the delivery-resolution columns, which are the only
-- ones that role is granted.
--
-- The delivery's keys narrow the lookup and decide nothing: every row this returns is a CANDIDATE,
-- and the tenant is whichever one's secret verifies the exact bytes (principle 2).
--
-- A subscription id on the delivery narrows further, but a row that recorded none still matches:
-- a provider that learns the id of its own registration only later would otherwise have every
-- delivery parked as unowned. The two conditions after the workspace are filters on the rows the
-- index prefix (provider, workspace_id) already found, not the way the rows are found.
--
-- This is HALF of the candidate set. The other half is CandidatesBySubscription, and internal/hub
-- runs both and unions them whenever a delivery carries both keys: a row registered with only a
-- registration id cannot satisfy the workspace equality here, however exactly the delivery names
-- it, and asking only this query would hide a tenant that has a claim on the delivery.
--
-- The limit is the hub's maximum plus one, so that "more candidates than the hub will verify" is
-- something the caller can see rather than a set silently cut short: a truncated candidate set
-- could hide the second tenant that verifies, and route a delivery that should have been parked.
SELECT id, tenant_id, secret
  FROM subscriptions
 WHERE provider = @provider
   AND workspace_id = @workspace::text
   AND (external_id = '' OR @subscription::text = '' OR external_id = @subscription::text)
 ORDER BY id
 LIMIT @max_candidates;

-- name: CandidatesBySubscription :many
-- The candidate subscriptions a delivery's registration id could belong to: the mirror image of
-- CandidatesByWorkspace, over the (provider, external_id) index, and everything that query says
-- applies here too.
--
-- It is the whole candidate set for a delivery that carries no workspace id at all, such as a
-- Microsoft Graph notification, and half of it for a delivery that carries both. The workspace
-- filter is the mirror of the subscription filter in the other query: a key that both the delivery
-- and the row carry must agree, and a key either of them left empty says nothing either way.
SELECT id, tenant_id, secret
  FROM subscriptions
 WHERE provider = @provider
   AND external_id = @subscription::text
   AND (workspace_id = '' OR @workspace::text = '' OR workspace_id = @workspace::text)
 ORDER BY id
 LIMIT @max_candidates;

-- name: UpsertSubscription :one
-- Registers a subscription, or updates the one already registered for the same resource in place
-- (architecture section 5: unique on tenant, provider, resource). Runs bound to the tenant, as the
-- application role: the resolver role may only read, and only on the accept path.
--
-- The id of an existing row is kept, because it is what the outbox orders that subscription's
-- deliveries by: giving a re-registered subscription a new id would put its next delivery in a new
-- queue, alongside the one still in flight in the old one.
--
-- It does NOT return the secret, on purpose. The two candidate queries above are the only readers
-- of that column in the program, which is what makes encrypting it (B13) a change to them and to
-- one function; a RETURNING list with the secret in it would be a third reader, and one whose
-- value travels on to the operator API (B14). The caller already holds what it just wrote.
--
-- A registration is new as far as renewal goes, so its expiry and its next renewal are what the
-- registrar said, and the failures the old one had are forgotten.
INSERT INTO subscriptions (id, tenant_id, provider, resource, workspace_id, external_id, secret, expires_at, renew_at)
VALUES (@id, @tenant_id, @provider, @resource, @workspace_id, @external_id, @secret,
        sqlc.narg('expires_at')::timestamptz, sqlc.narg('renew_at')::timestamptz)
ON CONFLICT (tenant_id, provider, resource) DO UPDATE
   SET workspace_id     = EXCLUDED.workspace_id,
       external_id      = EXCLUDED.external_id,
       secret           = EXCLUDED.secret,
       expires_at       = EXCLUDED.expires_at,
       renew_at         = EXCLUDED.renew_at,
       renewal_failures = 0
RETURNING id, tenant_id, provider, resource, workspace_id, external_id;

-- name: ListSubscriptions :many
-- One tenant's subscriptions at one provider, for the operator API (B14): what a connection has
-- registered, what a re-registration updates in place, and what a deletion deregisters. Runs bound
-- to the tenant, as the application role, and the tenant_id predicate is there for the index
-- (UNIQUE (tenant_id, provider, resource) leads with both columns) as much as for isolation, which
-- row-level security already gives.
--
-- It does NOT return the secret, for the reason UpsertSubscription gives: the two candidate
-- queries stay the only readers of that column.
SELECT id, tenant_id, provider, resource, workspace_id, external_id
  FROM subscriptions
 WHERE tenant_id = @tenant_id
   AND provider = @provider
 ORDER BY resource
 LIMIT @max_rows;

-- name: DeleteSubscription :execrows
-- Removes one subscription of the bound tenant, after its provider-side webhook has been
-- deregistered (provider.Registrar.Deregister says why that order). Bound to the tenant, as the
-- application role; another tenant's row is invisible and so is never deleted.
DELETE FROM subscriptions
 WHERE tenant_id = @tenant_id
   AND id = @id;

-- name: DueSubscriptions :many
-- The subscriptions whose renewal is due, across tenants, for the renewal sweep (B19, ADR 20). It
-- runs as lawang_worker, which may read these four columns of this table and nothing else, so it
-- returns which subscription, whose and at which provider (the connection's lock is keyed by the
-- last two), and the sweep reads the rest bound to that tenant.
--
-- @now is the sweep's own clock and never the server's, so a test can move it. The partial index
-- subscriptions_renew_due serves both the predicate and the order, and the limit bounds one pass.
SELECT id, tenant_id, provider
  FROM subscriptions
 WHERE renew_at <= @now::timestamptz
 ORDER BY renew_at
 LIMIT @max_rows;

-- name: SubscriptionForRenewal :one
-- One subscription as the renewal sweep renews it, bound to its tenant, as the application role.
-- Not the secret: renewing a registration is authenticated with the tenant's API token, and the
-- two candidate queries stay the only readers of that column.
SELECT id, provider, resource, workspace_id, external_id, expires_at, renew_at, renewal_failures
  FROM subscriptions
 WHERE tenant_id = @tenant_id
   AND id = @id;

-- name: RecordRenewal :execrows
-- Writes what a renewal returned over the row it renewed, bound to its tenant. It matches only
-- while the row still records the registration the sweep renewed (@previous_external): a row that
-- was deleted meanwhile, or registered again by the operator API, is left as it is, and the
-- sweep removes at the provider whatever its renewal created that no row now records.
--
-- An empty secret is "unchanged": a renewal that only extends a registration has no new one to
-- give, and the column refuses an empty value anyway.
UPDATE subscriptions
   SET external_id      = @external_id,
       secret           = CASE WHEN octet_length(@secret::bytea) > 0 THEN @secret::bytea ELSE secret END,
       expires_at       = sqlc.narg('expires_at')::timestamptz,
       renew_at         = sqlc.narg('renew_at')::timestamptz,
       renewal_failures = 0
 WHERE tenant_id = @tenant_id
   AND id = @id
   AND external_id = @previous_external;

-- name: RecordRenewalFailure :execrows
-- Counts a renewal that failed and puts the next attempt at @renew_at, bound to the tenant, on the
-- same condition as RecordRenewal.
UPDATE subscriptions
   SET renewal_failures = renewal_failures + 1,
       renew_at         = @renew_at::timestamptz
 WHERE tenant_id = @tenant_id
   AND id = @id
   AND external_id = @previous_external;
