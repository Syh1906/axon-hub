package scopes_test

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/privacy"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/scopes"
)

func TestUserProjectScopeReadRequestsRulePreservesProjectAudit(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:request_user_isolation?mode=memory&_fk=0")
	t.Cleanup(func() { client.Close() })

	const projectID = 100
	setupCtx := authz.WithTestBypass(ent.NewContext(context.Background(), client))

	creatorRequest, err := client.Request.Create().
		SetProjectID(projectID).
		SetUserID(1).
		SetSource(request.SourcePlayground).
		SetModelID("playground-owner-model").
		SetRequestBody([]byte(`{}`)).
		SetStatus(request.StatusCompleted).
		SetStream(false).
		Save(setupCtx)
	require.NoError(t, err)

	otherRequest, err := client.Request.Create().
		SetProjectID(projectID).
		SetUserID(2).
		SetSource(request.SourcePlayground).
		SetModelID("playground-other-model").
		SetRequestBody([]byte(`{}`)).
		SetStatus(request.StatusCompleted).
		SetStream(false).
		Save(setupCtx)
	require.NoError(t, err)

	legacyRequest, err := client.Request.Create().
		SetProjectID(projectID).
		SetSource(request.SourcePlayground).
		SetModelID("legacy-playground-model").
		SetRequestBody([]byte(`{}`)).
		SetStatus(request.StatusCompleted).
		SetStream(false).
		Save(setupCtx)
	require.NoError(t, err)

	apiRequest, err := client.Request.Create().
		SetProjectID(projectID).
		SetSource(request.SourceAPI).
		SetModelID("api-model").
		SetRequestBody([]byte(`{}`)).
		SetStatus(request.StatusCompleted).
		SetStream(false).
		Save(setupCtx)
	require.NoError(t, err)

	for _, req := range []*ent.Request{creatorRequest, otherRequest, legacyRequest, apiRequest} {
		_, err = client.UsageLog.Create().
			SetRequestID(req.ID).
			SetProjectID(projectID).
			SetModelID(req.ModelID).
			SetSource(usagelog.Source(req.Source)).
			Save(setupCtx)
		require.NoError(t, err)
	}

	tests := []struct {
		name       string
		user       *ent.User
		requestIDs []int
		usageCount int
	}{
		{
			name: "project reader sees all project requests",
			user: projectRequestUser(1, projectID, false, nil),
			requestIDs: []int{
				creatorRequest.ID,
				otherRequest.ID,
				legacyRequest.ID,
				apiRequest.ID,
			},
			usageCount: 4,
		},
		{
			name: "another project reader shares the same audit scope",
			user: projectRequestUser(2, projectID, false, nil),
			requestIDs: []int{
				creatorRequest.ID,
				otherRequest.ID,
				legacyRequest.ID,
				apiRequest.ID,
			},
			usageCount: 4,
		},
		{
			name: "project owner can audit all requests including legacy playground requests",
			user: projectRequestUser(3, projectID, true, nil),
			requestIDs: []int{
				creatorRequest.ID,
				otherRequest.ID,
				legacyRequest.ID,
				apiRequest.ID,
			},
			usageCount: 4,
		},
		{
			name: "system scoped user can audit all requests in the selected project",
			user: projectRequestUser(4, projectID, false, []string{string(scopes.ScopeReadRequests)}),
			requestIDs: []int{
				creatorRequest.ID,
				otherRequest.ID,
				legacyRequest.ID,
				apiRequest.ID,
			},
			usageCount: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := ent.NewContext(
				contexts.WithProjectID(contexts.WithUser(context.Background(), tt.user), projectID),
				client,
			)

			requests, err := client.Request.Query().All(ctx)
			require.NoError(t, err)
			require.Equal(t, tt.requestIDs, sortedRequestIDs(requests))

			usageCount, err := client.UsageLog.Query().Count(ctx)
			require.NoError(t, err)
			require.Equal(t, tt.usageCount, usageCount)
		})
	}

	ctx := ent.NewContext(
		contexts.WithProjectID(contexts.WithUser(context.Background(), projectRequestUser(2, projectID, false, nil)), projectID),
		client,
	)
	_, err = client.Request.Get(ctx, creatorRequest.ID)
	require.NoError(t, err)
	otherProject := contexts.WithProjectID(contexts.WithUser(context.Background(), projectRequestUser(2, projectID+1, false, nil)), projectID+1)
	_, err = client.Request.Get(ent.NewContext(otherProject, client), creatorRequest.ID)
	require.True(t, ent.IsNotFound(err))
}

