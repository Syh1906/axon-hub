package api

import (
	"bufio"
	"bytes"
	"context"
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
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/internal/tracing"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/doubao"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type bodyIngressEndpoint struct {
	name     string
	path     string
	handler  gin.HandlerFunc
	envelope string
}

func bodyIngressEndpoints() []bodyIngressEndpoint {
	chat := NewChatCompletionHandlers(&orchestrator.ChatCompletionOrchestrator{Inbound: openai.NewInboundTransformer()})
	openaiHandlers := &OpenAIHandlers{SpeechHandlers: chat, VideoHandlers: chat}
	doubaoHandlers := &DoubaoHandlers{CreateOrchestrator: &orchestrator.ChatCompletionOrchestrator{Inbound: doubao.NewVideoInboundTransformer()}}
	geminiHandlers := &GeminiHandlers{ChatCompletionHandlers: NewChatCompletionHandlers(&orchestrator.ChatCompletionOrchestrator{Inbound: gemini.NewInboundTransformer()})}
	anthropicHandlers := NewChatCompletionHandlers(&orchestrator.ChatCompletionOrchestrator{Inbound: anthropic.NewInboundTransformer()})
	playground := new(PlaygroundHandlers)
	return []bodyIngressEndpoint{
		{"chat", "/v1/chat/completions", chat.ChatCompletion, "error.code"},
		{"speech", "/v1/audio/speech", openaiHandlers.CreateSpeech, "error.code"},
		{"video", "/v1/videos", openaiHandlers.CreateVideo, "error.code"},
		{"doubao", "/doubao/v3/contents/generations/tasks", doubaoHandlers.CreateTask, "error.code"},
		{"gemini", "/v1beta/models/m:generateContent", geminiHandlers.GenerateContent, "error.status"},
		{"playground", "/admin/playground/chat", playground.ChatCompletion, "error.code"},
		{"anthropic_shared_chat", "/v1/messages", anthropicHandlers.ChatCompletion, "error.type"},
	}
}

func assertBodyIngressEnvelope(t *testing.T, endpoint bodyIngressEndpoint, status int, body []byte) {
	t.Helper()
	require.True(t, gjson.ValidBytes(body), string(body))
	require.NotEmpty(t, gjson.GetBytes(body, "error.message").String())
	require.NotEmpty(t, gjson.GetBytes(body, endpoint.envelope).String())
	if endpoint.name == "gemini" || endpoint.name == "playground" {
		require.EqualValues(t, status, gjson.GetBytes(body, "error.code").Int())
	}
	if endpoint.name == "anthropic_shared_chat" {
		require.True(t, gjson.GetBytes(body, "type").Exists())
	}
}

func TestBodyIngressAllHandlersPreserveEnvelopeOverTLS(t *testing.T) {
	for _, trace := range []bool{false, true} {
		for _, budget := range []bool{false, true} {
			for _, endpoint := range bodyIngressEndpoints() {
				t.Run(fmt.Sprintf("%s/trace=%t/budget=%t", endpoint.name, trace, budget), func(t *testing.T) {
					router := gin.New()
					if budget {
						payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), MaxInflightBodyMiB: 2})
						router.Use(middleware.WithInferenceBody(payload))
					}
					if trace {
						router.Use(middleware.WithTrace(tracing.Config{ExtraTraceBodyFields: []string{"trace_id"}, ClaudeCodeTraceEnabled: true}, nil))
					}
					router.POST(endpoint.path, endpoint.handler)
					server := httptest.NewTLSServer(router)
					defer server.Close()
					for _, encoding := range []string{"gzip", "deflate", "zstd", "private-unsupported-coding"} {
						for _, chunked := range []bool{false, true} {
							request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+endpoint.path, strings.NewReader("private-body-fragment"))
							require.NoError(t, err)
							request.Header.Set("Content-Encoding", encoding)
							if chunked {
								request.ContentLength = -1
							}
							response, err := server.Client().Do(request)
							require.NoError(t, err)
							body, readErr := io.ReadAll(response.Body)
							response.Body.Close()
							require.NoError(t, readErr)
							require.Equal(t, http.StatusBadRequest, response.StatusCode, "%s", body)
							assertBodyIngressEnvelope(t, endpoint, response.StatusCode, body)
							require.NotContains(t, string(body), "private-")
						}
					}
				})
			}
		}
	}
}

