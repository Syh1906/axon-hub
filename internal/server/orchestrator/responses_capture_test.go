package orchestrator

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesRejectIncompleteStoredTool(t *testing.T) {
	for _, item := range []string{
		`{"type":"function_call","call_id":"c","name":"read","arguments":"{"}`,
		`{"type":"function_call","call_id":"c","name":"read","arguments":"{}","status":"incomplete"}`,
		`{"type":"custom_tool_call","call_id":"c","name":"apply"}`,
		`{"type":"tool_search_call","execution":"client","arguments":{}}`,
	} {
		_, _, record := decodeResponseSessionRecord([]byte(`{"input":"go"}`), []byte(`{"id":"r","status":"completed","output":[`+item+`]}`))
		require.Nil(t, record)
	}
}

func TestResponsesNativeToolHistory(t *testing.T) {
	const call = `{"type":"tool_search_call","id":"ts","call_id":"s","execution":"client","arguments":{"query":"docs"},"status":"completed"}`
	const result = `{"type":"tool_search_output","call_id":"s","execution":"client","tools":[],"status":"completed"}`
	ctx := shared.WithSessionScope(shared.WithResponsesAPI(t.Context()), "scope")
	capture := new(responsesCompletion)
	capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":` + call + `}`)})
	capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"tool_search_call","id":"ts"}]}}`)})
	store := newResponsesSessionStore()
	store.record(ctx, []byte(`{"input":[]}`), capture.body)
	body, _, err := store.prepare(ctx, []byte(`{"model":"test","previous_response_id":"r","input":[`+result+`]}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"test","input":[`+call+`,`+result+`]}`, string(body))

	for _, bad := range []string{
		`{"type":"response.output_item.done","output_index":2,"item":` + call + `}`,
		`{"type":"response.output_item.done","output_index":0,"item":` + call + `}`,
	} {
		capture = new(responsesCompletion)
		capture.observe(&httpclient.StreamEvent{Data: []byte(bad)})
		capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"tool_search_call","id":"different","execution":"client","call_id":"x","arguments":{}}]}}`)})
		require.True(t, capture.metadataOnly)
	}
}

func TestNativeMediaPendingCallSurvivesSnapshotEviction(t *testing.T) {
	lane := shared.NewResponsesLane("video", shared.NewResponsesBudget(1))
	defer lane.Close()
	c := newResponsesContinuation(nil, []byte(`{"input":"first"}`))
	c.lane, c.retain, c.complete = lane, true, true
	c.capture.budget = lane.Budget()
	c.capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"video_metadata_call","call_id":"lookup","execution":"client","video_id":"clip","status":"completed"}}`)})
	c.capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"id":"parent","status":"completed","output":[]}}`)})
	ctx := shared.WithSessionScope(t.Context(), "scope")
	c.accept(shared.WithResponsesLane(ctx, lane))
	require.Nil(t, lane.Record().Snapshot)
	require.True(t, lane.Record().PendingVideo)
	store := newResponsesSessionStore()
	store.record(ctx, []byte(`{"previous_response_id":"unavailable"}`), []byte(`{"id":"parent","status":"completed","output":[{"type":"video_metadata_call","call_id":"lookup","execution":"client","video_id":"clip","status":"completed"}]}`))
	parent := store.lookup(ctx, "parent")
	require.NotNil(t, parent)
	require.False(t, parent.complete)
	require.True(t, parent.pendingVideo)
}

func TestResponsesSparseTerminalKeepsCompletedToolInHistory(t *testing.T) {
	lane := shared.NewResponsesLane("sparse", shared.NewResponsesBudget(4096))
	defer lane.Close()
	c := newResponsesContinuation(nil, []byte(`{"input":"first"}`))
	c.lane, c.retain, c.complete = lane, true, true
	c.capture.budget = lane.Budget()
	item := `{"type":"function_call","call_id":"t","name":"tool","arguments":"{}"}`
	c.capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`)})
	c.capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"id":"previous","status":"completed","output":[]}}`)})
	c.accept(shared.WithResponsesLane(t.Context(), lane))
	history := lane.Record().Snapshot
	require.NotNil(t, history)
	require.Len(t, history.Output, 1)
	require.JSONEq(t, item, string(history.Output[0]))
}

