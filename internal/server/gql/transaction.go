package gql

import (
	"context"
	"errors"
	"strings"
	"sync"

	"entgo.io/contrib/entgql"
	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
)

type txRequiredContextKey struct{}

// skipMutationTransactionFields lists root mutation fields that manage their
// own transactions (or execute long-running external I/O) and must not run
// inside the outer request transaction.
var skipMutationTransactionFields = map[string]bool{
	"interruptRequest":                true,
	"terminateRequestSession":         true,
	"testChannel":                     true,
	"testChannelAPIKeys":              true,
	"testChannelAPIKey":               true,
	"bulkImportChannels":              true,
	"refreshChannelUpstreams":         true,
	"refreshAssignedChannelUpstreams": true,
	"verifyChannelUpstreamAccount":    true,
	"saveChannelUpstreamAccount":      true,
	"probeChannelAddress":             true,
	"detectChannelEndpoints":          true,
	"saveAPIKeyBudget":                true,
	"resetAPIKeyBudget":               true,
	"applyKeyManagement":              true,
	"startCleanupTask":                true,
	"setCleanupTaskPaused":            true,
	"triggerGcCleanup":                true,
}

func classifyMutationTransaction(oc *graphql.OperationContext) (skip bool, conflictErr *gqlerror.Error) {
	if oc == nil || oc.Operation == nil || oc.Operation.Operation != ast.Mutation {
		return true, nil
	}
	fields := graphql.CollectFields(oc, oc.Operation.SelectionSet, []string{"Mutation"})
	var hasSkipField, hasTxField bool
	for _, field := range fields {
		if strings.HasPrefix(field.Name, "__") {
			continue
		}
		if skipMutationTransactionFields[field.Name] {
			hasSkipField = true
		} else {
			hasTxField = true
		}
	}
	if hasSkipField && hasTxField {
		return true, &gqlerror.Error{
			Message: "cannot combine non-transactional and transactional mutations in the same operation",
			Extensions: map[string]any{
				"code": xerrors.ErrCodeInvalidInput,
			},
		}
	}
	if hasSkipField || !hasTxField {
		return true, nil
	}
	return false, nil
}

// transactioner manages outer request transactions using gqlgen's native
// OperationInterceptor + ResponseInterceptor pipeline. Because InterceptOperation
// runs strictly after variable validation and stores the decision on the request
// context, there is no shared mutable map, no memory leak when upstream
// AroundOperations short-circuit, and no CollectFields panic on DispatchError.
type transactioner struct {
	txOpener entgql.TxOpener
}

func newTransactioner(opener entgql.TxOpener) transactioner {
	return transactioner{txOpener: opener}
}

var _ interface {
	graphql.HandlerExtension
	graphql.OperationInterceptor
	graphql.ResponseInterceptor
} = transactioner{}

func (transactioner) ExtensionName() string {
	return "EntGQLTransactioner"
}

func (t transactioner) Validate(graphql.ExecutableSchema) error {
	if t.txOpener == nil {
		return errors.New("entgql: tx opener is nil")
	}
	return nil
}

func (t transactioner) InterceptOperation(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
	if !graphql.HasOperationContext(ctx) {
		return next(ctx)
	}
	oc := graphql.GetOperationContext(ctx)
	skip, conflictErr := classifyMutationTransaction(oc)
	if conflictErr != nil {
		return graphql.OneShot(&graphql.Response{Errors: gqlerror.List{conflictErr}})
	}
	if !skip {
		previous := oc.ResolverMiddleware
		var mu sync.Mutex
		oc.ResolverMiddleware = func(ctx context.Context, next graphql.Resolver) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			return previous(ctx, next)
		}
		ctx = context.WithValue(ctx, txRequiredContextKey{}, true)
	}
	return next(ctx)
}

func (t transactioner) InterceptResponse(ctx context.Context, next graphql.ResponseHandler) *graphql.Response {
	required, _ := ctx.Value(txRequiredContextKey{}).(bool)
	if !required {
		return next(ctx)
	}
	txCtx, tx, err := t.txOpener.OpenTx(ctx)
	if err != nil {
		log.Error(ctx, "failed to open graphql request transaction", log.Cause(err))
		return graphql.ErrorResponse(ctx, "failed to start transaction")
	}
	ctx = txCtx

	defer func() {
		if r := recover(); r != nil {
			_ = tx.Rollback()
			panic(r)
		}
	}()
	rsp := next(ctx)
	if len(rsp.Errors) > 0 {
		_ = tx.Rollback()
		return &graphql.Response{Errors: rsp.Errors}
	}
	if err := tx.Commit(); err != nil {
		log.Error(ctx, "failed to commit graphql request transaction", log.Cause(err))
		return graphql.ErrorResponse(ctx, "failed to commit transaction")
	}
	return rsp
}
