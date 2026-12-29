package responses

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestResponsesHTTPUploadBudgetFinalDispatch(t *testing.T) {
	body := append([]byte(`{"input":"`), bytes.Repeat([]byte{'a'}, 1<<20)...)
	body = append(body, '"', '}')
	var posts, upgrades, proxies atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			upgrades.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		posts.Add(1)
		if r.URL.IsAbs() {
			proxies.Add(1)
		}
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n != int64(len(body)) || r.URL.Path != "/final" || r.Header.Get("Authorization") != "Bearer final" {
			t.Errorf("unexpected final dispatch: path=%s bytes=%d err=%v", r.URL.Path, n, err)
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	client := httpclient.NewHttpClient()
	defer client.CloseIdleConnections()
	ws := NewWebSocketExecutor(client)
	defer ws.Close()
	executor := NewTransportExecutor(client, ws, false)
	request := func() *httpclient.Request {
		return &httpclient.Request{
			Method: http.MethodPost, URL: srv.URL + "/native", Body: []byte(`{"input":"short"}`),
			ContentType: "application/json", Headers: make(http.Header), TransportTrace: new(httpclient.TransportTrace),
			StartDeadline: time.Now().Add(-time.Second),
			ResponsesWebSocket: &httpclient.ResponsesWebSocketPolicy{
				HTTPURL: srv.URL + "/final",
				PrepareHTTP: func(r *httpclient.Request) *httpclient.Request {
					r.Body = body
					r.Headers = http.Header{"Authorization": {"Bearer final"}}
					return r
				},
			},
		}
	}
	cold := request()
	// Delay the real socket's first write to leave a positive, deterministic
	// budget for the subsequent context-deadline case, even on loopback.
	cold.OnHTTPProgress = func(phase httpclient.TransportPhase, _ time.Time) {
		if phase == httpclient.TransportConnected {
			time.Sleep(40 * time.Millisecond)
		}
	}
	result, err := executor.Do(t.Context(), cold)
	require.NoError(t, err)
	require.True(t, result.Request.MeasurePlainUpload)
	require.False(t, cold.MeasurePlainUpload)
	require.NotNil(t, cold.ResponsesWebSocket)
	require.Equal(t, "unmeasured", cold.TransportTrace.Snapshot().UploadBudget.Outcome)
	final := *result.Request
	final.ResponsesWebSocket = nil
	baseline := client.EstimateUpload(&final)
	require.Greater(t, baseline.DurationNS, float64(20*time.Millisecond))
	require.EqualValues(t, 1, posts.Load())

	for _, path := range []string{"direct", "dial protection", "handshake"} {
		t.Run(path, func(t *testing.T) {
			r := request()
			ctx := t.Context()
			r.StartDeadline = time.Now().Add(time.Hour)
			switch path {
			case "direct":
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 10*time.Millisecond)
				defer cancel()
			case "dial protection":
				r.ResponsesWebSocket.VerifiedHTTP = true
				r.ResponsesWebSocket.BeginDial = func(context.Context) (func(httpclient.WebSocketObservation), error) {
					return nil, httpclient.ErrWebSocketDialProtected
				}
			case "handshake":
				r.ResponsesWebSocket.VerifiedHTTP = true
			}
			var reason string
			r.OnTransportSelected = func(protocol, fallback string) {
				if protocol == TransportHTTP {
					reason = fallback
					if path != "direct" {
						// Exhaust only the fallback budget, not the preceding dial.
						r.StartDeadline = time.Now().Add(10 * time.Millisecond)
					}
				}
			}
			r.OnReplayUnsafe = func() { t.Error("rejection was marked dispatched") }
			var failure error
			if path == "dial protection" {
				_, failure = executor.DoStream(ctx, r)
				require.Equal(t, "websocket_discovery_in_progress", reason)
			} else {
				_, failure = executor.Do(ctx, r)
				if path == "handshake" {
					require.Equal(t, "websocket_handshake_failed", reason)
				}
			}
			require.ErrorIs(t, failure, httpclient.ErrHTTPUploadBudget)
			require.ErrorIs(t, failure, httpclient.ErrRequestNotSent)
			require.NotErrorIs(t, failure, httpclient.ErrRequestMayHaveExecuted)
			var response *llm.ResponseError
			require.ErrorAs(t, failure, &response)
			require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
			require.Equal(t, "http_upload_budget", response.Detail.Code)
			snapshot := r.TransportTrace.Snapshot()
			require.False(t, snapshot.HTTPObserved)
			require.False(t, snapshot.UploadCompleted)
			require.Equal(t, "rejected", snapshot.UploadBudget.Outcome)
			require.Equal(t, len(body), snapshot.UploadBudget.BodyBytes)
			require.Equal(t, time.Duration(baseline.DurationNS).Microseconds(), snapshot.UploadBudget.PredictedUs)
			require.EqualValues(t, 1, posts.Load())
		})
	}
	require.EqualValues(t, 1, upgrades.Load())

	proxy := client.WithProxy(&httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: srv.URL})
	defer proxy.CloseIdleConnections()
	r := request()
	_, err = NewTransportExecutor(proxy, nil, false).Do(t.Context(), r)
	require.NoError(t, err)
	require.EqualValues(t, 1, proxies.Load())
	require.Equal(t, "unmeasured", r.TransportTrace.Snapshot().UploadBudget.Outcome)
	require.Equal(t, baseline, client.EstimateUpload(&final))

	r = request()
	r.StartDeadline = time.Now().Add(time.Minute)
	stream, err := executor.DoStream(t.Context(), r)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	require.Equal(t, "admitted", r.TransportTrace.Snapshot().UploadBudget.Outcome)
	require.EqualValues(t, 3, posts.Load())
}

