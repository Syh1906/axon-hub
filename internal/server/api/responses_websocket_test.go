package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesWebSocketPeerReasoningBeforeContent(t *testing.T) {
	release := make(chan struct{})
	reasoning := &httpclient.StreamEvent{Data: []byte(`{"type":"response.output_item.added","item":{"type":"reasoning"}}`)}
	server := newResponsesWebSocketTestServer(t, func(ctx context.Context, req *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if req.Headers.Get(responses.WebSocketProgressHeader) != "" {
			t.Error("progress negotiation leaked to the provider")
		}
		attempt := contexts.GetRequestClock(ctx).AddAttempt(1, 2, nil)
		attempt.ObserveOutputProgress(llm.APIFormatOpenAIResponse, reasoning)
		select {
		case <-release:
		case <-ctx.Done():
			return orchestrator.ChatCompletionResult{}, ctx.Err()
		}
		return orchestrator.ChatCompletionResult{ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{
			reasoning,
			{Data: []byte(`{"type":"response.reasoning_summary_text.delta","delta":"ready"}`)},
			{Data: []byte(`{"type":"response.completed","response":{"id":"r","status":"completed","output":[]}}`)},
		})}, nil
	}, nil, 5*time.Second)

	ctx, cancel := context.WithTimeout(shared.WithSessionID(shared.WithSessionScope(t.Context(), "scope"), "session"), 5*time.Second)
	defer cancel()
	executor := responses.NewWebSocketExecutor(nil)
	defer executor.Close()
	trace := new(httpclient.TransportTrace)
	_, clock := contexts.WithRequestClock(ctx, time.Now())
	attempt := clock.AddAttempt(3, 4, trace)
	stream, err := executor.DoStream(ctx, &httpclient.Request{
		URL: server.URL + "/v1/responses", TransportTrace: trace, Body: []byte(`{"model":"m","input":"hello"}`),
	})
	require.NoError(t, err)
	defer stream.Close()
	require.Eventually(t, func() bool { return attempt.OutputProgress(true) != nil }, 3*time.Second, 5*time.Millisecond)
	hint := attempt.OutputProgress(true)
	require.Equal(t, httpclient.WebSocketReasoningSignal, hint.Type)
	require.Nil(t, clock.Snapshot().Attempts[0].Semantic)
	require.True(t, attempt.ProtocolFirstOutput().IsZero())
	close(release)
	var events []string
	for stream.Next() {
		ev := stream.Current()
		events = append(events, ev.Type)
		attempt.ObserveOutputProgress(llm.APIFormatOpenAIResponseWebSocket, ev)
		attempt.ObserveResponsesEvent(ev)
	}
	require.NoError(t, stream.Err())
	require.Equal(t, []string{"response.output_item.added", "response.reasoning_summary_text.delta", "response.completed"}, events)
	final := clock.Snapshot().Attempts[0]
	require.Equal(t, hint.At, final.Semantic.At)
	require.True(t, final.FirstDelta.At.After(hint.At))
	require.True(t, attempt.ProtocolFirstOutput().After(hint.At))
}

func TestResponsesWebSocketProgressRequiresNegotiatedDefaultStream(t *testing.T) {
	server := newResponsesWebSocketTestServer(t, func(ctx context.Context, req *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		attempt := contexts.GetRequestClock(ctx).AddAttempt(1, 2, nil)
		attempt.ObserveOutputProgress(llm.APIFormatOpenAIResponse, &httpclient.StreamEvent{
			Data: []byte(`{"type":"response.output_item.added","item":{"type":"reasoning"}}`),
		})
		return orchestrator.ChatCompletionResult{ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{
			{Data: []byte(`{"type":"response.completed","response":{"id":"r","status":"completed","output":[]}}`)},
		})}, nil
	}, nil)
	for _, tc := range []struct {
		header http.Header
		input  string
	}{
		{nil, `{"type":"response.create","model":"m","input":"hello"}`},
		{http.Header{responses.WebSocketProgressHeader: {"1"}}, `{"type":"response.create","model":"m","stream_id":"other","input":"hello"}`},
	} {
		conn := dialResponsesWebSocket(t, server.URL, tc.header)
		conn.SetPongHandler(func(string) error { return errors.New("unexpected progress frame") })
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(tc.input)))
		_, payload, err := conn.ReadMessage()
		_ = conn.Close()
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(payload, "type").String())
	}
}

