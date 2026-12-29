package middleware

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type inferenceDeadlineRecorder struct {
	*httptest.ResponseRecorder
	mu               sync.Mutex
	reads            []time.Time
	writes           []time.Time
	writeErr         error
	interruptStarted chan struct{}
	releaseInterrupt chan struct{}
}

func (w *inferenceDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	if !deadline.IsZero() && w.interruptStarted != nil {
		close(w.interruptStarted)
		<-w.releaseInterrupt
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reads = append(w.reads, deadline)
	return nil
}

func (w *inferenceDeadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, deadline)
	return w.writeErr
}

func TestInferenceDeadlineClearsAtBodyCompletion(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		t.Run(map[bool]string{false: "fixed", true: "chunked"}[chunked], func(t *testing.T) {
			w := &inferenceDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			deadline := time.Now().Add(time.Second)
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			router := gin.New()
			router.Use(WithInferenceDeadline())
			router.POST("/", func(c *gin.Context) {
				_, err := httpclient.ReadHTTPRequest(c.Request)
				require.NoError(t, err)
				require.Equal(t, []time.Time{{}}, w.reads, "read deadline must clear before processing")
				cancel()
				c.Status(http.StatusNoContent)
			})
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("payload")).WithContext(ctx)
			if chunked {
				request.ContentLength = -1
			}
			router.ServeHTTP(w, request)
			require.Equal(t, []time.Time{{}}, w.reads, "completed body must stop cancellation callback")
			require.Equal(t, []time.Time{deadline.Add(InferenceDeliveryWindow)}, w.writes)
		})
	}
}

func TestInferenceDeadlineJoinsRunningInterruptBeforeClear(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &inferenceDeadlineRecorder{ResponseRecorder: httptest.NewRecorder(), interruptStarted: make(chan struct{}), releaseInterrupt: make(chan struct{})}
	finished := make(chan struct{})
	router := gin.New()
	router.Use(WithInferenceDeadline())
	router.POST("/", func(c *gin.Context) {
		cancel()
		<-w.interruptStarted
		_, _ = httpclient.ReadHTTPRequest(c.Request)
	})
	go func() {
		defer close(finished)
		defer func() {
			if cause := recover(); cause != nil {
				t.Errorf("deadline fixture panicked: %v", cause)
			}
		}()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("payload")).WithContext(ctx))
	}()
	select {
	case <-w.interruptStarted:
	case <-time.After(time.Second):
		t.Fatal("interrupt callback did not run")
	}
	select {
	case <-finished:
		t.Fatal("cleanup passed a running deadline callback")
	case <-time.After(10 * time.Millisecond):
	}
	close(w.releaseInterrupt)
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("deadline cleanup did not finish")
	}
	require.Len(t, w.reads, 2)
	require.False(t, w.reads[0].IsZero())
	require.True(t, w.reads[1].IsZero(), "clear must follow the last callback write")
}

func TestInferenceDeadlineNoDeadlineAndWebSocketAreUntouched(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		w := &inferenceDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		if upgrade {
			ctx, cancel := context.WithTimeout(request.Context(), time.Second)
			defer cancel()
			request = request.WithContext(ctx)
			request.Header.Set("Connection", "Upgrade")
			request.Header.Set("Upgrade", "websocket")
		}
		router := gin.New()
		router.Use(WithInferenceDeadline())
		router.GET("/", func(c *gin.Context) { c.Status(http.StatusNoContent) })
		router.ServeHTTP(w, request)
		require.Empty(t, w.reads)
		require.Empty(t, w.writes)
	}
}

