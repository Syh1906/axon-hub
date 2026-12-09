package gql

import (
	"context"
	"fmt"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
)

func (r *Resolver) replyRuleScope(ctx context.Context, id *objects.GUID, write bool) (int, error) {
	allowed := []scopes.ScopeSlug{scopes.ScopeWriteSettings}
	if id != nil {
		allowed = []scopes.ScopeSlug{scopes.ScopeWriteChannels}
	}
	if !write {
		if id == nil {
			allowed = append(allowed, scopes.ScopeReadSettings)
		}
		allowed = append(allowed, scopes.ScopeReadChannels, scopes.ScopeWriteChannels)
	}
	granted := false
	for _, scope := range allowed {
		if authz.HasScope(ctx, scope) && hasProtocolSystemScope(ctx, scope) {
			granted = true
			break
		}
	}
	if !granted {
		return 0, fmt.Errorf("system permission required for reply rules")
	}
	if id == nil {
		return 0, nil
	}
	if id.ID <= 0 || id.Type != ent.TypeChannel {
		return 0, fmt.Errorf("invalid channel ID")
	}
	_, err := r.client.Channel.Query().Where(channel.IDEQ(id.ID)).Select(channel.FieldID).Only(ctx)
	return id.ID, err
}