func TestResponsesWebSocketProcessesSequentialResponseCreateEvents(t *testing.T) {
	requests := make(chan *httpclient.Request, 2)
	process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if _, ok := shared.GetSessionID(ctx); !ok {
			return orchestrator.ChatCompletionResult{}, errors.New("missing websocket session ID")
		}
		if !shared.IsResponsesWebSocket(ctx) {
			return orchestrator.ChatCompletionResult{}, errors.New("missing responses websocket marker")
		}
		if _, ok := ctx.Deadline(); !ok {
			return orchestrator.ChatCompletionResult{}, errors.New("missing per-event timeout")
		}
		requests <- request

		return orchestrator.ChatCompletionResult{
			ChatCompletion: nil,
			ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{
				{LastEventID: "", Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_1"}}`), Size: 0},
				{LastEventID: "", Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`), Size: 0},
			}),
		}, nil
	}

	server := newResponsesWebSocketTestServer(t, process, nil, time.Second)
	conn := dialResponsesWebSocket(t, server.URL, http.Header{"Authorization": []string{"Bearer test-key"}})
	defer conn.Close()

	for _, input := range []string{
		`{"type":"response.create","model":"gpt-test","stream":false,"background":true,"input":"hello"}`,
		`{"type":"response.create","model":"gpt-test","previous_response_id":"resp_1","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`,
	} {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(input)))

		_, created, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "response.created", gjson.GetBytes(created, "type").String())

		_, completed, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(completed, "type").String())
	}

	first := <-requests
	second := <-requests

	require.Equal(t, http.MethodPost, first.Method)
	require.Equal(t, "/v1/responses", first.Path)
	require.Equal(t, "Bearer test-key", first.Headers.Get("Authorization"))
	require.Equal(t, "application/json", first.Headers.Get("Content-Type"))
	require.Empty(t, first.Headers.Get("Connection"))
	require.Empty(t, first.Headers.Get("Upgrade"))
	require.True(t, gjson.GetBytes(first.Body, "stream").Bool())
	require.False(t, gjson.GetBytes(first.Body, "type").Exists())
	require.False(t, gjson.GetBytes(first.Body, "background").Exists())
	require.Equal(t, "response.create", gjson.GetBytes(first.JSONBody, "type").String())
	require.Equal(t, []byte(`{"type":"response.create","model":"gpt-test","stream":false,"background":true,"input":"hello"}`), first.JSONBody)

	require.True(t, gjson.GetBytes(second.Body, "stream").Bool())
	require.Equal(t, "resp_1", gjson.GetBytes(second.Body, "previous_response_id").String())
	require.Equal(t, "response.create", gjson.GetBytes(second.JSONBody, "type").String())
	require.False(t, gjson.GetBytes(second.JSONBody, "stream").Exists())
}