func TestInferenceDeadlinePreservesEarlierReadTimeoutAndReleasesBudget(t *testing.T) {
	payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), MaxInflightBodyMiB: 1})
	finished := make(chan time.Duration, 1)
	router := gin.New()
	router.Use(WithTimeout(300*time.Millisecond), WithInferenceDeadline(), func(c *gin.Context) {
		deadline, _ := c.Request.Context().Deadline()
		c.Next()
		// net/http cancels the connection context on any read error, including
		// ReadTimeout. The remaining application budget identifies which won.
		finished <- time.Until(deadline)
	}, WithInferenceBody(payload))
	router.POST("/", func(c *gin.Context) {
		_, err := httpclient.ReadHTTPRequest(c.Request)
		if failure := RequestBodyResponse(c, err); failure != nil {
			c.JSON(failure.StatusCode, failure)
		}
	})
	server := httptest.NewUnstartedServer(router)
	server.Config.ReadTimeout = 30 * time.Millisecond
	server.Config.WriteTimeout = 30 * time.Millisecond
	server.Start()
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: local\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", httpclient.LargeBodyThreshold)
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer response.Body.Close()
	_, err = io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusRequestTimeout, response.StatusCode)
	select {
	case remaining := <-finished:
		require.Positive(t, remaining, "shorter server read timeout must fire before the request budget")
	case <-time.After(time.Second):
		t.Fatal("timed-out body did not finish")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	lease, err := payload.BodyBudget.Admit(ctx, httpclient.LargeBodyThreshold)
	require.NoError(t, err, "timed-out upload retained body capacity")
	lease.Release()
}

func TestInferenceDeadlineSlowChunkedUploadAndKeepAlive(t *testing.T) {
	router := gin.New()
	router.POST("/", WithTimeout(200*time.Millisecond), WithInferenceDeadline(), func(c *gin.Context) {
		request, err := httpclient.ReadHTTPRequest(c.Request)
		if err != nil {
			if failure := RequestBodyResponse(c, err); failure != nil {
				c.JSON(failure.StatusCode, failure)
			}
			return
		}
		c.Data(http.StatusOK, "application/octet-stream", request.Body)
	})
	server := httptest.NewServer(router)
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
	_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: local\r\nTransfer-Encoding: chunked\r\n\r\n2\r\nab\r\n")
	require.NoError(t, err)
	timer := time.NewTimer(30 * time.Millisecond)
	defer timer.Stop()
	<-timer.C
	_, err = io.WriteString(conn, "2\r\ncd\r\n0\r\n\r\n")
	require.NoError(t, err)
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "abcd", string(body))
	// Cross the first request's absolute cutoff before reusing its connection.
	timer.Reset(230 * time.Millisecond)
	<-timer.C
	_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: local\r\nContent-Length: 4\r\nConnection: close\r\n\r\nnext")
	require.NoError(t, err)
	response, err = http.ReadResponse(reader, nil)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err = io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "next", string(body))
}

func TestInferenceDeadlineProgressDoesNotExtendTotalBudget(t *testing.T) {
	router := gin.New()
	router.POST("/", WithTimeout(60*time.Millisecond), WithInferenceDeadline(), func(c *gin.Context) {
		_, err := httpclient.ReadHTTPRequest(c.Request)
		if failure := RequestBodyResponse(c, err); failure != nil {
			c.JSON(failure.StatusCode, failure)
		}
	})
	server := httptest.NewServer(router)
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: local\r\nTransfer-Encoding: chunked\r\n\r\n")
	require.NoError(t, err)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer func() {
			if cause := recover(); cause != nil {
				t.Errorf("progressing upload panicked: %v", cause)
			}
		}()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for range 12 {
			<-ticker.C
			if _, err := io.WriteString(conn, "1\r\nx\r\n"); err != nil {
				return
			}
		}
		_, _ = io.WriteString(conn, "0\r\n\r\n")
	}()
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	_, err = io.ReadAll(response.Body)
	response.Body.Close()
	conn.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusRequestTimeout, response.StatusCode)
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("slow upload writer did not exit")
	}
}

func TestInferenceDeadlineDeliversProcessingTimeout(t *testing.T) {
	router := gin.New()
	router.POST("/", WithTimeout(40*time.Millisecond), WithInferenceDeadline(), func(c *gin.Context) {
		_, err := httpclient.ReadHTTPRequest(c.Request)
		if err != nil {
			t.Errorf("read fixture body: %v", err)
			return
		}
		<-c.Request.Context().Done()
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "processing timeout"})
	})
	server := httptest.NewUnstartedServer(router)
	server.Config.WriteTimeout = 40 * time.Millisecond
	server.Start()
	defer server.Close()
	response, err := server.Client().Post(server.URL, "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusGatewayTimeout, response.StatusCode)
	require.Contains(t, string(body), "processing timeout")
}

