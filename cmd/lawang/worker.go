package main

import (
	"context"
	"log/slog"

	"github.com/gablooge/lawang/internal/appversion"
	"github.com/gablooge/lawang/internal/config"
	"github.com/gablooge/lawang/internal/pipeline"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenantsink"
	"github.com/gablooge/lawang/internal/vault"
	"github.com/gablooge/lawang/internal/worker"
)

// runWorker is the worker role: the drain (architecture 3.2), claiming outbox rows across tenants
// and carrying each to its tenant's sink, until ctx is cancelled, and then letting what is in
// flight finish (internal/worker, Drain.Run). The maintenance sweeps of architecture section 2
// (renewal, reconciliation, access sync, retention) are later items and are not run here.
//
// Each tenant's sink is the one its operator configured through PUT /v1/sink, read from the vault
// on every delivery (internal/tenantsink, ADR 18). A tenant with none has its rows halted, not
// dead-lettered, so configuring one later delivers them.
//
// Like serve, everything that can refuse to start does so before the first claim: the database
// and its preflight, the vault and its key, the provider registry and the drain's options.
func runWorker(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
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
	logger.Info("draining", "version", appversion.String())
	if err := drain.Run(ctx); err != nil {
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
func newRegistry(cfg config.Config, v vault.Vault, logger *slog.Logger) (*provider.Registry, error) {
	warnInsecureSinks(cfg, logger)
	cu, err := newClickUp(cfg, v, logger)
	if err != nil {
		return nil, err
	}
	return provider.NewRegistry(cu)
}

// warnInsecureSinks logs, once at start, that LAWANG_INSECURE_SINKS is set: records and sink
// tokens may then travel in clear text, and this line is the operator's only trace of it.
func warnInsecureSinks(cfg config.Config, logger *slog.Logger) {
	if cfg.InsecureSinks {
		logger.Warn("LAWANG_INSECURE_SINKS is true: a tenant's sink endpoint may be plain http, and its records and token are sent over it unencrypted")
	}
}