func TestResponsesWebSocketStreamIDIsClientOnlyAndReturnedOnEveryEvent(t *testing.T) {
	requests := make(chan *httpclient.Request, 1)
	process := func(_ context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		requests <- request
		return orchestrator.ChatCompletionResult{
			ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{
				{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_lane"}}`)},
				{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_lane","status":"completed"}}`)},
			}),
		}, nil
	}

	server := newResponsesWebSocketTestServer(t, process, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"lane.alpha-1","model":"gpt-test","input":"hello"}`)))
	for _, eventType := range []string{"response.created", "response.completed"} {
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, eventType, gjson.GetBytes(event, "type").String())
		require.Equal(t, "lane.alpha-1", gjson.GetBytes(event, "stream_id").String())
	}

	request := <-requests
	require.False(t, gjson.GetBytes(request.Body, "stream_id").Exists())
	require.Equal(t, "lane.alpha-1", gjson.GetBytes(request.JSONBody, "stream_id").String())
}

func TestResponsesWebSocketRunsDifferentStreamsConcurrentlyAndSameStreamFIFO(t *testing.T) {
	startedA1 := make(chan struct{})
	startedA2 := make(chan struct{})
	startedB := make(chan struct{})
	releaseA1 := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(releaseA1)
		}
	}()

	process := func(_ context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		input := gjson.GetBytes(request.Body, "input").String()
		switch input {
		case "a1":
			close(startedA1)
			<-releaseA1
		case "a2":
			close(startedA2)
		case "b1":
			close(startedB)
		}

		return orchestrator.ChatCompletionResult{
			ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{{
				Type: "response.completed",
				Data: []byte(`{"type":"response.completed","response":{"id":"resp_` + input + `","status":"completed"}}`),
			}}),
		}, nil
	}

	server := newResponsesWebSocketTestServer(t, process, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"lane-a","model":"gpt-test","input":"a1"}`)))
	select {
	case <-startedA1:
	case <-time.After(time.Second):
		t.Fatal("first lane-a request did not start")
	}

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"lane-a","model":"gpt-test","input":"a2"}`)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"lane-b","model":"gpt-test","input":"b1"}`)))
	select {
	case <-startedB:
	case <-time.After(time.Second):
		t.Fatal("lane-b request did not run concurrently")
	}
	select {
	case <-startedA2:
		t.Fatal("second lane-a request started before the first completed")
	case <-time.After(100 * time.Millisecond):
	}

	_, eventB, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "lane-b", gjson.GetBytes(eventB, "stream_id").String())
	require.Equal(t, "resp_b1", gjson.GetBytes(eventB, "response.id").String())

	close(releaseA1)
	released = true
	select {
	case <-startedA2:
	case <-time.After(time.Second):
		t.Fatal("second lane-a request did not start after the first completed")
	}

	for _, responseID := range []string{"resp_a1", "resp_a2"} {
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "lane-a", gjson.GetBytes(event, "stream_id").String())
		require.Equal(t, responseID, gjson.GetBytes(event, "response.id").String())
	}
}

func TestResponsesWebSocketValidatesAndLimitsNamedStreams(t *testing.T) {
	server := newResponsesWebSocketTestServer(t, nil, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"bad/lane","model":"gpt-test","generate":false}`)))
	_, invalidEvent, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "error", gjson.GetBytes(invalidEvent, "type").String())
	require.Equal(t, "invalid_stream_id", gjson.GetBytes(invalidEvent, "error.code").String())
	require.False(t, gjson.GetBytes(invalidEvent, "stream_id").Exists())

	for i := range responsesWebSocketMaxNamedStreams {
		message := fmt.Sprintf(`{"type":"response.create","stream_id":"lane-%d","model":"gpt-test","generate":false}`, i)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(message)))
	}

	completed := make(map[string]struct{}, responsesWebSocketMaxNamedStreams)
	for range responsesWebSocketMaxNamedStreams * 3 {
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		if gjson.GetBytes(event, "type").String() == "response.completed" {
			completed[gjson.GetBytes(event, "stream_id").String()] = struct{}{}
		}
	}
	require.Len(t, completed, responsesWebSocketMaxNamedStreams)

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"lane-over-limit","model":"gpt-test","generate":false}`)))
	_, limitEvent, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "error", gjson.GetBytes(limitEvent, "type").String())
	require.Equal(t, "websocket_stream_limit_reached", gjson.GetBytes(limitEvent, "error.code").String())
	require.Equal(t, "lane-over-limit", gjson.GetBytes(limitEvent, "stream_id").String())
}

func TestResponsesWebSocketLimitsActiveResponsesPerConnection(t *testing.T) {
	started := make(chan string, responsesWebSocketMaxActive+1)
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()

	process := func(_ context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		input := gjson.GetBytes(request.Body, "input").String()
		started <- input
		<-release
		return orchestrator.ChatCompletionResult{
			ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{{
				Type: "response.completed",
				Data: []byte(`{"type":"response.completed","response":{"id":"resp_` + input + `","status":"completed"}}`),
			}}),
		}, nil
	}

	server := newResponsesWebSocketTestServer(t, process, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	for i := range responsesWebSocketMaxActive + 1 {
		message := fmt.Sprintf(`{"type":"response.create","stream_id":"active-%d","model":"gpt-test","input":"%d"}`, i, i)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(message)))
	}
	for range responsesWebSocketMaxActive {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("expected active response did not start")
		}
	}
	select {
	case value := <-started:
		t.Fatalf("response %s exceeded the active response limit", value)
	case <-time.After(100 * time.Millisecond):
	}

	release <- struct{}{}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("queued response did not start after a slot became available")
	}
	close(release)
	released = true

	for range responsesWebSocketMaxActive + 1 {
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
	}
}

