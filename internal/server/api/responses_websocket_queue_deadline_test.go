package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type responsesQueueAdmission struct {
	input         string
	before, after time.Time
	budget        time.Duration
	done          <-chan struct{}
	lane          *responsesWebSocketLane
}

// Per-input budgets are assigned by the test's socket reader before dispatch;
// this permits a long-lived predecessor and shorter queued turns on real WS.
func newResponsesQueueDeadlineServer(t *testing.T, budgets map[string]time.Duration, process responsesWebSocketProcessFunc, decorate func(*websocket.Conn) responsesWebSocketMessageWriter, setup ...func(*responsesWebSocketDispatcher)) (*websocket.Conn, <-chan responsesQueueAdmission, <-chan *responsesWebSocketDispatcher, <-chan responsesObservedLog) {
	t.Helper()
	admitted := make(chan responsesQueueAdmission, responsesWebSocketMaxPending)
	finished := make(chan *responsesWebSocketDispatcher, 1)
	logs := make(chan responsesObservedLog, 128)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		ctx, cancel := context.WithCancel(captureResponsesWebSocketLogs(r.Context(), logs))
		defer cancel()
		observation := &responsesWebSocketObservation{connectionID: "queue-test-connection"}
		var transport responsesWebSocketMessageWriter = conn
		if decorate != nil {
			transport = decorate(conn)
		}
		writer := &responsesWebSocketWriter{conn: transport, observation: observation}
		d := newResponsesWebSocketDispatcher(ctx, cancel, conn, writer, r, 0, process, nil, newResponsesWebSocketCache(nil))
		observation.dispatcher = d
		for _, configure := range setup {
			configure(d)
		}
		var sequence uint64
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				observation.failed("read", err)
				cancel()
				break
			}
			frame, failure := parseResponsesFrame(payload)
			if failure != nil {
				t.Error(failure)
				break
			}
			sequence++
			frame.turn = contexts.ResponsesWebSocketTurn{ConnectionID: observation.connectionID, Sequence: sequence}
			lane, failure := d.lane(frame.streamID)
			if failure != nil || !d.reserve(len(payload)) {
				t.Error("failed to reserve queued turn")
				break
			}
			input := gjson.GetBytes(payload, "input").Str
			d.requestTimeout = budgets[input]
			before := time.Now()
			d.dispatch(lane, frame)
			admitted <- responsesQueueAdmission{input: input, before: before, after: time.Now(), budget: d.requestTimeout, done: lane.tail, lane: lane}
		}
		d.wait()
		finished <- d
	}))
	t.Cleanup(server.Close)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, admitted, finished, logs
}

func readResponsesQueueAdmission(t *testing.T, admitted <-chan responsesQueueAdmission) responsesQueueAdmission {
	t.Helper()
	select {
	case turn := <-admitted:
		return turn
	case <-time.After(3 * time.Second):
		t.Fatal("socket reader did not admit the turn")
		return responsesQueueAdmission{}
	}
}

func waitResponsesQueueTurn(t *testing.T, turn responsesQueueAdmission) {
	t.Helper()
	select {
	case <-turn.done:
	case <-time.After(3 * time.Second):
		t.Fatalf("turn %s did not release its FIFO handoff", turn.input)
	}
}

