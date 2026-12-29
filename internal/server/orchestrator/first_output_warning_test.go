package orchestrator

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

type firstOutputWarningSink struct{}

func init() {
	// Install before tests run. Only the request carrying the sink is observed.
	log.GetGlobalLogger().AddHook(log.HookFunc(func(ctx context.Context, msg string, fields ...log.Field) []log.Field {
		if ctx != nil && msg == "上游首个事件后仍未收到有效模型输出" {
			if sink, ok := ctx.Value(firstOutputWarningSink{}).(chan map[string]any); ok {
				enc := zapcore.NewMapObjectEncoder()
				for _, f := range fields {
					f.AddTo(enc)
				}
				sink <- enc.Fields
			}
		}
		return fields
	}))
}

func TestFirstOutputWarning(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, window time.Duration
	}{
		{"inner", 180 * time.Second, 120 * time.Second}, {"outer", 240 * time.Second, 180 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sink := make(chan map[string]any, 8)
				ctx, clock := contexts.WithRequestClock(context.WithValue(log.ForceEnableLevel(t.Context(), log.WarnLevel), firstOutputWarningSink{}, sink), time.Now())
				owner, _ := newStreamLifecycle(ctx)
				defer owner.Close()
				start := func(id int) (*contexts.AttemptClock, *httpclient.Request) {
					r := &httpclient.Request{TransportTrace: new(httpclient.TransportTrace)}
					a := clock.AddAttempt(id, 9, r.TransportTrace)
					owner.trackProgress(a, time.Now())
					owner.observeFirstOutput(r, a, tc.first)
					return a, r
				}
				firstEvent := func(r *httpclient.Request) { r.ReportHTTPProgress(httpclient.TransportFirstEvent, time.Now()) }
				event := func(a *contexts.AttemptClock, data string) {
					e := &httpclient.StreamEvent{Data: []byte(data)}
					a.ObserveResponsesEvent(e)
					a.ObserveOutputProgress(llm.APIFormatOpenAIResponseWebSocket, e)
				}
				old, oldReq := start(11)
				event(old, `{"type":"response.in_progress"}`)
				time.Sleep(tc.window + time.Second)
				require.Empty(t, sink, "filtered protocol events are not converted LLM events")
				firstEvent(oldReq)
				active, r := start(12)
				event(active, `{"type":"response.created"}`)
				firstEvent(r)
				event(old, `{"type":"response.output_text.delta","delta":"previous"}`)
				event(active, `{"type":"response.output_item.added","item":{"type":"message","content":[]}}`)
				event(active, `{"type":"response.output_item.added","item":{"type":"reasoning","summary":[]}}`)
				time.Sleep(tc.window - time.Second)
				require.Empty(t, sink)
				r.TransportTrace.SetPeerReasoning(true)
				r.TransportTrace.SetPeerReasoning(false)
				r.TransportTrace.RecordWebSocketPong(time.Now(), 42)
				err := owner.Deliver(ctx, func() (bool, error) { time.Sleep(2 * time.Second); return false, nil })
				require.NoError(t, err)
				require.Len(t, sink, 1)
				entry := <-sink
				require.EqualValues(t, 12, entry["execution_id"])
				require.Equal(t, true, entry["response_created"])
				require.Equal(t, true, entry["downstream_writing"])
				require.NotNil(t, entry["last_matched_pong"])
				require.NoError(t, owner.Context().Err())
				firstEvent(r)
				for id, output := range []string{
					`{"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"opaque"}}`,
					`{"type":"response.output_item.added","item":{"type":"function_call","name":"search"}}`,
					`{"type":"response.output_text.delta","delta":"ok"}`,
				} {
					a, req := start(13 + id)
					if id == 0 {
						event(a, output)
					}
					firstEvent(req)
					if id != 0 {
						event(a, output)
					}
					require.False(t, a.ProtocolFirstOutput().IsZero())
					time.Sleep(tc.window + time.Second)
					require.Empty(t, sink)
				}
				_, last := start(16)
				firstEvent(last)
				owner.Close()
				time.Sleep(tc.window + time.Second)
				require.Empty(t, sink)
			})
		})
	}
}
