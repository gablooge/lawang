package hub

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gablooge/lawang/internal/hub/hubdb"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
)

// What the renewal sweep (internal/worker, B19) reads and writes. The sweep is the only caller,
// and the shape of every method follows from one rule: the sweep finds what is due across tenants
// and works each subscription under its own tenant (store.RoleTx says why those are never one
// transaction).

// Due is one subscription the renewal sweep is due to renew: which one, whose, and at which
// provider, which is what the connection's lock is keyed by. It carries nothing else, because the
// role that finds it may read nothing else.
type Due struct {
	ID       string
	Tenant   tenancy.ID
	Provider string
}

// ErrUnreadableTenant reports a due subscription whose tenant column does not hold a tenant id.
// The table's domain makes it unreachable; it is a refusal rather than a row worked under a tenant
// nobody can name.
var ErrUnreadableTenant = errors.New("hub: a due subscription's tenant is not a tenant id")

// Due returns up to limit subscriptions whose renewal is due at now, across tenants, oldest due
// first. It runs as lawang_worker, which may read the id, the tenant, the provider and the renewal
// time of a subscription and nothing else (migration 00009). now is the caller's clock, never the server's.
func (s *Subscriptions) Due(ctx context.Context, now time.Time, limit int) ([]Due, error) {
	if limit <= 0 || limit > MaxListed {
		return nil, fmt.Errorf("hub: due subscriptions: the limit must be 1 to %d", MaxListed)
	}
	var out []Due
	err := s.db.RoleTx(ctx, store.RoleWorker, func(tx pgx.Tx) error {
		// G115: limit is 1 to MaxListed, checked above, so it fits an int32.
		rows, err := hubdb.New(tx).DueSubscriptions(ctx, hubdb.DueSubscriptionsParams{Now: now, MaxRows: int32(limit)}) //nolint:gosec // see above
		if err != nil {
			return err
		}
		out = make([]Due, 0, len(rows))
		for _, r := range rows {
			t, err := tenancy.Parse(r.TenantID)
			if err != nil {
				return ErrUnreadableTenant
			}
			out = append(out, Due{ID: r.ID, Tenant: t, Provider: r.Provider})
		}
		return nil
	})
	if errors.Is(err, ErrUnreadableTenant) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("hub: due subscriptions: %w", err)
	}
	return out, nil
}

// Renewing is one subscription as the renewal sweep renews it: the row without its secret, and how
// many renewals have failed in a row.
type Renewing struct {
	provider.Subscription
	Failures int
}

// ForRenewal reads one subscription of tenant t, bound to t, for the renewal sweep. A subscription
// t does not have, which includes one that was deleted since it was found due and one that belongs
// to another tenant, is ErrNoSuchSubscription.
func (s *Subscriptions) ForRenewal(ctx context.Context, t tenancy.ID, id string) (Renewing, error) {
	if _, err := tenancy.Parse(string(t)); err != nil {
		return Renewing{}, fmt.Errorf("%w: tenant: %w", ErrInvalidSubscription, err)
	}
	var row hubdb.SubscriptionForRenewalRow
	err := s.db.TenantTx(ctx, t, func(tx pgx.Tx) error {
		var err error
		row, err = hubdb.New(tx).SubscriptionForRenewal(ctx, hubdb.SubscriptionForRenewalParams{TenantID: t.String(), ID: id})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Renewing{}, ErrNoSuchSubscription
	}
	if err != nil {
		return Renewing{}, fmt.Errorf("hub: read a subscription for renewal: %w", err)
	}
	return Renewing{
		Subscription: provider.Subscription{
			ID:        row.ID,
			Tenant:    t, // the bound tenant: row-level security returns no other
			Provider:  row.Provider,
			Resource:  row.Resource,
			Workspace: row.WorkspaceID,
			External:  row.ExternalID,
			Expires:   fromOptional(row.ExpiresAt),
			RenewAt:   fromOptional(row.RenewAt),
		},
		Failures: int(row.RenewalFailures),
	}, nil
}

// Renewed writes what a renewal returned over the subscription it renewed, bound to was.Tenant,
// while the row still records the registration was names (was.External). A row that no longer does
// (deleted meanwhile, or registered again by the operator API) is left as it is and the answer is
// ErrNoSuchSubscription: the caller then deregisters whatever its renewal created.
//
// renewed must be the same subscription: the same tenant, provider and resource. Its External,
// Expires and RenewAt are written, and its Secret when it is not empty. It is held to what Register
// holds a row to, so a renewal cannot store a registration the accept path could not use.
func (s *Subscriptions) Renewed(ctx context.Context, was provider.Subscription, renewed provider.Subscription) error {
	if renewed.Tenant != was.Tenant || renewed.Provider != was.Provider || renewed.Resource != was.Resource {
		return fmt.Errorf("%w: a renewal returned another tenant's, provider's or resource's subscription", ErrInvalidSubscription)
	}
	check := renewed
	check.ID = was.ID
	check.Workspace = was.Workspace // not written: a renewal never moves a row to another workspace
	if err := validateFields(check, false); err != nil {
		return err
	}
	var n int64
	err := s.db.TenantTx(ctx, was.Tenant, func(tx pgx.Tx) error {
		var err error
		n, err = hubdb.New(tx).RecordRenewal(ctx, hubdb.RecordRenewalParams{
			ExternalID:       renewed.External,
			Secret:           renewed.Secret,
			ExpiresAt:        optionalTime(renewed.Expires),
			RenewAt:          optionalTime(renewed.RenewAt),
			TenantID:         was.Tenant.String(),
			ID:               was.ID,
			PreviousExternal: was.External,
		})
		return err
	})
	if err != nil {
		if cerr := conflict(err); cerr != nil {
			return cerr
		}
		return fmt.Errorf("hub: record a renewal: %w", err)
	}
	if n == 0 {
		return ErrNoSuchSubscription
	}
	return nil
}

// RenewalFailed counts a failed renewal of was and puts the next attempt at next, bound to
// was.Tenant, on the same condition as Renewed. A row that no longer records was is
// ErrNoSuchSubscription, and nothing needs doing about it.
func (s *Subscriptions) RenewalFailed(ctx context.Context, was provider.Subscription, next time.Time) error {
	if _, err := tenancy.Parse(string(was.Tenant)); err != nil {
		return fmt.Errorf("%w: tenant: %w", ErrInvalidSubscription, err)
	}
	var n int64
	err := s.db.TenantTx(ctx, was.Tenant, func(tx pgx.Tx) error {
		var err error
		n, err = hubdb.New(tx).RecordRenewalFailure(ctx, hubdb.RecordRenewalFailureParams{
			RenewAt:          next,
			TenantID:         was.Tenant.String(),
			ID:               was.ID,
			PreviousExternal: was.External,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("hub: record a failed renewal: %w", err)
	}
	if n == 0 {
		return ErrNoSuchSubscription
	}
	return nil
}
