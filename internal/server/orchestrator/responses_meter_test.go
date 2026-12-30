package orchestrator

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/biz/upstream"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const meterTestFinal = `{"type":"response.completed","response":{"id":"resp_meter","model":"gpt-4","status":"completed","output":[],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":5},"total_tokens":120}}}`

const meterTestLegacyFinal = `{"type":"response.completed","response":{"id":"resp_meter","model":"gpt-4","status":"completed","output":[],"usage":{"input_tokens":100,"cache_read_input_tokens":40,"output_tokens":20,"output_tokens_details":{"reasoning_tokens":5},"total_tokens":125}}}`

const geminiMeterFirst = `{"responseId":"meter","candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":1,"totalTokenCount":101}}`
const geminiMeterUsage = `"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":40,"candidatesTokenCount":20,"thoughtsTokenCount":5,"totalTokenCount":125}`
const geminiMeterFinal = `{"responseId":"meter","candidates":[{"finishReason":"STOP"}],` + geminiMeterUsage + `}`
const geminiFirstCandidateEnd = `{"responseId":"meter","candidates":[{"index":0,"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":40,"candidatesTokenCount":9,"thoughtsTokenCount":1,"totalTokenCount":110}}`
const geminiSecondCandidateEnd = `{"responseId":"meter","candidates":[{"index":1,"finishReason":"STOP"}],` + geminiMeterUsage + `}`

func geminiMeterGateway(t *testing.T, url string) (context.Context, *ChatCompletionOrchestrator, *ent.Client, *ChannelModelsCandidate) {
	t.Helper()
	ctx, db := setupTest(t)
	base := createTestChannel(t, ctx, db)
	base = db.Channel.UpdateOneID(base.ID).SetStatus("enabled").SetType(channel.TypeGemini).SetBaseURL(url).SaveX(ctx)
	ctx, processor, _ := healthGateOrchestratorFixture(t, ctx, db, httpclient.NewHttpClient(), base)
	processor.Inbound = gemini.NewInboundTransformer()
	ch := processor.channelSelector.(*staticChannelSelector).candidates[0]
	ch.APIFormat = string(llm.APIFormatGeminiContents)
	out, err := gemini.NewOutboundTransformerWithConfig(gemini.Config{
		BaseURL: url, APIKeyProvider: biz.NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider("fixture")),
	})
	require.NoError(t, err)
	ch.Channel.Outbound = out
	return ctx, processor, db, ch
}

func geminiMeterRequest(multipleCandidates bool) *httpclient.Request {
	config := `{"maxOutputTokens":100}`
	if multipleCandidates {
		config = `{"maxOutputTokens":100,"candidateCount":2}`
	}
	return &httpclient.Request{
		Method: "POST", APIFormat: string(llm.APIFormatGeminiContents), Path: "/v1beta/models/gpt-4:streamGenerateContent",
		Body: []byte(`{"contents":[{"role":"user","parts":[{"text":"test"}]}],"generationConfig":` + config + `}`),
	}
}

func configureMeterChannel(ch *ChannelModelsCandidate, provider objects.UpstreamProvider) {
	ch.Channel.Settings = &objects.ChannelSettings{
		PassThroughBody: new(true),
		KeySettings:     []objects.ChannelKeySettings{{KeyRef: upstream.KeyRef("fixture"), AccountRef: "upstream"}},
	}
	ch.Channel.UpstreamCredentials = &objects.ChannelUpstreamCredentials{Accounts: []objects.UpstreamAccountCredentials{{Ref: "upstream", Provider: provider}}}
	input, cache, output := decimal.NewFromInt(2), decimal.NewFromFloat(0.5), decimal.NewFromInt(10)
	ch.ModelCard = &objects.ModelCard{Limit: objects.ModelCardLimit{Output: 1000}, Price: &objects.ModelPrice{Items: []objects.ModelPriceItem{
		{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &input}},
		{ItemCode: objects.PriceItemCodePromptCachedToken, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &cache}},
		{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &output}},
	}}}
}

func meterClientContext(ctx context.Context, db *ent.Client, withBudget bool) context.Context {
	project, _ := contexts.GetProjectID(ctx)
	key := db.APIKey.Create().SetProjectID(project).SetUserID(1).SetName("meter").SetKey("fixture-meter").SaveX(ctx)
	if withBudget {
		acct := budget.NewState()
		acct.Policy.StartedAt = time.Now().Add(-time.Hour)
		acct.Policy.Rules = []budget.Rule{{Period: budget.Total, Mode: budget.Fixed, Limit: 100000000}}
		db.BudgetAccount.Create().SetProjectID(project).SetOwnerKind(budgetaccount.OwnerKindKey).SetOwnerID(key.ID).SetState(acct).SaveX(ctx)
	}
	return contexts.WithAPIKey(ctx, key)
}

func TestGeminiMeterUpstreamDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name               string
		last               string
		billed             bool
		multipleCandidates bool
	}{
		{name: "only intermediate counts"},
		{name: "only first candidate", last: geminiFirstCandidateEnd, multipleCandidates: true},
		{name: "final counts before disconnect", last: geminiMeterFinal, billed: true},
		{name: "finish without final counts", last: `{"candidates":[{"finishReason":"STOP"}]}`},
		{name: "inconsistent total", last: `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":25,"totalTokenCount":1}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				// 让 HTTP 客户端在读完已有事件后收到 unexpected EOF。
				w.Header().Set("Content-Length", "10000")
				fmt.Fprintf(w, "data: %s\n\n", geminiMeterFirst)
				if tc.last != "" {
					fmt.Fprintf(w, "data: %s\n\n", tc.last)
				}
			}))
			defer up.Close()
			ctx, processor, db, ch := geminiMeterGateway(t, up.URL)
			configureMeterChannel(ch, objects.UpstreamProviderNewAPI)
			ch.Channel.Settings.ModelPriceMultiplier = new(decimal.RequireFromString("0.8"))
			result, err := processor.Process(ctx, geminiMeterRequest(tc.multipleCandidates))
			require.NoError(t, err)
			s := result.ChatCompletionStream
			for s.Next() {
				s.Current()
			}
			readErr := s.Err()
			_ = s.Close()
			require.ErrorIs(t, readErr, io.ErrUnexpectedEOF)
			if tc.multipleCandidates {
				require.Equal(t, request.StatusFailed, db.Request.Query().OnlyX(ctx).Status)
				require.Equal(t, requestexecution.StatusFailed, db.RequestExecution.Query().OnlyX(ctx).Status)
			}
			if tc.billed {
				row := db.UsageLog.Query().OnlyX(ctx)
				require.EqualValues(t, 125, row.TotalTokens)
				require.InDelta(t, 0.000312, *row.TotalCost, 1e-12)
			} else {
				require.Zero(t, db.UsageLog.Query().CountX(ctx))
			}
		})
	}
}

