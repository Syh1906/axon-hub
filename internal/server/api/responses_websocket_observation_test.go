package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesWebSocketTurnSequenceFollowsSocketReadOrder(t *testing.T) {
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	started := make(chan struct{}, 1)
	turns := make(chan contexts.ResponsesWebSocketTurn, responsesWebSocketMaxPending+2)
	server := newResponsesWebSocketTestServer(t, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		turn, ok := contexts.GetResponsesWebSocketTurn(ctx)
		if !ok || request.Headers.Get(responses.WebSocketConnectionHeader) != "" || request.RawRequest.Header.Get(responses.WebSocketConnectionHeader) != "" {
			return orchestrator.ChatCompletionResult{}, errors.New("missing correlation or leaked private negotiation header")
		}
		turns <- turn
		if gjson.GetBytes(request.Body, "input").Str == "block" {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return orchestrator.ChatCompletionResult{}, ctx.Err()
			}
		}
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"done","status":"completed","output":[]}`)}}, nil
	}, nil)
	dial := func(header string) (*websocket.Conn, string) {
		conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", http.Header{responses.WebSocketConnectionHeader: {header}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		return conn, response.Header.Get(responses.WebSocketConnectionHeader)
	}
	conn, id := dial("1")
	require.Regexp(t, `^[0-9a-f]{32}$`, id)

	// Warmups count even though they never reach process. Interrupts do not.
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"m","generate":false,"input":"warm"}`)))
	for range 3 {
		_, _, err := conn.ReadMessage()
		require.NoError(t, err)
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.interrupt","response_id":"unknown"}`)))
	_, interrupted, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "error", gjson.GetBytes(interrupted, "type").Str)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"private-lane","model":"m","input":"block"}`)))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not start")
	}
	for range responsesWebSocketMaxPending - 1 {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"private-lane","model":"m","input":"queued"}`)))
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"rejected-private-lane","model":"m","input":"rejected"}`)))
	_, rejected, err := conn.ReadMessage()
	require.NoError(t, err)
	require.EqualValues(t, 429, gjson.GetBytes(rejected, "status").Int())
	close(release)
	for range responsesWebSocketMaxPending {
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").Str)
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"another-private-lane","model":"m","input":"next"}`)))
	_, _, err = conn.ReadMessage()
	require.NoError(t, err)
	var sequences []uint64
	var streamHash string
	for range responsesWebSocketMaxPending {
		turn := <-turns
		require.Equal(t, id, turn.ConnectionID)
		require.Regexp(t, `^[0-9a-f]{32}$`, turn.StreamIDHash)
		if streamHash == "" {
			streamHash = turn.StreamIDHash
		}
		require.Equal(t, streamHash, turn.StreamIDHash)
		sequences = append(sequences, turn.Sequence)
	}
	slices.Sort(sequences)
	for i, sequence := range sequences {
		require.Equal(t, uint64(i+2), sequence)
	}
	next := <-turns
	require.Equal(t, uint64(responsesWebSocketMaxPending+3), next.Sequence)
	require.NotEqual(t, streamHash, next.StreamIDHash)
	require.Equal(t, id, next.ConnectionID)

	fresh, freshID := dial("1")
	require.NotEqual(t, id, freshID)
	require.NoError(t, fresh.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"m","input":"reset"}`)))
	_, _, err = fresh.ReadMessage()
	require.NoError(t, err)
	reset := <-turns
	require.Equal(t, uint64(1), reset.Sequence)
	require.Equal(t, freshID, reset.ConnectionID)
	require.Empty(t, reset.StreamIDHash)
	for _, advertisement := range []string{"", "client-supplied-id"} {
		_, unnegotiated := dial(advertisement)
		require.Empty(t, unnegotiated)
	}
}

func TestResponsesWebSocketPeerCorrelationWithoutFirstEvent(t *testing.T) {
	turns := make(chan contexts.ResponsesWebSocketTurn, 2)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	server := newResponsesWebSocketTestServer(t, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		turn, _ := contexts.GetResponsesWebSocketTurn(ctx)
		turns <- turn
		if gjson.GetBytes(request.Body, "previous_response_id").Str != "" {
			select {
			case <-release:
			case <-ctx.Done():
				return orchestrator.ChatCompletionResult{}, ctx.Err()
			}
		}
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"parent","status":"completed","output":[]}`)}}, nil
	}, nil)
	executor := responses.NewWebSocketExecutor(nil)
	defer executor.Close()
	ctx, cancel := context.WithTimeout(shared.WithResponsesWebSocket(shared.WithSessionID(shared.WithSessionScope(t.Context(), "peer-correlation-scope"), "peer-correlation-session")), 5*time.Second)
	defer cancel()
	firstTrace := new(httpclient.TransportTrace)
	_, err := executor.Do(ctx, &httpclient.Request{URL: server.URL + "/v1/responses", TransportTrace: firstTrace, Body: []byte(`{"model":"m","input":"first"}`)})
	require.NoError(t, err)
	first := <-turns
	firstWrite := firstTrace.Snapshot().WebSocket
	require.NotNil(t, firstWrite)
	require.Equal(t, first.ConnectionID, firstWrite.ConnectionID)
	require.Equal(t, first.Sequence, firstWrite.TurnSeq)

	var firstByte atomic.Bool
	secondTrace := new(httpclient.TransportTrace)
	stream, err := executor.DoStream(ctx, &httpclient.Request{
		URL: server.URL + "/v1/responses", TransportTrace: secondTrace,
		Body:                []byte(`{"model":"m","previous_response_id":"parent","input":"second"}`),
		OnFirstResponseByte: func(time.Time) { firstByte.Store(true) },
	})
	require.NoError(t, err)
	defer stream.Close()
	var second contexts.ResponsesWebSocketTurn
	select {
	case second = <-turns:
	case <-ctx.Done():
		t.Fatal("peer did not receive the second create")
	}
	secondWrite := secondTrace.Snapshot().WebSocket
	require.NotNil(t, secondWrite)
	require.Equal(t, first.ConnectionID, second.ConnectionID)
	require.Equal(t, uint64(2), second.Sequence)
	require.Equal(t, second.ConnectionID, secondWrite.ConnectionID)
	require.Equal(t, second.Sequence, secondWrite.TurnSeq)
	require.False(t, firstByte.Load(), "correlation must be available before any second-turn response arrives")
	close(release)
	for stream.Next() {
	}
	require.NoError(t, stream.Err())
}

