package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/replyrule"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestContradictoryEvidenceCannotUndoDispatch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ctx, db, outbound := setupContinuationBudgetAttempt(t)
			outbound.state.RequestExec.Selection.Dispatch = objects.RequestExecutionDispatchPending
			require.NoError(t, outbound.state.RequestService.SetExecutionSelection(ctx, outbound.state.RequestExec.ID, outbound.state.RequestExec.Selection))
			cause := errors.Join(httpclient.ErrRequestNotSent, httpclient.ErrContinuationUnavailable,
				httpclient.ErrContinuationRestoreFailed, shared.ErrUpstreamContinuationRejected, httpclient.ErrRequestMayHaveExecuted,
				&httpclient.Error{StatusCode: http.StatusServiceUnavailable})
			unsafe := false
			raw := &httpclient.Request{TransportTrace: new(httpclient.TransportTrace), OnReplayUnsafe: func() { unsafe = true }}
			recorder := dispatchRecordingExecutor{
				Executor: &immediateEvidenceErrorExecutor{cause: cause}, service: outbound.state.RequestService,
				execution: outbound.state.RequestExec, preventReplay: true,
			}
			executor := outbound.budgetExecutor(recorder)
			var err error
			if stream {
				_, err = executor.DoStream(ctx, raw)
			} else {
				_, err = executor.Do(ctx, raw)
			}
			require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.True(t, unsafe)
			require.False(t, transportConfirmedUnsent(err))
			require.Equal(t, objects.RequestExecutionDispatchStarted, db.RequestExecution.GetX(ctx, outbound.state.RequestExec.ID).Selection.Dispatch)
			require.Equal(t, budgetcharge.StatusSent, db.BudgetCharge.Query().OnlyX(ctx).Status)
			require.Positive(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
			require.Zero(t, outbound.state.budgetReleasedExecutionID)
			require.NoError(t, persistRequestExecutionFailure(ctx, outbound.state.RequestService, outbound.state.RequestExec, err, nil, nil, "", nil))
			failure := db.RequestExecution.GetX(ctx, outbound.state.RequestExec.ID).Failure
			require.True(t, failure.MayHaveExecuted)
			require.False(t, failure.ConfirmedUnsent)
			require.NoError(t, outbound.endBudgetAttempt(ctx))
			require.NoError(t, outbound.endBudgetAttempt(ctx))
			charge := db.BudgetCharge.Query().OnlyX(ctx)
			require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
			require.Nil(t, charge.Actual)
			require.Zero(t, db.BudgetPosting.Query().CountX(ctx))
			require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
		})
	}
}

type immediateEvidenceErrorExecutor struct {
	cause error
}

func (e *immediateEvidenceErrorExecutor) Do(context.Context, *httpclient.Request) (*httpclient.Response, error) {
	return nil, e.cause
}

func (e *immediateEvidenceErrorExecutor) DoStream(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return nil, e.cause
}

func TestExecutionEvidenceSurvivesReplyRuleDiagnostics(t *testing.T) {
	local := errors.Join(httpclient.ErrRequestNotSent, httpclient.ErrContinuationUnavailable)
	ruled := replyRuleError("fixture", replyrule.Action{Kind: "error", Status: 503, Code: "fixture"}, 0, local)
	failure := ExtractErrorInfo(ruled).Failure
	require.True(t, failure.ConfirmedUnsent)
	require.False(t, failure.MayHaveExecuted)
	failure = ExtractErrorInfo(errors.Join(ruled, httpclient.ErrRequestMayHaveExecuted)).Failure
	require.True(t, failure.MayHaveExecuted)
	require.False(t, failure.ConfirmedUnsent)
}

// Inject contradictory metadata only after the actual WS transport has failed.
// A mock-only executor would miss the stream pre-read and error conversion paths.
type contradictoryWebSocketOutbound struct {
	*responses.OutboundTransformer
}

func (o *contradictoryWebSocketOutbound) CustomizeExecutor(inner pipeline.Executor) pipeline.Executor {
	return &contradictoryWebSocketExecutor{Executor: o.OutboundTransformer.CustomizeExecutor(inner)}
}

type contradictoryWebSocketExecutor struct {
	pipeline.Executor
}

func contradictoryWebSocketError(err error) error {
	if err == nil {
		return nil
	}
	return errors.Join(err, httpclient.ErrRequestNotSent, httpclient.ErrContinuationUnavailable, shared.ErrUpstreamContinuationRejected)
}

