package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// The observer surrounds the real executor without replacing its network or
// transport callbacks. In particular, WS must not acquire HTTP trace evidence.
type secondBatchObservedOutbound struct {
	*responses.OutboundTransformer
	observe func(*httpclient.Request)
	after   func(context.Context, error) error
}

func (o *secondBatchObservedOutbound) CustomizeExecutor(inner pipeline.Executor) pipeline.Executor {
	return &secondBatchObservedExecutor{Executor: o.OutboundTransformer.CustomizeExecutor(inner), observe: o.observe, after: o.after}
}

type secondBatchObservedExecutor struct {
	pipeline.Executor
	observe func(*httpclient.Request)
	after   func(context.Context, error) error
}

func (e *secondBatchObservedExecutor) Do(ctx context.Context, raw *httpclient.Request) (*httpclient.Response, error) {
	e.observe(raw)
	response, err := e.Executor.Do(ctx, raw)
	if e.after != nil {
		err = e.after(ctx, err)
	}
	return response, err
}

func (e *secondBatchObservedExecutor) DoStream(ctx context.Context, raw *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	e.observe(raw)
	stream, err := e.Executor.DoStream(ctx, raw)
	if e.after != nil && err != nil {
		err = e.after(ctx, err)
	}
	return stream, err
}

type secondBatchFailureSnapshots struct {
	mu    sync.Mutex
	first map[int]objects.RequestExecutionFailure
}

func secondBatchCaptureFailures(db *ent.Client) *secondBatchFailureSnapshots {
	snapshots := &secondBatchFailureSnapshots{first: make(map[int]objects.RequestExecutionFailure)}
	db.RequestExecution.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			change := mutation.(*ent.RequestExecutionMutation)
			failure, set := change.Failure()
			if !set || failure == nil {
				return next.Mutate(ctx, mutation)
			}
			// Both normal finalization and owner recovery use predicate-based
			// updates. Resolve the affected IDs before the predicates change.
			ids, err := change.IDs(ctx)
			if err != nil {
				return nil, err
			}
			value, err := next.Mutate(ctx, mutation)
			if err != nil {
				return value, err
			}
			copy := *failure
			if failure.WebSocket != nil {
				ws := *failure.WebSocket
				copy.WebSocket = &ws
			}
			snapshots.mu.Lock()
			defer snapshots.mu.Unlock()
			for _, id := range ids {
				if _, exists := snapshots.first[id]; !exists {
					snapshots.first[id] = copy
				}
			}
			return value, nil
		})
	})
	return snapshots
}

func (s *secondBatchFailureSnapshots) get(t *testing.T, id int) objects.RequestExecutionFailure {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	first, ok := s.first[id]
	require.True(t, ok, "the first execution failure must be observable, not inferred from final state")
	return first
}

func secondBatchGateway(t *testing.T, server *httptest.Server, fallback bool) (context.Context, *ChatCompletionOrchestrator, *ent.Client, *ChannelModelsCandidate, *atomic.Pointer[httpclient.Request]) {
	t.Helper()
	client := httpclient.NewHttpClientWithClient(server.Client())
	t.Cleanup(client.CloseIdleConnections)
	ctx, processor, db, candidate := responsesOriginGateway(t, client)
	ws, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
		BaseURL: server.URL, Transport: responses.TransportWebSocket,
		APIKeyProvider: biz.NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider(candidate.Channel.Credentials.APIKey)),
	})
	require.NoError(t, err)
	t.Cleanup(ws.Stop)
	observed := new(atomic.Pointer[httpclient.Request])
	candidate.Channel.BaseURL = server.URL
	candidate.Channel.Outbound = &secondBatchObservedOutbound{OutboundTransformer: ws, observe: observed.Store}
	candidate.APIFormat = ws.APIFormat().String()
	mode := objects.ResponsesTransportWSOnly
	if fallback {
		mode = objects.ResponsesTransportPreferWS
	}
	candidate.Channel.Settings = &objects.ChannelSettings{ResponsesTransportMode: mode}
	if fallback {
		candidate.Channel.Settings.ModelProtocols = []objects.ModelProtocol{{Model: "gpt-4", APIFormats: []string{"openai/responses-ws", "openai/responses"}}}
	}
	ctx = shared.WithResponsesWebSocket(attachTierBudget(t, ctx, processor, db, candidate))
	lane := shared.NewResponsesLane(t.Name(), shared.NewResponsesBudget(1<<20))
	t.Cleanup(lane.Close)
	ctx = shared.WithResponsesLane(ctx, lane)
	policy := processor.SystemService.RetryPolicyOrDefault(ctx)
	policy.Enabled, policy.RetryDelayMs = true, 0
	policy.MaxSingleChannelRetries, policy.MaxChannelRetries = 1, 1
	require.NoError(t, processor.SystemService.SetRetryPolicy(ctx, policy))
	processor.channelSelector = &staticChannelSelector{candidates: []*ChannelModelsCandidate{candidate, candidate}}
	return ctx, processor, db, candidate, observed
}