func TestResponsesSparseHistoryKeepsLiteralCodeWithinBudget(t *testing.T) {
	code := strings.Repeat("<>&", 1024)
	lane := shared.NewResponsesLane("sparse-code", shared.NewResponsesBudget(16<<10))
	t.Cleanup(lane.Close)
	c := newResponsesContinuation(nil, []byte(`{"input":"first"}`))
	c.lane, c.retain, c.complete = lane, true, true
	c.capture.budget = lane.Budget()
	for _, event := range []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"m","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"delta":"` + code + `"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"f","call_id":"call","name":"run","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"html\":\"` + code + `\"}"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"f","type":"function_call"}}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"custom_tool_call","id":"t","call_id":"edit","name":"apply"}}`,
		`{"type":"response.custom_tool_call_input.delta","output_index":2,"delta":"line\n` + code + `"}`,
		`{"type":"response.completed","response":{"id":"parent","status":"completed","output":[{"id":"m","type":"message"},{"id":"f","type":"function_call"},{"id":"t","type":"custom_tool_call"}]}}`,
	} {
		c.capture.observe(&httpclient.StreamEvent{Data: []byte(event)})
	}
	c.accept(shared.WithResponsesLane(t.Context(), lane))
	snapshot := lane.Record().Snapshot
	require.NotNil(t, snapshot)
	body, err := expandResponsesSnapshot([]byte(`{"previous_response_id":"parent","input":"next"}`), snapshot)
	require.NoError(t, err)
	require.Equal(t, 3, strings.Count(string(body), code))
	require.JSONEq(t, `{"input":[{"type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":"`+code+`"}]},{"type":"function_call","id":"f","call_id":"call","name":"run","arguments":"{\"html\":\"`+code+`\"}"},{"type":"custom_tool_call","id":"t","call_id":"edit","name":"apply","input":"line\n`+code+`"},{"type":"message","role":"user","content":"next"}]}`, string(body))
}

func TestResponsesCaptureCommitsActualProviderIdentity(t *testing.T) {
	// Given
	lane := shared.NewResponsesLane("lane", shared.NewResponsesBudget(64<<20))
	t.Cleanup(lane.Close)
	ctx := shared.WithResponsesLane(t.Context(), lane)
	continuation := newResponsesContinuation(nil, []byte(`{"input":"root"}`))
	continuation.complete = true
	continuation.retain = true
	continuation.capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"id":"actual_provider_id","status":"completed","output":[{"id":"actual_item_id","type":"message"}]}}`)})
	// When
	continuation.accept(ctx)
	// Then
	record := lane.Record()
	require.Equal(t, "actual_provider_id", record.ID)
	require.NotNil(t, record.Snapshot)
	require.JSONEq(t, `{"id":"actual_item_id","type":"message"}`, string(record.Snapshot.Output[0]))
}

func TestResponsesCapture16MiBBoundary(t *testing.T) {
	for _, size := range []int{(16 << 20) - 1, (16 << 20) + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			// Given
			terminal := []byte(`{"type":"response.completed","response":{"id":"provider_id","status":"completed","output":[]}}`)
			capture := &responsesCompletion{}
			deltaPrefix := `{"type":"response.output_text.delta","delta":"`
			delta := []byte(deltaPrefix + strings.Repeat("x", size-len(terminal)-len(deltaPrefix)-2) + `"}`)
			capture.observe(&httpclient.StreamEvent{Data: delta})
			// When
			capture.observe(&httpclient.StreamEvent{Data: terminal})
			// Then
			require.Equal(t, size, capture.bytes)
			require.Equal(t, size > 16<<20, capture.overflow)
		})
	}
}

