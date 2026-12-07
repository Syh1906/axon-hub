package biz

import (
	"context"
	"maps"
	"slices"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/thread"
	"github.com/looplj/axonhub/internal/log"
)

// The request records the thread used for routing. The trace's original thread
// can differ if a client reuses a trace ID in a later conversation.
func (s *RequestService) controlSessions(ctx context.Context, projectID int, records []*ent.Request) map[int]routingSession {
	if !s.canResetSession() {
		return nil
	}
	sessions := make(map[int]routingSession, len(records))
	threadIDs := make(map[int]struct{})
	for _, req := range records {
		if req.RoutingThreadID != nil && *req.RoutingThreadID > 0 {
			threadIDs[*req.RoutingThreadID] = struct{}{}
		}
	}
	labels := make(map[int]string, len(threadIDs))
	if len(threadIDs) != 0 {
		db := s.entFromContext(ctx)
		rows, err := authz.RunAsHost(ctx, db, "request-control-threads", func(host context.Context) ([]*ent.Thread, error) {
			return db.Thread.Query().Where(thread.ProjectIDEQ(projectID), thread.IDIn(slices.Collect(maps.Keys(threadIDs))...)).Select(thread.FieldID, thread.FieldThreadID).All(host)
		})
		if err != nil {
			log.Warn(ctx, "Cannot read session labels", log.Cause(err))
		}
		for _, row := range rows {
			labels[row.ID] = row.ThreadID
		}
	}
	for _, req := range records {
		// Historical rows do not distinguish an explicit thread override.
		if req.RoutingThreadID == nil {
			continue
		}
		threadID := *req.RoutingThreadID
		session := routingSession{threadID: threadID, label: labels[threadID]}
		if tr := req.Edges.Trace; tr != nil && tr.ThreadID == threadID {
			session.traceID = tr.ID
			if threadID == 0 {
				session.label = tr.TraceID
			}
		}
		if session.label != "" {
			sessions[req.ID] = session
		}
	}
	return sessions
}