func TestResponsesHTTPUploadBudgetRejectsMeasuredZstdOverhead(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	client := httpclient.NewHttpClient()
	defer client.CloseIdleConnections()
	executor := NewTransportExecutor(client, nil, false)

	// Incompressible bytes force the encoder to discard its output and send
	// the original body. This yields a real negative saving without timing races.
	body := make([]byte, 1<<20)
	_, err := rand.NewChaCha8([32]byte{}).Read(body)
	require.NoError(t, err)
	r := &httpclient.Request{
		Method: http.MethodPost, URL: srv.URL, ContentType: "application/json", Body: body,
		ZstdEndpoints: []string{srv.URL}, StartDeadline: time.Now().Add(-time.Second),
		TransportTrace: new(httpclient.TransportTrace),
	}
	_, err = executor.Do(t.Context(), r)
	require.NoError(t, err)
	require.False(t, r.TransportTrace.Snapshot().ZstdEncoded)
	e := client.EstimateUpload(r)
	require.True(t, e.PreferZstd)
	require.Negative(t, e.ZstdSavingsNS)
	require.Positive(t, e.NSPerByte)
	require.Greater(t, e.DurationNS, e.NSPerByte*float64(len(body)))

	r.TransportTrace = new(httpclient.TransportTrace)
	_, err = executor.Do(t.Context(), r)
	require.ErrorIs(t, err, httpclient.ErrHTTPUploadBudget)
	require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
	require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	timing := r.TransportTrace.Snapshot()
	require.False(t, timing.HTTPObserved)
	require.Equal(t, "rejected", timing.UploadBudget.Outcome)
	require.Equal(t, time.Duration(e.DurationNS).Microseconds(), timing.UploadBudget.PredictedUs)
	require.EqualValues(t, 1, posts.Load())
}

func TestResponsesHTTPUploadBudgetEncodingEvidence(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(int(status.Load()))
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	client := httpclient.NewHttpClient()
	defer client.CloseIdleConnections()
	executor := NewTransportExecutor(client, nil, false)
	body := append([]byte(`{"input":"`), bytes.Repeat([]byte{'a'}, 1<<20)...)
	body = append(body, '"', '}')
	base := httpclient.Request{Method: http.MethodPost, URL: srv.URL, ContentType: "application/json", Body: body}
	send := func(zstd bool, code int, wantEncoded bool) httpclient.UploadEstimate {
		t.Helper()
		status.Store(int32(code))
		r := base
		r.ResponsesWebSocket = &httpclient.ResponsesWebSocketPolicy{HTTPURL: srv.URL}
		r.TransportTrace = new(httpclient.TransportTrace)
		if zstd {
			r.ZstdEndpoints = []string{srv.URL}
		}
		_, err := executor.Do(t.Context(), &r)
		if code == http.StatusOK {
			require.NoError(t, err)
		} else {
			var upstream *httpclient.Error
			require.ErrorAs(t, err, &upstream)
			require.Equal(t, code, upstream.StatusCode)
		}
		require.Equal(t, wantEncoded, r.TransportTrace.Snapshot().ZstdEncoded)
		r.ResponsesWebSocket = nil
		return client.EstimateUpload(&r)
	}
	encodedOnly := send(true, http.StatusOK, true)
	require.Zero(t, encodedOnly.NSPerByte)
	require.Zero(t, encodedOnly.DurationNS)
	plain := send(false, http.StatusOK, false)
	require.Positive(t, plain.NSPerByte)
	require.Equal(t, plain.NSPerByte, send(true, http.StatusOK, true).NSPerByte)
	require.Equal(t, plain.NSPerByte, send(false, http.StatusBadGateway, false).NSPerByte)
	rejected := send(true, http.StatusUnsupportedMediaType, true)
	require.Zero(t, rejected.NSPerByte)
	require.False(t, rejected.PreferZstd)
	base.StartDeadline = time.Now().Add(-time.Second)
	require.Zero(t, send(true, http.StatusOK, false).NSPerByte)
}
