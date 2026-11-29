-- +goose Up

-- The operator credentials of the /v1 API (B14, docs/adr/0017-operator-api.md).
--
-- An operator credential is a bearer token, and the tenant of every /v1 request comes from the
-- row its token belongs to and from nothing the request says (architecture section 4). So this is
-- the one table besides subscriptions that has to be read before the tenant is known, and it is
-- read the same way: under lawang_resolver, whose whole job is deriving a tenant, and through two
-- columns only.
--
-- The token itself is never stored. What is stored is the SHA-256 of it, which is enough because
-- the token is 32 random bytes and not something a person chose: there is nothing to guess that a
-- slow hash would protect, and a fast one keeps the lookup on every request an index probe. A
-- backup of this table therefore hands nobody a credential.
--
-- The foreign key is what makes "no operator credential is ever issued for the sentinel tenant"
-- the database's rule (internal/tenancy, Sentinel): a credential needs a tenants row, and the
-- tenants table refuses '_parked' with a CHECK of its own (migration 00003). Referential checks
-- bypass row-level security, so the key holds whichever tenant is bound.
CREATE TABLE operator_credentials (
  token_hash bytea       PRIMARY KEY CHECK (octet_length(token_hash) = 32),
  tenant_id  tenant_id   NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL DEFAULT now()
);

-- Revoking is by tenant ("lawang operator revoke"), so the tenant needs an index of its own: the
-- primary key leads with the hash and cannot serve that WHERE.
CREATE INDEX operator_credentials_by_tenant ON operator_credentials (tenant_id);

ALTER TABLE operator_credentials ENABLE ROW LEVEL SECURITY;
ALTER TABLE operator_credentials FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON operator_credentials
  USING (tenant_id = current_tenant())
  WITH CHECK (tenant_id = current_tenant());

-- The lookup of a presented token, before any tenant is bound. The resolver may read the hash it
-- is matching and the tenant it answers, and nothing else, and it can never write.
CREATE POLICY resolver_read ON operator_credentials FOR SELECT TO lawang_resolver USING (true);

GRANT SELECT (token_hash, tenant_id) ON operator_credentials TO lawang_resolver;

-- One tenant's connection to one provider: the lifecycle the /v1 API drives (created, completed,
-- deleted). The credential is the vault's (vault_credentials) and the webhook registrations are
-- subscriptions; this row is what says the operator asked for the connection, and whether it has
-- been completed. It is keyed like vault_credentials, because a vault holds one credential per
-- tenant and provider, so a tenant has at most one connection to a provider.
CREATE TABLE connections (
  tenant_id  tenant_id   NOT NULL,
  -- The provider key as this program spells it (ADR 3); bounded like vault_credentials.provider.
  provider   text        NOT NULL CHECK (provider <> '' AND octet_length(provider) <= 32),
  -- pending: created and waiting for a credential. active: completed, the credential stored and
  -- the provider's webhooks registered.
  state      text        NOT NULL CHECK (state IN ('pending', 'active')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, provider)
);

ALTER TABLE connections ENABLE ROW LEVEL SECURITY;
ALTER TABLE connections FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON connections
  USING (tenant_id = current_tenant())
  WITH CHECK (tenant_id = current_tenant());

-- +goose Down
DROP TABLE connections;
DROP TABLE operator_credentials;
