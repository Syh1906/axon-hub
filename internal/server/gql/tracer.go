package gql

import (
	"context"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"
	"go.uber.org/zap"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/tracing"
)

// sensitiveVariableKeys are variable paths whose values must never reach the
// debug log. Matching is case-insensitive on the final key segment; nested
// maps and slices are walked.
var sensitiveVariableKeys = map[string]struct{}{
	"authcookie":   {},
	"apikey":       {},
	"credentials":  {},
	"accesstoken":  {},
	"refreshtoken": {},
	"password":     {},
	"secret":       {},
}

func redactSensitiveVariables(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			if _, ok := sensitiveVariableKeys[strings.ToLower(k)]; ok {
				out[k] = "<redacted>"
			} else {
				out[k] = redactSensitiveVariables(item)
			}
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = redactSensitiveVariables(item)
		}
		return out
	default:
		return v
	}
}

type loggingTracer struct{}

var _ interface {
	graphql.HandlerExtension
	graphql.ResponseInterceptor
} = &loggingTracer{}

func (t *loggingTracer) ExtensionName() string {
	return "logging_tracer"
}

func (t *loggingTracer) Validate(schema graphql.ExecutableSchema) error {
	return nil
}

func (t *loggingTracer) InterceptResponse(ctx context.Context, next graphql.ResponseHandler) *graphql.Response {
	var rankingStarted time.Time
	if graphql.HasOperationContext(ctx) {
		opCtx := graphql.GetOperationContext(ctx)
		ctx = tracing.WithOperationName(ctx, opCtx.OperationName)

		if log.DebugEnabled(ctx) {
			// Walk AST selections (including fragments) without calling graphql.CollectFields,
			// because InterceptResponse also runs on variable-validation DispatchError
			// where missing/non-boolean directive variables would panic CollectFields.
			if opCtx.Operation != nil && selectsFieldInAST(opCtx.Doc, opCtx.Operation.SelectionSet, "consumptionRankedPage", map[string]bool{}) {
				rankingStarted = time.Now()
			}
			fields := []zap.Field{zap.String("operation", opCtx.OperationName)}
			// Rankings can contain raw key names or account email in the search filter.
			if rankingStarted.IsZero() {
				fields = append(fields, zap.Any("variables", redactSensitiveVariables(opCtx.Variables)))
			}
			log.Debug(ctx, "received graphql request", fields...)
		}
	}

	resp := next(ctx)
	if !rankingStarted.IsZero() && resp != nil {
		log.Debug(ctx, "encoded consumption ranked page", zap.Duration("resolve_and_encode", time.Since(rankingStarted)), zap.Int("data_bytes", len(resp.Data)))
	}
	recordRequestErrors(ctx, resp)

	// Capture GraphQL errors to context for access logging
	if resp != nil && len(resp.Errors) > 0 {
		for _, gqlErr := range resp.Errors {
			contexts.AddError(ctx, gqlErr)
		}
	}

	return resp
}

func selectsFieldInAST(doc *ast.QueryDocument, set ast.SelectionSet, target string, visited map[string]bool) bool {
	for _, sel := range set {
		switch s := sel.(type) {
		case *ast.Field:
			if s.Name == target {
				return true
			}
		case *ast.InlineFragment:
			if selectsFieldInAST(doc, s.SelectionSet, target, visited) {
				return true
			}
		case *ast.FragmentSpread:
			if doc == nil || visited[s.Name] {
				continue
			}
			visited[s.Name] = true
			if frag := doc.Fragments.ForName(s.Name); frag != nil {
				if selectsFieldInAST(doc, frag.SelectionSet, target, visited) {
					return true
				}
			}
		}
	}
	return false
}
