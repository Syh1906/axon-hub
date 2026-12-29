package contexts

import (
	"context"
	"slices"

	"github.com/looplj/axonhub/internal/ent"
)

// ForkRequest inherits authentication, tenant and tracing identity without sharing
// mutable per-request bookkeeping. Cancellation and other context values remain
// inherited. Internal requests must not replace the outer HTTP request's record.
func ForkRequest(ctx context.Context) context.Context {
	parent := getContainer(ctx)
	parent.mu.RLock()
	child := &contextContainer{
		ProjectID: parent.ProjectID,
		TraceID:   parent.TraceID,
		APIKey:    parent.APIKey,
		User:      parent.User,
		Source:    parent.Source,
		Thread:    parent.Thread,
		Trace:     parent.Trace,
	}
	parent.mu.RUnlock()
	ctx = context.WithValue(ctx, containerContextKey, child)
	return WithRequestRecordObserver(ctx, func(int) {})
}

// WithIsolatedUser clones the request container before setting User so concurrent
// resolvers (e.g. aliased GraphQL queries) never race on the shared container.
func WithIsolatedUser(ctx context.Context, user *ent.User) context.Context {
	parent := getContainer(ctx)
	parent.mu.RLock()
	child := &contextContainer{
		ProjectID:        parent.ProjectID,
		TraceID:          parent.TraceID,
		RequestID:        parent.RequestID,
		OperationName:    parent.OperationName,
		APIKey:           parent.APIKey,
		User:             user,
		Source:           parent.Source,
		Thread:           parent.Thread,
		Trace:            parent.Trace,
		Errors:           slices.Clone(parent.Errors),
		ChannelAPIKey:    parent.ChannelAPIKey,
		RequestHookState: parent.RequestHookState,
	}
	parent.mu.RUnlock()
	return context.WithValue(ctx, containerContextKey, child)
}