func TestRequestExecutionProjectAccess(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	seed := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	project := db.Project.Create().SetName("current").SaveX(seed)
	other := db.Project.Create().SetName("other").SaveX(seed)
	addRequest := func(projectID int) *ent.Request {
		return db.Request.Create().SetProjectID(projectID).SetUserID(2).SetSource(request.SourcePlayground).
			SetModelID("test").SetStatus("completed").SetRequestBody([]byte("{}")).SaveX(seed)
	}
	addExecution := func(projectID, requestID int) *ent.RequestExecution {
		return db.RequestExecution.Create().SetProjectID(projectID).SetRequestID(requestID).
			SetModelID("test").SetStatus("completed").SetRequestBody([]byte("{}")).SaveX(seed)
	}
	own, outside := addRequest(project.ID), addRequest(other.ID)
	visible := addExecution(project.ID, own.ID)
	addExecution(other.ID, outside.ID)
	// A denormalized project ID must not admit an execution from a different parent.
	addExecution(project.ID, outside.ID)
	addExecution(other.ID, own.ID)
	addExecution(project.ID, outside.ID+1) // No parent request.

	userCtx := func(user *ent.User) context.Context {
		ctx := contexts.WithUser(authz.NewUserContext(t.Context(), user.ID), user)
		return contexts.WithProjectID(ctx, project.ID)
	}
	keyCtx := func(kind apikey.Type, permissions ...string) context.Context {
		key := &ent.APIKey{ID: 1, Type: kind, ProjectID: project.ID, Scopes: permissions}
		return contexts.WithAPIKey(authz.NewAPIKeyContext(t.Context(), key.ID, key.ProjectID), key)
	}
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		allowed bool
	}{
		{"project reader", userCtx(projectRequestUser(1, project.ID, false, nil)), true},
		{"project owner", userCtx(&ent.User{ID: 1, Edges: ent.UserEdges{
			ProjectUsers: []*ent.UserProject{{ProjectID: project.ID, IsOwner: true}},
		}}), true},
		{"system reader in selected project", userCtx(&ent.User{ID: 1, Scopes: []string{"read_requests"}}), true},
		{"other project reader", userCtx(projectRequestUser(1, other.ID, false, nil)), false},
		{"user without scope", userCtx(&ent.User{ID: 1}), false},
		{"read-only service account", keyCtx(apikey.TypeServiceAccount, "read_requests"), true},
		{"service account without scope", keyCtx(apikey.TypeServiceAccount), false},
		{"personal key without inference grant", keyCtx(apikey.TypePersonal, "read_requests"), false},
		{"personal inference key", keyCtx(apikey.TypePersonal, "write_requests"), true},
		{"inference key", keyCtx(apikey.TypeUser, "write_requests"), true},
		{"anonymous", t.Context(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ent.NewContext(tc.ctx, db)
			requests, requestErr := db.Request.Query().IDs(ctx)
			executions, executionErr := db.RequestExecution.Query().IDs(ctx)
			related, relatedErr := own.QueryExecutions().IDs(ctx)
			if !tc.allowed {
				for _, err := range []error{requestErr, executionErr, relatedErr} {
					require.ErrorIs(t, err, privacy.Deny)
				}
				return
			}
			require.NoError(t, requestErr)
			require.NoError(t, executionErr)
			require.NoError(t, relatedErr)
			require.Equal(t, []int{own.ID}, requests)
			require.Equal(t, []int{visible.ID}, executions)
			require.Equal(t, executions, related)
		})
	}
}

func projectRequestUser(id, projectID int, isOwner bool, systemScopes []string) *ent.User {
	return &ent.User{
		ID:     id,
		Scopes: systemScopes,
		Edges: ent.UserEdges{
			ProjectUsers: []*ent.UserProject{{
				ProjectID: projectID,
				IsOwner:   isOwner,
				Scopes:    []string{string(scopes.ScopeReadRequests)},
			}},
		},
	}
}

func sortedRequestIDs(requests []*ent.Request) []int {
	ids := make([]int, len(requests))
	for i, req := range requests {
		ids[i] = req.ID
	}
	sort.Ints(ids)
	return ids
}
