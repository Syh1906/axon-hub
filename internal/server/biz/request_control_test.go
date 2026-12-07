package biz

import (
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/pkg/xredis"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestTerminateSessionIsolatesOldRequests(t *testing.T) {
	cfg := xcache.Config{Mode: xcache.ModeMemory}
	ctx, db, service := newRequestStickyTestService(t, cfg, cfg)
	th, tr, ch := createRequestStickyScope(t, ctx, db)
	proj := tr.ProjectID
	ctx = contexts.WithProjectID(contexts.WithTrace(ctx, tr), proj)
	old := service.WithRoutingGeneration(ctx)
	req, err := service.CreateRequest(old, &llm.Request{Model: "test"}, &httpclient.Request{Body: []byte(`{}`)}, llm.APIFormatOpenAIChatCompletion)
	require.NoError(t, err)
	service.AssignRequestChannel(old, req, ch.ID)
	input := []byte(`{"model":"test","input":[{"encrypted_content":"history"}]}`)
	execution := &ent.RequestExecution{ChannelID: ch.ID, Selection: &objects.RequestExecutionSelection{}}
	require.NoError(t, service.RecordResponsesAffinity(old, execution, input, []byte(`{"status":"completed"}`)))
	_, found, err := service.GetResponsesAffinity(old, "test", "", "history")
	require.NoError(t, err)
	require.True(t, found)
	writeOwner := func(_ SessionOwner, _ bool) (SessionOwner, bool) { return SessionOwner{ChannelID: ch.ID}, true }
	service.UpdateSessionOwner(old, th.ID, tr.ID, writeOwner)
	states, err := service.RequestControlStates(ctx, proj, []int{req.ID})
	require.NoError(t, err)
	require.Equal(t, th.ThreadID, states[req.ID].SessionID)
	require.False(t, states[req.ID].CanInterrupt)
	version := states[req.ID].BindingVersion
	done, err := service.TerminateRequestSession(ctx, proj+1, req.ID, version)
	require.NoError(t, err)
	require.False(t, done)
	done, err = service.TerminateRequestSession(ctx, proj, req.ID, version)
	require.NoError(t, err)
	require.True(t, done)
	service.AssignRequestChannel(old, req, ch.ID)
	service.UpdateSessionOwner(old, th.ID, tr.ID, writeOwner)
	next := service.WithRoutingGeneration(ctx)
	require.NoError(t, service.RecordResponsesAffinity(old, execution, input, []byte(`{"status":"completed"}`)))
	_, found, err = service.GetResponsesAffinity(next, "test", "", "history")
	require.NoError(t, err)
	require.False(t, found)
	previous, err := service.GetPreviousChannelID(next, tr.ID)
	require.NoError(t, err)
	require.Zero(t, previous)
	previous, err = service.GetPreviousChannelIDByThread(next, th.ID)
	require.NoError(t, err)
	require.Zero(t, previous)
	_, found, err = service.GetSessionOwner(next, th.ID, tr.ID)
	require.NoError(t, err)
	require.False(t, found)
	service.AssignRequestChannel(next, req, ch.ID)
	done, err = service.TerminateRequestSession(ctx, proj, req.ID, version)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, request.StatusProcessing, db.Request.GetX(ctx, req.ID).Status)
}