func secondBatchAssertUnknown(t *testing.T, ctx context.Context, db *ent.Client, snapshots *secondBatchFailureSnapshots) *ent.RequestExecution {
	t.Helper()
	row := db.RequestExecution.Query().OnlyX(ctx)
	require.NotEqual(t, "completed", string(row.Status))
	require.NotNil(t, row.Failure)
	first := snapshots.get(t, row.ID)
	require.True(t, first.MayHaveExecuted)
	require.False(t, first.ConfirmedUnsent)
	require.Equal(t, first, *row.Failure, "later cancellation/finalization must not replace the first real failure")
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
	require.Nil(t, charge.Actual)
	require.NotNil(t, charge.ReservationReleasedAt)
	require.Zero(t, db.BudgetPosting.Query().CountX(ctx))
	require.Zero(t, db.UsageLog.Query().CountX(ctx))
	for _, account := range db.BudgetAccount.Query().AllX(ctx) {
		require.Zero(t, account.Reserved)
	}
	return row
}

func secondBatchAbortTCP(t *testing.T, conn net.Conn) {
	t.Helper()
	for {
		wrapped, ok := conn.(interface{ NetConn() net.Conn })
		if !ok {
			break
		}
		conn = wrapped.NetConn()
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		if err := tcp.SetLinger(0); err != nil {
			t.Error(err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Error(err)
	}
}

func TestResponsesSecondBatchPartialWritesKeepUnknownLedger(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("http-fallback=%t/stream=%t", fallback, streaming), func(t *testing.T) {
				var upgrades, posts, messages, received atomic.Int64
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if websocket.IsWebSocketUpgrade(r) {
						upgrades.Add(1)
						if fallback {
							w.WriteHeader(http.StatusMethodNotAllowed)
							return
						}
						conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
						if err != nil {
							t.Error(err)
							return
						}
						defer conn.Close()
						_, reader, err := conn.NextReader()
						if err != nil {
							t.Error(err)
							return
						}
						messages.Add(1)
						n, err := io.CopyN(io.Discard, reader, 1024)
						if err != nil {
							t.Error(err)
							return
						}
						received.Add(n)
						secondBatchAbortTCP(t, conn.NetConn())
						return
					}
					posts.Add(1)
					n, err := io.CopyN(io.Discard, r.Body, 1024)
					if err != nil {
						t.Error(err)
						return
					}
					received.Add(n)
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					secondBatchAbortTCP(t, conn)
				}))
				t.Cleanup(server.Close)
				ctx, processor, db, _, observed := secondBatchGateway(t, server, fallback)
				snapshots := secondBatchCaptureFailures(db)
				body := fmt.Appendf(nil, `{"model":"gpt-4","input":%q,"stream":%t,"max_output_tokens":128}`, strings.Repeat("w", 8<<20), streaming)
				callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: body})
				require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
				require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
				require.EqualValues(t, 1, upgrades.Load())
				require.EqualValues(t, 1024, received.Load())
				raw := observed.Load()
				require.NotNil(t, raw)
				trace := raw.TransportTrace.Snapshot()
				row := secondBatchAssertUnknown(t, ctx, db, snapshots)
				if fallback {
					require.EqualValues(t, 1, posts.Load())
					require.Zero(t, messages.Load())
					require.True(t, trace.HTTPObserved)
					require.False(t, trace.UploadCompleted, "the receiver reset a genuinely partial POST body")
					require.Equal(t, "http", row.Selection.UpstreamTransport)
				} else {
					require.Zero(t, posts.Load())
					require.EqualValues(t, 1, messages.Load())
					require.False(t, trace.HTTPObserved)
					require.NotNil(t, trace.WebSocket)
					require.NotNil(t, trace.WebSocket.Write)
					require.Positive(t, trace.WebSocket.Write.Flushed)
					require.Less(t, trace.WebSocket.Write.Flushed, trace.WebSocket.Write.Submitted)
					require.Equal(t, "write_unknown", row.Failure.WebSocket.Phase)
				}
			})
		}
	}
}