func TestResponsesWebSocketBoundsPendingResponsesPerConnection(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()

	process := func(_ context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return orchestrator.ChatCompletionResult{
			ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{{
				Type: "response.completed",
				Data: []byte(`{"type":"response.completed","response":{"id":"resp_pending","status":"completed"}}`),
			}}),
		}, nil
	}

	server := newResponsesWebSocketTestServer(t, process, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	for i := range responsesWebSocketMaxPending + 1 {
		message := fmt.Sprintf(`{"type":"response.create","model":"gpt-test","input":"%d"}`, i)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(message)))
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first pending response did not start")
	}

	_, limitEvent, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "error", gjson.GetBytes(limitEvent, "type").String())
	require.Equal(t, int64(http.StatusTooManyRequests), gjson.GetBytes(limitEvent, "status").Int())
	require.Equal(t, "websocket_queue_limit_reached", gjson.GetBytes(limitEvent, "error.code").String())

	close(release)
	released = true
	for range responsesWebSocketMaxPending {
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
	}
}

func TestResponsesWebSocketStreamsHTTPSSEResponseIncrementally(t *testing.T) {
	type capturedRequest struct {
		method string
		header http.Header
		body   []byte
	}

	requests := make(chan capturedRequest, 1)
	releaseUpstream := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(releaseUpstream)
		}
	}()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			requests <- capturedRequest{method: r.Method, header: r.Header.Clone(), body: nil}
			return
		}
		requests <- capturedRequest{method: r.Method, header: r.Header.Clone(), body: body}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_sse\"}}\n\n")
		flusher.Flush()

		<-releaseUpstream
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
		flusher.Flush()
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sse\",\"status\":\"completed\"}}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	client := httpclient.NewHttpClientWithClient(upstream.Client())
	defer client.CloseIdleConnections()
	process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		upstreamRequest := *request
		upstreamRequest.URL = upstream.URL + "/v1/responses"
		upstreamRequest.Auth = nil
		stream, err := client.DoStream(ctx, &upstreamRequest)
		if err != nil {
			return orchestrator.ChatCompletionResult{}, err
		}

		return orchestrator.ChatCompletionResult{ChatCompletion: nil, ChatCompletionStream: stream}, nil
	}

	server := newResponsesWebSocketTestServer(t, process, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-test","input":"hello"}`)))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))

	_, created, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response.created", gjson.GetBytes(created, "type").String(), string(created))

	captured := <-requests
	require.Equal(t, http.MethodPost, captured.method)
	require.Equal(t, "text/event-stream", captured.header.Get("Accept"))
	require.True(t, gjson.GetBytes(captured.body, "stream").Bool())

	close(releaseUpstream)
	released = true

	_, delta, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response.output_text.delta", gjson.GetBytes(delta, "type").String())
	_, completed, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(completed, "type").String())
}

func TestResponsesWebSocketRecoveryErrorPolicyBoundary(t *testing.T) {
	for _, upstream := range []bool{false, true} {
		t.Run(fmt.Sprintf("upstream_%t", upstream), func(t *testing.T) {
			failure := shared.ResponsesRecoveryError()
			if upstream {
				failure = errors.Join(responses.ErrWebSocketErrorFrame, httpclient.ErrRequestMayHaveExecuted,
					&httpclient.Error{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"code":"previous_response_not_found","message":"provider-private-message","private_extension":"provider-private-extension"}}`)},
					shared.ErrResponsesContinuationUnavailable)
			}
			transformed := false
			result := transformResponsesWebSocketError(t.Context(), failure, func(_ context.Context, err error) *httpclient.Error {
				transformed = true
				require.ErrorIs(t, err, responses.ErrWebSocketErrorFrame)
				return &httpclient.Error{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"code":"previous_response_not_found","message":"safe configured message"}}`)}
			})
			require.Equal(t, upstream, transformed)
			require.Equal(t, http.StatusBadRequest, result.StatusCode)
			require.Equal(t, "previous_response_not_found", gjson.GetBytes(result.Body, "error.code").Str)
			require.NotContains(t, string(result.Body), "provider-private-message")
			require.NotContains(t, string(result.Body), "provider-private-extension")
			if upstream {
				require.Equal(t, "safe configured message", gjson.GetBytes(result.Body, "error.message").Str)
			} else {
				local, ok := errors.AsType[*httpclient.Error](failure)
				require.True(t, ok)
				require.Same(t, local, result, "local fixed recovery errors must retain their existing delivery")
			}
		})
	}
}

