package httpclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTransportTraceWebSocketRedialPreservesCloseAndIsolatesAttempts(t *testing.T) {
	tr := new(TransportTrace)
	tr.RecordWebSocket(WebSocketTimings{ConnectionID: "retired", Write: &WebSocketWriteTiming{Submitted: 123}})
	tr.RecordWebSocketClose(WebSocketCloseTiming{Reason: "read_error", RawClose: true, DurationUs: 9})
	before := tr.Snapshot().WebSocket
	tr.RecordWebSocketDial(WebSocketDialTiming{Outcome: "protected", ProtectedMs: 9000})
	tr.RecordWebSocket(WebSocketTimings{Restored: true})
	after := tr.Snapshot().WebSocket
	require.Equal(t, "retired", before.ConnectionID)
	require.Nil(t, before.Dial)
	require.Equal(t, "read_error", after.Close.Reason)
	require.Equal(t, "protected", after.Dial.Outcome)
	require.Empty(t, after.ConnectionID)
	require.Nil(t, after.Write)
	tr.RecordWebSocket(WebSocketTimings{Dial: &WebSocketDialTiming{Outcome: "accepted"}, Close: &WebSocketCloseTiming{Reason: "unpooled"}})
	latest := tr.Snapshot().WebSocket
	require.Equal(t, "accepted", latest.Dial.Outcome)
	require.Equal(t, "unpooled", latest.Close.Reason)
}

func TestExpectContinueConfirmsOnlyTransmittedBodies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reject" {
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusExpectationFailed)
			return
		}
		_, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	client := NewHttpClient()
	defer client.GetNativeClient().CloseIdleConnections()
	for _, encoded := range []bool{false, true} {
		for _, path := range []string{"/reject", "/accept"} {
			r := &Request{URL: server.URL + path, Method: http.MethodPost, Headers: http.Header{"Expect": {"100-continue"}},
				ContentType: "application/json", Body: bytes.Repeat([]byte(" "), minZstdRequestBytes)}
			if encoded {
				r.ZstdEndpoints = []string{r.URL}
			}
			_, err := client.Do(t.Context(), r)
			require.Equal(t, path == "/reject", err != nil)
			require.Equal(t, encoded, r.TransportTrace.Snapshot().ZstdEncoded)
			require.Equal(t, path == "/accept", r.TransportTrace.UploadedBody(), "path=%s encoded=%v", path, encoded)
			size, compressed, wsMode, sent := r.TransportTrace.UploadedPayload()
			require.Empty(t, wsMode)
			if path == "/reject" {
				require.False(t, sent)
				require.Zero(t, size)
				require.Zero(t, compressed)
				continue
			}
			require.True(t, sent)
			require.Equal(t, len(r.Body), size)
			if encoded {
				require.Positive(t, compressed)
				require.Less(t, compressed, size)
			} else {
				require.Zero(t, compressed)
			}
		}
	}
}

func TestHTTPTransportTraceIncludesErrorResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(524); _, _ = w.Write([]byte("timeout")) }))
	defer server.Close()
	request := &Request{Method: http.MethodPost, URL: server.URL, Body: []byte(`{}`), TransportTrace: new(TransportTrace)}
	_, err := NewHttpClient().DoStream(context.Background(), request)
	require.Error(t, err)
	got := request.TransportTrace.Snapshot()
	require.True(t, got.UploadCompleted)
	require.NotNil(t, got.ConnectMs)
	require.NotNil(t, got.FirstByteWaitMs)
	require.Nil(t, got.FirstEventWaitMs, "an HTTP error body is not a model stream event")
}

func TestTransportTraceEarlyWebSocketFrameAndLateFinalization(t *testing.T) {
	trace := new(TransportTrace)
	deadline := time.Now().Add(-5 * time.Second)
	trace.ObserveWebSocketFrame(deadline.Add(-time.Second))
	require.Nil(t, trace.Snapshot().FirstFrameWaitMs)
	trace.record(TransportUploaded, deadline.Add(-time.Millisecond))
	trace.RecordResponseTimeout("request_deadline", deadline)
	got := trace.Snapshot()
	require.Zero(t, *got.FirstFrameWaitMs)
	require.Nil(t, got.FirstProtocolEventWaitMs)
	require.Equal(t, deadline, got.Timeout.At)
	require.Zero(t, *got.Timeout.RemainingMs)
}