func TestGeminiMeterDisconnectDuringReplyInspection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		frame  string
		cost   float64
		budget bool
	}{
		{name: "no text", frame: geminiMeterFinal, cost: 0.00039},
		{name: "blocked", frame: `{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":100,"totalTokenCount":100}}`, cost: 0.0002, budget: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Length", "10000")
				fmt.Fprintf(w, "data: %s\n\n", tc.frame)
			}))
			defer up.Close()
			ctx, processor, db, ch := geminiMeterGateway(t, up.URL)
			configureMeterChannel(ch, objects.UpstreamProviderNewAPI)
			require.NoError(t, processor.SystemService.SaveReplyRules(ctx, 0, []byte(noticeRules)))
			_, err := processor.Process(meterClientContext(ctx, db, tc.budget), geminiMeterRequest(false))
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Equal(t, request.StatusFailed, db.Request.Query().OnlyX(ctx).Status)
			require.Equal(t, requestexecution.StatusFailed, db.RequestExecution.Query().OnlyX(ctx).Status)
			row := db.UsageLog.Query().OnlyX(ctx)
			require.InDelta(t, tc.cost, *row.TotalCost, 1e-12)
			if tc.budget {
				require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
				require.Equal(t, budgetcharge.StatusSettled, db.BudgetCharge.Query().OnlyX(ctx).Status)
				require.EqualValues(t, 20000, db.BudgetPosting.Query().OnlyX(ctx).Amount)
			}
		})
	}
}

