package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestStreamDeliveryWebSocketDisconnectReleasesEveryLane(t *testing.T) {
	// Given: real loopback sockets with active, same-lane queued, and slot-waiting turns.
	started := make(chan struct{}, responsesWebSocketMaxActive)
	finished := make(chan *responsesWebSocketDispatcher, 1)
	queued := []string{"lane-a", "lane-a", "lane-a", "waiting-for-slot"}
	reserved := make(chan struct{}, responsesWebSocketMaxActive+len(queued))
	process := func(ctx context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		return orchestrator.ChatCompletionResult{}, ctx.Err()
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		d := newResponsesWebSocketDispatcher(ctx, cancel, conn, &responsesWebSocketWriter{conn: conn}, r, 0, process, nil, newResponsesWebSocketCache(nil))
		for {
			_, message, err := conn.ReadMessage()
			if err != nil {
				break
			}
			frame, envelopeErr := parseResponsesFrame(message)
			if envelopeErr != nil {
				t.Error(envelopeErr)
				break
			}
			lane, laneErr := d.lane(frame.streamID)
			if laneErr != nil || !d.reserve(len(message)) {
				t.Error("failed to reserve lane")
				break
			}
			d.dispatch(lane, frame)
			reserved <- struct{}{}
		}
		d.wait()
		finished <- d
	}))
	t.Cleanup(server.Close)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()
	for i := range responsesWebSocketMaxActive {
		message := []byte(`{"type":"response.create","stream_id":"lane-` + string(rune('a'+i)) + `","model":"gpt-test"}`)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, message))
	}
	for range responsesWebSocketMaxActive {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("active turn did not start")
		}
	}
	for _, lane := range queued {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"`+lane+`","model":"gpt-test"}`)))
	}
	for range responsesWebSocketMaxActive + len(queued) {
		select {
		case <-reserved:
		case <-time.After(5 * time.Second):
			t.Fatal("queued turn was not reserved")
		}
	}
	// When: the client closes while every active slot is occupied.
	require.NoError(t, conn.Close())
	// Then: all goroutines, active slots, pending slots, and lane tails are released.
	select {
	case d := <-finished:
		require.Empty(t, d.active)
		require.Empty(t, d.pending)
		for id, lane := range d.lanes {
			select {
			case <-lane.tail:
			default:
				t.Errorf("lane %s was not released", id)
			}
		}
		require.Empty(t, started, "canceled queued turns must not reach the processor")
		t.Logf("released %d lane tails and %d queued/active turns", len(d.lanes), responsesWebSocketMaxActive+len(queued))
	case <-time.After(5 * time.Second):
		t.Fatal("dispatcher did not quiesce")
	}
}

type expiringDeliveryStream struct {
	*responsesWebSocketDeliveryStream
}

func (s *expiringDeliveryStream) Deliver(ctx context.Context, _ func() (bool, error)) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestStreamDeliveryWebSocketTimeoutBeforeWriteIsLaneLocal(t *testing.T) {
	expiring := &expiringDeliveryStream{newResponsesWebSocketDeliveryStream("response.completed")}
	server := newResponsesWebSocketTestServer(t, func(_ context.Context, req *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if gjson.GetBytes(req.Body, "input").Str == "slow" {
			return orchestrator.ChatCompletionResult{ChatCompletionStream: expiring}, nil
		}
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"next","status":"completed","output":[]}`)}}, nil
	}, func(_ context.Context, err error) *httpclient.Error {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("wrong timeout reason: %v", err)
		}
		return &httpclient.Error{StatusCode: http.StatusGatewayTimeout}
	}, 100*time.Millisecond)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()
	timeout := responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"a","input":"slow"}`)
	require.EqualValues(t, http.StatusGatewayTimeout, gjson.GetBytes(timeout, "status").Int())
	require.Equal(t, "a", gjson.GetBytes(timeout, "stream_id").Str)
	require.False(t, expiring.DeliveryAcknowledged())
	next := responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"b","input":"next"}`)
	require.Equal(t, "next", gjson.GetBytes(next, "response.id").Str)
}

func TestStreamDeliveryWebSocketTurnContextsAreIndependent(t *testing.T) {
	// Given: two same-lane turns without a configured timeout.
	contexts := make(chan context.Context, 2)
	process := func(ctx context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		contexts <- ctx
		return orchestrator.ChatCompletionResult{ChatCompletionStream: newResponsesWebSocketDeliveryStream("response.completed")}, nil
	}
	server := newResponsesWebSocketTestServer(t, process, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	// When: consecutive turns complete while the connection remains open.
	for range 2 {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"lane-a","model":"gpt-test"}`)))
		_, data, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(data, "type").String())
	}
	first, second := <-contexts, <-contexts
	// Then: each turn has its own cancellation lifetime, independent of the open session.
	require.False(t, first == second, "turns reused the same context")
	for _, ctx := range []context.Context{first, second} {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("completed turn context was not released")
		}
	}
}