func TestResponsesWebSocketQueueDeadlineKeepsSameLaneFIFOAndParentIsolation(t *testing.T) {
	for _, parent := range []string{"old-parent", "new-parent"} {
		t.Run(parent, func(t *testing.T) {
			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			defer releaseOnce()
			started := make(chan struct{})
			seenParent := make(chan string, 1)
			calls := make(chan string, 8)
			process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
				input := gjson.GetBytes(request.Body, "input").Str
				calls <- input
				lane := shared.GetResponsesLane(ctx)
				switch input {
				case "A":
					lane.Remember(shared.ResponsesRecord{ID: "old-parent"})
					close(started)
					select {
					case <-release:
					case <-ctx.Done():
						return orchestrator.ChatCompletionResult{}, ctx.Err()
					}
					lane.Remember(shared.ResponsesRecord{ID: "new-parent"})
				case "C":
					seenParent <- lane.Record().ID
				}
				return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(fmt.Sprintf(`{"id":%q,"status":"completed","output":[]}`, input))}}, nil
			}
			conn, admissions, _, logs := newResponsesQueueDeadlineServer(t, map[string]time.Duration{"A": 3 * time.Second, "B": 80 * time.Millisecond, "C": 3 * time.Second}, process, nil)
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"same","input":"A"}`)))
			a := readResponsesQueueAdmission(t, admissions)
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("predecessor did not start")
			}
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","stream_id":"same","previous_response_id":%q,"input":"B"}`, parent))))
			b := readResponsesQueueAdmission(t, admissions)
			// Hold A beyond B's fixed admission deadline, then enqueue C.
			<-time.After(time.Until(b.after.Add(b.budget)) + 10*time.Millisecond)
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"same","input":"C"}`)))
			c := readResponsesQueueAdmission(t, admissions)
			select {
			case <-b.done:
				t.Fatal("expired B released its successor before A finished")
			default:
			}
			select {
			case <-c.done:
				t.Fatal("C crossed the unfinished predecessor")
			default:
			}
			releaseOnce()
			for _, expected := range []string{"A", "timeout", "C"} {
				event := readLocalRejectionTerminal(t, conn)
				require.Equal(t, "same", gjson.GetBytes(event, "stream_id").Str)
				if expected == "timeout" {
					require.EqualValues(t, http.StatusGatewayTimeout, gjson.GetBytes(event, "status").Int(), string(event))
					require.Equal(t, "websocket_queue_timeout", gjson.GetBytes(event, "error.code").Str)
				} else {
					require.Equal(t, expected, gjson.GetBytes(event, "response.id").Str, string(event))
				}
			}
			waitResponsesQueueTurn(t, a)
			waitResponsesQueueTurn(t, b)
			waitResponsesQueueTurn(t, c)
			wantParent := "new-parent"
			if parent == "new-parent" {
				wantParent = ""
			}
			require.Equal(t, wantParent, <-seenParent, "queue expiry must invalidate only its own referenced parent")
			require.Equal(t, "A", <-calls)
			require.Equal(t, "C", <-calls)
			require.Empty(t, calls, "expired B must never reach upstream processing")
			var timeoutLogs int
			for len(logs) > 0 {
				entry := <-logs
				if entry.message == "Responses WebSocket request expired in queue" {
					timeoutLogs++
					require.Equal(t, "queue", entry.fields["timeout_stage"])
					require.Equal(t, true, entry.fields["confirmed_unsent"])
					require.Equal(t, false, entry.fields["may_have_executed"])
					require.Equal(t, uint64(2), entry.fields["downstream_ws_turn_seq"])
					require.Equal(t, "queue-test-connection", entry.fields["downstream_ws_connection_id"])
				}
			}
			require.Equal(t, 1, timeoutLogs)
		})
	}
}

func TestResponsesWebSocketQueueDeadlineAcrossLanesDoesNotCloseSession(t *testing.T) {
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	started := make(chan struct{}, responsesWebSocketMaxActive)
	var expiredCalls atomic.Int32
	process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		input := gjson.GetBytes(request.Body, "input").Str
		switch input {
		case "seed-victim", "seed-healthy":
			shared.GetResponsesLane(ctx).Remember(shared.ResponsesRecord{ID: input})
		case "hold":
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return orchestrator.ChatCompletionResult{}, ctx.Err()
			}
		case "expired":
			expiredCalls.Add(1)
		}
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(fmt.Sprintf(`{"id":%q,"status":"completed","output":[]}`, input))}}, nil
	}
	conn, admissions, finished, _ := newResponsesQueueDeadlineServer(t, map[string]time.Duration{"hold": 3 * time.Second, "expired": 80 * time.Millisecond}, process, nil)
	var victim, healthy responsesQueueAdmission
	for _, lane := range []string{"victim", "healthy"} {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","stream_id":%q,"input":%q}`, lane, "seed-"+lane))))
		turn := readResponsesQueueAdmission(t, admissions)
		readLocalRejectionTerminal(t, conn)
		waitResponsesQueueTurn(t, turn)
		if lane == "victim" {
			victim = turn
		} else {
			healthy = turn
		}
	}
	for i := range responsesWebSocketMaxActive {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","stream_id":"holder-%d","input":"hold"}`, i))))
		readResponsesQueueAdmission(t, admissions)
	}
	for range responsesWebSocketMaxActive {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent slot was not occupied")
		}
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"victim","previous_response_id":"seed-victim","input":"expired"}`)))
	expired := readResponsesQueueAdmission(t, admissions)
	event := readLocalRejectionTerminal(t, conn)
	require.Equal(t, "victim", gjson.GetBytes(event, "stream_id").Str)
	require.Equal(t, "websocket_queue_timeout", gjson.GetBytes(event, "error.code").Str, string(event))
	waitResponsesQueueTurn(t, expired)
	require.Zero(t, expiredCalls.Load())
	require.Empty(t, victim.lane.owner.Record().ID)
	require.Equal(t, "seed-healthy", healthy.lane.owner.Record().ID, "an expired lane must not retire another lane's delivered parent")
	select {
	case <-finished:
		t.Fatal("lane-local queue expiry closed the entire connection")
	default:
	}
	releaseOnce()
	for range responsesWebSocketMaxActive {
		event := readLocalRejectionTerminal(t, conn)
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").Str, string(event))
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"healthy","previous_response_id":"seed-healthy","input":"still-healthy"}`)))
	last := readResponsesQueueAdmission(t, admissions)
	event = readLocalRejectionTerminal(t, conn)
	require.Equal(t, "still-healthy", gjson.GetBytes(event, "response.id").Str, string(event))
	waitResponsesQueueTurn(t, last)
	require.NoError(t, conn.Close())
	select {
	case d := <-finished:
		require.Empty(t, d.pending)
		require.Empty(t, d.active)
	case <-time.After(3 * time.Second):
		t.Fatal("dispatcher did not release expired and completed turns")
	}
}