func TestTerminateSessionConcurrentRedis(t *testing.T) {
	cache := miniredis.RunT(t)
	cfg := xcache.Config{Mode: xcache.ModeRedis, Redis: xredis.Config{Addr: cache.Addr()}}
	ctx, db, first := newRequestStickyTestService(t, xcache.Config{Mode: xcache.ModeMemory}, cfg)
	second := NewRequestService(db, cfg, nil, nil, nil, nil, nil)
	_, tr, ch := createRequestStickyScope(t, ctx, db)
	ctx = contexts.WithProjectID(contexts.WithTrace(ctx, tr), tr.ProjectID)
	row, err := first.CreateRequest(ctx, &llm.Request{Model: "test"}, &httpclient.Request{Body: []byte(`{}`)}, llm.APIFormatOpenAIChatCompletion)
	require.NoError(t, err)
	first.AssignRequestChannel(ctx, row, ch.ID)
	start := make(chan struct{})
	type result struct {
		applied bool
		err     error
	}
	results := make(chan result, 2)
	for _, service := range []*RequestService{first, second} {
		go func() {
			<-start
			applied, err := service.TerminateRequestSession(ctx, tr.ProjectID, row.ID, "")
			results <- result{applied, err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.NotEqual(t, a.applied, b.applied)
	for _, service := range []*RequestService{first, second} {
		next := service.WithRoutingGeneration(contexts.WithTrace(ctx, tr))
		prior, err := service.GetPreviousChannelID(next, tr.ID)
		require.NoError(t, err)
		require.Zero(t, prior)
	}
}

func TestTerminateSessionWithThreadOnly(t *testing.T) {
	rs := miniredis.RunT(t)
	for _, cfg := range []xcache.Config{{Mode: xcache.ModeMemory}, {Mode: xcache.ModeRedis, Redis: xredis.Config{Addr: rs.Addr()}}} {
		t.Run(string(cfg.Mode), func(t *testing.T) {
			ctx, db, service := newRequestStickyTestService(t, xcache.Config{Mode: xcache.ModeMemory}, cfg)
			thread, _, channel := createRequestStickyScope(t, ctx, db)
			ctx = contexts.WithThread(contexts.WithProjectID(ctx, thread.ProjectID), thread)
			old := service.WithRoutingGeneration(ctx)
			row, err := service.CreateRequest(old, &llm.Request{Model: "model"}, &httpclient.Request{Body: []byte(`{}`)}, llm.APIFormatOpenAIChatCompletion)
			require.NoError(t, err)
			require.Zero(t, row.TraceID)
			service.UpdateSessionOwner(old, thread.ID, 0, func(SessionOwner, bool) (SessionOwner, bool) { return SessionOwner{ChannelID: channel.ID}, true })
			states, err := service.RequestControlStates(ctx, thread.ProjectID, []int{row.ID})
			require.NoError(t, err)
			require.Equal(t, thread.ThreadID, states[row.ID].SessionID)
			ok, err := service.TerminateRequestSession(ctx, thread.ProjectID, row.ID, states[row.ID].BindingVersion)
			require.NoError(t, err)
			require.True(t, ok)
			_, found, err := service.GetSessionOwner(service.WithRoutingGeneration(ctx), thread.ID, 0)
			require.NoError(t, err)
			require.False(t, found)
		})
	}
}

func TestTerminateSessionUsesEffectiveThreadForReusedTrace(t *testing.T) {
	cfg := xcache.Config{Mode: xcache.ModeMemory}
	base, db, s := newRequestStickyTestService(t, cfg, cfg)
	a, tr, ch := createRequestStickyScope(t, base, db)
	b := db.Thread.Create().SetProjectID(a.ProjectID).SetThreadID("thread-b").SaveX(base)
	standalone := db.Trace.Create().SetProjectID(a.ProjectID).SetTraceID("standalone").SaveX(base)
	for _, saved := range []*ent.Trace{tr, standalone} {
		t.Run(saved.TraceID, func(t *testing.T) {
			ctx := contexts.WithProjectID(contexts.WithTrace(contexts.ForkRequest(base), saved), a.ProjectID)
			original := s.WithRoutingGeneration(ctx)
			authored, err := s.CreateRequest(original, &llm.Request{Model: "test"}, &httpclient.Request{Body: []byte(`{}`)}, llm.APIFormatOpenAIChatCompletion)
			require.NoError(t, err)
			s.AssignRequestChannel(original, authored, ch.ID)
			override := s.WithRoutingGeneration(contexts.WithThread(contexts.ForkRequest(ctx), b))
			requestB, err := s.CreateRequest(override, &llm.Request{Model: "test"}, &httpclient.Request{Body: []byte(`{}`)}, llm.APIFormatOpenAIChatCompletion)
			require.NoError(t, err)
			s.AssignRequestChannel(override, requestB, ch.ID+1)
			states, err := s.RequestControlStates(base, a.ProjectID, []int{authored.ID, requestB.ID})
			require.NoError(t, err)
			require.Equal(t, b.ThreadID, states[requestB.ID].SessionID)
			ok, err := s.TerminateRequestSession(base, a.ProjectID, requestB.ID, states[requestB.ID].BindingVersion)
			require.NoError(t, err)
			require.True(t, ok)
			s.AssignRequestChannel(override, requestB, ch.ID+1)
			prior, err := s.GetPreviousChannelID(s.WithRoutingGeneration(ctx), saved.ID)
			require.NoError(t, err)
			require.Equal(t, ch.ID, prior)
			prior, err = s.GetPreviousChannelIDByThread(s.WithRoutingGeneration(override), b.ID)
			require.NoError(t, err)
			require.Zero(t, prior)
			legacy := db.Request.Create().SetProjectID(a.ProjectID).SetTraceID(saved.ID).SetModelID("old").SetStatus("completed").SetRequestBody([]byte(`{}`)).SaveX(base)
			states, err = s.RequestControlStates(base, a.ProjectID, []int{legacy.ID})
			require.NoError(t, err)
			require.Empty(t, states[legacy.ID].SessionID)
		})
	}
}