func TestResponsesMeterHTTPBilling(t *testing.T) {
	for _, tc := range []struct {
		name                                            string
		beforeHeaders, budget, usage                    bool
		finalBeforeCancel, redirect, shutdown, complete bool
		gemini, splitUsage                              bool
		multipleCandidates, correlated                  bool
	}{
		{name: "billing transaction during output", budget: true, correlated: true},
		{name: "billing transaction waiting for headers", beforeHeaders: true, budget: true, correlated: true},
		{name: "during output", budget: true, usage: true},
		{name: "waiting for headers", beforeHeaders: true, budget: true, usage: true},
		{name: "upstream closes without usage", budget: true},
		{name: "no budget", usage: true},
		{name: "delivered normally", complete: true, budget: true, usage: true},
		{name: "terminal before cancel", finalBeforeCancel: true, budget: true, usage: true},
		{name: "redirect after cancel", beforeHeaders: true, budget: true, redirect: true},
		{name: "shutdown during collection", budget: true, shutdown: true},
		{name: "Gemini during output", gemini: true, budget: true, usage: true},
		{name: "Gemini waiting for headers", gemini: true, beforeHeaders: true, budget: true, usage: true},
		{name: "Gemini trailing usage", gemini: true, splitUsage: true, usage: true},
		{name: "Gemini no final usage", gemini: true, budget: true},
		{name: "Gemini delivered normally", gemini: true, complete: true, budget: true, usage: true},
		{name: "Gemini terminal before cancel", gemini: true, finalBeforeCancel: true, usage: true},
		{name: "Gemini redirect after cancel", gemini: true, beforeHeaders: true, budget: true, redirect: true},
		{name: "Gemini multiple candidates canceled", gemini: true, multipleCandidates: true, budget: true, usage: true},
		{name: "Gemini multiple candidates complete", gemini: true, multipleCandidates: true, complete: true, usage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arrived, release := make(chan struct{}), make(chan struct{})
			stopped := make(chan struct{})
			var finish sync.Once
			sendFinal := func() { finish.Do(func() { close(release) }) }
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 {
					http.Error(w, "duplicate", http.StatusInternalServerError)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				close(arrived)
				w.Header().Set("Content-Type", "text/event-stream")
				if !tc.beforeHeaders {
					if tc.gemini {
						fmt.Fprintf(w, "data: %s\n\n", geminiMeterFirst)
					} else {
						fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_meter\",\"model\":\"gpt-4\",\"status\":\"in_progress\"}}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
					}
					w.(http.Flusher).Flush()
				}
				select {
				case <-release:
					if tc.redirect {
						http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
					} else if tc.multipleCandidates {
						fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", geminiFirstCandidateEnd, geminiSecondCandidateEnd)
					} else if tc.splitUsage {
						fmt.Fprint(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n")
						fmt.Fprintf(w, "data: {%s}\n\n", geminiMeterUsage)
					} else if tc.gemini && tc.usage {
						fmt.Fprintf(w, "data: %s\n\n", geminiMeterFinal)
					} else if tc.usage {
						fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", meterTestLegacyFinal)
					} else {
						fmt.Fprint(w, "data: [DONE]\n\n")
					}
				case <-r.Context().Done():
					close(stopped)
				}
			}))
			defer up.Close()
			defer sendFinal()
			var (
				ctx       context.Context
				processor *ChatCompletionOrchestrator
				db        *ent.Client
				ch        *ChannelModelsCandidate
				raw       *httpclient.Request
				provider  objects.UpstreamProvider
			)
			if tc.gemini {
				ctx, processor, db, ch = geminiMeterGateway(t, up.URL)
				provider = objects.UpstreamProviderNewAPI
				raw = geminiMeterRequest(tc.multipleCandidates)
			} else {
				ctx, processor, db, ch = responsesOriginGateway(t, httpclient.NewHttpClient())
				out, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: up.URL, APIKeyProvider: biz.NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider("fixture"))})
				require.NoError(t, err)
				ch.Channel.Outbound = out
				provider = objects.UpstreamProviderSub2API
				raw = &httpclient.Request{Method: "POST", APIFormat: "openai/responses", Body: []byte(`{"model":"gpt-4","stream":true,"input":"test","max_output_tokens":100}`)}
			}
			ch.Channel.BaseURL = up.URL
			configureMeterChannel(ch, provider)
			ctx = meterClientContext(ctx, db, tc.budget)
			if tc.correlated {
				raw.Headers = http.Header{biz.BillingTransactionIDHeader: {"tx-cancel"}}
			}
			manager := lifecycle.New()
			ctx = manager.Attach(ctx)
			downstream := ctx
			if !tc.beforeHeaders && !tc.gemini && !tc.correlated {
				downstream = shared.WithResponsesWebSocket(ctx)
			}
			client, cancel := context.WithCancel(downstream)
			defer cancel()
			finalSeen := make(chan struct{})
			opened, closed := make(chan struct{}), make(chan error, 1)
			go func() {
				defer reportMeterTestPanic(t)
				result, err := processor.Process(client, raw)
				if err == nil {
					s := result.ChatCompletionStream
					if s.Next() {
						s.Current()
						close(opened)
					}
					if tc.finalBeforeCancel || tc.complete {
						expected := s.(interface{ ExpectedStreamChoices() int }).ExpectedStreamChoices()
						if tc.multipleCandidates && expected != 2 {
							t.Errorf("expected two Gemini candidates, got %d", expected)
						}
						tracker := NewStreamTerminalTracker(expected)
						for s.Next() {
							ev := s.Current()
							if !tracker.Observe(ev) {
								continue
							}
							if tc.multipleCandidates && string(ev.Data) != geminiSecondCandidateEnd {
								t.Error("Gemini delivery acknowledged before the second candidate finished")
							}
							close(finalSeen)
							break
						}
					}
					if tc.complete {
						s.(streams.DeliveryAcknowledger).AcknowledgeDelivery()
						for s.Next() {
							s.Current()
						}
						if readErr := s.Err(); readErr != nil {
							t.Errorf("normal stream read: %v", readErr)
						}
					} else {
						<-client.Done()
					}
					err = s.Close()
				}
				closed <- err
			}()
			select {
			case <-arrived:
			case err := <-closed:
				t.Fatalf("request failed before dispatch: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("no dispatch")
			}
			if !tc.beforeHeaders {
				select {
				case <-opened:
				case err := <-closed:
					t.Fatalf("stream did not open: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("no first event")
				}
			}
			if tc.finalBeforeCancel || tc.complete {
				sendFinal()
				select {
				case <-finalSeen:
				case <-time.After(3 * time.Second):
					t.Fatal("no terminal event")
				}
			}
			if !tc.complete {
				cancel()
			}
			select {
			case closeErr := <-closed:
				if tc.complete {
					require.NoError(t, closeErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("client waited for upstream usage")
			}
			if tc.correlated {
				select {
				case <-stopped:
				case <-time.After(2 * time.Second):
					t.Fatal("upstream kept generating after the client left")
				}
			} else if !tc.finalBeforeCancel && !tc.complete {
				require.Zero(t, db.UsageLog.Query().CountX(ctx))
				if tc.budget {
					require.Positive(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
				}
			}
			if tc.shutdown {
				manager.Shutdown(nil)
				stopCtx, stop := context.WithTimeout(ctx, 2*time.Second)
				defer stop()
				require.NoError(t, manager.WaitDetached(stopCtx))
				require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
			}
			sendFinal()
			require.Eventually(t, func() bool { return len(httpMeterSlots) == 0 }, 5*time.Second, time.Millisecond)
			status := request.StatusCanceled
			if tc.complete {
				status = request.StatusCompleted
			}
			recorded := db.Request.Query().OnlyX(ctx)
			require.Equal(t, status, recorded.Status)
			require.True(t, db.RequestExecution.Query().OnlyX(ctx).PassThroughApplied)
			require.EqualValues(t, 1, calls.Load())
			if tc.budget {
				require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
			}
			if !tc.usage {
				require.Zero(t, db.UsageLog.Query().CountX(ctx))
				require.Zero(t, db.BudgetPosting.Query().CountX(ctx))
				require.Equal(t, budgetcharge.StatusUnknown, db.BudgetCharge.Query().OnlyX(ctx).Status)
				return
			}
			row := db.UsageLog.Query().OnlyX(ctx)
			require.Equal(t, recorded.ID, row.RequestID)
			require.Equal(t, ch.Channel.ID, row.ChannelID)
			require.Equal(t, recorded.Format, row.Format)
			require.EqualValues(t, 100, row.PromptTokens)
			require.EqualValues(t, 40, row.PromptCachedTokens)
			require.EqualValues(t, 5, row.CompletionReasoningTokens)
			require.EqualValues(t, 25, row.CompletionTokens)
			require.InDelta(t, 0.00039, *row.TotalCost, 1e-12)
			if tc.budget {
				require.Equal(t, budgetcharge.StatusSettled, db.BudgetCharge.Query().OnlyX(ctx).Status)
				require.EqualValues(t, 39000, db.BudgetPosting.Query().OnlyX(ctx).Amount)
			} else {
				require.Zero(t, db.BudgetPosting.Query().CountX(ctx))
			}
		})
	}
}

// 上游请求一直停在响应头之前，测试时钟直接推进到读取期限。
type silentMeterHTTP struct {
	pipeline.Executor

	sent, stopped chan struct{}
	upload        bool
}

func (e *silentMeterHTTP) DoStream(ctx context.Context, r *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	if e.upload {
		r.ReportHTTPProgress(httpclient.TransportUploaded, time.Now())
	}
	close(e.sent)
	<-ctx.Done()
	close(e.stopped)
	return nil, ctx.Err()
}

func TestResponsesMeterLimits(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		uploaded, full, internal, interrupted bool
		wait                                  time.Duration
	}{
		{name: "silent after upload", uploaded: true, wait: time.Minute},
		{name: "unsent"},
		{name: "pool full", uploaded: true, full: true},
		{name: "local timeout", uploaded: true, internal: true},
		{name: "client leaves after administrator interrupts", uploaded: true, interrupted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, disconnect := context.WithCancel(t.Context())
				owner, execution := newStreamLifecycle(client)
				attempt, stopAttempt := context.WithCancelCause(execution)
				defer owner.Close()
				defer disconnect()
				remote := &silentMeterHTTP{sent: make(chan struct{}), stopped: make(chan struct{}), upload: tc.uploaded}
				slots := make(chan struct{}, 1)
				if tc.full {
					slots <- struct{}{}
				}
				m := &httpAttemptMeter{unreserved: true}
				returned := make(chan error, 1)
				go func() {
					defer reportMeterTestPanic(t)
					_, err := m.startHTTP(attempt, owner, &httpclient.Request{TransportTrace: new(httpclient.TransportTrace)}, remote.DoStream, time.Minute, slots)
					returned <- err
				}()
				<-remote.sent
				if tc.interrupted {
					require.True(t, owner.Interrupt())
					disconnect()
				} else if tc.internal {
					stopAttempt(context.DeadlineExceeded)
				} else {
					disconnect()
				}
				require.Error(t, <-returned)
				synctest.Wait()
				if tc.wait > 0 {
					select {
					case <-remote.stopped:
						t.Fatal("wire canceled on client disconnect")
					default:
					}
					time.Sleep(tc.wait - time.Nanosecond)
					select {
					case <-remote.stopped:
						t.Fatal("wire canceled before deadline")
					default:
					}
					time.Sleep(time.Nanosecond)
				}
				synctest.Wait()
				select {
				case <-remote.stopped:
				default:
					t.Fatal("upstream was not closed")
				}
				require.Equal(t, tc.full, len(slots) == 1)
				stopAttempt(nil)
			})
		})
	}
}