func TestResponsesWebSocketQueueDeadlineRejectsOnlyReferencedWarmup(t *testing.T) {
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	started := make(chan struct{})
	process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if gjson.GetBytes(request.Body, "input").Str == "A" {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return orchestrator.ChatCompletionResult{}, ctx.Err()
			}
		}
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"done","status":"completed","output":[]}`)}}, nil
	}
	conn, admissions, _, _ := newResponsesQueueDeadlineServer(t, map[string]time.Duration{"A": 3 * time.Second, "expired": 50 * time.Millisecond}, process, nil)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"warm","model":"m","generate":false,"input":"original"}`)))
	warm := readResponsesQueueAdmission(t, admissions)
	event := readLocalRejectionTerminal(t, conn)
	id := gjson.GetBytes(event, "response.id").Str
	waitResponsesQueueTurn(t, warm)
	require.NotEmpty(t, id)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"warm","input":"A"}`)))
	readResponsesQueueAdmission(t, admissions)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("predecessor did not start")
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","stream_id":"warm","previous_response_id":%q,"input":"expired"}`, id))))
	expired := readResponsesQueueAdmission(t, admissions)
	<-time.After(time.Until(expired.after.Add(expired.budget)) + 10*time.Millisecond)
	require.Equal(t, id, warm.lane.session.currentWarmup(), "expiry must not cross the predecessor to mutate the warmup")
	releaseOnce()
	readLocalRejectionTerminal(t, conn)
	event = readLocalRejectionTerminal(t, conn)
	require.Equal(t, "websocket_queue_timeout", gjson.GetBytes(event, "error.code").Str)
	waitResponsesQueueTurn(t, expired)
	require.Empty(t, warm.lane.session.currentWarmup())
}