func TestBodyIngressWireLimitsAndCapacityPreserveEnvelope(t *testing.T) {
	for _, endpoint := range bodyIngressEndpoints() {
		for _, status := range []int{http.StatusRequestEntityTooLarge, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprintf("%s/%d", endpoint.name, status), func(t *testing.T) {
				router := gin.New()
				payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), MaxInflightBodyMiB: 1})
				if status == http.StatusServiceUnavailable {
					held, err := payload.BodyBudget.Admit(t.Context(), httpclient.LargeBodyThreshold)
					require.NoError(t, err)
					defer held.Release()
				} else {
					router.Use(func(c *gin.Context) { c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16); c.Next() })
				}
				router.Use(middleware.WithInferenceBody(payload), middleware.WithTrace(tracing.Config{ExtraTraceBodyFields: []string{"trace_id"}}, nil))
				router.POST(endpoint.path, endpoint.handler)
				server := httptest.NewServer(router)
				defer server.Close()
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+endpoint.path, strings.NewReader(strings.Repeat("x", httpclient.LargeBodyThreshold)))
				require.NoError(t, err)
				request.ContentLength = -1
				response, err := server.Client().Do(request)
				require.NoError(t, err)
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.Equal(t, status, response.StatusCode, string(body))
				assertBodyIngressEnvelope(t, endpoint, status, body)
			})
		}
	}
}

func TestBodyIngressReadTimeoutOverTCP(t *testing.T) {
	for _, endpoint := range bodyIngressEndpoints() {
		t.Run(endpoint.name, func(t *testing.T) {
			router := gin.New()
			router.Use(middleware.WithTimeout(40*time.Millisecond), middleware.WithInferenceDeadline())
			payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), AcceptPeerDictionary: true})
			router.Use(func(c *gin.Context) {
				c.Request = c.Request.WithContext(shared.WithSessionScope(c.Request.Context(), "api_key:fixture"))
				c.Next()
			}, middleware.WithInferenceBody(payload), middleware.WithThread(tracing.Config{}, nil), middleware.WithTrace(tracing.Config{ExtraTraceBodyFields: []string{"trace_id"}}, nil))
			router.POST(endpoint.path, endpoint.handler)
			server := httptest.NewUnstartedServer(router)
			server.Config.WriteTimeout = 40 * time.Millisecond
			server.Start()
			defer server.Close()
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
			_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: local\r\nContent-Length: 100\r\n%s: %s\r\nAH-Thread-Id: body-timeout-thread\r\nAH-Trace-Id: body-timeout-trace\r\n\r\n{", endpoint.path, httpclient.PeerOffer, strings.Repeat("a", 64))
			require.NoError(t, err)
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusRequestTimeout, response.StatusCode)
			assertBodyIngressEnvelope(t, endpoint, response.StatusCode, body)
		})
	}
}