func TestInferenceDeadlineNonpositiveTimeoutDoesNotRenewBudget(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		w := &inferenceDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		router := gin.New()
		router.GET("/", WithTimeout(timeout), WithInferenceDeadline(), func(c *gin.Context) {
			<-c.Request.Context().Done()
			require.ErrorIs(t, c.Request.Context().Err(), context.DeadlineExceeded)
			deadline, ok := c.Request.Context().Deadline()
			require.True(t, ok)
			require.False(t, deadline.After(time.Now()))
			c.Status(http.StatusRequestTimeout)
		})
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Empty(t, w.reads)
		require.Len(t, w.writes, 1)
		require.Equal(t, http.StatusRequestTimeout, w.Code)
	}
}

func TestInferenceDeadlineHTTP2TimeoutAndStreamIsolation(t *testing.T) {
	router := gin.New()
	router.POST("/inference", WithTimeout(40*time.Millisecond), WithInferenceDeadline(), func(c *gin.Context) {
		_, err := httpclient.ReadHTTPRequest(c.Request)
		if failure := RequestBodyResponse(c, err); failure != nil {
			c.JSON(failure.StatusCode, failure)
		}
	})
	for _, path := range []string{"/files", "/admin/graphql", "/cachedContents"} {
		router.POST(path, func(c *gin.Context) {
			data, err := io.ReadAll(c.Request.Body)
			if err != nil {
				c.Status(http.StatusBadRequest)
				return
			}
			c.Data(http.StatusOK, "application/octet-stream", data)
		})
	}
	server := httptest.NewUnstartedServer(router)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	for _, path := range []string{"/inference", "/files", "/admin/graphql", "/cachedContents"} {
		reader, writer := io.Pipe()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, reader)
		require.NoError(t, err)
		request.ContentLength = 4
		written := make(chan error, 1)
		go func() {
			defer func() {
				if cause := recover(); cause != nil {
					t.Errorf("slow HTTP/2 upload panicked: %v", cause)
					written <- errors.New("writer panic")
				}
			}()
			timer := time.NewTimer(80 * time.Millisecond)
			defer timer.Stop()
			<-timer.C
			_, err := io.WriteString(writer, "body")
			_ = writer.CloseWithError(err)
			written <- err
		}()
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		reader.Close()
		require.NoError(t, err)
		require.Equal(t, 2, response.ProtoMajor)
		if path == "/inference" {
			require.Equal(t, http.StatusRequestTimeout, response.StatusCode)
		} else {
			require.Equal(t, http.StatusOK, response.StatusCode)
			require.Equal(t, "body", string(data))
		}
		select {
		case <-written:
		case <-time.After(time.Second):
			t.Fatal("upload writer did not stop")
		}
	}
}

func TestInferenceDeadlinePostUpgradeHeadersStillBoundBody(t *testing.T) {
	router := gin.New()
	router.POST("/", WithTimeout(30*time.Millisecond), WithInferenceDeadline(), func(c *gin.Context) {
		_, err := httpclient.ReadHTTPRequest(c.Request)
		if failure := RequestBodyResponse(c, err); failure != nil {
			c.JSON(failure.StatusCode, failure)
		}
	})
	server := httptest.NewServer(router)
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: local\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nContent-Length: 100\r\n\r\n")
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusRequestTimeout, response.StatusCode)
	require.Contains(t, string(body), "request_body_timeout")
}