func (e *contradictoryWebSocketExecutor) Do(ctx context.Context, raw *httpclient.Request) (*httpclient.Response, error) {
	response, err := e.Executor.Do(ctx, raw)
	return response, contradictoryWebSocketError(err)
}

func (e *contradictoryWebSocketExecutor) DoStream(ctx context.Context, raw *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	stream, err := e.Executor.DoStream(ctx, raw)
	if err != nil {
		return nil, contradictoryWebSocketError(err)
	}
	return &contradictoryWebSocketStream{Stream: stream}, nil
}

type contradictoryWebSocketStream struct {
	streams.Stream[*httpclient.StreamEvent]
}

func (s *contradictoryWebSocketStream) Err() error {
	return contradictoryWebSocketError(s.Stream.Err())
}

func responsesSafetyGateway(t *testing.T, handler http.HandlerFunc) (context.Context, *ChatCompletionOrchestrator, *ent.Client, *ChannelModelsCandidate, *shared.ResponsesLane) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	ctx, processor, db, candidate := responsesOriginGateway(t, &mockExecutor{})
	ws, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
		BaseURL: server.URL, APIKeyProvider: biz.NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider(candidate.Channel.Credentials.APIKey)), Transport: responses.TransportWebSocket,
	})
	require.NoError(t, err)
	t.Cleanup(ws.Stop)
	candidate.Channel.BaseURL = server.URL
	candidate.Channel.Outbound, candidate.APIFormat = ws, ws.APIFormat().String()
	candidate.Channel.Settings = &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly}
	ctx = attachTierBudget(t, ctx, processor, db, candidate)
	lane := shared.NewResponsesLane(t.Name(), shared.NewResponsesBudget(1<<20))
	t.Cleanup(lane.Close)
	ctx = shared.WithResponsesLane(shared.WithResponsesWebSocket(ctx), lane)
	policy := processor.SystemService.RetryPolicyOrDefault(ctx)
	policy.Enabled, policy.RetryDelayMs = true, 0
	policy.MaxSingleChannelRetries, policy.MaxChannelRetries = 1, 1
	require.NoError(t, processor.SystemService.SetRetryPolicy(ctx, policy))
	return ctx, processor, db, candidate, lane
}

func TestContradictoryWebSocketEvidenceDoesNotReplay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var frames, posts atomic.Int32
			ctx, processor, db, candidate, _ := responsesSafetyGateway(t, func(w http.ResponseWriter, r *http.Request) {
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
				if _, _, err := conn.ReadMessage(); err != nil {
					t.Error(err)
					return
				}
				frames.Add(1)
				if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "fixture"), time.Now().Add(time.Second)); err != nil {
					t.Error(err)
				}
			})
			candidate.Channel.Outbound = &contradictoryWebSocketOutbound{OutboundTransformer: candidate.Channel.Outbound.(*responses.OutboundTransformer)}
			processor.channelSelector = &staticChannelSelector{candidates: []*ChannelModelsCandidate{candidate, candidate}}
			processCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := processor.Process(processCtx, &httpclient.Request{Method: http.MethodPost, Body: fmt.Appendf(nil, `{"model":"gpt-4","input":"hello","max_output_tokens":128,"stream":%t}`, stream)})
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
			require.EqualValues(t, 1, frames.Load())
			require.Zero(t, posts.Load())
			row := db.RequestExecution.Query().OnlyX(ctx)
			require.Equal(t, objects.RequestExecutionDispatchStarted, row.Selection.Dispatch)
			require.True(t, row.Failure.MayHaveExecuted)
			require.False(t, row.Failure.ConfirmedUnsent)
			require.Equal(t, budgetcharge.StatusUnknown, db.BudgetCharge.Query().OnlyX(ctx).Status)
			require.Zero(t, db.BudgetPosting.Query().CountX(ctx))
			require.Zero(t, db.UsageLog.Query().CountX(ctx))
		})
	}
}

