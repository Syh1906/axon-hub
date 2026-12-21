package biz

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/patrickmn/go-cache"
	"github.com/redis/go-redis/v9"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/trace"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
)

var ErrRequestInterrupted = &llm.ResponseError{
	StatusCode:         499,
	SuppressStatusText: true,
	Detail:             llm.ErrorDetail{Code: "admin_interrupted", Type: "request_canceled", Message: "An administrator interrupted this request."},
	Cause:              context.Canceled,
}

type RequestControls struct {
	CanInterrupt   bool
	SessionID      string
	BindingVersion string
}

type ActiveRequest interface {
	CanInterrupt() bool
	Interrupt() bool
	LiveStreamTiming() *objects.RequestStreamTiming
}

// PopulateLiveStreamTiming 仅补充已通过权限检查的请求列表，不写入数据库。
func (s *RequestService) PopulateLiveStreamTiming(req *ent.Request) {
	if !req.Stream || req.StreamTiming != nil || (req.Status != request.StatusProcessing && req.Status != request.StatusPending) {
		return
	}
	if run, ok := s.activeRequest(req.ID); ok {
		req.StreamTiming = run.LiveStreamTiming()
	}
}

func (s *RequestService) TrackActiveRequest(id int, run ActiveRequest) func() {
	s.activeRequests.Store(id, run)
	return func() { s.activeRequests.CompareAndDelete(id, run) }
}

func (s *RequestService) activeRequest(id int) (ActiveRequest, bool) {
	value, _ := s.activeRequests.Load(id)
	run, ok := value.(ActiveRequest)
	return run, ok
}

func (s *RequestService) InterruptRequest(id int) bool {
	run, ok := s.activeRequest(id)
	return ok && run.Interrupt()
}

type sessionGenerationKey struct{}

func sessionCacheKey(ctx context.Context, key string) string {
	if generation, _ := ctx.Value(sessionGenerationKey{}).(string); generation != "" {
		return key + ":" + generation
	}
	return key
}

func (s *RequestService) routingGeneration(ctx context.Context, key string) (string, error) {
	key = "axonhub:routing:reset:" + key
	store := s.responsesAffinity
	if store.redis != nil {
		value, err := store.redis.Get(ctx, key).Result()
		if errors.Is(err, redis.Nil) {
			return "", nil
		}
		return value, err
	}
	value, _ := store.memory.Get(key)
	generation, _ := value.(string)
	return generation, nil
}

func (s *RequestService) canResetSession() bool {
	store := s.responsesAffinity
	return store != nil && (store.memory != nil || store.redis != nil)
}

// WithRoutingGeneration pins retries and accounting to the request's routing
// generation so a late write cannot restore a binding that was reset.
func (s *RequestService) WithRoutingGeneration(ctx context.Context) context.Context {
	if !s.canResetSession() {
		return ctx
	}
	threadID, traceID := contexts.RoutingSessionIDs(ctx)
	key := sessionOwnerKey(threadID, traceID)
	if key == "" {
		return ctx
	}
	generation, err := s.routingGeneration(ctx, key)
	if err != nil {
		log.Warn(ctx, "Failed to read session routing generation", log.Cause(err))
		// Continue routing independently when the binding store cannot be read.
		generation = uuid.NewString()
	}
	return context.WithValue(ctx, sessionGenerationKey{}, generation)
}

// Control lookups use the same trace/thread identity as routing. Only request
// IDs already authorized in the named project are passed by the API.
func (s *RequestService) controlRecords(ctx context.Context, projectID int, ids []int) ([]*ent.Request, error) {
	db := s.entFromContext(ctx)
	return authz.RunAsHost(ctx, db, "request-controls", func(host context.Context) ([]*ent.Request, error) {
		return db.Request.Query().Where(request.ProjectIDEQ(projectID), request.IDIn(ids...)).
			Select(request.FieldID, request.FieldTraceID, request.FieldRoutingThreadID, request.FieldStatus).
			WithTrace(func(q *ent.TraceQuery) {
				q.Where(trace.ProjectIDEQ(projectID)).Select(trace.FieldID, trace.FieldTraceID, trace.FieldThreadID)
			}).All(host)
	})
}

type routingSession struct {
	threadID int
	traceID  int
	label    string
}

func (s *RequestService) boundSession(ctx context.Context, session routingSession, generation string) (string, error) {
	ctx = context.WithValue(ctx, sessionGenerationKey{}, generation)
	_, found, err := s.GetSessionOwner(ctx, session.threadID, session.traceID)
	if err != nil {
		return "", err
	}
	if found {
		return session.label, nil
	}
	if session.traceID > 0 {
		channelID, err := s.GetPreviousChannelID(ctx, session.traceID)
		if err != nil {
			return "", err
		}
		if channelID != 0 {
			return session.label, nil
		}
	}
	if session.threadID > 0 {
		channelID, err := s.GetPreviousChannelIDByThread(ctx, session.threadID)
		if err != nil {
			return "", err
		}
		if channelID != 0 {
			return session.label, nil
		}
	}
	return "", nil
}

func (s *RequestService) RequestControlStates(ctx context.Context, projectID int, ids []int) (map[int]*RequestControls, error) {
	records, err := s.controlRecords(ctx, projectID, ids)
	if err != nil {
		return nil, err
	}
	result := make(map[int]*RequestControls, len(records))
	identities := s.controlSessions(ctx, projectID, records)
	sessions := make(map[routingSession]RequestControls)
	for _, req := range records {
		var control RequestControls
		if session, ok := identities[req.ID]; ok {
			var seen bool
			control, seen = sessions[session]
			if !seen {
				control.BindingVersion, err = s.routingGeneration(ctx, sessionOwnerKey(session.threadID, session.traceID))
				if err == nil {
					control.SessionID, err = s.boundSession(ctx, session, control.BindingVersion)
				}
				if err != nil {
					log.Warn(ctx, "Cannot inspect request session binding", log.Int("request_id", req.ID), log.Cause(err))
				}
				sessions[session] = control
			}
		}
		if req.Status == request.StatusProcessing {
			if run, ok := s.activeRequest(req.ID); ok {
				control.CanInterrupt = run.CanInterrupt()
			}
		}
		result[req.ID] = &control
	}
	return result, nil
}

func (s *RequestService) TerminateRequestSession(ctx context.Context, projectID, id int, expected string) (bool, error) {
	records, err := s.controlRecords(ctx, projectID, []int{id})
	if err != nil {
		return false, err
	}
	session, ok := s.controlSessions(ctx, projectID, records)[id]
	if !ok {
		return false, nil
	}
	key := sessionOwnerKey(session.threadID, session.traceID)
	label, err := s.boundSession(ctx, session, expected)
	if err != nil || label == "" {
		return false, err
	}
	store := s.responsesAffinity
	resetKey := "axonhub:routing:reset:" + key
	next := uuid.NewString()
	if store.redis != nil {
		applied, err := rotateRoutingGeneration.Run(ctx, store.redis, []string{resetKey}, expected, next).Int()
		return applied == 1, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	current, err := s.routingGeneration(ctx, key)
	if err != nil || current != expected {
		return false, err
	}
	// Only explicitly reset sessions get a marker. It must outlive every old
	// writer; channel/owner entries themselves keep their normal expiration.
	store.memory.Set(resetKey, next, cache.NoExpiration)
	return true, nil
}

var rotateRoutingGeneration = redis.NewScript(`
if (redis.call('GET', KEYS[1]) or '') ~= ARGV[1] then return 0 end
redis.call('SET', KEYS[1], ARGV[2])
return 1
`)
