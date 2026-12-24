package gql

import (
	"context"
	"errors"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/plugin"
)

func (r *Resolver) editablePluginGroups(ctx context.Context, id, action, revision string) (plugin.GroupAction, error) {
	if _, err := loggedInPluginUser(ctx); err != nil {
		return plugin.GroupAction{}, err
	}
	project, err := r.apiKeyService.EditableGroupProject(contexts.WithPrimaryRead(ctx))
	if err != nil {
		return plugin.GroupAction{}, xerrors.NewCodedError("GROUP_ACCESS_UNAVAILABLE", "cannot verify group editing access").WithCause(err)
	}
	return plugin.GroupAction{ProjectID: project, PluginID: id, Key: action, Revision: revision}, nil
}

func (r *Resolver) pluginGroupSummary(ctx context.Context, groupRef int) (objects.JSONRawMessage, error) {
	if _, err := loggedInPluginUser(ctx); err != nil {
		return nil, err
	}
	if groupRef <= 0 || r.pluginManager.GroupCatalogRevision(objects.GroupSummarySlot) == "" {
		return nil, nil
	}
	result, err := r.apiKeyService.ManagedGroupMonth(ctx, r.consumptionService, groupRef)
	if err != nil {
		return nil, err
	}
	return r.pluginManager.GroupReportJSON(ctx, objects.GroupSummarySlot, result), nil
}

func (r *Resolver) pluginUIEntries(ctx context.Context) (*plugin.UIEntries, error) {
	if _, err := loggedInPluginUser(ctx); err != nil {
		return nil, err
	}
	manager, err := r.pluginManagerOrErr()
	if err != nil {
		return nil, err
	}
	return manager.UIEntries(), nil
}

func (r *Resolver) createPluginUISession(ctx context.Context, pluginID, entry string, groupAction *plugin.GroupAction) (*plugin.UISession, error) {
	user, err := loggedInPluginUser(ctx)
	if err != nil {
		return nil, err
	}
	// Owner or write_plugins, from the caller before the plugin endpoint's downgrade.
	canWriteKV := callerCanWritePluginKV(ctx)
	manager, err := r.pluginManagerOrErr()
	if err != nil {
		return nil, err
	}
	if r.systemService == nil {
		return nil, errors.New("plugin ui secret is unavailable")
	}
	secret, err := authz.RunWithSystemBypass(ctx, "plugin-ui-secret", func(ctx context.Context) (string, error) {
		return r.systemService.SecretKey(ctx)
	})
	if err != nil || secret == "" {
		return nil, errors.New("plugin ui secret is unavailable")
	}
	if groupAction != nil {
		target, err := r.editablePluginGroups(ctx, pluginID, groupAction.Key, groupAction.Revision)
		if err != nil {
			return nil, err
		}
		groupAction = &target
	}
	return manager.NewUISession(ctx, secret, pluginID, entry, user.ID, canWriteKV, groupAction)
}

func loggedInPluginUser(ctx context.Context) (*ent.User, error) {
	user, ok := contexts.GetUser(ctx)
	if !ok || user == nil || user.ID <= 0 {
		return nil, xerrors.ForbiddenError("authentication required")
	}
	if err := authz.RequireDirectUser(ctx); err != nil {
		return nil, xerrors.ForbiddenError("direct user required")
	}
	return user, nil
}

// callerCanWritePluginKV reports whether this caller may write plugin KV.
// On the plugin GraphQL endpoint the host stores this qualification before delegation.
func callerCanWritePluginKV(ctx context.Context) bool {
	if call, ok := plugin.CallFromContext(ctx); ok {
		return call.KVWritable
	}
	user, ok := contexts.GetUser(ctx)
	if !ok || user == nil {
		return false
	}
	return scopes.HasSystemScope(user, scopes.ScopeWritePlugins)
}
