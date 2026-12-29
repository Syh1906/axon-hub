package middleware

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/tracing"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestPeerOfferReadFailureSkipsThreadAndTracePersistence(t *testing.T) {
	router, db, traceService := setupTestTraceMiddleware(t)
	defer db.Close()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	owner, err := db.Project.Create().SetName("body-failure-owner").SetStatus(project.StatusActive).Save(ctx)
	require.NoError(t, err)
	payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), AcceptPeerDictionary: true})
	router.Use(func(c *gin.Context) {
		requestContext := authz.WithTestBypass(ent.NewContext(c.Request.Context(), db))
		requestContext = contexts.WithProjectID(requestContext, owner.ID)
		c.Request = c.Request.WithContext(shared.WithSessionScope(requestContext, "api_key:fixture"))
		c.Next()
	}, WithInferenceBody(payload), WithThread(tracing.Config{}, biz.NewThreadService(db, traceService)), WithTrace(tracing.Config{TraceHeader: "Ah-Trace-Id", ExtraTraceBodyFields: []string{"trace_id"}}, traceService))
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		_, err := httpclient.ReadHTTPRequest(c.Request)
		if err != nil {
			_, hasThread := contexts.GetThread(c.Request.Context())
			_, hasTrace := contexts.GetTrace(c.Request.Context())
			if hasThread || hasTrace {
				t.Error("failed ingress acquired persisted conversation state")
			}
			if failure := RequestBodyResponse(c, err); failure != nil {
				c.JSON(failure.StatusCode, failure)
			}
			return
		}
		c.Status(http.StatusNoContent)
	})
	for _, mode := range []string{"decode", "size"} {
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("broken gzip"))
		request.Header.Set("Content-Encoding", "gzip")
		if mode == "size" {
			request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("too large"))
			request.Body = http.MaxBytesReader(httptest.NewRecorder(), request.Body, 1)
		}
		request.Header.Set(httpclient.PeerOffer, strings.Repeat("a", 64))
		request.Header.Set("Ah-Thread-Id", "failed-thread-"+mode)
		request.Header.Set("Ah-Trace-Id", "failed-trace-"+mode)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, request)
		want := http.StatusBadRequest
		if mode == "size" {
			want = http.StatusRequestEntityTooLarge
		}
		require.Equal(t, want, w.Code, w.Body.String())
		threads, err := db.Thread.Query().Count(ctx)
		require.NoError(t, err)
		require.Zero(t, threads)
		traces, err := db.Trace.Query().Count(ctx)
		require.NoError(t, err)
		require.Zero(t, traces)
	}
	// The same authenticated services and headers must be capable of writing
	// conversation state, rather than passing because the fixture is inert.
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"fixture"}`))
	request.Header.Set("Ah-Thread-Id", "valid-thread")
	request.Header.Set("Ah-Trace-Id", "valid-trace")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, request)
	require.Equal(t, http.StatusNoContent, w.Code)
	threads, err := db.Thread.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, threads)
	traces, err := db.Trace.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, traces)
}

type bodyAdmissionReadObserver struct {
	io.ReadCloser

	reads *atomic.Int32
}

func (r bodyAdmissionReadObserver) Read(p []byte) (int, error) {
	r.reads.Add(1)
	return r.ReadCloser.Read(p)
}

func TestBodyAdmissionHTTP2ClientCancellationIsObservableWithoutRead(t *testing.T) {
	payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), MaxInflightBodyMiB: 1})
	held, err := payload.BodyBudget.Admit(t.Context(), httpclient.LargeBodyThreshold)
	require.NoError(t, err)
	defer held.Release()
	entered := make(chan struct{}, 1)
	finished := make(chan httpclient.RequestBodyFailure, 1)
	var reads atomic.Int32
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request.Body = bodyAdmissionReadObserver{c.Request.Body, &reads}
		entered <- struct{}{}
		c.Next()
	}, WithInferenceBody(payload))
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		_, err := httpclient.ReadHTTPRequest(c.Request)
		finished <- httpclient.ClassifyRequestBodyError(c.Request.Context(), err)
		RequestBodyResponse(c, err)
	})
	server := httptest.NewUnstartedServer(router)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/chat/completions", reader)
	require.NoError(t, err)
	request.ContentLength = httpclient.LargeBodyThreshold
	clientResult := make(chan error, 1)
	go func() {
		defer func() {
			if cause := recover(); cause != nil {
				t.Errorf("queued HTTP/2 client panicked: %v", cause)
				clientResult <- fmt.Errorf("client panic: %v", cause)
			}
		}()
		response, err := server.Client().Do(request)
		if response != nil {
			response.Body.Close()
		}
		clientResult <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("HTTP/2 headers did not reach admission")
	}
	select {
	case result := <-finished:
		t.Fatalf("admission unexpectedly completed before client cancellation: %+v", result)
	case <-time.After(20 * time.Millisecond):
	}
	require.Zero(t, reads.Load(), "budget waiting must not read upload data")
	cancel()
	select {
	case result := <-finished:
		require.True(t, result.Canceled)
		require.Equal(t, httpclient.RequestBodyAdmission, result.Stage)
	case <-time.After(time.Second):
		t.Fatal("HTTP/2 stream cancellation did not unblock admission")
	}
	select {
	case err := <-clientResult:
		require.True(t, errors.Is(err, context.Canceled), "client result: %v", err)
	case <-time.After(time.Second):
		t.Fatal("canceled HTTP/2 client did not terminate")
	}
	require.Zero(t, reads.Load())
}

func TestBodyAdmissionHTTP1DisconnectIsObservedAfterBudgetRelease(t *testing.T) {
	payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), MaxInflightBodyMiB: 1})
	held, err := payload.BodyBudget.Admit(t.Context(), httpclient.LargeBodyThreshold)
	require.NoError(t, err)
	defer held.Release()
	entered := make(chan struct{}, 1)
	finished := make(chan httpclient.RequestBodyFailure, 1)
	var reads atomic.Int32
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request.Body = bodyAdmissionReadObserver{c.Request.Body, &reads}
		entered <- struct{}{}
		c.Next()
	}, WithInferenceBody(payload))
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		_, err := httpclient.ReadHTTPRequest(c.Request)
		finished <- httpclient.ClassifyRequestBodyError(c.Request.Context(), err)
		RequestBodyResponse(c, err)
	})
	server := httptest.NewServer(router)
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	_, err = fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: local\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", httpclient.LargeBodyThreshold)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("HTTP/1 headers did not reach admission")
	}
	// With unread HTTP/1 data, net/http cannot distinguish a silent client
	// from a disconnected one until the request body is actually read.
	select {
	case result := <-finished:
		t.Fatalf("unobservable disconnect unexpectedly completed admission: %+v", result)
	case <-time.After(20 * time.Millisecond):
	}
	require.Zero(t, reads.Load())
	held.Release()
	select {
	case result := <-finished:
		require.True(t, result.Canceled)
		require.Equal(t, httpclient.RequestBodyRead, result.Stage)
	case <-time.After(time.Second):
		t.Fatal("released admission did not observe disconnected body")
	}
	require.Positive(t, reads.Load())
}
