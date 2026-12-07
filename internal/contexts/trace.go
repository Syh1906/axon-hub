package contexts

import (
	"context"

	"github.com/looplj/axonhub/internal/ent"
)

// WithTrace stores the trace entity in the context.
func WithTrace(ctx context.Context, trace *ent.Trace) context.Context {
	container := getContainer(ctx)
	container.Trace = trace

	return withContainer(ctx, container)
}

// GetTrace retrieves the trace entity from the context.
func GetTrace(ctx context.Context) (*ent.Trace, bool) {
	container := getContainer(ctx)
	return container.Trace, container.Trace != nil
}

// A reused trace belongs to its original thread. An explicit different thread
// routes independently, while the stored trace still identifies the request.
func RoutingSessionIDs(ctx context.Context) (threadID, traceID int) {
	tr, _ := GetTrace(ctx)
	if tr != nil {
		threadID, traceID = tr.ThreadID, tr.ID
	}
	if th, _ := GetThread(ctx); th != nil && th.ID != threadID {
		return th.ID, 0
	}
	return threadID, traceID
}