func TestTransportTraceUnknownAndEarlyResponseAreNotZero(t *testing.T) {
	trace := new(TransportTrace)
	require.Equal(t, TransportTimings{}, trace.Snapshot())
	now := time.Now()
	trace.record(TransportStarted, now)
	trace.record(TransportHeaders, now.Add(time.Millisecond))
	require.Nil(t, trace.Snapshot().HeadersWaitMs)
	trace.record(TransportUploaded, now.Add(2*time.Millisecond))
	require.Nil(t, trace.Snapshot().HeadersWaitMs, "response can arrive before upload completes")
}

func TestTransportTraceDoesNotCarryRecoveryAcrossRedirectOrigins(t *testing.T) {
	trace := new(TransportTrace)
	trace.beginPoolAttempt(1, func() (string, func()) { return "pool_replaced", nil }, func() bool { return true })
	trace.record(TransportUploaded, time.Now())
	trace.record(TransportHeaders, time.Now())
	trace.beginPoolAttempt(2, func() (string, func()) { return "pool_replaced", nil }, nil)
	got := trace.Snapshot()
	require.EqualValues(t, 2, got.PoolGeneration)
	require.False(t, got.UploadCompleted)
	require.Empty(t, got.PoolRecovery, "a redirect must not attribute the previous origin's upload verification to its new pool")
}

func TestConnectionIdentityThroughHTTPSProxyTLS(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	owned := &identifiedConn{Conn: client, id: 42}
	proxyTLS := tls.Client(owned, &tls.Config{ServerName: "proxy.example"})
	upstreamTLS := tls.Client(proxyTLS, &tls.Config{ServerName: "upstream.example"})
	id, _ := connectionIdentity(upstreamTLS)
	require.EqualValues(t, 42, id)
}

func TestTransportTraceConfirmedHTTPPreConnectFailure(t *testing.T) {
	var nilTrace *TransportTrace
	require.False(t, nilTrace.ConfirmedHTTPPreConnectFailure())
	require.False(t, new(TransportTrace).ConfirmedHTTPPreConnectFailure())

	// 仅记录了 TransportStarted 但从未观测到 GetConn（例如不转发 httptrace 的自定义传输）不得判为确证未发送。
	unobservedDial := new(TransportTrace)
	unobservedDial.record(TransportStarted, time.Now())
	require.False(t, unobservedDial.ConfirmedHTTPPreConnectFailure())

	// 首次普通 HTTP 建连前失败（观测到 GetConn 且无建连、无上传、无重定向）确证未发送。
	preConnect := new(TransportTrace)
	preConnect.record(TransportStarted, time.Now())
	preConnect.startConnectionAttempt()
	require.True(t, preConnect.ConfirmedHTTPPreConnectFailure())

	// 已建立连接后不再判定为建连前失败。
	connected := new(TransportTrace)
	connected.record(TransportStarted, time.Now())
	connected.startConnectionAttempt()
	connected.record(TransportConnected, time.Now())
	require.False(t, connected.ConfirmedHTTPPreConnectFailure())

	// 重定向后第二跳建连前失败不得误判为从未发送。
	redirected := new(TransportTrace)
	redirected.beginPoolAttempt(1, nil, nil)
	redirected.startConnectionAttempt()
	redirected.record(TransportConnected, time.Now())
	redirected.record(TransportHeaders, time.Now())
	redirected.beginPoolAttempt(2, nil, nil)
	redirected.startConnectionAttempt()
	require.False(t, redirected.ConfirmedHTTPPreConnectFailure())

	// WebSocket 路径不走普通 HTTP 建连前失败分支。
	ws := new(TransportTrace)
	ws.record(TransportStarted, time.Now())
	ws.webSocket = &WebSocketTimings{}
	require.False(t, ws.ConfirmedHTTPPreConnectFailure())
}