func TestResponsesWebSocketQueueNonPositiveTimeoutHasNoDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			defer releaseOnce()
			contexts := make(chan context.Context, 2)
			process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
				contexts <- ctx
				if gjson.GetBytes(request.Body, "input").Str == "A" {
					select {
					case <-release:
					case <-ctx.Done():
						return orchestrator.ChatCompletionResult{}, ctx.Err()
					}
				}
				return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"done","status":"completed","output":[]}`)}}, nil
			}
			conn, admissions, _, _ := newResponsesQueueDeadlineServer(t, map[string]time.Duration{"A": timeout, "B": timeout}, process, nil)
			for _, input := range []string{"A", "B"} {
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","input":%q}`, input))))
				readResponsesQueueAdmission(t, admissions)
			}
			releaseOnce()
			for range 2 {
				event := readLocalRejectionTerminal(t, conn)
				require.Equal(t, "response.completed", gjson.GetBytes(event, "type").Str, string(event))
			}
			for range 2 {
				ctx := <-contexts
				_, hasDeadline := ctx.Deadline()
				require.False(t, hasDeadline)
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
					t.Fatal("completed zero-timeout turn was not canceled")
				}
			}
		})
	}
}

type responsesQueueDisconnectingWriter struct {
	*websocket.Conn
	once   sync.Once
	failed chan<- error
}

func (w *responsesQueueDisconnectingWriter) WriteMessage(kind int, body []byte) error {
	first := false
	w.once.Do(func() {
		first = true
		_ = w.NetConn().Close()
	})
	err := w.Conn.WriteMessage(kind, body)
	if first {
		w.failed <- err
	}
	return err
}

func TestResponsesWebSocketQueueTimeoutReplyNetworkFailureClosesSession(t *testing.T) {
	failed := make(chan error, 1)
	started := make(chan struct{}, responsesWebSocketMaxActive)
	var expiredCalls atomic.Int32
	process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if gjson.GetBytes(request.Body, "input").Str == "expired" {
			expiredCalls.Add(1)
			return orchestrator.ChatCompletionResult{}, fmt.Errorf("expired turn reached processor")
		}
		started <- struct{}{}
		<-ctx.Done()
		return orchestrator.ChatCompletionResult{}, ctx.Err()
	}
	conn, admissions, finished, _ := newResponsesQueueDeadlineServer(t, map[string]time.Duration{"expired": 50 * time.Millisecond}, process, func(conn *websocket.Conn) responsesWebSocketMessageWriter {
		return &responsesQueueDisconnectingWriter{Conn: conn, failed: failed}
	})
	for i := range responsesWebSocketMaxActive {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","stream_id":"holder-%d","input":"hold"}`, i))))
		readResponsesQueueAdmission(t, admissions)
	}
	for range responsesWebSocketMaxActive {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("active slot did not start")
		}
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"expired","input":"expired"}`)))
	readResponsesQueueAdmission(t, admissions)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err := conn.ReadMessage()
	require.Error(t, err, "a failed timeout reply must close the real client socket")
	select {
	case err := <-failed:
		require.Error(t, err, "the fixture must inject an actual socket write failure")
	case <-time.After(3 * time.Second):
		t.Fatal("queue timeout did not reach the network writer")
	}
	select {
	case d := <-finished:
		require.ErrorIs(t, d.ctx.Err(), context.Canceled)
		require.Empty(t, d.pending)
		require.Empty(t, d.active)
		require.True(t, d.queueBudget.Replace(0, 128<<20), "all queued-frame budget must be returned")
		d.queueBudget.Replace(128<<20, 0)
	case <-time.After(3 * time.Second):
		t.Fatal("network failure did not cancel and release the dispatcher")
	}
	require.Zero(t, expiredCalls.Load())
}

func TestResponsesWebSocketCanceledSessionDoesNotWriteQueuedTimeout(t *testing.T) {
	started := make(chan struct{})
	var calls atomic.Int32
	process := func(ctx context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-ctx.Done()
		return orchestrator.ChatCompletionResult{}, ctx.Err()
	}
	conn, admissions, finished, logs := newResponsesQueueDeadlineServer(t, map[string]time.Duration{"B": 50 * time.Millisecond}, process, nil)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"A"}`)))
	readResponsesQueueAdmission(t, admissions)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("active predecessor did not start")
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"B"}`)))
	b := readResponsesQueueAdmission(t, admissions)
	<-time.After(time.Until(b.after.Add(b.budget)) + 10*time.Millisecond)
	require.NoError(t, conn.Close())
	select {
	case d := <-finished:
		require.Empty(t, d.pending)
		require.Empty(t, d.active)
	case <-time.After(3 * time.Second):
		t.Fatal("disconnected session did not release its expired waiter")
	}
	require.EqualValues(t, 1, calls.Load())
	for len(logs) > 0 {
		entry := <-logs
		require.NotEqual(t, "Responses WebSocket request expired in queue", entry.message, "session cancellation must suppress a queued timeout reply")
	}
}

func TestResponsesWebSocketIngressQueueDeadlineIsLaneLocal(t *testing.T) {
	const budget = 100 * time.Millisecond
	cleanup := make(chan struct{})
	releaseCleanup := sync.OnceFunc(func() { close(cleanup) })
	defer releaseCleanup()
	started := make(chan struct{})
	var expiredCalls atomic.Int32
	server := newResponsesWebSocketTestServer(t, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		switch gjson.GetBytes(request.Body, "input").Str {
		case "A":
			close(started)
			<-ctx.Done()
			// Cancellation cleanup can outlive the turn's deadline. Its FIFO
			// successor still must not receive a fresh execution budget.
			<-cleanup
			return orchestrator.ChatCompletionResult{}, ctx.Err()
		case "B":
			expiredCalls.Add(1)
		}
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"healthy","status":"completed","output":[]}`)}}, nil
	}, func(context.Context, error) *httpclient.Error {
		return &httpclient.Error{StatusCode: http.StatusGatewayTimeout}
	}, budget)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"a","input":"A"}`)))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("predecessor did not start")
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"a","input":"B"}`)))
	// A later invalid frame is an acknowledgement from the production reader
	// that B was enqueued before waiting out its configured absolute budget.
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"queue-barrier"}`)))
	readLocalRejectionTerminal(t, conn)
	<-time.After(budget + 10*time.Millisecond)
	releaseCleanup()
	for i := range 2 {
		event := readLocalRejectionTerminal(t, conn)
		require.Equal(t, "a", gjson.GetBytes(event, "stream_id").Str)
		require.EqualValues(t, http.StatusGatewayTimeout, gjson.GetBytes(event, "status").Int())
		if i == 1 {
			require.Equal(t, "websocket_queue_timeout", gjson.GetBytes(event, "error.code").Str, string(event))
		}
	}
	require.Zero(t, expiredCalls.Load())
	event := responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"b","input":"C"}`)
	require.Equal(t, "healthy", gjson.GetBytes(event, "response.id").Str, string(event))
}