func TestResponsesSecondBatchSilentFrameCannotUseBackupAddress(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			var frames, backups atomic.Int32
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backups.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(backup.Close)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
					frames.Add(1)
				}
			}))
			t.Cleanup(server.Close)
			ctx, processor, db, candidate, observed := secondBatchGateway(t, server, false)
			candidate.Channel.Settings.StreamFirstEventTimeoutSeconds = lo.ToPtr(1)
			candidate.Channel.Settings.NonStreamResponseTimeoutSeconds = lo.ToPtr(1)
			candidate.Channel.Settings.AddressFailover = true
			candidate.Channel.Settings.UpstreamAddresses = []objects.ChannelUpstreamAddress{
				{ID: "primary", URL: server.URL, Enabled: true}, {ID: "backup", URL: backup.URL, Enabled: true, Priority: 1},
			}
			snapshots := secondBatchCaptureFailures(db)
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: fmt.Appendf(nil, `{"model":"gpt-4","input":"silent","stream":%t,"max_output_tokens":128}`, streaming)})
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
			require.EqualValues(t, 1, frames.Load())
			require.Zero(t, backups.Load())
			row := secondBatchAssertUnknown(t, ctx, db, snapshots)
			require.Equal(t, objects.RequestExecutionDispatchStarted, row.Selection.Dispatch)
			require.Equal(t, "response_timeout", row.Failure.WebSocket.Reason)
			require.Equal(t, "awaiting_event", row.Failure.WebSocket.Phase)
			trace := observed.Load().TransportTrace.Snapshot()
			require.False(t, trace.HTTPObserved)
			if streaming {
				require.ErrorIs(t, err, pipeline.ErrStreamFirstEventTimeout)
			} else {
				require.ErrorIs(t, err, pipeline.ErrNonStreamResponseTimeout)
			}
		})
	}
}

func TestResponsesSecondBatchFilteredEventDoesNotStopFirstEventTimer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, _, err = conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		if err = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.in_progress","response":{"id":"pending","status":"in_progress"}}`)); err != nil {
			t.Error(err)
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(server.Close)
	ctx, processor, db, candidate, observed := secondBatchGateway(t, server, false)
	candidate.Channel.Settings.StreamFirstEventTimeoutSeconds = new(1)
	snapshots := secondBatchCaptureFailures(db)
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := processor.Process(call, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","input":"wait","stream":true,"max_output_tokens":128}`)})
	require.ErrorIs(t, err, pipeline.ErrStreamFirstEventTimeout)
	trace := observed.Load().TransportTrace.Snapshot()
	require.NotNil(t, trace.FirstFrameWaitMs)
	require.NotNil(t, trace.FirstProtocolEventWaitMs)
	require.Nil(t, trace.FirstEventWaitMs)
	require.Equal(t, "first_event", trace.Timeout.Timer)
	require.True(t, secondBatchAssertUnknown(t, ctx, db, snapshots).Failure.WebSocket.SeenEvent)
}