func TestBodyIngressDeadlineHTTP2PreservesProtocolEnvelopes(t *testing.T) {
	for _, endpoint := range bodyIngressEndpoints() {
		t.Run(endpoint.name, func(t *testing.T) {
			router := gin.New()
			payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), MaxInflightBodyMiB: 1})
			router.Use(middleware.WithTimeout(40*time.Millisecond), middleware.WithInferenceDeadline(), middleware.WithInferenceBody(payload))
			router.POST(endpoint.path, endpoint.handler)
			server := httptest.NewUnstartedServer(router)
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			written := make(chan struct{})
			go func() {
				defer close(written)
				defer func() {
					if cause := recover(); cause != nil {
						t.Errorf("HTTP/2 envelope upload panicked: %v", cause)
					}
				}()
				timer := time.NewTimer(100 * time.Millisecond)
				defer timer.Stop()
				<-timer.C
				_, err := io.WriteString(writer, "late")
				_ = writer.CloseWithError(err)
			}()
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+endpoint.path, reader)
			require.NoError(t, err)
			request.ContentLength = httpclient.LargeBodyThreshold
			response, err := server.Client().Do(request)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			reader.Close()
			require.NoError(t, err)
			require.Equal(t, 2, response.ProtoMajor)
			require.Equal(t, http.StatusRequestTimeout, response.StatusCode)
			assertBodyIngressEnvelope(t, endpoint, response.StatusCode, body)
			select {
			case <-written:
			case <-time.After(time.Second):
				t.Fatal("late upload writer did not terminate")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			lease, err := payload.BodyBudget.Admit(ctx, httpclient.LargeBodyThreshold)
			require.NoError(t, err, "timed-out HTTP/2 upload leaked body budget")
			lease.Release()
		})
	}
}

func TestBodyIngressDictionaryMissPreservesPeerAcknowledgment(t *testing.T) {
	for _, endpoint := range bodyIngressEndpoints() {
		t.Run(endpoint.name, func(t *testing.T) {
			payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir()})
			router := gin.New()
			router.Use(middleware.WithInferenceBody(payload), middleware.WithTrace(tracing.Config{ExtraTraceBodyFields: []string{"trace_id"}}, nil))
			router.POST(endpoint.path, endpoint.handler)
			request := httptest.NewRequest(http.MethodPost, endpoint.path, strings.NewReader("unused"))
			// A configured authenticated scope is necessary to acknowledge a miss.
			request = request.WithContext(shared.WithSessionScope(request.Context(), "api_key:fixture"))
			request.Header.Set(httpclient.PeerOffer, strings.Repeat("a", 64))
			request.Header.Set(httpclient.PeerBase, strings.Repeat("b", 64))
			request.Header.Set("Content-Encoding", httpclient.PeerEncoding)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, request)
			require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			require.Equal(t, strings.Repeat("b", 64), w.Header().Get(httpclient.PeerMiss))
			assertBodyIngressEnvelope(t, endpoint, w.Code, w.Body.Bytes())
		})
	}
}

type bodyIngressWriteObserver struct {
	gin.ResponseWriter

	writes *atomic.Int32
}

func (w bodyIngressWriteObserver) WriteHeader(status int) {
	w.writes.Add(1)
	w.ResponseWriter.WriteHeader(status)
}

func (w bodyIngressWriteObserver) Write(p []byte) (int, error) {
	w.writes.Add(1)
	return w.ResponseWriter.Write(p)
}

func (w bodyIngressWriteObserver) WriteString(s string) (int, error) {
	w.writes.Add(1)
	return w.ResponseWriter.WriteString(s)
}

func TestBodyIngressDisconnectedSocketDoesNotWriteError(t *testing.T) {
	for _, endpoint := range bodyIngressEndpoints() {
		for _, chunked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/chunked=%t", endpoint.name, chunked), func(t *testing.T) {
				type outcome struct {
					failure httpclient.RequestBodyFailure
					writes  int32
				}
				finished := make(chan outcome, 1)
				router := gin.New()
				router.Use(middleware.AccessLog(), func(c *gin.Context) {
					var writes atomic.Int32
					c.Writer = bodyIngressWriteObserver{c.Writer, &writes}
					c.Next()
					if len(c.Errors) == 0 {
						finished <- outcome{writes: writes.Load()}
						return
					}
					finished <- outcome{httpclient.ClassifyRequestBodyError(c.Request.Context(), c.Errors.Last().Err), writes.Load()}
				})
				router.POST(endpoint.path, endpoint.handler)
				server := httptest.NewServer(router)
				defer server.Close()
				conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
				require.NoError(t, err)
				var frame string
				if chunked {
					frame = fmt.Sprintf("POST %s HTTP/1.1\r\nHost: local\r\nTransfer-Encoding: chunked\r\n\r\n64\r\n{", endpoint.path)
				} else {
					frame = fmt.Sprintf("POST %s HTTP/1.1\r\nHost: local\r\nContent-Length: 100\r\n\r\n{", endpoint.path)
				}
				_, err = io.WriteString(conn, frame)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				select {
				case got := <-finished:
					require.True(t, got.failure.Canceled)
					require.Equal(t, httpclient.RequestBodyRead, got.failure.Stage)
					require.Zero(t, got.writes)
				case <-time.After(time.Second):
					t.Fatal("disconnected upload did not terminate")
				}
			})
		}
	}
}

