package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/gablooge/lawang/internal/appversion"
	"github.com/gablooge/lawang/internal/config"
	"github.com/gablooge/lawang/internal/pipeline"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenantsink"
	"github.com/gablooge/lawang/internal/vault"
	"github.com/gablooge/lawang/internal/worker"
)

// runWorker is the worker role: the drain (architecture 3.2), claiming outbox rows across tenants
// and carrying each to its tenant's sink, and beside it the renewal sweep (B19, ADR 20), until ctx
// is cancelled, and then letting what is in flight finish (internal/worker, Drain.Run and
// Sweeper.Run). The two are independent goroutines, so a slow renewal never holds up a delivery.
// The other maintenance sweeps of architecture section 2 (reconciliation, access sync, retention)
// are later items and are not run here.
//
// The renewal sweep runs in every worker replica and on one of them at a time: each ticks, and
// the one that takes the sweep's advisory lock renews what is due (store.WithSweepLock).
//
// Each tenant's sink is the one its operator configured through PUT /v1/sink, read from the vault
// on every delivery (internal/tenantsink, ADR 18). A tenant with none has its rows halted, not
// dead-lettered, so configuring one later delivers them.
//
// Like serve, everything that can refuse to start does so before the first claim: the database
// and its preflight, the vault and its key, the provider registry and the drain's options.
func runWorker(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	// ClickUp is always served, and its renewal (B19) updates every webhook to point at the public
	// URL once a day: with none, every recheck would fail and a deleted webhook would never come
	// back, and with another value than serve's, the recheck would repoint the webhooks there. The
	// first can be refused here; the second only documented (LAWANG_PUBLIC_BASE_URL).
	if cfg.PublicBaseURL == "" {
		return errors.New("LAWANG_PUBLIC_BASE_URL: required by the worker, whose renewal sweep points every ClickUp webhook at it; set it to serve's value")
	}
	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()

	// The same local vault, under the same key, as serve: a credential serve sealed when an
	// operator connected a provider or configured a sink is opened here.
	v, err := vault.NewLocal(db, vault.LocalOptions{Key: cfg.VaultKey.Bytes()})
	if err != nil {
		return err
	}
	reg, err := newRegistry(cfg, v, logger)
	if err != nil {
		return err
	}
	pl, err := pipeline.New(reg, pipeline.Options{})
	if err != nil {
		return err
	}
	sinks, err := tenantsink.New(tenantsink.Options{Vault: v, Insecure: cfg.InsecureSinks})
	if err != nil {
		return err
	}
	drain, err := worker.NewDrain(db, pl, sinks, worker.Options{Logger: logger})
	if err != nil {
		return err
	}
	renewal, err := worker.NewRenewal(db, reg, worker.RenewalOptions{Logger: logger})
	if err != nil {
		return err
	}
	sweeper, err := worker.NewSweeper(db, "renewal", store.SweepRenewal, renewal.Pass, worker.SweepOptions{Logger: logger})
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = sweeper.Run(ctx) // it logs its start and its stop, and returns nil once ctx is done
	})
	logger.Info("draining", "version", appversion.String())
	err = drain.Run(ctx)
	wg.Wait()
	if err != nil {
		return err
	}
	logger.Info("drain stopped")
	return nil
}

// newRegistry is every provider this binary serves, built once for serve and once for the worker
// from the one list, so that a delivery serve accepted under a provider key is one the worker can
// hydrate and normalize.
//
// It is also where both roles announce the two insecure switches (newClickUp the provider one,
// this the sink one), because it is the one function both of them run and the wiring test runs
// too: serve stores sink endpoints and the worker delivers to them, so each says so at start.
//
// Slack is in the list only when LAWANG_SLACK_SIGNING_SECRET is set (ADR 20). Without the one
// app's signing secret no Slack workspace can be registered and no challenge can be checked, so a
// deployment that has not configured a Slack app does not serve /ingress/slack at all.
func newRegistry(cfg config.Config, v vault.Vault, logger *slog.Logger) (*provider.Registry, error) {
	warnInsecureSinks(cfg, logger)
	cu, err := newClickUp(cfg, v, logger)
	if err != nil {
		return nil, err
	}
	providers := []provider.Provider{cu}
	if cfg.SlackSigningSecret != "" {
		sl, err := slack.New(slack.Options{Tokens: slack.VaultTokens(v), SigningSecret: []byte(cfg.SlackSigningSecret)})
		if err != nil {
			return nil, err
		}
		providers = append(providers, sl)
	}
	return provider.NewRegistry(providers...)
}

// warnInsecureSinks logs, once at start, that LAWANG_INSECURE_SINKS is set: records and sink
// tokens may then travel in clear text, and this line is the operator's only trace of it.
func warnInsecureSinks(cfg config.Config, logger *slog.Logger) {
	if cfg.InsecureSinks {
		logger.Warn("LAWANG_INSECURE_SINKS is true: a tenant's sink endpoint may be plain http, and its records and token are sent over it unencrypted")
	}
}
