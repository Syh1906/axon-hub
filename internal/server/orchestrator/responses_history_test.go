package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesStatuslessSSEHistorySurvivesDisabledLaneCache(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("cache=%t", enabled), func(t *testing.T) {
			executor := &mockExecutor{streamEvents: []*httpclient.StreamEvent{
				{Data: []byte(`{"type":"response.created","response":{"id":"resp_first","object":"response","status":"in_progress","model":"gpt-4","output":[]}}`)},
				{Data: []byte(`{"type":"response.done","response":{"id":"resp_first","object":"response","model":"gpt-4","output":[{"id":"msg_one","type":"message","role":"assistant","content":[{"type":"output_text","text":"first answer"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)},
			}}
			ctx, processor, _, source := responsesOriginGateway(t, executor)
			passthrough := true
			source.Channel.Settings = &objects.ChannelSettings{PassThroughBody: &passthrough}
			require.NoError(t, processor.SystemService.SetStoragePolicy(ctx, &biz.StoragePolicy{StoreRequestBody: false, StoreResponseBody: false}))
			lane := shared.NewResponsesLane("history", shared.NewResponsesBudget(4096))
			t.Cleanup(lane.Close)
			body := []byte(`{"model":"gpt-4","stream":true,"input":"first question"}`)
			lane.BeginUpload(len(body), "full", enabled)
			ws := shared.WithResponsesLane(shared.WithResponsesWebSocket(ctx), lane)
			result, err := processor.Process(ws, &httpclient.Request{Method: "POST", Body: body})
			require.NoError(t, err)
			stream := result.ChatCompletionStream
			for stream.Next() {
				_ = stream.Current()
			}
			require.NoError(t, stream.Err())
			if ack, ok := stream.(streams.DeliveryAcknowledger); ok {
				ack.AcknowledgeDelivery()
			}
			require.NoError(t, stream.Close())
			require.Equal(t, "resp_first", lane.Record().ID)
			require.Equal(t, enabled, lane.Record().Snapshot != nil)
			if !enabled {
				require.Equal(t, "disabled", lane.HistoryReason("resp_first"))
			}
			lane.Close()
			executor.response = &httpclient.Response{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"id":"resp_second","object":"response","status":"completed","model":"gpt-4","output":[],"usage":{"input_tokens":1,"output_tokens":0,"total_tokens":1}}`)}
			_, err = processor.Process(ctx, &httpclient.Request{Method: "POST", Body: []byte(`{"model":"gpt-4","previous_response_id":"resp_first","input":"next"}`)})
			require.NoError(t, err)
			require.Contains(t, string(executor.lastRequest.Body), "first question")
			require.Contains(t, string(executor.lastRequest.Body), "first answer")
			require.False(t, gjson.GetBytes(executor.lastRequest.Body, "previous_response_id").Exists())
		})
	}
}

func TestResponsesHistoryRequiresSuccessfulTerminal(t *testing.T) {
	for _, terminal := range []string{
		`{"type":"response.failed","response":{"id":"bad","output":[{"type":"message"}]}}`,
		`{"type":"response.completed","response":{"id":"bad","status":"failed","output":[{"type":"message"}]}}`,
		`{"type":"response.done","response":{"id":"bad","status":"incomplete","output":[{"type":"message"}]}}`,
		`{"type":"response.done","response":{"id":"bad","status":"","output":[{"type":"message"}]}}`,
		`{"type":"response.completed","response":{"output":[{"type":"message"}]}}`,
	} {
		lane := shared.NewResponsesLane("negative", shared.NewResponsesBudget(4096))
		t.Cleanup(lane.Close)
		ctx := shared.WithSessionScope(shared.WithResponsesLane(t.Context(), lane), "scope")
		store := newResponsesSessionStore()
		c := newResponsesContinuation(store, []byte(`{"input":"first"}`))
		c.complete, c.retain, c.lane = true, true, lane
		event := &httpclient.StreamEvent{Data: []byte(terminal)}
		c.capture.observe(event)
		c.accept(ctx)
		require.Empty(t, lane.Record().ID, terminal)
		stream := store.wrapStream(ctx, c.original, streams.SliceStream([]*httpclient.StreamEvent{event}), c)
		require.True(t, stream.Next())
		require.NoError(t, stream.Close())
		require.Empty(t, store.byResponse, terminal)
	}
}