func TestResponsesWebSocketDisconnectSnapshotPrecedesWait(t *testing.T) {
	type result struct {
		observation *responsesWebSocketObservation
		pending     int
		active      int
	}
	finished := make(chan result, 1)
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		observation := &responsesWebSocketObservation{connectionID: "local-test-connection"}
		writer := &responsesWebSocketWriter{conn: responsesClientConn{conn}, observation: observation}
		d := newResponsesWebSocketDispatcher(ctx, cancel, conn, writer, r, 0, func(ctx context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			started <- struct{}{}
			<-ctx.Done()
			return orchestrator.ChatCompletionResult{}, ctx.Err()
		}, nil, newResponsesWebSocketCache(nil))
		observation.dispatcher = d
		lane, _ := d.lane("")
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				observation.failed("read", err)
				d.wait()
				finished <- result{observation: observation, pending: len(d.pending), active: len(d.active)}
				return
			}
			frame, failure := parseResponsesFrame(payload)
			if failure != nil || !d.reserve(len(payload)) {
				return
			}
			d.dispatch(lane, frame)
		}
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"active"}`)))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("active request did not start")
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"queued"}`)))
	require.NoError(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second)))
	select {
	case result := <-finished:
		require.Zero(t, result.pending)
		require.Zero(t, result.active)
		snapshot := result.observation.disconnect
		require.Equal(t, 2, snapshot.pending)
		require.Equal(t, 1, snapshot.active)
		require.Equal(t, "read", snapshot.source)
		require.True(t, websocket.IsCloseError(snapshot.err, websocket.CloseNormalClosure))
		// Cancellation-time errors must not replace the original close evidence.
		result.observation.failed("write", context.Canceled)
		require.Same(t, snapshot, result.observation.disconnect)
	case <-time.After(3 * time.Second):
		t.Fatal("dispatcher did not finish after disconnect")
	}
}