func TestResponsesSecondBatchParentDeadlineAfterFramePreservesRisk(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			var creates atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
					creates.Add(1)
				}
			}))
			t.Cleanup(server.Close)
			ctx, processor, db, candidate, observed := secondBatchGateway(t, server, false)
			candidate.Channel.Settings.StreamFirstEventTimeoutSeconds = lo.ToPtr(10)
			candidate.Channel.Settings.NonStreamResponseTimeoutSeconds = lo.ToPtr(10)
			snapshots := secondBatchCaptureFailures(db)
			callCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			_, err := processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: fmt.Appendf(nil, `{"model":"gpt-4","input":"deadline","stream":%t,"max_output_tokens":128}`, streaming)})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
			require.NotErrorIs(t, err, pipeline.ErrStreamFirstEventTimeout)
			require.EqualValues(t, 1, creates.Load())
			row := secondBatchAssertUnknown(t, ctx, db, snapshots)
			require.Equal(t, "request_deadline_exceeded", row.Failure.Code)
			require.Equal(t, "request_deadline", observed.Load().TransportTrace.Snapshot().Timeout.Timer)
			require.NotNil(t, row.Failure.WebSocket)
			require.False(t, row.Failure.WebSocket.SeenEvent)
			require.False(t, observed.Load().TransportTrace.Snapshot().HTTPObserved)
		})
	}
}

func TestResponsesSecondBatch1011AfterDeliveredOutputCannotSettleOrReplay(t *testing.T) {
	var creates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		creates.Add(1)
		for _, event := range []string{
			`{"type":"response.created","response":{"id":"partial-1011","model":"gpt-4","status":"in_progress","output":[]}}`,
			`{"type":"response.output_item.added","output_index":0,"item":{"id":"partial-message","type":"message","role":"assistant","status":"in_progress","content":[]}}`,
			`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"partial-message","delta":"delivered-before-1011"}`,
		} {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
				t.Error(err)
				return
			}
		}
		if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "after output"), time.Now().Add(time.Second)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	ctx, processor, db, _, _ := secondBatchGateway(t, server, false)
	snapshots := secondBatchCaptureFailures(db)
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	result, err := processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","input":"partial","stream":true,"max_output_tokens":128}`)})
	require.NoError(t, err)
	stream := result.ChatCompletionStream
	require.NotNil(t, stream)
	defer stream.Close()
	boundary := stream.(streams.DeliveryBoundary)
	var delivered strings.Builder
	for stream.Next() {
		event := stream.Current()
		require.NoError(t, boundary.Deliver(callCtx, func() (bool, error) {
			_, writeErr := delivered.Write(event.Data)
			return false, writeErr
		}))
	}
	require.Contains(t, delivered.String(), "delivered-before-1011")
	require.NotContains(t, delivered.String(), `"status":"completed"`)
	err = stream.Err()
	require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
	require.NoError(t, stream.Close())
	require.NoError(t, stream.Close())
	row := secondBatchAssertUnknown(t, ctx, db, snapshots)
	require.Equal(t, 1011, row.Failure.WebSocket.CloseCode)
	require.True(t, row.Failure.WebSocket.SeenEvent)
	require.Equal(t, "streaming", row.Failure.WebSocket.Phase)
	require.Empty(t, shared.GetResponsesLane(ctx).Record().ID, "partial output cannot become a successful continuation parent")
	require.EqualValues(t, 1, creates.Load())
}

func TestResponsesSecondBatchCompleted1011RestoresBeforeNextWrite(t *testing.T) {
	var frames, upgrades atomic.Int32
	var restored atomic.Pointer[[]byte]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		id := "completed-parent"
		if frames.Add(1) > 1 {
			restored.Store(&body)
			id = "restored-child"
		}
		if err := conn.WriteMessage(websocket.TextMessage, safetyCompletedResponse(id)); err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "after terminal"), time.Now().Add(time.Second)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	ctx, processor, db, _, _ := secondBatchGateway(t, server, false)
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","input":"root","max_output_tokens":128}`)})
	require.NoError(t, err)
	lane := shared.GetResponsesLane(ctx)
	parent := lane.Record()
	postings := db.BudgetPosting.Query().CountX(ctx)
	require.Positive(t, postings)
	require.Equal(t, "completed-parent", parent.ID)
	require.Eventually(t, func() bool { return !lane.CanContinue(parent) }, time.Second, time.Millisecond)
	_, err = processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","previous_response_id":"completed-parent","input":"next","max_output_tokens":128}`)})
	require.NoError(t, err)
	require.NotNil(t, restored.Load())
	require.False(t, gjson.GetBytes(*restored.Load(), "previous_response_id").Exists())
	require.Contains(t, string(*restored.Load()), "root")
	require.Contains(t, string(*restored.Load()), "next")
	require.EqualValues(t, 2, frames.Load())
	require.EqualValues(t, 2, upgrades.Load())
	require.Equal(t, "restored-child", lane.Record().ID)
	charges := db.BudgetCharge.Query().AllX(ctx)
	require.Len(t, charges, 2)
	for _, charge := range charges {
		require.Equal(t, budgetcharge.StatusSettled, charge.Status)
		require.NotNil(t, charge.Actual)
	}
	require.Equal(t, 2, db.UsageLog.Query().CountX(ctx))
	require.Equal(t, 2*postings, db.BudgetPosting.Query().CountX(ctx), "a close after either terminal cannot settle its execution a second time")
}

