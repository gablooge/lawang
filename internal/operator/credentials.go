package operator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/operator/operatordb"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
)

// TokenPrefix starts every operator token. It is there so that a token pasted into the wrong
// place (a ticket, a chat, a repository) is recognisable as one by a person and by a secret
// scanner, and so that a value that is plainly not a token is refused before anything is hashed.
const TokenPrefix = "lwo_"

// tokenBytes is how much randomness a token carries. 32 bytes is far past guessing, which is why
// the stored form is a plain SHA-256 and not a slow password hash: there is no human choice in it
// for a slow hash to protect (migration 00008).
const tokenBytes = 32

// tokenEncoding spells the random part: URL-safe base64 with no padding, so a token is one word
// that survives a shell, a header and an environment variable unquoted. Strict refuses the
// non-canonical spellings of the last character, so one token has one spelling and one hash.
var tokenEncoding = base64.RawURLEncoding.Strict()

// tokenLen is the length of every token: the prefix and 43 characters of base64.
var tokenLen = len(TokenPrefix) + tokenEncoding.EncodedLen(tokenBytes)

// ErrUnauthenticated reports a request with no operator credential, with more than one, or with
// one nobody holds. The three are one error on purpose: telling a caller which of them it was
// tells a guesser when a token has the right shape.
var ErrUnauthenticated = errors.New("api: an operator credential is required")

// ErrSentinelTenant reports an attempt to issue a credential for the sentinel tenant, which owns
// every parked delivery of every workspace that ever pointed at this deployment and so may never be
// anybody's (internal/tenancy, Sentinel). The tenants table refuses it too; this says so by name.
var ErrSentinelTenant = errors.New("api: the sentinel tenant can never hold an operator credential")

// hashToken is what is stored and looked up for a token.
func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// parseToken returns the hash of token, or false when token is not the shape of one. It reads no
// more than tokenLen bytes of anything, so a header the size of the server's limit costs no more
// to refuse than a short one.
func parseToken(token string) ([]byte, bool) {
	if len(token) != tokenLen || !strings.HasPrefix(token, TokenPrefix) {
		return nil, false
	}
	raw, err := tokenEncoding.DecodeString(token[len(TokenPrefix):])
	if err != nil || len(raw) != tokenBytes {
		return nil, false
	}
	return hashToken(token), true
}

// newToken returns a fresh operator token.
func newToken() string {
	b := make([]byte, tokenBytes)
	// crypto/rand.Read never returns an error (Go 1.24 and later): it crashes the program
	// rather than hand back fewer random bytes, which is the right failure for a credential.
	_, _ = rand.Read(b)
	return TokenPrefix + tokenEncoding.EncodeToString(b)
}

// IssueCredential creates the tenant if it does not exist yet, issues it a new operator credential
// and returns the token. The token is returned once and stored nowhere: what the database keeps is
// its hash. Issuing another for the same tenant leaves the earlier ones valid.
//
// It is what "lawang operator issue" runs. It refuses a tenant id that is not one, and the
// sentinel tenant by name.
func IssueCredential(ctx context.Context, db *store.DB, tenant string) (string, error) {
	t, err := tenancy.Parse(tenant)
	if err != nil {
		return "", err
	}
	if t == tenancy.Sentinel {
		return "", ErrSentinelTenant
	}
	token := newToken()
	err = db.TenantTx(ctx, t, func(tx pgx.Tx) error {
		q := operatordb.New(tx)
		if err := q.EnsureTenant(ctx, t.String()); err != nil {
			return err
		}
		return q.InsertOperatorCredential(ctx, operatordb.InsertOperatorCredentialParams{
			TokenHash: hashToken(token),
			TenantID:  t.String(),
		})
	})
	if err != nil {
		return "", fmt.Errorf("api: issue an operator credential: %w", err)
	}
	return token, nil
}

// RevokeCredentials removes every operator credential of a tenant and says how many there were.
// A request presenting one of them is refused from the next request on: nothing caches a lookup.
func RevokeCredentials(ctx context.Context, db *store.DB, tenant string) (int64, error) {
	t, err := tenancy.Parse(tenant)
	if err != nil {
		return 0, err
	}
	var n int64
	err = db.TenantTx(ctx, t, func(tx pgx.Tx) error {
		var err error
		n, err = operatordb.New(tx).RevokeOperatorCredentials(ctx, t.String())
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("api: revoke operator credentials: %w", err)
	}
	return n, nil
}

// authenticate returns the tenant of the operator credential r presents, as a bearer token in
// exactly one Authorization header (RFC 6750). Nothing else about the request is read: the tenant
// comes from the credential and from nothing the request says (architecture section 4).
//
// The lookup runs under lawang_resolver, the role whose job is deriving a tenant, because no
// tenant can be bound before it is known. It reads two columns through the primary key.
func authenticate(ctx context.Context, db *store.DB, r *http.Request) (tenancy.ID, error) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", ErrUnauthenticated
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", ErrUnauthenticated
	}
	hash, ok := parseToken(token)
	if !ok {
		return "", ErrUnauthenticated
	}
	var tenant string
	err := db.RoleTx(ctx, store.RoleResolver, func(tx pgx.Tx) error {
		var err error
		tenant, err = operatordb.New(tx).TenantForToken(ctx, hash)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnauthenticated
	}
	if err != nil {
		return "", fmt.Errorf("api: look up the operator credential: %w", err)
	}
	// Not parsed again: the column is the tenant_id domain, which is tenancy.Parse's rule in SQL
	// (TestTheGoRuleAndTheDomainAgree), and its foreign key to tenants rules out the sentinel,
	// which the tenants table refuses with a CHECK. A branch here could be reached by no row.
	return tenancy.ID(tenant), nil
}