func TestResponsesWebSocketNetworkDisconnectClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		level  log.Level
	}{
		{"close", "client_close", log.DebugLevel},
		{"timeout", "read_timeout", log.InfoLevel},
		{"protocol", "protocol_error", log.WarnLevel},
		{"write", "write_failure", log.WarnLevel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failures := make(chan *responsesWebSocketDisconnect, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if tc.name == "write" {
					_ = conn.Close()
					err = conn.WriteMessage(websocket.TextMessage, []byte(`{}`))
					failures <- &responsesWebSocketDisconnect{source: "write", err: err}
					return
				}
				_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				_, _, err = conn.ReadMessage()
				failures <- &responsesWebSocketDisconnect{source: "read", err: err}
			}))
			defer server.Close()
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.Close()
			switch tc.name {
			case "close":
				require.NoError(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
			case "protocol":
				// Opcode 3 is reserved; use a masked client frame on the real socket.
				_, err := conn.NetConn().Write([]byte{0x83, 0x80, 0, 0, 0, 0})
				require.NoError(t, err)
			}
			select {
			case failure := <-failures:
				require.Error(t, failure.err)
				source, level := failure.classification()
				require.Equal(t, tc.source, source)
				require.Equal(t, tc.level, level)
				if tc.name == "write" {
					observation := &responsesWebSocketObservation{dispatcher: &responsesWebSocketDispatcher{}}
					observation.ping(nil)
					observation.ping(failure.err)
					observation.pong()
					observation.message()
					require.Equal(t, uint64(2), observation.pingCount)
					require.ErrorIs(t, observation.pingError, failure.err)
					require.False(t, observation.lastPong.IsZero())
					require.False(t, observation.lastMessage.IsZero())
					require.Nil(t, observation.disconnect, "a control write error does not prove the socket disconnected")
				}
				failure.pending, failure.active = 1, 1
				_, activeLevel := failure.classification()
				require.Equal(t, log.WarnLevel, activeLevel, "active interruptions must never be downgraded")
			case <-time.After(3 * time.Second):
				t.Fatal("network failure did not reach the handler")
			}
		})
	}
}

func TestResponsesWebSocketLocalMessageLimitPreservesNativeParent(t *testing.T) {
	var upgrades, businessWrites, replayUnsafe atomic.Int32
	messages := make(chan []byte, 2)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		conn, err := new(websocket.Upgrader).Upgrade(w, r, http.Header{responses.MaxMessageBytesHeader: {"1024"}})
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			n := businessWrites.Add(1)
			select {
			case messages <- payload:
			default:
				t.Error("unexpected extra business write")
				return
			}
			if conn.WriteJSON(gin.H{"type": "response.completed", "response": gin.H{"id": fmt.Sprintf("parent_%d", n), "status": "completed", "output": []any{}}}) != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	client := httpclient.NewHttpClientWithClient(upstream.Client())
	defer client.CloseIdleConnections()
	executor := responses.NewWebSocketExecutor(client)
	defer executor.Close()
	failure := make(chan error, 1)
	preserved := make(chan bool, 1)
	server := newResponsesWebSocketTestServer(t, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		lane := shared.GetResponsesLane(ctx)
		attempt := new(shared.ResponsesAttempt)
		attempt.SetOrigin(lane.Record().Origin)
		ctx = shared.WithResponsesAttempt(shared.WithSessionScope(ctx, "local-limit-test"), attempt)
		request.URL = upstream.URL
		request.Auth = nil // The fixture bypasses the outbound credential transformer.
		request.OnReplayUnsafe = func() { replayUnsafe.Add(1) }
		if gjson.GetBytes(request.Body, "input").Str == "small" {
			parent := lane.Record()
			preserved <- parent.ID == "parent_1" && lane.CanContinue(parent)
		}
		response, err := executor.Do(ctx, request)
		if err != nil {
			failure <- err
			return orchestrator.ChatCompletionResult{}, err
		}
		lane.Remember(shared.ResponsesRecord{ID: gjson.GetBytes(response.Body, "id").Str, Origin: attempt.Origin()})
		return orchestrator.ChatCompletionResult{ChatCompletion: response}, nil
	}, responses.NewWebSocketInboundTransformer().TransformError)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	parent := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"m","input":"first"}`)
	require.Equal(t, "parent_1", gjson.GetBytes(parent, "response.id").Str, string(parent))
	oversized, err := json.Marshal(gin.H{"type": "response.create", "model": "m", "previous_response_id": "parent_1", "input": strings.Repeat("x", 2048)})
	require.NoError(t, err)
	rejected := responsesIntegrationTurn(t, conn, string(oversized))
	require.Equal(t, "error", gjson.GetBytes(rejected, "type").Str)
	require.EqualValues(t, http.StatusRequestEntityTooLarge, gjson.GetBytes(rejected, "status").Int(), string(rejected))
	require.Equal(t, "websocket_message_too_large", gjson.GetBytes(rejected, "error.code").Str)
	localErr := <-failure
	require.ErrorIs(t, localErr, httpclient.ErrWebSocketMessageTooLarge)
	require.ErrorIs(t, localErr, httpclient.ErrRequestNotSent)
	require.NotErrorIs(t, localErr, httpclient.ErrRequestMayHaveExecuted)
	require.EqualValues(t, 1, businessWrites.Load())
	require.EqualValues(t, 1, replayUnsafe.Load())
	next := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"m","previous_response_id":"parent_1","input":"small"}`)
	require.Equal(t, "parent_2", gjson.GetBytes(next, "response.id").Str)
	require.True(t, <-preserved, "local rejection must preserve both the delivered parent and its live lease")
	require.EqualValues(t, 1, upgrades.Load(), "small delta must reuse the physical upstream connection")
	require.EqualValues(t, 2, businessWrites.Load())
	require.EqualValues(t, 2, replayUnsafe.Load())
	first := <-messages
	require.Empty(t, gjson.GetBytes(first, "previous_response_id").Str)
	second := <-messages
	require.Equal(t, "parent_1", gjson.GetBytes(second, "previous_response_id").Str)
	require.Equal(t, "small", gjson.GetBytes(second, "input").Str)
}