func TestInferenceDeadlineEarlyHTTP1RejectionDoesNotDrainStoppedUpload(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		for _, closeBody := range []bool{false, true} {
			t.Run(fmt.Sprintf("chunked=%t/close=%t", chunked, closeBody), func(t *testing.T) {
				payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), AcceptPeerDictionary: true})
				router := gin.New()
				router.Use(WithTimeout(5*time.Second), WithInferenceDeadline(), func(c *gin.Context) {
					c.Request = c.Request.WithContext(shared.WithSessionScope(c.Request.Context(), "caller:fixture"))
					c.Next()
				}, WithInferenceBody(payload))
				router.POST("/", func(c *gin.Context) {
					_, err := httpclient.ReadHTTPRequest(c.Request)
					if closeBody {
						_ = c.Request.Body.Close()
					}
					if failure := RequestBodyResponse(c, err); failure != nil {
						c.JSON(failure.StatusCode, failure)
					}
				})
				server := httptest.NewServer(router)
				defer server.Close()
				conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
				require.NoError(t, err)
				defer conn.Close()
				// The upload budget is five seconds. A one-second read ceiling
				// proves rejection does not wait for that cancellation to drain.
				require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
				framing := "Content-Length: 100\r\n"
				if chunked {
					framing = "Transfer-Encoding: chunked\r\n"
				}
				_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: local\r\n%sContent-Encoding: %s\r\n%s: %s\r\n%s: %s\r\n\r\n", framing, httpclient.PeerEncoding, httpclient.PeerOffer, strings.Repeat("a", 64), httpclient.PeerBase, strings.Repeat("b", 64))
				require.NoError(t, err)
				response, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				response.Body.Close()
				require.NoError(t, err)
				require.Equal(t, http.StatusConflict, response.StatusCode)
				require.Equal(t, strings.Repeat("b", 64), response.Header.Get(httpclient.PeerMiss))
				require.Contains(t, string(body), "peer_dictionary_miss")
				require.True(t, response.Close, "unread HTTP/1 rejection must not recycle its framing")
			})
		}
	}
}

func TestInferenceDeadlineEarlyHTTP2RejectionKeepsOtherStreams(t *testing.T) {
	payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), AcceptPeerDictionary: true})
	router := gin.New()
	router.Use(WithTimeout(5*time.Second), WithInferenceDeadline(), func(c *gin.Context) {
		c.Request = c.Request.WithContext(shared.WithSessionScope(c.Request.Context(), "caller:fixture"))
		c.Next()
	}, WithInferenceBody(payload))
	router.POST("/", func(c *gin.Context) {
		r, err := httpclient.ReadHTTPRequest(c.Request)
		if err != nil {
			if failure := RequestBodyResponse(c, err); failure != nil {
				c.JSON(failure.StatusCode, failure)
			}
			return
		}
		c.Data(http.StatusOK, "application/octet-stream", r.Body)
	})
	server := httptest.NewUnstartedServer(router)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, reader)
	require.NoError(t, err)
	request.ContentLength = 100
	request.Header.Set("Content-Encoding", httpclient.PeerEncoding)
	request.Header.Set(httpclient.PeerOffer, strings.Repeat("a", 64))
	request.Header.Set(httpclient.PeerBase, strings.Repeat("b", 64))
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	reader.Close()
	require.NoError(t, err)
	require.Equal(t, 2, response.ProtoMajor)
	require.Equal(t, http.StatusConflict, response.StatusCode)
	require.Contains(t, string(body), "peer_dictionary_miss")
	require.False(t, response.Close)
	response, err = server.Client().Post(server.URL, "application/octet-stream", strings.NewReader("next stream"))
	require.NoError(t, err)
	defer response.Body.Close()
	body, err = io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "next stream", string(body))
}

