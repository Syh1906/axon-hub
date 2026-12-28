package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func newDrainTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Debug: true})
	httpServer := httptest.NewUnstartedServer(srv.Engine)
	srv.server = httpServer.Config
	t.Cleanup(httpServer.Close)
	return srv, httpServer
}

func TestServerShutdownSingleInstanceDoesNotWaitForAnActiveTurn(t *testing.T) {
	srv := New(Config{Debug: true})
	release := srv.lifetime.TrackHandler()
	require.NotNil(t, release)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	stop := context.AfterFunc(srv.lifetime.Context(), release)
	defer stop()
	require.NoError(t, srv.Shutdown(ctx), "cancellation must precede the wait for a single instance")
	require.ErrorIs(t, srv.lifetime.Context().Err(), context.Canceled)
}

func TestServerShutdownDrainsHTTPBeforeCancelingLifetime(t *testing.T) {
	srv, site := newDrainTestServer(t)
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	srv.GET("/inflight", func(c *gin.Context) {
		started <- c.Request.Context()
		select {
		case <-release:
			c.String(http.StatusOK, "completed once")
		case <-c.Request.Context().Done():
			t.Error("HTTP request canceled before graceful completion")
		}
	})
	site.Start()
	response := make(chan string, 1)
	var workers sync.WaitGroup
	workers.Go(func() {
		defer close(response)
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("HTTP client panic: %v", p)
			}
		}()
		resp, err := site.Client().Get(site.URL + "/inflight")
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Error(err)
			return
		}
		response <- string(body)
	})
	requestCtx := <-started
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	workers.Go(func() {
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("shutdown panic: %v", p)
			}
		}()
		stopped <- srv.DrainAndShutdown(ctx)
	})
	<-srv.lifetime.DrainContext().Done()
	require.NoError(t, requestCtx.Err())
	require.NoError(t, srv.lifetime.Context().Err())
	select {
	case err := <-stopped:
		t.Fatalf("shutdown returned before HTTP completion: %v", err)
	default:
	}
	close(release)
	require.NoError(t, <-stopped)
	workers.Wait()
	require.Equal(t, "completed once", <-response)
	_, err := site.Client().Get(site.URL + "/inflight")
	require.Error(t, err, "the stopped listener must not accept new requests")
}

func TestServerShutdownReservesTimeForForcedWebSocketAccounting(t *testing.T) {
	srv, site := newDrainTestServer(t)
	entered := make(chan struct{})
	accounted := make(chan struct{})
	srv.GET("/stalled", func(c *gin.Context) {
		release := srv.lifetime.TrackHandler()
		if release == nil {
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		defer release()
		conn, err := new(websocket.Upgrader).Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		finish := srv.lifetime.TrackDetached()
		if finish == nil {
			t.Error("accounting registration was refused before shutdown")
			return
		}
		close(entered)
		<-srv.lifetime.Context().Done()
		time.AfterFunc(10*time.Millisecond, func() {
			close(accounted)
			finish()
		})
	})
	site.Start()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(site.URL, "http")+"/stalled", nil)
	require.NoError(t, err)
	defer conn.Close()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = srv.DrainAndShutdown(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a forced shutdown must not be reported as graceful success")
	require.Less(t, time.Since(start), time.Second)
	select {
	case <-accounted:
	default:
		t.Fatal("shutdown returned without allowing detached accounting to finish")
	}
	require.NoError(t, srv.lifetime.WaitHandlers(context.Background()))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	_, _, err = conn.ReadMessage()
	require.Error(t, err)
}
