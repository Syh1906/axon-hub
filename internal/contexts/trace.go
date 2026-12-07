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

// RoutingSessionIDs returns the thread and trace used for channel selection.
// An explicit thread takes precedence over a trace from a different thread.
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
