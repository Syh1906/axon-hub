package biz

import (
	"context"
	"database/sql"
	"errors"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
)

type authoritativeUserContextKey struct{}

// resolveAuthoritativeUser refreshes the authenticated activated user from the
// primary DB once per operation so stale JWT UserCache entries cannot grant or
// deny owner/role privileges after an OIDC or admin update. Delegated plugin
// principals recompute their restricted DelegatedUserView against fresh roles
// while never restoring owner flags or exceeding approved plugin grants.
func (a *AbstractService) resolveAuthoritativeUser(ctx context.Context) (context.Context, *ent.User, error) {
	cached, ok := contexts.GetUser(ctx)
	if !ok || cached == nil || cached.ID <= 0 {
		return ctx, cached, nil
	}
	if resolvedID, ok := ctx.Value(authoritativeUserContextKey{}).(int); ok && resolvedID == cached.ID {
		return ctx, cached, nil
	}
	db := a.entFromContext(ctx)
	fresh, err := authz.RunAsHost(ctx, db, "authoritative-user-lookup", func(hostCtx context.Context) (*ent.User, error) {
		readCtx := contexts.WithPrimaryRead(hostCtx)
		return db.User.Query().
			Where(user.IDEQ(cached.ID), user.StatusEQ(user.StatusActivated)).
			WithRoles().
			WithProjectUsers().
			Only(readCtx)
	})
	if err != nil {
		if ent.IsNotFound(err) {
			return ctx, nil, xerrors.NewCodedErrorWithExtensions(
				xerrors.ErrCodeForbidden,
				"authenticated user is no longer active",
				map[string]any{"resource": "project_scope"},
			)
		}
		return ctx, nil, err
	}
	if p, ok := authz.GetPrincipal(ctx); ok && p.Type == authz.PrincipalTypePlugin {
		next, delegated := authz.RefreshDelegatedPluginUser(ctx, fresh)
		if delegated == nil {
			return ctx, nil, xerrors.NewCodedErrorWithExtensions(
				xerrors.ErrCodeForbidden,
				"delegated plugin identity is no longer valid",
				map[string]any{"resource": "project_scope"},
			)
		}
		return context.WithValue(next, authoritativeUserContextKey{}, fresh.ID), delegated, nil
	}
	// Clone the request container before setting User to avoid data races on
	// concurrent GraphQL query aliases sharing the same outer contextContainer.
	ctx = contexts.WithIsolatedUser(ctx, fresh)
	return context.WithValue(ctx, authoritativeUserContextKey{}, fresh.ID), fresh, nil
}

type AbstractService struct {
	db *ent.Client
}

// entFromContext returns the Ent client from context if it exists (e.g., in a transaction),
// otherwise returns the default database client.
//
// Note: This method is primarily used for transaction support, NOT for privacy checks.
// Ent's privacy policy is evaluated through the context passed to query/mutation methods,
// regardless of which client is used. Privacy rules check context values like user and project ID
// to enforce access control.
func (a *AbstractService) entFromContext(ctx context.Context) *ent.Client {
	db := ent.FromContext(ctx)
	if db != nil {
		return db
	}

	return a.db
}

func (a *AbstractService) RunInTransaction(ctx context.Context, fn func(context.Context) error) (err error) {
	return a.runInTransaction(ctx, nil, fn)
}

func (a *AbstractService) runInTransaction(ctx context.Context, opts *sql.TxOptions, fn func(context.Context) error) (err error) {
	if tx := ent.TxFromContext(ctx); tx != nil {
		txClient := tx.Client()
		txCtx := ent.NewContext(ctx, txClient)

		return fn(txCtx)
	}

	db := a.entFromContext(ctx)

	var tx *ent.Tx
	if opts == nil {
		tx, err = db.Tx(ctx)
	} else {
		tx, err = db.BeginTx(ctx, opts)
	}
	if err != nil {
		// If the client is already transactional (e.g., from tx.Client()),
		// just run the function with the existing transactional client.
		if errors.Is(err, ent.ErrTxStarted) {
			return fn(ent.NewContext(ctx, db))
		}

		return err
	}

	committed := false

	defer func() {
		if r := recover(); r != nil {
			_ = tx.Rollback()

			panic(r)
		}

		if !committed {
			_ = tx.Rollback()
		}
	}()

	txClient := tx.Client()
	txCtx := ent.NewTxContext(ctx, tx)
	txCtx = ent.NewContext(txCtx, txClient)

	if err := fn(txCtx); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	committed = true

	return nil
}