func safetyCompletedResponse(id string) []byte {
	return fmt.Appendf(nil, `{"type":"response.completed","response":{"id":%q,"model":"gpt-4","status":"completed","output":[{"id":"msg_%s","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, id, id)
}

func TestLocalWebSocketMessageLimitPreservesParentThroughOrchestrator(t *testing.T) {
	var frames, upgrades, posts atomic.Int32
	var child atomic.Pointer[[]byte]
	ctx, processor, db, _, lane := responsesSafetyGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			posts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		upgrades.Add(1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, http.Header{responses.MaxMessageBytesHeader: {"2048"}})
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
			n := frames.Add(1)
			id := "parent"
			if n > 1 {
				child.Store(&body)
				id = "child"
			}
			if err := conn.WriteMessage(websocket.TextMessage, safetyCompletedResponse(id)); err != nil {
				t.Error(err)
				return
			}
		}
	})
	processCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	call := func(body []byte) error {
		_, err := processor.Process(processCtx, &httpclient.Request{Method: http.MethodPost, Body: body})
		return err
	}
	require.NoError(t, call([]byte(`{"model":"gpt-4","input":"root","max_output_tokens":128}`)))
	parent := lane.Record()
	require.Equal(t, "parent", parent.ID)
	require.True(t, lane.CanContinue(parent))
	postings := db.BudgetPosting.Query().CountX(ctx)
	require.Positive(t, postings)
	err := call(fmt.Appendf(nil, `{"model":"gpt-4","previous_response_id":"parent","input":%q,"max_output_tokens":128}`, strings.Repeat("x", 4096)))
	require.ErrorIs(t, err, httpclient.ErrWebSocketMessageTooLarge)
	require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
	require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	require.Equal(t, http.StatusRequestEntityTooLarge, ExtractStatusCodeFromError(err))
	require.Equal(t, parent, lane.Record())
	require.True(t, lane.CanContinue(parent))
	require.EqualValues(t, 1, frames.Load())
	require.Equal(t, postings, db.BudgetPosting.Query().CountX(ctx))
	local := db.RequestExecution.Query().Order(ent.Desc("id")).FirstX(ctx)
	require.Equal(t, objects.RequestExecutionDispatchPending, local.Selection.Dispatch)
	require.True(t, local.Failure.ConfirmedUnsent)
	require.False(t, local.Failure.MayHaveExecuted)
	require.Equal(t, "websocket_message_too_large", local.Failure.Code)
	require.NoError(t, call([]byte(`{"model":"gpt-4","previous_response_id":"parent","input":"small","max_output_tokens":128}`)))
	require.Equal(t, "parent", gjson.GetBytes(*child.Load(), "previous_response_id").String())
	require.EqualValues(t, 2, frames.Load())
	require.EqualValues(t, 1, upgrades.Load())
	require.Zero(t, posts.Load())
	require.Equal(t, "child", lane.Record().ID)
	charges := db.BudgetCharge.Query().Order(ent.Asc("execution_id")).AllX(ctx)
	require.Len(t, charges, 3)
	require.Equal(t, budgetcharge.StatusSettled, charges[0].Status)
	require.Equal(t, budgetcharge.StatusReleased, charges[1].Status)
	require.Nil(t, charges[1].Actual)
	require.Equal(t, budgetcharge.StatusSettled, charges[2].Status)
	require.Equal(t, 2*postings, db.BudgetPosting.Query().CountX(ctx))
}

func TestContradictoryEvidenceBlocksAddressAndModelRetry(t *testing.T) {
	candidate := stickyTestCandidate(1, 0)
	candidate.Models = []biz.ChannelModelEntry{{ActualModel: "first"}, {ActualModel: "second"}}
	candidate.Channel.BaseURL = "https://first.example/v1"
	candidate.Channel.Settings = &objects.ChannelSettings{
		AddressFailover: true,
		UpstreamAddresses: []objects.ChannelUpstreamAddress{
			{ID: "first", URL: candidate.Channel.BaseURL, Enabled: true},
			{ID: "second", URL: "https://second.example/v1", Enabled: true},
		},
		RetryableStatusCodes:   []int{503},
		RetryableErrorPatterns: []objects.RetryableErrorPattern{{Pattern: "retry-fixture"}},
	}
	outbound := &PersistentOutboundTransformer{state: &PersistenceState{CurrentCandidate: candidate}}
	for _, cause := range []error{
		&httpclient.Error{StatusCode: http.StatusServiceUnavailable},
		pipeline.ErrEmptyResponse,
		errors.New("retry-fixture"),
	} {
		err := errors.Join(cause, httpclient.ErrRequestNotSent, httpclient.ErrRequestMayHaveExecuted)
		require.False(t, outbound.CanRetry(err))
		require.False(t, outbound.CanRetryAfterTimeout(err))
		require.False(t, outbound.retryAddress)
	}
}

func TestLocalDialProtectionDoesNotSpendAddressRetry(t *testing.T) {
	candidate := stickyTestCandidate(1, 0)
	candidate.Models = []biz.ChannelModelEntry{{ActualModel: "first"}, {ActualModel: "second"}}
	candidate.Channel.BaseURL = "https://first.example/v1"
	candidate.Channel.Settings = &objects.ChannelSettings{
		AddressFailover: true,
		UpstreamAddresses: []objects.ChannelUpstreamAddress{
			{ID: "first", URL: candidate.Channel.BaseURL, Enabled: true},
			{ID: "second", URL: "https://second.example/v1", Enabled: true},
		},
		RetryableStatusCodes: []int{503},
	}
	outbound := &PersistentOutboundTransformer{state: &PersistenceState{
		CurrentCandidate: candidate, ChannelModelsCandidates: []*ChannelModelsCandidate{candidate, stickyTestCandidate(2, 0)},
	}}
	local := &llm.ResponseError{StatusCode: 503, Cause: errors.Join(httpclient.ErrRequestNotSent, httpclient.ErrWebSocketDialProtected)}
	require.False(t, isUpstreamAddressFailure(local))
	require.False(t, outbound.CanRetry(local))
	require.False(t, outbound.CanRetryAfterTimeout(local))
	require.False(t, outbound.retryAddress)
	require.True(t, outbound.HasMoreChannels(), "the existing cross-channel fallback policy is independent of address failure evidence")
	require.Equal(t, biz.HealthGateOutcomeNeutral, classifyHealthGateOutcome(t.Context(), local))
	require.Equal(t, tgNeutral, tgClassify(t.Context(), local))
	require.True(t, outbound.CanRetry(&httpclient.Error{StatusCode: 503}), "a real upstream 503 still permits configured address failover")
	require.True(t, outbound.retryAddress)
}

func TestWebSocketContinuationRecoveryStopsAtSecondFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		frame   string
		recover bool
	}{
		{"400", `{"type":"error","status":400,"code":"previous_response_not_found"}`, true},
		{"409", `{"type":"error","status":409,"code":"previous_response_not_found"}`, true},
		{"no status", `{"type":"error","code":"previous_response_not_found"}`, true},
		{"response null", `{"type":"error","status":400,"code":"previous_response_not_found","response":null}`, false},
		{"usage null", `{"type":"error","status":400,"code":"previous_response_not_found","usage":null}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frames, posts atomic.Int32
			var restored atomic.Pointer[[]byte]
			ctx, processor, db, _, lane := responsesSafetyGateway(t, func(w http.ResponseWriter, r *http.Request) {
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
						err = conn.WriteMessage(websocket.TextMessage, safetyCompletedResponse("parent"))
					case 2:
						if gjson.GetBytes(body, "previous_response_id").String() != "parent" {
							t.Error("the refusal must target a real native delta")
						}
						err = conn.WriteMessage(websocket.TextMessage, []byte(tc.frame))
					case 3:
						restored.Store(&body)
						err = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "recovery failed"), time.Now().Add(time.Second))
						if err != nil {
							t.Error(err)
						}
						return
					default:
						t.Error("a failed recovery was replayed")
						return
					}
					if err != nil {
						t.Error(err)
						return
					}
				}
			})
			processCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := processor.Process(processCtx, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","input":"root","max_output_tokens":128}`)})
			require.NoError(t, err)
			parent := lane.Record()
			_, err = processor.Process(processCtx, &httpclient.Request{Method: http.MethodPost, Body: []byte(`{"model":"gpt-4","previous_response_id":"parent","input":"follow-up","max_output_tokens":128}`)})
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.NotErrorIs(t, err, shared.ErrUpstreamContinuationRejected, "only the final real error may escape a failed recovery")
			require.Zero(t, posts.Load())
			charges := db.BudgetCharge.Query().Order(ent.Asc("execution_id")).AllX(ctx)
			require.Equal(t, budgetcharge.StatusSettled, charges[0].Status)
			if tc.recover {
				require.EqualValues(t, 3, frames.Load())
				require.NotNil(t, restored.Load())
				require.False(t, gjson.GetBytes(*restored.Load(), "previous_response_id").Exists())
				require.Contains(t, string(*restored.Load()), "root")
				require.Contains(t, string(*restored.Load()), "follow-up")
				require.Len(t, charges, 3)
				require.Equal(t, budgetcharge.StatusReleased, charges[1].Status)
				require.Equal(t, budgetcharge.StatusUnknown, charges[2].Status)
			} else {
				require.EqualValues(t, 2, frames.Load())
				require.Nil(t, restored.Load())
				require.Len(t, charges, 2)
				require.Equal(t, budgetcharge.StatusUnknown, charges[1].Status)
			}
			require.Equal(t, parent.RecoveredRefusals, lane.Record().RecoveredRefusals, "only a successful recovery can advance refusal backoff")
		})
	}
}