type responsesQueueFailingResultWriter struct {
	*websocket.Conn
	oversize  bool
	failReply bool
}

func (w *responsesQueueFailingResultWriter) WriteMessage(kind int, body []byte) error {
	if gjson.GetBytes(body, "response.id").Str == "fail" {
		if w.oversize {
			// Exercise the size-admission result without allocating a 64 MiB
			// event; the fallback still traverses the real socket writer.
			return errResponsesMessageTooLarge
		}
		_ = w.Conn.SetWriteDeadline(time.Now().Add(-time.Second))
	}
	if w.failReply && gjson.GetBytes(body, "error.code").Str == "response_too_large" {
		_ = w.Conn.SetWriteDeadline(time.Now().Add(-time.Second))
	}
	return w.Conn.WriteMessage(kind, body)
}

func TestResponsesWebSocketFullSlotsCancelBeforeReleaseOnFailure(t *testing.T) {
	for _, scenario := range []string{"write_failure", "panic", "oversize_reply_failure"} {
		t.Run(scenario, func(t *testing.T) {
			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			defer releaseOnce()
			started := make(chan struct{}, responsesWebSocketMaxActive)
			var waiterCalls atomic.Int32
			cancelState := make(chan struct {
				active  int
				waiters int32
			}, 1)
			process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
				input := gjson.GetBytes(request.Body, "input").Str
				if input == "waiter" {
					waiterCalls.Add(1)
					return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"unexpected","status":"completed","output":[]}`)}}, nil
				}
				started <- struct{}{}
				if input == "fail" {
					select {
					case <-release:
					case <-ctx.Done():
						return orchestrator.ChatCompletionResult{}, ctx.Err()
					}
					if scenario == "panic" {
						panic("test active turn panic")
					}
					return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"fail","status":"completed","output":[]}`)}}, nil
				}
				<-ctx.Done()
				return orchestrator.ChatCompletionResult{}, ctx.Err()
			}
			conn, admissions, finished, _ := newResponsesQueueDeadlineServer(t, nil, process, func(conn *websocket.Conn) responsesWebSocketMessageWriter {
				return &responsesQueueFailingResultWriter{Conn: conn, oversize: scenario == "oversize_reply_failure", failReply: scenario == "oversize_reply_failure"}
			}, func(d *responsesWebSocketDispatcher) {
				cancel := d.cancel
				var once sync.Once
				d.cancel = func() {
					once.Do(func() {
						// Keep cancellation pending briefly: a prematurely returned
						// slot would allow the already admitted waiter to execute.
						<-time.After(20 * time.Millisecond)
						cancelState <- struct {
							active  int
							waiters int32
						}{len(d.active), waiterCalls.Load()}
					})
					cancel()
				}
			})
			for i := range responsesWebSocketMaxActive {
				input := "hold"
				if i == 0 {
					input = "fail"
				}
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","stream_id":"holder-%d","input":%q}`, i, input))))
				readResponsesQueueAdmission(t, admissions)
			}
			for range responsesWebSocketMaxActive {
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("active slots were not filled")
				}
			}
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"waiting","input":"waiter"}`)))
			waiter := readResponsesQueueAdmission(t, admissions)
			releaseOnce()
			select {
			case state := <-cancelState:
				require.Equal(t, responsesWebSocketMaxActive, state.active, "failed turn released its slot before publishing cancellation")
				require.Zero(t, state.waiters)
			case <-time.After(3 * time.Second):
				t.Fatal("active failure did not cancel the session")
			}
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
			_, _, err := conn.ReadMessage()
			require.Error(t, err)
			select {
			case d := <-finished:
				require.Empty(t, d.pending)
				require.Empty(t, d.active)
				require.True(t, d.queueBudget.Replace(0, 128<<20))
				d.queueBudget.Replace(128<<20, 0)
			case <-time.After(3 * time.Second):
				t.Fatal("failed dispatcher did not finish")
			}
			waitResponsesQueueTurn(t, waiter)
			require.Zero(t, waiterCalls.Load(), "a waiting turn must not execute after a socket failure")
		})
	}
}

func TestResponsesWebSocketOversizeFailureIsLaneLocal(t *testing.T) {
	var processed atomic.Int32
	process := func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		id := "healthy"
		if processed.Add(1) == 1 {
			id = "fail"
		}
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(fmt.Sprintf(`{"id":%q,"status":"completed","output":[]}`, id))}}, nil
	}
	conn, admissions, _, _ := newResponsesQueueDeadlineServer(t, nil, process, func(conn *websocket.Conn) responsesWebSocketMessageWriter {
		return &responsesQueueFailingResultWriter{Conn: conn, oversize: true}
	})
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"oversize","input":"first"}`)))
	turn := readResponsesQueueAdmission(t, admissions)
	event := readLocalRejectionTerminal(t, conn)
	require.Equal(t, "oversize", gjson.GetBytes(event, "stream_id").Str)
	require.Equal(t, "response_too_large", gjson.GetBytes(event, "error.code").Str, string(event))
	waitResponsesQueueTurn(t, turn)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"healthy","input":"second"}`)))
	turn = readResponsesQueueAdmission(t, admissions)
	event = readLocalRejectionTerminal(t, conn)
	require.Equal(t, "healthy", gjson.GetBytes(event, "response.id").Str, string(event))
	waitResponsesQueueTurn(t, turn)
	require.EqualValues(t, 2, processed.Load())
}

type responsesQueueHeldTimeoutWriter struct {
	*websocket.Conn
	dispatcher *responsesWebSocketDispatcher
	observed   chan<- int
	release    <-chan struct{}
}

func (w *responsesQueueHeldTimeoutWriter) WriteMessage(kind int, body []byte) error {
	if gjson.GetBytes(body, "error.code").Str == "websocket_queue_timeout" {
		w.observed <- len(w.dispatcher.active)
		<-w.release
	}
	return w.Conn.WriteMessage(kind, body)
}

func TestResponsesWebSocketExpiredReplyDoesNotOwnActiveSlot(t *testing.T) {
	observed := make(chan int, 1)
	releaseReply := make(chan struct{})
	releaseReplyOnce := sync.OnceFunc(func() { close(releaseReply) })
	defer releaseReplyOnce()
	releaseActive := make(chan struct{})
	releaseActiveOnce := sync.OnceFunc(func() { close(releaseActive) })
	defer releaseActiveOnce()
	started := make(chan string, 2)
	var writer *responsesQueueHeldTimeoutWriter
	conn, admissions, _, _ := newResponsesQueueDeadlineServer(t, map[string]time.Duration{"expired": 50 * time.Millisecond}, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		input := gjson.GetBytes(request.Body, "input").Str
		started <- input
		if input == "A" {
			select {
			case <-releaseActive:
			case <-ctx.Done():
				return orchestrator.ChatCompletionResult{}, ctx.Err()
			}
		}
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(fmt.Sprintf(`{"id":%q,"status":"completed","output":[]}`, input))}}, nil
	}, func(conn *websocket.Conn) responsesWebSocketMessageWriter {
		writer = &responsesQueueHeldTimeoutWriter{Conn: conn, observed: observed, release: releaseReply}
		return writer
	}, func(d *responsesWebSocketDispatcher) {
		d.active = make(chan struct{}, 1)
		writer.dispatcher = d
	})
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"same","input":"A"}`)))
	readResponsesQueueAdmission(t, admissions)
	select {
	case input := <-started:
		require.Equal(t, "A", input)
	case <-time.After(3 * time.Second):
		t.Fatal("predecessor did not start")
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"same","input":"expired"}`)))
	expired := readResponsesQueueAdmission(t, admissions)
	<-time.After(time.Until(expired.after.Add(expired.budget)) + 10*time.Millisecond)
	releaseActiveOnce()
	event := readLocalRejectionTerminal(t, conn)
	require.Equal(t, "A", gjson.GetBytes(event, "response.id").Str)
	select {
	case active := <-observed:
		require.Zero(t, active, "a slow expired-turn reply must not own concurrency capacity")
	case <-time.After(3 * time.Second):
		t.Fatal("expired turn did not begin its held reply")
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"independent","input":"healthy"}`)))
	healthy := readResponsesQueueAdmission(t, admissions)
	select {
	case input := <-started:
		require.Equal(t, "healthy", input, "an expired turn must not reach the processor")
	case <-time.After(3 * time.Second):
		t.Fatal("the expired reply held the only active slot")
	}
	releaseReplyOnce()
	for range 2 {
		readLocalRejectionTerminal(t, conn)
	}
	waitResponsesQueueTurn(t, expired)
	waitResponsesQueueTurn(t, healthy)
}

