-- +goose Up

-- What the renewal sweep needs to know about a subscription (B19, ADR 20).
--
-- expires_at is when the provider lapses the registration unless it is renewed, as the registrar
-- reported it. NULL is a registration that does not lapse: a ClickUp webhook, and a Slack
-- workspace, neither of which has an expiry at the provider.
--
-- renew_at is when the sweep next calls the registrar's Renew. NULL is never. A registrar sets it:
-- before expires_at for a registration that lapses, and at a recheck interval for one that does
-- not but can still be deleted or suspended at the provider (ClickUp). The sweep moves it after
-- every attempt. It may lie past expires_at once renewals have failed for long enough: the
-- registration has then lapsed, and the sweep keeps trying, which is what recovers it.
--
-- renewal_failures counts the attempts that failed since the last one that succeeded, and spaces
-- the next attempt out (internal/worker, Renewal). A registration is never removed for failing.
ALTER TABLE subscriptions
  ADD COLUMN expires_at       timestamptz,
  ADD COLUMN renew_at         timestamptz,
  ADD COLUMN renewal_failures integer NOT NULL DEFAULT 0 CHECK (renewal_failures >= 0),
  -- A registration that lapses and that nothing will renew is a registration that silently stops
  -- delivering on a date nobody is told about. internal/hub refuses it too, by name.
  ADD CONSTRAINT subscriptions_that_lapse_are_renewed CHECK (expires_at IS NULL OR renew_at IS NOT NULL);

-- The sweep's one query that is not bound to a tenant reads the subscriptions that are due, in the
-- order they fell due. "renew_at <= $1" implies "renew_at IS NOT NULL", which the planner proves
-- from a strict operator, so the partial index serves the query under a generic plan too, and it
-- holds only the rows that will ever be renewed.
CREATE INDEX subscriptions_renew_due ON subscriptions (renew_at) WHERE renew_at IS NOT NULL;

-- The sweep finds what is due across tenants, so it runs that one query as lawang_worker, the role
-- that already claims outbox rows across tenants. It sees four columns and nothing else: never
-- the secret, the resource or the delivery keys. The provider is among them because the sweep
-- takes the connection's lock, which is keyed by tenant and provider, before it reads the row. Each subscription it finds is then worked in a
-- transaction of its own, bound to that subscription's tenant, as the application role
-- (store.RoleTx says why the two are never one transaction).
CREATE POLICY worker_renewal_select ON subscriptions FOR SELECT TO lawang_worker USING (true);
GRANT SELECT (id, tenant_id, provider, renew_at) ON subscriptions TO lawang_worker;

-- One Slack workspace is one tenant's, across the whole deployment.
--
-- A deployment serves one Slack app, so every Slack row carries the same signing secret (ADR 19,
-- decision 2). Two tenants holding one workspace would both verify every delivery from it, and
-- each of those deliveries would be parked as ambiguous: a tenant that registered another
-- tenant's team id would stop that tenant's Slack data with nothing but an id. The Slack
-- registrar proves the team id from Slack itself (auth.test with the tenant's own token), and this
-- index refuses the second tenant whatever the registrar did. It is the one uniqueness in this
-- table that spans tenants, and it is Slack's alone: for every other provider two tenants on one
-- workspace is designed behaviour (architecture section 5), told apart by their secrets.
CREATE UNIQUE INDEX subscriptions_one_tenant_per_slack_workspace
  ON subscriptions (provider, workspace_id)
  WHERE provider = 'slack';

-- +goose Down
DROP INDEX subscriptions_one_tenant_per_slack_workspace;
REVOKE SELECT (id, tenant_id, provider, renew_at) ON subscriptions FROM lawang_worker;
DROP POLICY worker_renewal_select ON subscriptions;
DROP INDEX subscriptions_renew_due;
ALTER TABLE subscriptions
  DROP CONSTRAINT subscriptions_that_lapse_are_renewed,
  DROP COLUMN renewal_failures,
  DROP COLUMN renew_at,
  DROP COLUMN expires_at;