func TestInferenceDeadlineHTTP2ContentLengthWithoutEndStream(t *testing.T) {
	router := gin.New()
	router.POST("/", WithTimeout(50*time.Millisecond), WithInferenceDeadline(), func(c *gin.Context) {
		r, err := httpclient.ReadHTTPRequest(c.Request)
		if err != nil {
			if failure := RequestBodyResponse(c, err); failure != nil {
				c.JSON(failure.StatusCode, failure)
			}
			return
		}
		c.Data(http.StatusOK, "application/octet-stream", r.Body)
	})
	server := httptest.NewUnstartedServer(router)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	conn, err := tls.Dial("tcp", server.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
	require.NoError(t, err)
	defer conn.Close()
	require.Equal(t, "h2", conn.ConnectionState().NegotiatedProtocol)
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = io.WriteString(conn, http2.ClientPreface)
	require.NoError(t, err)
	framer := http2.NewFramer(conn, conn)
	framer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	require.NoError(t, framer.WriteSettings())
	for _, stream := range []uint32{1, 3} {
		var block bytes.Buffer
		encoder := hpack.NewEncoder(&block)
		for _, field := range []hpack.HeaderField{{Name: ":method", Value: "POST"}, {Name: ":scheme", Value: "https"}, {Name: ":authority", Value: "local"}, {Name: ":path", Value: "/"}, {Name: "content-length", Value: "7"}} {
			require.NoError(t, encoder.WriteField(field))
		}
		require.NoError(t, framer.WriteHeaders(http2.HeadersFrameParam{StreamID: stream, BlockFragment: block.Bytes(), EndHeaders: true}))
		require.NoError(t, framer.WriteData(stream, stream == 3, []byte("payload")))
		var status string
		var body bytes.Buffer
		complete := false
		for !complete {
			frame, err := framer.ReadFrame()
			require.NoError(t, err)
			switch frame := frame.(type) {
			case *http2.SettingsFrame:
				if !frame.IsAck() {
					require.NoError(t, framer.WriteSettingsAck())
				}
			case *http2.MetaHeadersFrame:
				if frame.StreamID == stream {
					for _, field := range frame.Fields {
						if field.Name == ":status" {
							status = field.Value
						}
					}
					complete = frame.StreamEnded()
				}
			case *http2.DataFrame:
				if frame.StreamID == stream {
					body.Write(frame.Data())
					complete = frame.StreamEnded()
				}
			case *http2.RSTStreamFrame:
				if frame.StreamID == stream && status == "" {
					t.Fatalf("stream reset before timeout response: %v", frame.ErrCode)
				}
			}
		}
		if stream == 1 {
			require.Equal(t, "408", status)
			require.Contains(t, body.String(), "request_body_timeout")
		} else {
			require.Equal(t, "200", status)
			require.Equal(t, "payload", body.String())
		}
	}
}

func TestInferenceDeadlineFormatFailurePreservesLiveClient400(t *testing.T) {
	for _, wire := range []string{"g\r\n", "1\r\naXX", "3\r\nbad\r\n0\r\n\r\n"} {
		router := gin.New()
		router.POST("/", WithTimeout(time.Second), WithInferenceDeadline(), func(c *gin.Context) {
			_, err := httpclient.ReadHTTPRequest(c.Request)
			if failure := RequestBodyResponse(c, err); failure != nil {
				c.JSON(failure.StatusCode, failure)
			}
		})
		server := httptest.NewServer(router)
		conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
		require.NoError(t, err)
		require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
		_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: local\r\nTransfer-Encoding: chunked\r\nContent-Encoding: gzip\r\n\r\n%s", wire)
		require.NoError(t, err)
		response, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		conn.Close()
		server.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusBadRequest, response.StatusCode, string(body))
		require.NotContains(t, string(body), "request_body_canceled")
	}
}

func TestInferenceDeadlineWriteSetupFailureIsNotBodyFailure(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		w := &inferenceDeadlineRecorder{ResponseRecorder: httptest.NewRecorder(), writeErr: errors.New("write deadline unavailable")}
		router := gin.New()
		router.Handle(method, "/", WithTimeout(time.Second), WithInferenceDeadline(), func(c *gin.Context) {
			r, err := httpclient.ReadHTTPRequest(c.Request)
			require.NoError(t, err)
			require.Nil(t, httpclient.RequestBodyFailureFromContext(c.Request.Context()))
			c.Data(http.StatusOK, "text/plain", r.Body)
		})
		router.ServeHTTP(w, httptest.NewRequest(method, "/", strings.NewReader("valid")))
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, "valid", w.Body.String())
		if method != http.MethodGet {
			require.NotEmpty(t, w.reads, "write setup failure must not bypass body lifecycle")
		}
	}
}

func TestInferenceDeadlineWebSocketHijackSurvives(t *testing.T) {
	router := gin.New()
	router.GET("/", WithTimeout(20*time.Millisecond), WithInferenceDeadline(), func(c *gin.Context) {
		conn, err := (&websocket.Upgrader{}).Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			t.Errorf("upgrade fixture: %v", err)
			return
		}
		defer conn.Close()
		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read upgraded frame: %v", err)
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, body); err != nil {
			t.Errorf("write upgraded frame: %v", err)
		}
	})
	server := httptest.NewServer(router)
	defer server.Close()
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if response != nil {
		response.Body.Close()
	}
	require.NoError(t, err)
	defer conn.Close()
	timer := time.NewTimer(40 * time.Millisecond)
	defer timer.Stop()
	<-timer.C
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("still-live")))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	_, body, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "still-live", string(body))
}