func TestResponsesCaptureOverflowNeverCertifiesPrefix(t *testing.T) {
	// Given
	lane := shared.NewResponsesLane("lane", shared.NewResponsesBudget(64<<20))
	t.Cleanup(lane.Close)
	ctx := shared.WithResponsesLane(t.Context(), lane)
	c := newResponsesContinuation(nil, []byte(`{"input":"root"}`))
	c.complete = true
	c.capture.bytes = 16 << 20
	// When
	c.capture.observe(&httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"id":"provider_id","status":"completed","output":[]}}`)})
	c.accept(ctx)
	// Then
	require.Equal(t, "provider_id", lane.Record().ID)
	require.Nil(t, lane.Record().Snapshot)
}

func TestResponsesMergedWarmupRetentionAcrossAttempts(t *testing.T) {
	const limit, warmup = 4096, 3000
	budget := shared.NewResponsesBudget(limit)
	lane := shared.NewResponsesLane("merged", budget)
	ctx := shared.WithResponsesLane(shared.WithResponsesWebSocket(t.Context()), lane)
	require.True(t, budget.Replace(0, warmup))
	lane.SetWarmupReservation(warmup)
	body := []byte(`{"input":[{"role":"user","content":"` + strings.Repeat("x", warmup+100) + `"}]}`)
	c := newResponsesContinuation(nil, body)
	p := &PersistentOutboundTransformer{state: &PersistenceState{ResponsesContinuation: c}}
	for attempt := range 2 {
		outgoing, err := prepareResponsesAttemptBody(ctx, p, responsesAttemptTarget{origin: shared.ResponsesOrigin{Format: "openai/responses-ws"}})
		require.NoError(t, err)
		c.captureAttemptBody(outgoing)
		require.False(t, budget.Replace(0, limit-warmup), "the new suffix also needs a reservation")
		if attempt == 0 {
			c.releaseRetention()
			require.Equal(t, warmup, lane.TakeWarmupReservation())
			require.True(t, budget.Replace(0, limit-warmup))
			require.False(t, budget.Replace(0, 1))
			require.True(t, budget.Replace(limit-warmup, 0))
			lane.SetWarmupReservation(warmup)
		}
	}
	c.capture.body = []byte(`{"id":"next","status":"completed","output":[]}`)
	require.True(t, c.accept(ctx))
	require.Zero(t, lane.TakeWarmupReservation())
	snapshot := lane.Record().Snapshot
	require.NotNil(t, snapshot)
	require.JSONEq(t, string(body), `{"input":[`+string(snapshot.Input[0])+`]}`)
	lane.Close()
	require.True(t, budget.Replace(0, limit))
	require.False(t, budget.Replace(0, 1))
}

func TestResponsesCaptureRetainsFullSnapshotAtAggregateLimit(t *testing.T) {
	// Given
	body := []byte(`{"id":"provider_id","status":"completed","output":[{"type":"message"}]}`)
	input := []json.RawMessage{json.RawMessage(`{"type":"message","content":"input"}`)}
	inputBytes := len(input[0])
	snapshotBytes := shared.NewResponsesSnapshot(nil, input, []json.RawMessage{json.RawMessage(`{"type":"message"}`)}).Size()
	budget := shared.NewResponsesBudget(max(inputBytes+len(body), snapshotBytes))
	lane := shared.NewResponsesLane("lane", budget)
	t.Cleanup(lane.Close)
	continuation := newResponsesContinuation(nil, []byte(`{"input":[]}`))
	continuation.complete = true
	continuation.retain = true
	continuation.input = input
	continuation.retentionBytes = inputBytes
	continuation.lane = lane
	continuation.capture.body = body
	continuation.capture.budget = budget
	continuation.capture.retained = len(body)
	require.True(t, budget.Replace(0, inputBytes+len(body)))
	ctx := shared.WithResponsesLane(t.Context(), lane)

	// When
	continuation.accept(ctx)

	// Then
	record := lane.Record()
	require.NotNil(t, record.Snapshot)
	require.Len(t, record.Snapshot.Input, 1)
	require.Len(t, record.Snapshot.Output, 1)
}

func TestResponsesCaptureSharedBudgetRetainsMultipleLanes(t *testing.T) {
	// Given
	body := []byte(`{"id":"provider_id","status":"completed","output":[{"type":"message"}]}`)
	input := []json.RawMessage{json.RawMessage(`{"type":"message","content":"input"}`)}
	inputBytes := len(input[0])
	reservation := inputBytes + len(body)
	snapshotBytes := shared.NewResponsesSnapshot(nil, input, []json.RawMessage{json.RawMessage(`{"type":"message"}`)}).Size()
	budget := shared.NewResponsesBudget(2 * max(reservation, snapshotBytes))
	lanes := []*shared.ResponsesLane{
		shared.NewResponsesLane("lane-1", budget),
		shared.NewResponsesLane("lane-2", budget),
	}
	for _, lane := range lanes {
		t.Cleanup(lane.Close)
	}

	for _, lane := range lanes {
		continuation := newResponsesContinuation(nil, []byte(`{"input":[]}`))
		continuation.complete = true
		continuation.retain = true
		continuation.input = input
		continuation.retentionBytes = inputBytes
		continuation.lane = lane
		continuation.capture.body = body
		continuation.capture.budget = budget
		continuation.capture.retained = len(body)
		require.True(t, budget.Replace(0, reservation))

		// When
		continuation.accept(shared.WithResponsesLane(t.Context(), lane))

		// Then
		require.NotNil(t, lane.Record().Snapshot)
	}
}

func TestResponsesCaptureErrorCleanupReleasesReservationsOnce(t *testing.T) {
	// Given
	body := []byte(`{"id":"provider_id","status":"completed"}`)
	inputBytes := 32
	budget := shared.NewResponsesBudget(inputBytes + len(body))
	lane := shared.NewResponsesLane("lane", budget)
	t.Cleanup(lane.Close)
	continuation := newResponsesContinuation(nil, []byte(`{"input":[]}`))
	continuation.retentionBytes = inputBytes
	continuation.lane = lane
	continuation.capture.body = []byte(`not-json`)
	continuation.capture.budget = budget
	continuation.capture.retained = len(continuation.capture.body)
	require.True(t, budget.Replace(0, inputBytes+continuation.capture.retained))

	// When
	continuation.accept(shared.WithResponsesLane(t.Context(), lane))
	continuation.releaseRetention()
	continuation.releaseCapture()
	continuation.releaseRetention()
	continuation.releaseCapture()

	// Then
	require.True(t, budget.Replace(0, inputBytes+len(continuation.capture.body)))
	require.True(t, budget.Replace(inputBytes+len(continuation.capture.body), 0))
}

func TestResponsesCaptureCloseReleasesReservationsOnce(t *testing.T) {
	// Given
	body := []byte(`{"id":"provider_id","status":"completed"}`)
	inputBytes := 32
	budget := shared.NewResponsesBudget(inputBytes + len(body))
	lane := shared.NewResponsesLane("lane", budget)
	t.Cleanup(lane.Close)
	continuation := newResponsesContinuation(nil, []byte(`{"input":[]}`))
	continuation.retentionBytes = inputBytes
	continuation.lane = lane
	continuation.capture.budget = budget
	continuation.capture.retained = len(body)
	require.True(t, budget.Replace(0, inputBytes+len(body)))
	stream := &responsesAcceptedStream{Stream: &consumingResponsesStream{}, continuation: continuation}

	// When
	require.NoError(t, stream.Close())
	require.NoError(t, stream.Close())

	// Then
	require.True(t, budget.Replace(0, inputBytes+len(body)))
	require.True(t, budget.Replace(inputBytes+len(body), 0))
}

func TestResponsesInterruptedSnapshotPreservesCompletedItems(t *testing.T) {
	// Given an existing tool turn followed by an intentionally interrupted response.
	lane := shared.NewResponsesLane("interrupted", shared.NewResponsesBudget(64<<20))
	t.Cleanup(lane.Close)
	ctx := shared.WithResponsesAttempt(shared.WithResponsesLane(t.Context(), lane), &shared.ResponsesAttempt{})
	shared.GetResponsesAttempt(ctx).SetOrigin(shared.ResponsesOrigin{Format: "openai/responses-ws", Generation: 7})
	parent := shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`{"role":"user","content":"root"}`)}, []json.RawMessage{json.RawMessage(`{"type":"function_call","call_id":"call1","arguments":"{}"}`)})
	c := newResponsesContinuation(nil, nil)
	c.parent = parent
	c.retain = true
	c.input = []json.RawMessage{json.RawMessage(`{"type":"function_call_output","call_id":"call1","output":"result"}`)}
	body := []byte(`{"id":"interrupted","status":"incomplete","incomplete_details":{"reason":"interrupted"},"output":[{"type":"reasoning","id":"rs1","encrypted_content":"opaque-complete-item","summary":[]}]}`)
	// When the API supplies only completed items at its interruption boundary.
	c.acceptInterrupted(ctx, body)
	// Then the entire prior lineage and the completed reasoning survive, without a live old socket.
	record := lane.Record()
	require.Equal(t, "interrupted", record.ID)
	require.Zero(t, record.Origin.Generation)
	require.Len(t, record.Snapshot.Items(), 4)
	require.Contains(t, string(record.Snapshot.Items()[3]), "opaque-complete-item")
	require.False(t, lane.CanContinue(record))
	c.releaseRetention()
	c.releaseCapture()
}