func TestResponsesWebSocketWritesProtocolAndProcessingErrorsWithoutClosingConnection(t *testing.T) {
	process := func(_ context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if gjson.GetBytes(request.Body, "model").String() == "fail" {
			return orchestrator.ChatCompletionResult{}, errors.New("upstream unavailable")
		}

		return orchestrator.ChatCompletionResult{
			ChatCompletion: &httpclient.Response{
				StatusCode:  http.StatusOK,
				Headers:     nil,
				Body:        []byte(`{"id":"resp_ok","object":"response","status":"completed","output":[]}`),
				Stream:      nil,
				Request:     nil,
				RawResponse: nil,
				RawRequest:  nil,
			},
			ChatCompletionStream: nil,
		}, nil
	}
	transformError := func(_ context.Context, err error) *httpclient.Error {
		return &httpclient.Error{
			Method:     "",
			URL:        "",
			StatusCode: http.StatusBadGateway,
			Status:     "",
			Body:       []byte(`{"error":{"message":"` + err.Error() + `","type":"upstream_error","code":"provider_unavailable"}}`),
			Headers:    nil,
		}
	}

	server := newResponsesWebSocketTestServer(t, process, transformError)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"not.response.create"}`)))
	_, invalidEvent, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "error", gjson.GetBytes(invalidEvent, "type").String())
	require.Equal(t, int64(http.StatusBadRequest), gjson.GetBytes(invalidEvent, "status").Int())
	require.Equal(t, "type", gjson.GetBytes(invalidEvent, "error.param").String())

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"lane-errors","model":"fail","input":"hello"}`)))
	_, processError, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "error", gjson.GetBytes(processError, "type").String())
	require.Equal(t, int64(http.StatusBadGateway), gjson.GetBytes(processError, "status").Int())
	require.Equal(t, "provider_unavailable", gjson.GetBytes(processError, "error.code").String())
	require.Equal(t, "lane-errors", gjson.GetBytes(processError, "stream_id").String())

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"lane-errors","model":"ok","input":"hello"}`)))
	_, completed, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(completed, "type").String())
	require.Equal(t, "resp_ok", gjson.GetBytes(completed, "response.id").String())
	require.Equal(t, "lane-errors", gjson.GetBytes(completed, "stream_id").String())
}

func TestResponsesWebSocketWarmupReturnsIDAndMergesContinuation(t *testing.T) {
	requests := make(chan *httpclient.Request, 2)
	process := func(_ context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		requests <- request
		return orchestrator.ChatCompletionResult{
			ChatCompletion: nil,
			ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{
				{LastEventID: "", Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_generated","status":"completed"}}`), Size: 0},
			}),
		}, nil
	}

	server := newResponsesWebSocketTestServer(t, process, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	const declaration = `{"type":"additional_tools","id":"at_12345678-1234-5678-1234-123456789abc","tools":[]}`
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-test","generate":false,"previous_response_id":"resp_upstream","instructions":"be concise","input":[`+declaration+`,{"role":"user","content":"hello"}]}`)))
	_, created, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response.created", gjson.GetBytes(created, "type").String())
	warmupID := gjson.GetBytes(created, "response.id").String()
	require.NotEmpty(t, warmupID)
	require.Equal(t, "resp_upstream", gjson.GetBytes(created, "response.previous_response_id").String())

	_, inProgress, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response.in_progress", gjson.GetBytes(inProgress, "type").String())

	_, completed, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(completed, "type").String())
	require.Equal(t, warmupID, gjson.GetBytes(completed, "response.id").String())

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-test","input":"unrelated"}`)))
	_, unrelated, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "resp_generated", gjson.GetBytes(unrelated, "response.id").String())

	continuation := `{"type":"response.create","model":"gpt-test","previous_response_id":"` + warmupID + `","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(continuation)))
	_, generated, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "resp_generated", gjson.GetBytes(generated, "response.id").String())

	unrelatedRequest := <-requests
	require.Equal(t, "unrelated", gjson.GetBytes(unrelatedRequest.Body, "input").String())
	require.False(t, gjson.GetBytes(unrelatedRequest.Body, "instructions").Exists())

	continuationRequest := <-requests
	require.Equal(t, "be concise", gjson.GetBytes(continuationRequest.Body, "instructions").String())
	require.Equal(t, "resp_upstream", gjson.GetBytes(continuationRequest.Body, "previous_response_id").String())
	require.Len(t, gjson.GetBytes(continuationRequest.Body, "input").Array(), 3)
	require.JSONEq(t, declaration, gjson.GetBytes(continuationRequest.Body, "input.0").Raw)
	require.Equal(t, "hello", gjson.GetBytes(continuationRequest.Body, "input.1.content").String())
	require.Equal(t, "function_call_output", gjson.GetBytes(continuationRequest.Body, "input.2.type").String())
}

func TestResponsesWebSocketWarmupsAreIsolatedByStream(t *testing.T) {
	requests := make(chan *httpclient.Request, 2)
	process := func(_ context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		requests <- request
		return orchestrator.ChatCompletionResult{
			ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{{
				Type: "response.completed",
				Data: []byte(`{"type":"response.completed","response":{"id":"resp_generated","status":"completed"}}`),
			}}),
		}, nil
	}

	server := newResponsesWebSocketTestServer(t, process, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	warmupIDs := make(map[string]string, 2)
	for _, streamID := range []string{"lane-a", "lane-b"} {
		message := fmt.Sprintf(`{"type":"response.create","stream_id":%q,"model":"gpt-test","generate":false,"input":%q}`, streamID, streamID+"-base")
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(message)))
		for i := range 3 {
			_, event, err := conn.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, streamID, gjson.GetBytes(event, "stream_id").String())
			if i == 0 {
				warmupIDs[streamID] = gjson.GetBytes(event, "response.id").String()
			}
		}
	}

	for _, streamID := range []string{"lane-a", "lane-b"} {
		message := fmt.Sprintf(`{"type":"response.create","stream_id":%q,"model":"gpt-test","previous_response_id":%q,"input":%q}`, streamID, warmupIDs[streamID], streamID+"-next")
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(message)))
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, streamID, gjson.GetBytes(event, "stream_id").String())
	}

	seen := make(map[string][]string, 2)
	for range 2 {
		request := <-requests
		items := gjson.GetBytes(request.Body, "input").Array()
		require.Len(t, items, 2)
		base := items[0].Get("content").String()
		streamID := strings.TrimSuffix(base, "-base")
		seen[streamID] = []string{base, items[1].Get("content").String()}
	}
	require.Equal(t, []string{"lane-a-base", "lane-a-next"}, seen["lane-a"])
	require.Equal(t, []string{"lane-b-base", "lane-b-next"}, seen["lane-b"])
}

func TestResponsesWebSocketRejectsOversizedMessages(t *testing.T) {
	server := newResponsesWebSocketTestServer(t, nil, nil)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()

	message := bytes.Repeat([]byte("x"), responsesWebSocketMaxMessageSize+1)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, message))

	_, _, err := conn.ReadMessage()
	require.Error(t, err)
	var closeErr *websocket.CloseError
	require.ErrorAs(t, err, &closeErr)
	require.Equal(t, websocket.CloseMessageTooBig, closeErr.Code)
}

func TestResponsesWebSocketRequiresUpgrade(t *testing.T) {
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		serveResponsesWebSocket(c, newResponsesWebSocketCache(nil), 0, nil, nil)
	})

	request := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Body.String(), "websocket upgrade required")
}

func newResponsesWebSocketTestServer(
	t *testing.T,
	process responsesWebSocketProcessFunc,
	transformError responsesWebSocketErrorFunc,
	requestTimeout ...time.Duration,
) *httptest.Server {
	t.Helper()

	timeout := time.Duration(0)
	if len(requestTimeout) > 0 {
		timeout = requestTimeout[0]
	}

	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		serveResponsesWebSocket(c, newResponsesWebSocketCache(nil), timeout, process, transformError)
	})

	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	return server
}

func dialResponsesWebSocket(t *testing.T, serverURL string, headers http.Header) *websocket.Conn {
	t.Helper()

	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + "/v1/responses"
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if response != nil {
		defer response.Body.Close()
	}
	require.NoError(t, err)

	return conn
}