func TestResponsesSecondBatch1011DuringWriteKeepsFirstFailure(t *testing.T) {
	var creates, upgrades atomic.Int32
	stop := make(chan struct{})
	defer close(stop)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, reader, err := conn.NextReader()
		if err != nil {
			t.Error(err)
			return
		}
		creates.Add(1)
		if _, err := io.CopyN(io.Discard, reader, 1024); err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "mid-write"), time.Now().Add(time.Second)); err != nil {
			t.Error(err)
			return
		}
		// Reading no more payload keeps the client write in flight. Its close
		// handler must publish 1011 before the network writer is interrupted.
		<-stop
	}))
	t.Cleanup(server.Close)
	ctx, processor, db, _, observed := secondBatchGateway(t, server, false)
	snapshots := secondBatchCaptureFailures(db)
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: fmt.Appendf(nil, `{"model":"gpt-4","input":%q,"max_output_tokens":128}`, strings.Repeat("w", 8<<20))})
	require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
	wire := processor.Inbound.TransformError(ctx, ClassifyUpstreamTransportError(err))
	require.Equal(t, http.StatusBadGateway, wire.StatusCode)
	require.Contains(t, string(wire.Body), httpclient.ErrCodeUpstreamWebSocketClosed1011)
	row := secondBatchAssertUnknown(t, ctx, db, snapshots)
	require.NotNil(t, row.Failure.WebSocket)
	require.Equal(t, 1011, row.Failure.WebSocket.CloseCode)
	require.Equal(t, "write_unknown", row.Failure.WebSocket.Phase)
	require.False(t, observed.Load().TransportTrace.Snapshot().HTTPObserved)
	require.EqualValues(t, 1, creates.Load())
	require.EqualValues(t, 1, upgrades.Load())
}

func TestResponsesSecondBatchNativeRefusalRecoveryCannotFailOver(t *testing.T) {
	var frames, backups, posts atomic.Int32
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backups.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(backup.Close)
	restored := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			posts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			switch frames.Add(1) {
			case 1:
				err = conn.WriteMessage(websocket.TextMessage, safetyCompletedResponse("native-parent"))
			case 2:
				if gjson.GetBytes(body, "previous_response_id").String() != "native-parent" {
					t.Error("refusal was not sent against the live parent")
				}
				err = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":409,"code":"previous_response_not_found"}`))
			case 3:
				restored <- body
				err = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "recovery failed"), time.Now().Add(time.Second))
				if err != nil {
					t.Error(err)
				}
				return
			default:
				t.Error("the failed recovery was sent again")
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	ctx, processor, db, candidate, _ := secondBatchGateway(t, server, false)
	candidate.Channel.Settings.AddressFailover = true
	candidate.Channel.Settings.UpstreamAddresses = []objects.ChannelUpstreamAddress{
		{ID: "primary", URL: server.URL, Enabled: true}, {ID: "backup", URL: backup.URL, Enabled: true, Priority: 1},
	}
	snapshots := secondBatchCaptureFailures(db)
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","input":"root","max_output_tokens":128}`)})
	require.NoError(t, err)
	_, err = processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","previous_response_id":"native-parent","input":"follow-up","max_output_tokens":128}`)})
	require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	require.NotErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
	select {
	case body := <-restored:
		require.False(t, gjson.GetBytes(body, "previous_response_id").Exists())
		require.Contains(t, string(body), "root")
		require.Contains(t, string(body), "follow-up")
	case <-time.After(time.Second):
		t.Fatal("the single same-origin full recovery was not sent")
	}
	require.EqualValues(t, 3, frames.Load())
	require.Zero(t, backups.Load())
	require.Zero(t, posts.Load())
	rows := db.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
	require.Len(t, rows, 3)
	require.Equal(t, "continuation_recovery", rows[1].RetryDecision)
	require.False(t, snapshots.get(t, rows[1].ID).MayHaveExecuted)
	require.True(t, snapshots.get(t, rows[2].ID).MayHaveExecuted)
	require.Equal(t, snapshots.get(t, rows[2].ID), *rows[2].Failure)
	charges := db.BudgetCharge.Query().Order(ent.Asc("execution_id")).AllX(ctx)
	require.Len(t, charges, 3)
	require.Equal(t, budgetcharge.StatusSettled, charges[0].Status)
	require.Equal(t, budgetcharge.StatusReleased, charges[1].Status)
	require.Nil(t, charges[1].Actual)
	require.Equal(t, budgetcharge.StatusUnknown, charges[2].Status)
	require.Nil(t, charges[2].Actual)
	require.Equal(t, 1, db.UsageLog.Query().CountX(ctx))
	for _, account := range db.BudgetAccount.Query().AllX(ctx) {
		require.Zero(t, account.Reserved)
	}
}