func TestResponsesMeterFinalEvidence(t *testing.T) {
	m := &httpAttemptMeter{}
	for _, event := range []string{
		`{"type":"response.in_progress","response":{"usage":{"input_tokens":12,"output_tokens":1}}}`,
		`{"type":"response.output_text.delta","delta":"content"}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":12,"output_tokens":1}}`,
	} {
		require.False(t, m.observe(&httpclient.StreamEvent{Data: []byte(event)}))
	}
	for _, event := range []string{"[DONE]", `{"type":"response.completed","response":{}}`, `{"type":"response.failed","response":{"usage":{"input_tokens":null,"output_tokens":null}}}`} {
		require.True(t, m.observe(&httpclient.StreamEvent{Data: []byte(event)}))
	}
	require.False(t, m.settled.Load())
	for _, event := range []*httpclient.StreamEvent{
		{Type: "response.canceled", Data: []byte(`{"usage":{"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":40}}}`)},
		{Data: []byte(`{"type":"response.cancelled","data":{"response":{"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":40}}}}}`)},
		{Data: []byte(meterTestFinal)},
		{Type: "response.incomplete", Data: []byte(`{"data":{"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":40,"cache_creation_input_tokens":3}}}`)},
	} {
		u, end := sub2APIFinalUsage(event)
		require.True(t, end)
		require.NotNil(t, u)
		require.EqualValues(t, 100, u.PromptTokens)
		require.EqualValues(t, 20, u.CompletionTokens)
		require.EqualValues(t, 40, u.PromptTokensDetails.CachedTokens)
		require.EqualValues(t, 120, u.TotalTokens)
	}
	u, end := sub2APIFinalUsage(&httpclient.StreamEvent{Data: []byte(`{"type":"response.done","usage":{"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":0},"cache_read_tokens":10,"cache_write_input_tokens":3}}`)})
	require.True(t, end)
	require.Zero(t, u.PromptTokensDetails.CachedTokens)
	require.True(t, u.CachedTokensReported)
	require.EqualValues(t, 3, u.PromptTokensDetails.WriteCachedTokens)
	uOmitted, endOmitted := sub2APIFinalUsage(&httpclient.StreamEvent{Data: []byte(`{"type":"response.done","usage":{"input_tokens":100,"output_tokens":20}}`)})
	require.True(t, endOmitted)
	require.NotNil(t, uOmitted)
	require.Zero(t, uOmitted.PromptTokensDetails.CachedTokens)
	require.False(t, uOmitted.CachedTokensReported)
	uFloat, endFloat := sub2APIFinalUsage(&httpclient.StreamEvent{Data: []byte(`{"type":"response.done","usage":{"input_tokens":100,"output_tokens":20,"cache_read_tokens":0.5}}`)})
	require.True(t, endFloat)
	require.NotNil(t, uFloat)
	require.Zero(t, uFloat.PromptTokensDetails.CachedTokens)
	require.False(t, uFloat.CachedTokensReported)
	u, end = sub2APIFinalUsage(&httpclient.StreamEvent{Data: []byte(`{"type":"response.done","usage":{"input_tokens":0,"output_tokens":0}}`)})
	require.True(t, end)
	require.Nil(t, u)
	var writes atomic.Int32
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { defer reportMeterTestPanic(t); _ = m.settle(func() error { writes.Add(1); return nil }) })
	}
	wg.Wait()
	require.EqualValues(t, 1, writes.Load())
}

func reportMeterTestPanic(t *testing.T) {
	if v := recover(); v != nil {
		t.Errorf("计费测试协程异常: %v", v)
	}
}

func TestResponsesMeterCancelBeforeRetry(t *testing.T) {
	client, disconnect := context.WithCancel(t.Context())
	owner, execution := newStreamLifecycle(client)
	defer owner.Close()
	require.True(t, owner.stopDownstream())
	disconnect()
	require.NoError(t, execution.Err())

	middleware := httpMeterMiddleware{state: &PersistenceState{httpMeter: &httpAttemptMeter{}}}
	middleware.OnOutboundRawError(execution, io.ErrUnexpectedEOF)
	require.ErrorIs(t, execution.Err(), context.Canceled)
}