func TestBodyIngressRejectsDeleteBeforeVideoSideEffects(t *testing.T) {
	for _, route := range []struct {
		path    string
		handler gin.HandlerFunc
	}{
		{"/v1/videos/:id", new(OpenAIHandlers).DeleteVideo},
		{"/doubao/v3/contents/generations/tasks/:id", new(DoubaoHandlers).DeleteTask},
	} {
		for _, dictionaryMiss := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dictionary=%t", route.path, dictionaryMiss), func(t *testing.T) {
				payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), MaxInflightBodyMiB: 1})
				router := gin.New()
				router.Use(middleware.WithInferenceBody(payload))
				var deletes int
				router.DELETE(route.path, func(c *gin.Context) {
					deletes++
					route.handler(c)
				})
				path := strings.ReplaceAll(route.path, ":id", "video-existing")
				r := httptest.NewRequest(http.MethodDelete, path, strings.NewReader("private-body"))
				r = r.WithContext(shared.WithSessionScope(r.Context(), "api_key:fixture"))
				status := http.StatusBadRequest
				r.Header.Set("Content-Encoding", "gzip")
				if dictionaryMiss {
					r.Header.Set("Content-Encoding", httpclient.PeerEncoding)
					r.Header.Set(httpclient.PeerOffer, strings.Repeat("a", 64))
					r.Header.Set(httpclient.PeerBase, strings.Repeat("b", 64))
					status = http.StatusConflict
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				require.Equal(t, status, w.Code, w.Body.String())
				require.Zero(t, deletes, "rejected body must not reach the destructive video handler")
				require.NotContains(t, w.Body.String(), "private-body")
				if dictionaryMiss {
					require.Equal(t, strings.Repeat("b", 64), w.Header().Get(httpclient.PeerMiss))
				}
			})
		}
	}
}

func TestGeminiCacheRetainsIndependentBodyStatuses(t *testing.T) {
	key := &ent.APIKey{ID: 7}
	for _, status := range []int{http.StatusBadRequest, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := &GeminiHandlers{cacheConfig: GeminiCacheConfig{APIKeyIDs: []int{key.ID}}, bodyBudget: httpclient.NewBodyBudget(httpclient.LargeBodyThreshold)}
			ctx, cancel := context.WithCancel(contexts.WithAPIKey(authz.WithTestBypass(t.Context()), key))
			defer cancel()
			var body io.Reader = strings.NewReader("not JSON")
			if status == http.StatusServiceUnavailable {
				held, err := h.bodyBudget.Admit(t.Context(), httpclient.LargeBodyThreshold)
				require.NoError(t, err)
				defer held.Release()
				cancel()
				body = bytes.NewReader(make([]byte, httpclient.LargeBodyThreshold))
			}
			router := gin.New()
			router.POST("/cachedContents", h.CacheResource)
			request := httptest.NewRequest(http.MethodPost, "/cachedContents", body).WithContext(ctx)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, request)
			require.Equal(t, status, w.Code, w.Body.String())
			require.EqualValues(t, status, gjson.Get(w.Body.String(), "error.code").Int())
		})
	}
}
