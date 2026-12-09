package gql

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
)

func TestReplyRuleScopes(t *testing.T) {
	r := &Resolver{}
	user := &ent.User{ID: 1, Scopes: []string{string(scopes.ScopeWriteChannels)}}
	ctx := contexts.WithUser(authz.NewUserContext(t.Context(), 1), user)
	_, err := r.replyRuleScope(ctx, nil, false)
	require.NoError(t, err)
	_, err = r.replyRuleScope(ctx, nil, true)
	require.Error(t, err)
	projectUser := &ent.User{ID: 2}
	projectUser.Edges.ProjectUsers = []*ent.UserProject{{ProjectID: 3, IsOwner: true}}
	ctx = contexts.WithProjectID(contexts.WithUser(authz.NewUserContext(t.Context(), 2), projectUser), 3)
	_, err = r.replyRuleScope(ctx, &objects.GUID{Type: ent.TypeChannel, ID: 1}, true)
	require.Error(t, err)
	ctx = contexts.WithUser(authz.NewAPIKeyContext(t.Context(), 1, 3), &ent.User{ID: 1, IsOwner: true})
	ctx = contexts.WithAPIKey(ctx, &ent.APIKey{ID: 1})
	_, err = r.replyRuleScope(ctx, nil, false)
	require.Error(t, err)
}
