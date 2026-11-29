-- name: TenantForToken :one
-- The tenant a presented operator token belongs to, under the resolver role and before any tenant
-- is bound: the one lookup of the operator API that cannot be tenant-scoped, because deriving the
-- tenant is what it is for. It reads the two columns that role is granted, through the primary
-- key, and answers no row for a token nobody holds.
SELECT tenant_id
  FROM operator_credentials
 WHERE token_hash = @token_hash;

-- name: EnsureTenant :exec
-- The tenants row an operator credential needs (its foreign key), bound to that tenant. Issuing a
-- second credential for a tenant that already exists changes nothing here.
INSERT INTO tenants (id) VALUES (@id)
ON CONFLICT (id) DO NOTHING;

-- name: InsertOperatorCredential :exec
-- Stores the hash of a newly issued token, bound to its tenant. The token itself is never stored.
INSERT INTO operator_credentials (token_hash, tenant_id)
VALUES (@token_hash, @tenant_id);

-- name: RevokeOperatorCredentials :execrows
-- Removes every operator credential of the bound tenant, through operator_credentials_by_tenant.
DELETE FROM operator_credentials
 WHERE tenant_id = @tenant_id;

-- name: CreateConnection :one
-- Creates a pending connection, or leaves the one that exists alone, and returns it as it stands
-- either way. Creating twice is how "lawang connect" can be run again without the operator first
-- checking what is there. The xmax trick tells the two apart: a row this statement inserted has
-- xmax 0, and the no-op update of an existing one does not.
INSERT INTO connections (tenant_id, provider, state)
VALUES (@tenant_id, @provider, 'pending')
ON CONFLICT (tenant_id, provider) DO UPDATE
   SET state = connections.state
RETURNING provider, state, created_at, updated_at, (xmax = 0)::boolean AS inserted;

-- name: GetConnection :one
SELECT provider, state, created_at, updated_at
  FROM connections
 WHERE tenant_id = @tenant_id
   AND provider = @provider;

-- name: ListConnections :many
-- Bounded by the number of providers this program has, which is a handful; the LIMIT is the
-- caller's statement of that, so a table that somehow grew is refused rather than read whole.
SELECT provider, state, created_at, updated_at
  FROM connections
 WHERE tenant_id = @tenant_id
 ORDER BY provider
 LIMIT @max_rows;

-- name: ActivateConnection :execrows
UPDATE connections
   SET state = 'active', updated_at = now()
 WHERE tenant_id = @tenant_id
   AND provider = @provider;

-- name: DeleteConnection :execrows
DELETE FROM connections
 WHERE tenant_id = @tenant_id
   AND provider = @provider;
