package gql

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/99designs/gqlgen/graphql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz"
)

type requestControlCacheKey struct{}

type requestControlResult struct {
	state *biz.RequestControls
}

func withRequestControlCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, requestControlCacheKey{}, &sync.Map{})
}

// Fetch the visible records' routing identities together. Read-only viewers
// never trigger the additional metadata query or binding-cache reads.
func (r *Resolver) primeRequestControls(ctx context.Context, records []*ent.Request) {
	cache, ok := ctx.Value(requestControlCacheKey{}).(*sync.Map)
	if !ok || len(records) == 0 {
		return
	}
	project, scoped := contexts.GetProjectID(ctx)
	if scoped && !authz.HasScope(ctx, scopes.ScopeWriteRequests) {
		return
	}
	fields := graphql.CollectFieldsCtx(ctx, []string{"Node", "Request", "RequestConnection"})
	op := graphql.GetOperationContext(ctx)
	fields = requestLogFields(op, requestLogFields(op, fields, "edges"), "node")
	if !slices.ContainsFunc(fields, func(f graphql.CollectedField) bool { return f.Name == "controls" }) {
		return
	}
	groups := map[int][]int{}
	for _, req := range records {
		if !scoped || project == req.ProjectID {
			groups[req.ProjectID] = append(groups[req.ProjectID], req.ID)
		}
	}
	for projectID, ids := range groups {
		groupCtx := ctx
		if !scoped {
			groupCtx = contexts.WithProjectID(contexts.ForkRequest(ctx), projectID)
			if !authz.HasScope(groupCtx, scopes.ScopeWriteRequests) {
				for _, id := range ids {
					cache.Store(id, requestControlResult{})
				}
				continue
			}
		}
		states, err := r.requestService.RequestControlStates(groupCtx, projectID, ids)
		if err != nil {
			log.Warn(ctx, "Cannot load request controls", log.Int("project_id", projectID), log.Cause(err))
		}
		for _, id := range ids {
			cache.Store(id, requestControlResult{states[id]})
		}
	}
}

func (r *Resolver) requestControls(ctx context.Context, req *ent.Request) (*biz.RequestControls, error) {
	project, scoped := contexts.GetProjectID(ctx)
	if scoped && project != req.ProjectID {
		return nil, nil
	}
	if cache, ok := ctx.Value(requestControlCacheKey{}).(*sync.Map); ok {
		value, _ := cache.Load(req.ID)
		if row, found := value.(requestControlResult); found {
			return row.state, nil
		}
	}
	if !scoped {
		ctx = contexts.WithProjectID(contexts.ForkRequest(ctx), req.ProjectID)
	}
	if !authz.HasScope(ctx, scopes.ScopeWriteRequests) {
		return nil, nil
	}
	rows, err := r.requestService.RequestControlStates(ctx, req.ProjectID, []int{req.ID})
	if err != nil {
		log.Warn(ctx, "Cannot load request controls", log.Int("request_id", req.ID), log.Cause(err))
	}
	return rows[req.ID], nil
}

func (r *Resolver) authorizeRequestControl(ctx context.Context, id objects.GUID) (int, error) {
	projectID, ok := contexts.GetProjectID(ctx)
	if !ok || id.Type != ent.TypeRequest {
		return 0, errors.New("request and project are required")
	}
	if err := authz.RequireScope(ctx, scopes.ScopeWriteRequests); err != nil {
		return 0, err
	}
	_, err := r.client.Request.Query().Where(request.IDEQ(id.ID), request.ProjectIDEQ(projectID)).OnlyID(ctx)
	return projectID, err
}