func TestResponsesWebSocketQueueWaitUsesOriginalDeadline(t *testing.T) {
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	deadline := make(chan time.Time, 1)
	process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if gjson.GetBytes(request.Body, "input").Str == "A" {
			select {
			case <-release:
			case <-ctx.Done():
				return orchestrator.ChatCompletionResult{}, ctx.Err()
			}
		} else {
			end, ok := ctx.Deadline()
			if !ok {
				return orchestrator.ChatCompletionResult{}, fmt.Errorf("missing original deadline")
			}
			deadline <- end
		}
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"completed","status":"completed","output":[]}`)}}, nil
	}
	conn, admissions, _, _ := newResponsesQueueDeadlineServer(t, map[string]time.Duration{"A": 3 * time.Second, "B": 500 * time.Millisecond}, process, nil)
	for _, input := range []string{"A", "B"} {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","input":%q}`, input))))
		turn := readResponsesQueueAdmission(t, admissions)
		if input == "B" {
			<-time.After(50 * time.Millisecond)
			releaseOnce()
			for range 2 {
				readLocalRejectionTerminal(t, conn)
			}
			end := <-deadline
			require.False(t, end.Before(turn.before.Add(turn.budget)))
			require.False(t, end.After(turn.after.Add(turn.budget)), "processing must reuse the admission deadline, not renew its timeout")
		}
	}
}