type secondBatchDelayedErrorConversion struct {
	*secondBatchObservedOutbound
}

func (o *secondBatchDelayedErrorConversion) TransformError(ctx context.Context, raw *httpclient.Error) *llm.ResponseError {
	// Let the real non-stream timer fire between raw persistence and the
	// pipeline's final timeout check, not while waiting for the peer frame.
	<-ctx.Done()
	return o.OutboundTransformer.TransformError(ctx, raw)
}

func TestResponsesSecondBatchRelayed1011DuringNonStreamConversion(t *testing.T) {
	var creates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		creates.Add(1)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":502,"error":{"code":"upstream_websocket_closed_1011","type":"upstream_error","message":"peer closed"}}`)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	ctx, processor, db, candidate, observed := secondBatchGateway(t, server, false)
	candidate.Channel.Settings.NonStreamResponseTimeoutSeconds = new(1)
	candidate.Channel.Outbound = &secondBatchDelayedErrorConversion{candidate.Channel.Outbound.(*secondBatchObservedOutbound)}
	snapshots := secondBatchCaptureFailures(db)
	call, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	_, err := processor.Process(call, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","input":"relay","stream":false,"max_output_tokens":128}`)})
	require.NoError(t, call.Err())
	require.ErrorIs(t, err, httpclient.ErrWebSocketPeerClosed1011)
	require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	require.NotErrorIs(t, err, pipeline.ErrNonStreamResponseTimeout)
	require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
	require.EqualValues(t, 1, creates.Load())
	timeout := observed.Load().TransportTrace.Snapshot().Timeout
	require.NotNil(t, timeout)
	require.Equal(t, "non_stream", timeout.Timer)
	wire := processor.Inbound.TransformError(ctx, err)
	require.Equal(t, http.StatusBadGateway, wire.StatusCode)
	require.Equal(t, httpclient.ErrCodeUpstreamWebSocketClosed1011, gjson.GetBytes(wire.Body, "error.code").Str)
	row := secondBatchAssertUnknown(t, ctx, db, snapshots)
	require.Equal(t, httpclient.ErrCodeUpstreamWebSocketClosed1011, row.Failure.Code)
	require.Equal(t, websocket.CloseInternalServerErr, row.Failure.WebSocket.CloseCode)
}

func TestResponsesSecondBatchSocketFailureBeforeDeadlineFinalization(t *testing.T) {
	for _, tc := range []struct {
		code string
		err  error
	}{
		{"upstream_websocket_heartbeat_timeout", httpclient.ErrWebSocketHeartbeatTimeout},
		{httpclient.ErrCodeUpstreamWebSocketClosed1011, &websocket.CloseError{Code: websocket.CloseInternalServerErr}},
		{httpclient.ErrCodeUpstreamWebSocketClosed1011, responses.TopLevelWebSocketError([]*httpclient.StreamEvent{
			{Type: "error", Data: []byte(`{"type":"error","status":502,"code":"upstream_websocket_closed_1011"}`)},
		})},
	} {
		t.Run(tc.code, func(t *testing.T) {
			ctx, db, outbound := setupContinuationBudgetAttempt(t)
			snapshots := secondBatchCaptureFailures(db)
			cause := errors.Join(httpclient.ErrRequestMayHaveExecuted, tc.err)
			source, err := outbound.budgetExecutor(&continuationBudgetExecutor{cause: cause}).DoStream(ctx, &httpclient.Request{})
			require.NoError(t, err)
			require.False(t, source.Next())
			require.ErrorIs(t, source.Err(), tc.err)
			// The reader already published its verdict. Finalization sees both
			// that verdict and the request deadline, without a timer race in test.
			expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
			defer cancel()
			state := outbound.state
			state.ExecutionTransport = &executionTransport{trace: new(httpclient.TransportTrace)}
			transformer, err := responses.NewOutboundTransformer("https://example.test", "fixture")
			require.NoError(t, err)
			stream := NewOutboundPersistentStream(expired, source, state.Request, state.RequestExec, state.RequestService, state.UsageLogService, transformer, nil, state)
			require.NoError(t, stream.Close())
			require.NoError(t, outbound.endBudgetAttempt(ctx))
			row := secondBatchAssertUnknown(t, ctx, db, snapshots)
			require.Equal(t, tc.code, row.Failure.Code)
			require.Nil(t, state.ExecutionTransport.trace.Snapshot().Timeout)
		})
	}
}

func TestResponsesSecondBatchHeartbeatFailureKeepsBudgetSent(t *testing.T) {
	// The physical Ping/Pong failure is covered by the llm pool fixtures. This
	// boundary verifies that their typed transport verdict survives accounting.
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			ctx, db, outbound := setupContinuationBudgetAttempt(t)
			snapshots := secondBatchCaptureFailures(db)
			cause := errors.Join(httpclient.ErrWebSocketHeartbeatTimeout, httpclient.ErrRequestMayHaveExecuted)
			raw := &httpclient.Request{TransportTrace: new(httpclient.TransportTrace), OnReplayUnsafe: func() {}}
			executor := outbound.budgetExecutor(&continuationBudgetExecutor{cause: cause})
			var err error
			if streaming {
				var stream streams.Stream[*httpclient.StreamEvent]
				stream, err = executor.DoStream(ctx, raw)
				require.NoError(t, err)
				require.False(t, stream.Next())
				err = stream.Err()
				require.NoError(t, stream.Close())
			} else {
				_, err = executor.Do(ctx, raw)
			}
			require.ErrorIs(t, err, httpclient.ErrWebSocketHeartbeatTimeout)
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
			require.NoError(t, persistRequestExecutionFailure(ctx, outbound.state.RequestService, outbound.state.RequestExec, err, nil, nil, "", nil))
			require.NoError(t, outbound.endBudgetAttempt(ctx))
			require.NoError(t, outbound.endBudgetAttempt(ctx))
			secondBatchAssertUnknown(t, ctx, db, snapshots)
		})
	}
}

func TestResponsesSecondBatchOwnerRevocationAndCancelAfterRealFrame(t *testing.T) {
	var frames atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		frames.Add(1)
		if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "owner race"), time.Now().Add(time.Second)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	ctx, processor, db, candidate, _ := secondBatchGateway(t, server, false)
	snapshots := secondBatchCaptureFailures(db)
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	revoker := &lostBudgetOwnerExecutor{db: db, service: processor.UsageLogService.BudgetService}
	candidate.Channel.Outbound.(*secondBatchObservedOutbound).after = func(_ context.Context, cause error) error {
		if revokeErr := revoker.revoke(ctx); revokeErr != nil {
			return errors.Join(cause, revokeErr)
		}
		cancel()
		return cause
	}
	_, err := processor.Process(callCtx, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","input":"owned","max_output_tokens":128}`)})
	require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
	require.EqualValues(t, 1, frames.Load())
	secondBatchAssertUnknown(t, ctx, db, snapshots)
}
