package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/gablooge/lawang/internal/config"
	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/tenancy"
)

// operatorCommand is "lawang operator issue <tenant>" and "lawang operator revoke <tenant>": the
// operator credentials of the /v1 API, issued and revoked against the database directly, because
// a credential is what the API itself would ask for.
//
// issue prints the new token on stdout and nothing else, once; it is stored nowhere but as a hash.
// revoke removes every credential the tenant holds. Neither prints the tenant id back: like every
// argument, it is not repeated into a log.
func operatorCommand(action, tenant string, stdout io.Writer) func(context.Context, config.Config, *slog.Logger) error {
	return func(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
		db, err := store.Open(ctx, cfg.DatabaseURL)
		if err != nil {
			return err
		}
		defer db.Close()
		switch action {
		case "issue":
			token, err := operator.IssueCredential(ctx, db, tenant)
			if err != nil {
				return tenantError(err)
			}
			fmt.Fprintln(stdout, token)
			logger.Info("operator credential issued")
		case "revoke":
			n, err := operator.RevokeCredentials(ctx, db, tenant)
			if err != nil {
				return tenantError(err)
			}
			logger.Info("operator credentials revoked", "count", n)
		}
		return nil
	}
}

// tenantError says what is wrong with a tenant argument without repeating it.
func tenantError(err error) error {
	if errors.Is(err, tenancy.ErrInvalidID) {
		return errors.New("the tenant id is not one: 1 to 64 characters of A-Z, a-z, 0-9, underscore and hyphen")
	}
	return err
}