func TestResponsesHistorySeparatesProviderAndDeliveredItems(t *testing.T) {
	for _, mode := range []string{"unchanged", "rewritten", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			store := newResponsesSessionStore()
			lane := shared.NewResponsesLane("one", shared.NewResponsesBudget(4096))
			t.Cleanup(lane.Close)
			ctx := shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(t.Context()), lane), "scope")
			c := newResponsesContinuation(store, []byte(`{"input":"question"}`))
			p := &PersistentOutboundTransformer{state: &PersistenceState{ResponsesContinuation: c}}
			body, err := prepareResponsesAttemptBody(ctx, p, responsesAttemptTarget{origin: shared.ResponsesOrigin{Format: "openai/responses"}})
			require.NoError(t, err)
			c.captureAttemptBody(body)
			provider := []byte(`{"id":"parent","status":"completed","output":[{"type":"message","content":"provider"}]}`)
			delivered := provider
			if mode == "interrupted" {
				delivered = []byte(`{"id":"parent","status":"incomplete","incomplete_details":{"reason":"interrupted"},"output":[{"type":"message","content":"finished"}]}`)
				c.acceptInterrupted(ctx, delivered)
				store.recordDetached(ctx, body, delivered, c)
			} else {
				c.capture.body = provider
				c.accept(ctx)
				if mode == "rewritten" {
					delivered = []byte(`{"id":"parent","status":"completed","output":[{"type":"message","content":"client"}]}`)
				}
				c.recordDelivered(ctx, store, body, delivered)
			}
			snapshot := lane.Record().Snapshot
			require.NotNil(t, snapshot)
			record := store.lookup(ctx, "parent")
			require.NotNil(t, record)
			require.True(t, record.complete)
			require.Same(t, &snapshot.Input[0][0], &record.input[0][0])
			if mode == "rewritten" {
				require.Contains(t, string(snapshot.Output[0]), "provider")
				require.Contains(t, string(record.output[0]), "client")
			} else {
				require.Same(t, &snapshot.Output[0][0], &record.output[0][0])
			}
		})
	}
}

func TestResponsesCapacityMissAfterActualReservationFailure(t *testing.T) {
	for _, tc := range []struct {
		stage string
		limit int
	}{
		{"input", 1}, {"rewrite", 8}, {"item", 16}, {"terminal", 32}, {"snapshot", 96},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			budget := shared.NewResponsesBudget(tc.limit)
			lane := shared.NewResponsesLane("limited", budget)
			t.Cleanup(lane.Close)
			ctx := shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(t.Context()), lane), "scope")
			c := newResponsesContinuation(nil, []byte(`{"input":"root"}`))
			p := &PersistentOutboundTransformer{state: &PersistenceState{ResponsesContinuation: c}}
			target := responsesAttemptTarget{origin: shared.ResponsesOrigin{Format: "openai/responses"}, forwardsID: true}
			body, err := prepareResponsesAttemptBody(ctx, p, target)
			require.NoError(t, err)
			if tc.stage == "rewrite" {
				body = []byte(`{"input":"expanded by plugin"}`)
			}
			c.captureAttemptBody(body)
			var observed string
			c.capture.observeHistory = func(reason string) { observed = reason }
			if tc.stage == "item" {
				c.capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","content":"already done"}}`)})
			}
			c.capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"id":"previous","status":"completed","output":[]}}`)})
			c.accept(ctx)
			require.Equal(t, "capacity", observed)
			require.Nil(t, lane.Record().Snapshot)
			require.True(t, budget.Replace(0, tc.limit), "the failed reservation must not leak")
			require.True(t, budget.Replace(tc.limit, 0))
			p.state.ResponsesContinuation = newResponsesContinuation(nil, []byte(`{"previous_response_id":"previous","input":"next"}`))
			ctx = context.WithValue(ctx, responsesPreviousIDContextKey{}, "previous")
			_, err = prepareResponsesAttemptBody(ctx, p, target)
			require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
			require.Contains(t, responsesHistoryFailure(ctx), "capacity")
		})
	}
}

func TestResponsesRejectedMediaDoesNotCommitRecovery(t *testing.T) {
	body := []byte(`{"model":"gpt-4","previous_response_id":"parent","input":"delta"}`)
	c := newResponsesContinuation(nil, body)
	c.owner = &shared.ResponsesRecord{ID: "parent", Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`{"role":"user","content":"first"}`)}, nil)}
	selection := &objects.RequestExecutionSelection{Transfer: &objects.ResponsesTransfer{ClientMode: "delta"}}
	p := &PersistentOutboundTransformer{media: llm.ResponsesMedia{Audio: true}, state: &PersistenceState{
		ResponsesContinuation: c,
		CurrentCandidate:      &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{ID: 1}}},
		RequestExec:           &ent.RequestExecution{Selection: selection},
	}}
	raw := &httpclient.Request{Body: body}
	err := p.restoreNativeContinuation(t.Context(), raw)
	require.ErrorIs(t, err, errResponsesHistoryRejected)
	require.Nil(t, selection.Transfer.RestoredBytes)
	require.Empty(t, selection.Transfer.History)
	require.Equal(t, body, raw.Body)
}
