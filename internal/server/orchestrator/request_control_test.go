package orchestrator

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestAdministratorInterruptStopsUpstream(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ctx, client := setupTest(t)
			var calls, id atomic.Int64
			var service *biz.RequestService
			disconnected := make(chan struct{}, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"id\":\"test\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n")
					w.(http.Flusher).Flush()
				} else {
					service.InterruptRequest(int(id.Load()))
				}
				select {
				case <-r.Context().Done():
					disconnected <- struct{}{}
				case <-time.After(5 * time.Second):
				}
			}))
			defer upstream.Close()
			first, backup := createTestChannel(t, ctx, client), createTestChannel(t, ctx, client)
			first.BaseURL, backup.BaseURL = upstream.URL, upstream.URL
			processCtx, processor, _ := healthGateOrchestratorFixture(t, ctx, client, httpclient.NewHttpClient(), first, backup)
			service = processor.RequestService
			processCtx = contexts.WithRequestRecordObserver(processCtx, func(n int) { id.Store(int64(n)) })
			processCtx, cancel := context.WithTimeout(processCtx, 8*time.Second)
			defer cancel()
			result, err := processor.Process(processCtx, buildTestRequest("gpt-4", "hello", stream))
			if stream {
				require.NoError(t, err)
				require.True(t, service.InterruptRequest(result.RequestID))
				require.NoError(t, result.ChatCompletionStream.Close())
			} else {
				require.ErrorIs(t, err, biz.ErrRequestInterrupted)
			}
			select {
			case <-disconnected:
			case <-time.After(time.Second):
				t.Fatal("upstream connection was still open")
			}
			require.EqualValues(t, 1, calls.Load())
			record := client.Request.GetX(ctx, int(id.Load()))
			require.Equal(t, "canceled", record.Status.String())
			require.NotNil(t, record.Failure)
			require.Equal(t, "admin_interrupted", record.Failure.Code)
			require.False(t, service.InterruptRequest(record.ID))
		})
	}
}

func TestAdministratorInterruptCompletionBoundary(t *testing.T) {
	parent, ctx := newStreamLifecycle(t.Context())
	winner, _ := newStreamLifecycle(ctx)
	sibling, _ := newStreamLifecycle(t.Context())
	defer parent.Close()
	defer winner.Close()
	defer sibling.Close()
	require.NoError(t, parent.controlWinningStream(winner))
	winner.AcknowledgeDelivery()
	require.False(t, parent.CanInterrupt())
	require.False(t, parent.Interrupt())
	require.True(t, sibling.CanInterrupt())
	require.NoError(t, sibling.finishRequestControl())
	require.False(t, sibling.Interrupt())
	active, _ := newStreamLifecycle(t.Context())
	defer active.Close()
	require.True(t, active.Interrupt())
	require.ErrorIs(t, active.finishRequestControl(), biz.ErrRequestInterrupted)
}

func TestAdministratorInterruptKeepsSiblingAndUsage(t *testing.T) {
	ctx, db := setupTest(t)
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"id":"chat","object":"chat.completion.chunk","model":"gpt-4","choices":[{"index":0,"delta":{"content":"hello"}}],"usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-finish:
			fmt.Fprint(w, "data: "+`{"id":"chat","object":"chat.completion.chunk","model":"gpt-4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		}
	}))
	defer upstream.Close()
	ch := createTestChannel(t, ctx, db)
	ch.BaseURL = upstream.URL
	base, processor, _ := healthGateOrchestratorFixture(t, ctx, db, httpclient.NewHttpClient(), ch)
	base, cancel := context.WithTimeout(base, 5*time.Second)
	defer cancel()
	projectID, _ := contexts.GetProjectID(base)
	trace := db.Trace.Create().SetTraceID("concurrent-session").SetProjectID(projectID).SaveX(ctx)
	base = contexts.WithTrace(base, trace)
	first, err := processor.Process(contexts.ForkRequest(base), buildTestRequest("gpt-4", "first", true))
	require.NoError(t, err)
	second, err := processor.Process(contexts.ForkRequest(base), buildTestRequest("gpt-4", "second", true))
	require.NoError(t, err)
	require.True(t, first.ChatCompletionStream.Next())
	_ = first.ChatCompletionStream.Current()
	require.True(t, processor.RequestService.InterruptRequest(first.RequestID))
	require.NoError(t, first.ChatCompletionStream.Close())
	usage := db.UsageLog.Query().Where(usagelog.RequestIDEQ(first.RequestID)).OnlyX(ctx)
	require.Equal(t, int64(10), int64(usage.TotalTokens))
	require.Equal(t, "processing", db.Request.GetX(ctx, second.RequestID).Status.String())
	close(finish)
	for second.ChatCompletionStream.Next() {
		_ = second.ChatCompletionStream.Current()
	}
	second.ChatCompletionStream.(streams.DeliveryAcknowledger).AcknowledgeDelivery()
	require.NoError(t, second.ChatCompletionStream.Close())
	require.Equal(t, "completed", db.Request.GetX(ctx, second.RequestID).Status.String())
}
