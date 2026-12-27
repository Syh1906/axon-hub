package scopes

import (
	"context"

	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/privacy"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
)

// UserProjectScopeReadRequestsRule grants readers access to all records in their authorized project.
// Personal credentials retain their authentication semantics; management reads
// use the project permission rather than credential ownership.
func UserProjectScopeReadRequestsRule(requiredScope ScopeSlug) privacy.QueryRule {
	return UserProjectScopeReadRule(requiredScope)
}

// RequestExecutionParentRule checks the denormalized project against the
// parent before the request policy can grant access to an execution.
func RequestExecutionParentRule() privacy.QueryRule {
	return privacy.RequestExecutionQueryRuleFunc(func(_ context.Context, q *ent.RequestExecutionQuery) error {
		q.Where(func(s *sql.Selector) {
			parent := sql.Table(request.Table).As("parent_request")
			match := sql.Dialect(s.Dialect()).Select(parent.C(request.FieldID)).From(parent).Where(sql.And(
				sql.ColumnsEQ(parent.C(request.FieldID), s.C(requestexecution.FieldRequestID)),
				sql.ColumnsEQ(parent.C(request.FieldProjectID), s.C(requestexecution.FieldProjectID)),
			))
			s.Where(sql.Exists(match))
		})
		return privacy.Skip
	})
}