func TestResponsesWebSocketOnlyConfirmedLocalMessageLimitPreservesParent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		preserve    bool
		independent bool
	}{
		{"local_unsent", errors.Join(httpclient.ErrWebSocketMessageTooLarge, httpclient.ErrRequestNotSent), true, false},
		{"contradictory_evidence", errors.Join(httpclient.ErrWebSocketMessageTooLarge, httpclient.ErrRequestNotSent, httpclient.ErrRequestMayHaveExecuted), false, false},
		{"without_unsent", httpclient.ErrWebSocketMessageTooLarge, false, false},
		{"other_unsent", errors.Join(httpclient.ErrRequestNotSent, errors.New("remote rejection")), false, false},
		{"independent_local_unsent", errors.Join(httpclient.ErrWebSocketMessageTooLarge, httpclient.ErrRequestNotSent), true, true},
		{"independent_contradictory", errors.Join(httpclient.ErrWebSocketMessageTooLarge, httpclient.ErrRequestNotSent, httpclient.ErrRequestMayHaveExecuted), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var retired atomic.Int32
			preserved := make(chan bool, 1)
			server := newResponsesWebSocketTestServer(t, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
				lane := shared.GetResponsesLane(ctx)
				switch gjson.GetBytes(request.Body, "input").Str {
				case "parent":
					lane.Remember(shared.ResponsesRecord{ID: "parent"})
					lane.RegisterLease(shared.ResponsesOrigin{}, func(string) bool { return true }, func() { retired.Add(1) })
				case "reject":
					return orchestrator.ChatCompletionResult{}, tc.err
				case "probe":
					preserved <- lane.Record().ID == "parent" && retired.Load() == 0
				}
				return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"reply","status":"completed","output":[]}`)}}, nil
			}, func(context.Context, error) *httpclient.Error {
				return &httpclient.Error{StatusCode: http.StatusBadRequest}
			})
			conn := dialResponsesWebSocket(t, server.URL, nil)
			defer conn.Close()
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
			responsesIntegrationTurn(t, conn, `{"type":"response.create","input":"parent"}`)
			parent := "parent"
			if tc.independent {
				parent = ""
			}
			responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","previous_response_id":%q,"input":"reject"}`, parent))
			responsesIntegrationTurn(t, conn, `{"type":"response.create","input":"probe"}`)
			require.Equal(t, tc.preserve, <-preserved)
		})
	}
}
