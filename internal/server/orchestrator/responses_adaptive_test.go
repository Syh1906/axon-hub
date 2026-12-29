package orchestrator

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesAdaptiveBackoffCountsDeliveredTurns(t *testing.T) {
	lane := shared.NewResponsesLane("adaptive", shared.NewResponsesBudget(1<<20))
	t.Cleanup(lane.Close)
	attempt := &shared.ResponsesAttempt{}
	ctx := shared.WithResponsesAttempt(shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(t.Context()), lane), "scope"), attempt)
	origin := shared.ResponsesOrigin{ChannelID: 1, Model: "test", Auth: "first", Format: "openai/responses-ws", Generation: 1}
	lane.Remember(shared.ResponsesRecord{ID: "root", Origin: origin, Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`"start"`)}, nil)})
	turn := 0
	next := func(reject, full, reconnect bool) {
		t.Helper()
		turn++
		parent := lane.Record()
		require.True(t, lane.RegisterLease(parent.Origin, func(id string) bool { return id == parent.ID }, func() {}))
		if reconnect {
			lane.RetireLeases()
			origin.Generation++
		}
		input := []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":"question-%d"}`, parent.ID, turn))
		c := newResponsesContinuation(nil, input)
		p := &PersistentOutboundTransformer{state: &PersistenceState{ResponsesContinuation: c}}
		target := responsesAttemptTarget{origin: origin, forwardsID: true}
		body, err := prepareResponsesAttemptBody(ctx, p, target)
		require.NoError(t, err)
		require.Equal(t, !full, gjson.GetBytes(body, "previous_response_id").Exists(), "turn %d", turn)
		if reject {
			c.recoveryOrigin = &parent.Origin
			body, err = prepareResponsesAttemptBody(ctx, p, target)
			require.NoError(t, err)
			require.False(t, gjson.GetBytes(body, "previous_response_id").Exists())
			origin.Generation++
		}
		if full || reject {
			require.EqualValues(t, turn+1, gjson.GetBytes(body, "input.#").Int())
		}
		attempt.SetOrigin(origin)
		c.captureAttemptBody(body)
		c.capture.body = fmt.Appendf(nil, `{"id":"r%d","status":"completed","output":[]}`, turn)
		require.True(t, c.accept(ctx))
		require.False(t, c.accept(ctx), "a duplicate terminal cannot advance the backoff")
	}
	next(true, false, false)
	for _, count := range []int{4, 8, 16, 16} {
		next(true, false, false)
		require.EqualValues(t, count, lane.Record().FullTurnsLeft)
		refusals := lane.Record().RecoveredRefusals
		for i := range count {
			next(false, true, i == 1)
		}
		// Losing the socket just as the probe is due cannot count as
		// a successful probe or cause the next refusal to restart at four.
		next(false, true, true)
		require.Equal(t, refusals, lane.Record().RecoveredRefusals, "socket loss and local restoration must not count as another refusal")
	}
	next(false, false, false)
	require.Zero(t, lane.Record().RecoveredRefusals)
	require.Zero(t, lane.Record().FullTurnsLeft)
	next(true, false, false)
	require.EqualValues(t, 1, lane.Record().RecoveredRefusals)
	require.Zero(t, lane.Record().FullTurnsLeft)
	next(false, false, false)
	require.Zero(t, lane.Record().RecoveredRefusals)
}

func TestResponsesAdaptiveFullRequiresReplayableParent(t *testing.T) {
	for _, size := range []int{8, 12, 20} {
		t.Run(fmt.Sprintf("%dMiB", size), func(t *testing.T) {
			lane := shared.NewResponsesLane("large", shared.NewResponsesBudget(64<<20))
			t.Cleanup(lane.Close)
			origin := shared.ResponsesOrigin{ChannelID: 1, Model: "test", Auth: "original", Format: "openai/responses-ws", Generation: 2}
			image := json.RawMessage(`{"role":"user","content":[{"type":"input_image","image_url":"data:image/jpeg;base64,` + strings.Repeat("A", size<<20) + `"}]}`)
			parent := shared.ResponsesRecord{ID: "root", Origin: origin, Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{image}, nil)}
			lane.Remember(parent)
			require.True(t, lane.RegisterLease(origin, func(id string) bool { return id == "root" }, func() {}))
			ctx := shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(t.Context()), lane), "scope")
			input := []byte(`{"previous_response_id":"root","input":"next"}`)
			prepare := func(target shared.ResponsesOrigin) ([]byte, string) {
				t.Helper()
				c := newResponsesContinuation(nil, input)
				defer c.releaseRetention()
				body, err := prepareResponsesAttemptBody(ctx, &PersistentOutboundTransformer{state: &PersistenceState{ResponsesContinuation: c}}, responsesAttemptTarget{origin: target, forwardsID: true})
				require.NoError(t, err)
				return body, c.transfer().History
			}
			delta, _ := prepare(origin)
			require.Equal(t, input, delta, "size alone must not cause replay")
			parent.RecoveredRefusals, parent.FullTurnsLeft = 2, 4
			lane.Remember(parent)
			full, reason := prepare(origin)
			require.Equal(t, "adaptive_full", reason)
			require.Equal(t, string(image), gjson.GetBytes(full, "input.0").Raw)
			require.False(t, gjson.GetBytes(full, "previous_response_id").Exists())
			if size == 8 {
				other := origin
				other.Auth = "rotated"
				_, reason = prepare(other)
				require.Equal(t, "restored", reason, "a different credential cannot inherit the backoff")
			}
			lane.DropHistory("evicted")
			delta, _ = prepare(origin)
			require.Equal(t, input, delta, "a live socket is still useful without a replayable snapshot")
		})
	}
}
