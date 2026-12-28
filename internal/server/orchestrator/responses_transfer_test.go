package orchestrator

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesTransferRetryKeepsOnlyCurrentRecovery(t *testing.T) {
	lane := shared.NewResponsesLane("retry", shared.NewResponsesBudget(1<<20))
	t.Cleanup(lane.Close)
	ctx := shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(t.Context()), lane), "scope")
	origin := shared.ResponsesOrigin{ChannelID: 1, Format: "openai/responses-ws", Model: "model", Generation: 1}
	lane.Remember(shared.ResponsesRecord{ID: "parent", Origin: origin, Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`{"role":"user","content":"root"}`)}, nil)})
	require.True(t, lane.RegisterLease(origin, func(string) bool { return true }, func() {}))
	body := []byte(`{"previous_response_id":"parent","input":"next"}`)
	turn := newResponsesContinuation(nil, body)
	turn.clientBytes, turn.clientMode = len(body), "delta"
	p := &PersistentOutboundTransformer{state: &PersistenceState{ResponsesContinuation: turn}}
	full, err := prepareResponsesAttemptBody(ctx, p, responsesAttemptTarget{origin: shared.ResponsesOrigin{ChannelID: 2, Format: "openai/responses"}})
	require.NoError(t, err)
	first := turn.transfer()
	require.Equal(t, new(len(full)), first.RestoredBytes)
	require.Equal(t, "restored", first.History)
	require.Nil(t, first.UpstreamBytes)

	delta, err := prepareResponsesAttemptBody(ctx, p, responsesAttemptTarget{origin: origin, forwardsID: true})
	require.NoError(t, err)
	require.Equal(t, body, delta)
	retry := turn.transfer()
	require.Equal(t, new(len(body)), retry.ClientBytes)
	require.Nil(t, retry.RestoredBytes)
	require.Empty(t, retry.History)
	require.Equal(t, new(len(full)), first.RestoredBytes)
	turn.releaseRetention()
}

func TestResponsesTransferLegacySelectionAndCacheCommit(t *testing.T) {
	var legacy objects.RequestExecutionSelection
	require.NoError(t, json.Unmarshal([]byte(`{"upstream_transport":"websocket"}`), &legacy))
	require.Nil(t, legacy.Transfer)
	require.Nil(t, legacy.FinalExecutionSelection())

	lane := shared.NewResponsesLane("snapshot", shared.NewResponsesBudget(4096))
	t.Cleanup(lane.Close)
	ctx := shared.WithResponsesLane(t.Context(), lane)
	c := newResponsesContinuation(nil, []byte(`{"input":"hello"}`))
	c.retain, c.complete = true, true
	selection := objects.RequestExecutionSelection{Transfer: c.transfer()}
	c.capture.observeHistory = selection.ObserveResponsesHistory()
	observe := selection.ObserveWebSocket()
	dispatched := selection
	c.remember(ctx, []byte(`{"id":"turn","status":"completed","output":[]}`))
	lane.DropHistory("expired")
	observe(&objects.ChannelWebSocketEvidence{State: "verified"})
	final := dispatched.FinalExecutionSelection()
	require.Equal(t, "stored", final.Transfer.History)
	require.Equal(t, "verified", final.WebSocketEvidence.State)
	require.Empty(t, selection.Transfer.History)
}

func TestResponsesTransferRecoveryFailureReasons(t *testing.T) {
	ctx, db := setupTest(t)
	_, service, _, _ := setupTestServices(t, db)
	for _, tc := range []struct{ reason, detail string }{
		{"expired", "expired"}, {"evicted", "evicted"}, {"disabled", "disabled"}, {"incomplete", "complete conversation history"}, {"capacity", "capacity"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			lane := shared.NewResponsesLane("history", shared.NewResponsesBudget(4096))
			t.Cleanup(lane.Close)
			origin := shared.ResponsesOrigin{ChannelID: 1, Format: "openai/responses", Model: "model"}
			lane.Remember(shared.ResponsesRecord{ID: "old", Origin: origin, Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`"question"`)}, nil)})
			lane.DropHistory(tc.reason)
			req := db.Request.Create().SetModelID("model").SetStatus("processing").SetRequestBody([]byte(`{}`)).SaveX(ctx)
			state := &PersistenceState{Request: req, RequestService: service, ResponsesContinuation: newResponsesContinuation(nil, []byte(`{"previous_response_id":"old","input":"next"}`))}
			turnCtx := shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(ctx), lane), "scope")
			require.Equal(t, "missing", responsesHistoryReason(context.WithValue(turnCtx, responsesPreviousIDContextKey{}, "other")))
			turnCtx = context.WithValue(turnCtx, responsesPreviousIDContextKey{}, "old")
			body, err := prepareResponsesAttemptBody(turnCtx, &PersistentOutboundTransformer{state: state}, responsesAttemptTarget{origin: origin, forwardsID: true})
			require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
			require.Nil(t, body)
			persistRequestFailure(turnCtx, state, err)
			failure := db.Request.GetX(ctx, req.ID).Failure
			require.NotNil(t, failure)
			require.Equal(t, "previous_response_not_found", failure.Code)
			require.Contains(t, failure.Message, tc.detail)
		})
	}
}
