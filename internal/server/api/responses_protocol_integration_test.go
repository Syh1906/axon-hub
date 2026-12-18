package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestResponsesDisabledTools(t *testing.T) {
	for _, kind := range []string{"web_search", "image_generation"} {
		for _, shape := range []string{"tools", "additional_tools", "inline"} {
			t.Run(kind+"_"+shape, func(t *testing.T) {
				var posted atomic.Int32
				upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					posted.Add(1)
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"id":"r","status":"completed","output":[{"type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`)
				}))
				disabled := false
				db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
					c.SetSettings(&objects.ChannelSettings{AllowWebSearchTool: &disabled, AllowImageGenerationTool: &disabled})
				})
				gateway := responsesIntegrationGateway(t, db, handlers, project)
				raw := fmt.Sprintf(`{"model":"synthetic-model","input":"hello",%q:[{"type":%q}]}`, shape, kind)
				if shape == "inline" {
					raw = fmt.Sprintf(`{"model":"synthetic-model","input":[{"type":"additional_tools","id":"a","role":"developer","tools":[{"type":%q}]},{"type":"message","role":"user","content":"hello"}]}`, kind)
				}
				status, _ := responsesIntegrationPost(t, gateway, "/v1/responses", raw)
				require.GreaterOrEqual(t, status, 400)
				require.Zero(t, posted.Load())
			})
		}
	}
}

func TestResponsesSparseSearchDoesNotRetry(t *testing.T) {
	for _, kind := range []string{"full", "sparse", "sparsePass", "addedOnly"} {
		t.Run(kind, func(t *testing.T) {
			var posted atomic.Int32
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posted.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				item := `{"type":"tool_search_call","id":"ts","call_id":"c","execution":"client","arguments":{"q":"x"},"status":"completed"}`
				if kind != "full" {
					item = `{"type":"tool_search_call","id":"ts","status":"completed"}`
				}
				fmt.Fprint(w, "event: response.output_item.added\ndata: "+`{"type":"response.output_item.added","output_index":0,"item":{"type":"tool_search_call","id":"ts","call_id":"c","execution":"client","arguments":{"q":"x"},"status":"in_progress"}}`+"\n\n")
				if kind != "addedOnly" {
					fmt.Fprint(w, "event: response.output_item.done\ndata: "+`{"type":"response.output_item.done","output_index":0,"item":`+item+"}\n\n")
				}
				fmt.Fprint(w, "event: response.completed\ndata: "+`{"type":"response.completed","response":{"id":"resp","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`+"\n\n")
			}))
			pass := kind == "sparsePass"
			db, h, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) { c.SetSettings(&objects.ChannelSettings{PassThroughBody: &pass}) })
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			service := h.ResponseCompletionHandlers.ChatCompletionOrchestrator.SystemService
			policy := service.RetryPolicyOrDefault(ctx)
			policy.Enabled = true
			policy.MaxChannelRetries = 0
			policy.MaxSingleChannelRetries = 1
			policy.EmptyResponseDetection = true
			policy.RetryDelayMs = 0
			require.NoError(t, service.SetRetryPolicy(ctx, policy))
			gateway := responsesIntegrationGateway(t, db, h, project)
			status, raw := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","input":"hello","stream":true,"tools":[{"type":"tool_search","execution":"client"}]}`)
			require.Equal(t, 200, status)
			require.Contains(t, string(raw), "response.completed")
			require.EqualValues(t, 1, posted.Load())
			require.Equal(t, 1, db.RequestExecution.Query().CountX(ctx))
			require.Equal(t, 1, db.UsageLog.Query().CountX(ctx))
		})
	}
}

func TestResponsesGatewaysUseSameBillingTier(t *testing.T) {
	// The supplier reports standard. The upstream gateway can bill the client's
	// Fast request or a fixed tier even when the supplier reports otherwise.
	supplier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(httpclient.AcceptBillingTierHeader) != "" {
			t.Error("a gateway with a fixed or client billing policy forwarded its caller's negotiation")
		}
		body, err := readRequestBody(r)
		if err != nil {
			t.Error(err)
			return
		}
		response := `{"id":"resp_peer","object":"response","model":"synthetic-model","service_tier":"default","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}`
		if gjson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", response)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, response)
	}))
	defer supplier.Close()
	for _, mode := range []objects.ServiceTierBasis{objects.ServiceTierBasisClient, objects.ServiceTierBasisFixedFast, objects.ServiceTierBasisFixedStandard, objects.ServiceTierBasisFixedUltrafast} {
		t.Run(string(mode), func(t *testing.T) {
			newGateway := func(t *testing.T, upstream string, basis objects.ServiceTierBasis, rate int64) (*ent.Client, http.Handler, context.Context) {
				t.Helper()
				db, h, project := newResponsesIntegrationFixture(t, upstream, func(c *ent.ChannelCreate) {
					c.SetSettings(&objects.ChannelSettings{ServiceTierBilling: &objects.ServiceTierSettings{Enabled: true, Basis: basis}})
				})
				ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
				ctx = contexts.WithProjectID(contexts.WithAPIKey(ctx, db.APIKey.Query().OnlyX(ctx)), project.ID)
				channels := h.ResponseCompletionHandlers.ChatCompletionOrchestrator.ChannelService
				ch := channels.GetEnabledChannels()[0]
				price := objects.ModelPrice{
					Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: lo.ToPtr(decimal.NewFromInt(rate))}}},
					ServiceTiers: &objects.ServiceTierPrices{
						Fast:      &objects.ServiceTierPrice{Source: objects.ServiceTierPriceCustom, Multiplier: lo.ToPtr(decimal.NewFromInt(2))},
						Ultrafast: &objects.ServiceTierPrice{Source: objects.ServiceTierPriceCustom, Multiplier: lo.ToPtr(decimal.NewFromInt(6))},
					},
				}
				db.ChannelModelPrice.Create().SetChannelID(ch.ID).SetModelID("synthetic-model").SetPrice(price).SetReferenceID("tier-fixture").SaveX(ctx)
				channels.PreloadModelPricesForTest(ctx, ch)
				router := gin.New()
				router.POST("/v1/responses", h.CreateResponse)
				return db, router, ctx
			}
			innerDB, inner, innerCtx := newGateway(t, supplier.URL, mode, 10)
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				inner.ServeHTTP(w, r.WithContext(innerCtx))
			}))
			defer peer.Close()
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
					db, outer, ctx := newGateway(t, peer.URL, objects.ServiceTierBasisUpstream, 20)
					req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"synthetic-model","input":"test","service_tier":"priority","stream":%t}`, stream)))
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					outer.ServeHTTP(rec, req.WithContext(ctx))
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					require.NotContains(t, rec.Body.String(), "axonhub_billing_tier")
					outerLog := db.UsageLog.Query().OnlyX(ctx)
					evidence := outerLog.CostSnapshot.ServiceTier
					want := strings.TrimPrefix(string(mode), "fixed_")
					if mode == objects.ServiceTierBasisClient {
						want = "fast"
					}
					require.Equal(t, want, evidence.Decision().Mode)
					require.Equal(t, "upstream_billing", evidence.Decision().Reason)
					require.Equal(t, "default", evidence.Upstream)
					multiplier := map[string]float64{"standard": 1, "fast": 2, "ultrafast": 6}[want]
					innerLog := innerDB.UsageLog.Query().Order(ent.Desc("id")).FirstX(innerCtx)
					require.InDelta(t, 2*10*multiplier/1e6, *innerLog.TotalCost, 1e-12)
					require.InDelta(t, 2*20*multiplier/1e6, *outerLog.TotalCost, 1e-12)
				})
			}
		})
	}
}

func TestResponsesNativeToolRejectsChatOnly(t *testing.T) {
	var executions atomic.Int32
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		executions.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIChatCompletion.String()}})
		c.SetSettings(&objects.ChannelSettings{DisabledEndpoints: []string{llm.APIFormatOpenAIResponse.String()}})
	})
	gateway := responsesIntegrationGateway(t, db, handlers, project)
	status, body := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","input":[{"type":"tool_search_call","execution":"client","call_id":"s","arguments":{"query":"mail"}}]}`)
	require.Zero(t, executions.Load())
	require.Zero(t, db.RequestExecution.Query().CountX(authz.WithTestBypass(ent.NewContext(t.Context(), db))))
	require.Equal(t, http.StatusUnprocessableEntity, status, string(body))
	require.Equal(t, "no_compatible_endpoint", gjson.GetBytes(body, "error.code").String())
	require.Contains(t, gjson.GetBytes(body, "error.message").String(), "tool_search_call")
}

func TestResponsesInvalidToolKeepsFinalUsage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ack        bool
		multiplier float64
	}{
		{"provider", false, 1}, {"negotiated_peer", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var executions atomic.Int32
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers := http.Header{}
				if tc.ack {
					headers.Set(httpclient.BillingTierAckHeader, "1")
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, headers)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if _, _, err := conn.ReadMessage(); err != nil {
					t.Error(err)
					return
				}
				executions.Add(1)
				for _, event := range []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"f","call_id":"c","name":"read","arguments":""}}`,
					`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"f","delta":"{"}`,
					`{"type":"response.completed","response":{"id":"invalid-call","status":"completed","service_tier":"default","axonhub_billing_tier":"fast","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`,
				} {
					if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
						t.Error(err)
						return
					}
				}
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
				c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}})
				c.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly, ServiceTierBilling: &objects.ServiceTierSettings{Enabled: true, Basis: objects.ServiceTierBasisUpstream}})
			})
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			service := handlers.ResponseCompletionHandlers.ChatCompletionOrchestrator.ChannelService
			ch := service.GetEnabledChannels()[0]
			base, fast := decimal.NewFromInt(10), decimal.NewFromInt(2)
			price := objects.ModelPrice{
				Items:        []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &base}}},
				ServiceTiers: &objects.ServiceTierPrices{Fast: &objects.ServiceTierPrice{Source: objects.ServiceTierPriceCustom, Multiplier: &fast}},
			}
			db.ChannelModelPrice.Create().SetChannelID(ch.ID).SetModelID("synthetic-model").SetPrice(price).SetReferenceID("invalid-tool").SaveX(ctx)
			service.PreloadModelPricesForTest(ctx, ch)
			gateway := responsesIntegrationGateway(t, db, handlers, project)
			status, _ := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","input":"read","service_tier":"priority","tools":[{"type":"function","name":"read"}]}`)
			require.GreaterOrEqual(t, status, 500)
			require.EqualValues(t, 1, executions.Load())

			rows, err := db.UsageLog.Query().All(ctx)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.EqualValues(t, 3, rows[0].PromptTokens)
			require.EqualValues(t, 5, rows[0].CompletionTokens)
			require.NotNil(t, rows[0].TotalCost)
			require.InDelta(t, 5*10*tc.multiplier/1e6, *rows[0].TotalCost, 1e-12)
		})
	}
}

func TestResponsesReasoningAtDispatch(t *testing.T) {
	for _, pass := range []bool{false, true} {
		t.Run(fmt.Sprintf("pass=%t", pass), func(t *testing.T) {
			var calls atomic.Int32
			received := make(chan []byte, 4)
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := readRequestBody(r)
				if err != nil {
					t.Error(err)
					return
				}
				received <- body
				n := calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				report := ""
				if n == 1 {
					report = `"reasoning":{"effort":"medium"},`
				}
				fmt.Fprintf(w, `{"id":"provider-%d","model":"synthetic-model","status":"completed",%s"output":[{"type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`, n, report)
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
				c.SetSettings(&objects.ChannelSettings{PassThroughBody: &pass, TransformOptions: objects.TransformOptions{
					ReasoningEffortMapping: []llm.ReasoningEffortMapping{{From: "max", To: "high"}, {From: "high", To: "low"}},
				}})
			})
			gateway := responsesIntegrationGateway(t, db, handlers, project)
			status, got := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"max"}},{"type":"configuration_update","reasoning":{"summary":"auto"}},{"role":"user","content":"hello"}]}`)
			require.Equal(t, 200, status, string(got))
			wire := gjson.ParseBytes(<-received)
			require.Equal(t, "low", wire.Get("reasoning.effort").Str)
			require.Equal(t, "high", wire.Get("input.0.reasoning.effort").Str)
			require.False(t, wire.Get("input.1.reasoning.effort").Exists())
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			require.Equal(t, "max", db.Request.Query().OnlyX(ctx).ReasoningEffort)
			require.Equal(t, &objects.RequestReasoningEvidence{Requested: "high", Reported: "medium"}, db.RequestExecution.Query().OnlyX(ctx).ReasoningEvidence)
			status, got = responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","previous_response_id":"provider-1","input":"continue"}`)
			require.Equal(t, 200, status, string(got))
			wire = gjson.ParseBytes(<-received)
			require.Equal(t, "high", wire.Get("input.0.reasoning.effort").Str)
			status, got = responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","previous_response_id":"provider-2","input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"user","content":"change"}]}`)
			require.Equal(t, 200, status, string(got))
			wire = gjson.ParseBytes(<-received)
			require.JSONEq(t, `["high","low"]`, wire.Get(`input.#(type=="configuration_update")#.reasoning.effort`).Raw)
			const persistent = `{"model":"synthetic-model","store":false,"include":["message.input_image.image_url"],"tools":[{"type":"clock"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"input":"hello"}`
			status, got = responsesIntegrationPost(t, gateway, "/v1/responses", persistent)
			require.Equal(t, 200, status, string(got))
			wire = gjson.ParseBytes(<-received)
			require.Equal(t, "24h", wire.Get("reasoning.experimental.persistent.deadline").Str)
			require.False(t, wire.Get("reasoning.effort").Exists())
			require.Equal(t, "clock", wire.Get("tools.0.type").Str)
			require.JSONEq(t, `["message.input_image.image_url","reasoning.encrypted_content"]`, wire.Get("include").Raw)
			for _, invalid := range []string{strings.Replace(persistent, "24h", "2h", 1), strings.Replace(persistent, `"input"`, `"background":true,"input"`, 1)} {
				status, got = responsesIntegrationPost(t, gateway, "/v1/responses", invalid)
				require.Equal(t, 400, status, string(got))
			}
			require.EqualValues(t, 4, calls.Load())
			execs := db.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
			require.Len(t, execs, 4)
			require.Equal(t, &objects.RequestReasoningEvidence{Requested: "high"}, execs[1].ReasoningEvidence)
			require.Equal(t, &objects.RequestReasoningEvidence{Requested: "low"}, execs[2].ReasoningEvidence)
			require.Equal(t, &objects.RequestReasoningEvidence{Requested: "persistent"}, execs[3].ReasoningEvidence)
		})
	}
}

func TestResponsesStatelessReasoningReplay(t *testing.T) {
	const output = `[{"type":"reasoning_deadline","id":"deadline","deadline":123,"reason":"activated"},{"type":"reasoning","id":"rs","summary":[],"encrypted_content":"opaque"},{"type":"message","id":"msg","phase":"commentary","role":"assistant","status":"completed","content":[{"type":"output_text","text":"working"}]},{"type":"clock_call","id":"call"},{"type":"clock_call_output","id":"out","output":{"time":120}},{"type":"message","id":"answer","phase":"final_answer","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}]`
	const start = `{"model":"synthetic-model","store":false,"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"},{"type":"function","name":"lookup","parameters":{"type":"object"}}],`
	const first = `{"type":"message","role":"user","content":"start"}`
	for _, pass := range []bool{false, true} {
		t.Run(fmt.Sprintf("pass=%t", pass), func(t *testing.T) {
			received := make(chan []byte, 2)
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := readRequestBody(r)
				if err != nil {
					t.Error(err)
					return
				}
				received <- body
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"stateless","model":"synthetic-model","status":"completed","output":`+output+`}`)
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
				c.SetSettings(&objects.ChannelSettings{PassThroughBody: &pass})
			})
			gateway := responsesIntegrationGateway(t, db, handlers, project)
			status, data := responsesIntegrationPost(t, gateway, "/v1/responses", start+`"input":[`+first+`]}`)
			require.Equal(t, http.StatusOK, status, string(data))
			require.JSONEq(t, `["reasoning.encrypted_content"]`, gjson.GetBytes(<-received, "include").Raw)
			history := gjson.GetBytes(data, "output").Raw
			require.JSONEq(t, gjson.Get(output, "#.type").Raw, gjson.Get(history, "#.type").Raw)
			require.Equal(t, "commentary", gjson.Get(history, "2.phase").Str)
			status, data = responsesIntegrationPost(t, gateway, "/v1/responses", start+`"include":["reasoning.encrypted_content"],"input":[`+first+`,`+history[1:len(history)-1]+`,{"type":"message","role":"user","content":"continue"}]}`)
			require.Equal(t, http.StatusOK, status, string(data))
			wire := gjson.ParseBytes(<-received)
			require.JSONEq(t, `["reasoning.encrypted_content"]`, wire.Get("include").Raw)
			require.JSONEq(t, `["clock","function"]`, wire.Get("tools.#.type").Raw)
			require.JSONEq(t, `["message","reasoning_deadline","reasoning","message","clock_call","clock_call_output","message","message"]`, wire.Get("input.#.type").Raw)
			require.Equal(t, "opaque", wire.Get("input.2.encrypted_content").Str)
			require.Equal(t, "commentary", wire.Get("input.3.phase").Str)
			require.Equal(t, "msg", wire.Get("input.3.id").Str)
			require.Equal(t, "working", wire.Get("input.3.content.0.text").Str)
			require.Equal(t, "answer", wire.Get("input.6.id").Str)
			require.Equal(t, "final_answer", wire.Get("input.6.phase").Str)
			require.Equal(t, "done", wire.Get("input.6.content.0.text").Str)
			require.Equal(t, "123", wire.Get("input.1.deadline").Raw)
			require.False(t, wire.Get("previous_response_id").Exists())
		})
	}
}

func TestResponsesCompactReasoningHistory(t *testing.T) {
	const history = `[{"type":"reasoning_deadline","id":"dl","deadline":123,"reason":"activated"},{"type":"clock_call","id":"clock1"},{"type":"clock_call_output","id":"clock2","output":{"time":1}},{"type":"compaction","encrypted_content":"fixture"},{"type":"current_time_reminder","time":2},{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}]`
	for _, pass := range []bool{false, true} {
		t.Run(fmt.Sprintf("pass=%t", pass), func(t *testing.T) {
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"cmp","object":"response.compaction","model":"synthetic-model","output":`+history+`}`)
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
				c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses_compact"}})
				c.SetSettings(&objects.ChannelSettings{PassThroughBody: &pass})
			})
			router := responsesFixtureRouter(db, project)
			router.POST("/v1/responses/compact", handlers.CompactResponse)
			status, data := responsesIntegrationPost(t, responsesIntegrationServer(t, router), "/v1/responses/compact", `{"model":"synthetic-model","input":[{"role":"user","content":"hello"}]}`)
			require.Equal(t, http.StatusOK, status, string(data))
			require.JSONEq(t, history, gjson.GetBytes(data, "output").Raw)
		})
	}
}

func TestResponsesNativeToolTransports(t *testing.T) {
	const notice = `{"type":"function_call_output","id":"notice","namespace":"agent","name":"browser_tabs","output":"[]","retain_across_windows":true}`
	const declaration = `{"type":"additional_tools","id":"at_12345678-1234-5678-1234-123456789abc","tools":[]}`
	const input = `{"model":"synthetic-model","input":[` + declaration + `,` + notice + `,{"role":"user","content":"find mail"}],"tools":[{"type":"tool_search","execution":"client"},{"type":"function","name":"read","defer_loading":true,"parameters":{"type":"object","properties":{}}}]}`
	const item = `{"type":"tool_search_call","id":"ts","call_id":"s","execution":"client","arguments":{"query":"mail"},"status":"completed"}`
	const answer = `{"id":"provider-native","object":"response","model":"synthetic-model","status":"completed","output":[` + item + `],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}`
	const event = `{"type":"response.completed","response":` + answer + `}`
	for _, clientWS := range []bool{false, true} {
		for _, providerWS := range []bool{false, true} {
			t.Run(fmt.Sprintf("clientWS=%t/providerWS=%t", clientWS, providerWS), func(t *testing.T) {
				var executions atomic.Int32
				received := make(chan []byte, 4)
				upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if websocket.IsWebSocketUpgrade(r) != providerWS {
						t.Error("wrong transport")
						w.WriteHeader(400)
						return
					}
					if providerWS {
						conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
						if err != nil {
							t.Error(err)
							return
						}
						defer conn.Close()
						_, body, err := conn.ReadMessage()
						if err != nil {
							t.Error(err)
							return
						}
						executions.Add(1)
						received <- body
						if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
							t.Error(err)
						}
						return
					}
					body, err := readRequestBody(r)
					if err != nil {
						t.Error(err)
						return
					}
					executions.Add(1)
					received <- body
					if clientWS {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, "data: "+event+"\n\n")
					} else {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprint(w, answer)
					}
				}))
				db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
					if providerWS {
						c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}})
						c.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly})
					} else {
						c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}})
					}
				})
				gateway := responsesIntegrationGateway(t, db, handlers, project)
				var output gjson.Result
				if clientWS {
					conn := responsesIntegrationDial(t, gateway)
					defer conn.Close()
					got := responsesIntegrationTurn(t, conn, `{"type":"response.create",`+input[1:])
					output = gjson.GetBytes(got, "response.output")
				} else {
					status, got := responsesIntegrationPost(t, gateway, "/v1/responses", input)
					require.Equal(t, 200, status, string(got))
					output = gjson.GetBytes(got, "output")
				}
				require.JSONEq(t, "["+item+"]", output.Raw)
				require.EqualValues(t, 1, executions.Load())
				wire := gjson.ParseBytes(<-received)
				require.JSONEq(t, gjson.Get(input, "tools").Raw, wire.Get("tools").Raw)
				require.JSONEq(t, declaration, wire.Get("input.0").Raw)
				require.JSONEq(t, notice, wire.Get("input.1").Raw)
			})
		}
	}
}

func TestResponsesProtocolIntegrationHTTPUsesProductionHandlerAndUpstream(t *testing.T) {
	upstreamRequests := make(chan []byte, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBody(r)
		require.NoError(t, err)
		upstreamRequests <- body
		w.Header().Set("Content-Type", "application/json")
		_, err = w.Write([]byte(`{"id":"provider-response-1","object":"response","status":"completed","output":[{"type":"message","id":"provider-item-1","content":[{"type":"output_text","text":"synthetic-answer"}]}]}`))
		require.NoError(t, err)
	}))
	t.Cleanup(upstream.Close)

	client, handlers, project := newResponsesIntegrationFixture(t, upstream.URL)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", stringsReader(`{"model":"synthetic-model","input":"synthetic-input"}`))
	requestContext := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	requestContext = contexts.WithAPIKey(requestContext, client.APIKey.Query().OnlyX(requestContext))
	request = request.WithContext(contexts.WithProjectID(requestContext, project.ID))
	recorder := httptest.NewRecorder()
	router := gin.New()
	router.POST("/v1/responses", handlers.CreateResponse)
	router.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	var response map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.Equal(t, "provider-response-1", response["id"])
	require.Equal(t, "provider-item-1", response["output"].([]any)[0].(map[string]any)["id"])
	var upstreamBody map[string]any
	require.NoError(t, json.Unmarshal(<-upstreamRequests, &upstreamBody))
	require.Equal(t, "synthetic-model", upstreamBody["model"])
	require.Equal(t, "synthetic-input", upstreamBody["input"])
}

func TestFirstContentHTTPTrialLearnsOnlyFromDeliveredComparableSessions(t *testing.T) {
	var posts [2]atomic.Int32
	var reportCache atomic.Bool
	reportCache.Store(true)
	makeEndpoint := func(index int) *httptest.Server {
		return responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := posts[index].Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			details := ""
			if reportCache.Load() {
				details = `,"input_tokens_details":{"cached_tokens":0}`
			}
			fmt.Fprint(w, "data: "+`{"type":"response.output_text.delta","item_id":"i","output_index":0,"content_index":0,"delta":"hi"}`+"\n\n")
			fmt.Fprintf(w, "data: "+`{"type":"response.completed","response":{"id":"r%d-%d","object":"response","model":"synthetic-model","service_tier":"default","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6%s}}}`+"\n\n", index, n, details)
		}))
	}
	a, b := makeEndpoint(0), makeEndpoint(1)
	db, h, project := newResponsesIntegrationFixture(t, a.URL, func(c *ent.ChannelCreate) {
		c.SetSettings(&objects.ChannelSettings{AddressFailover: true, UpstreamAddresses: []objects.ChannelUpstreamAddress{
			{ID: "a", URL: a.URL, Priority: 1, Enabled: true}, {ID: "b", URL: b.URL, Priority: 1, Enabled: true},
		}})
	})
	o := h.ResponseCompletionHandlers.ChatCompletionOrchestrator
	o.RequestService.PayloadService = biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), FirstContentTrialPercent: 10})
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	require.NoError(t, o.SystemService.SetRetryPolicy(ctx, &biz.RetryPolicy{TraceStickyMode: biz.TraceStickyPreferPreviousChannel, LoadBalancerStrategy: biz.LoadBalancerStrategyAdaptive}))
	ctx = contexts.WithProjectID(contexts.WithAPIKey(ctx, db.APIKey.Query().OnlyX(ctx)), project.ID)
	var traces []*ent.Trace
	for i := 0; len(traces) < 3; i++ {
		id := fmt.Sprintf("fixture-session-%d", i)
		slot := xxhash.Sum64String(id)
		if slot%100 < 10 && slot/100%2 == 1 {
			traces = append(traces, db.Trace.Create().SetProjectID(project.ID).SetTraceID(id).SaveX(ctx))
		}
	}
	router := gin.New()
	router.POST("/v1/responses", h.CreateResponse)
	send := func(trace *ent.Trace, want int, afterTerminal ...func()) {
		t.Helper()
		before := [2]int32{posts[0].Load(), posts[1].Load()}
		body := `{"model":"synthetic-model","stream":true,"input":[{"role":"user","content":"complete history"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Session-Id", traces[0].TraceID)
		req.Header.Set("Content-Type", "application/json")
		requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if trace != nil {
			requestCtx = contexts.WithTrace(requestCtx, trace)
		}
		recorder := httptest.NewRecorder()
		var writer http.ResponseWriter = recorder
		if len(afterTerminal) != 0 {
			writer = &firstContentFlushRecorder{ResponseRecorder: recorder, onTerminal: afterTerminal[0]}
		}
		router.ServeHTTP(writer, req.WithContext(requestCtx))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Contains(t, recorder.Body.String(), "response.completed")
		require.Equal(t, before[want]+1+int32(len(afterTerminal)), posts[want].Load(), "unexpected primary, trace=%v", trace)
		require.Equal(t, before[1-want], posts[1-want].Load())
	}
	send(nil, 0) // a client-supplied session header alone cannot enter the trial
	send(traces[0], 1, func() {
		// Deliver the next full-history request as soon as the client sees
		// the terminal frame, before the first ServeHTTP can finalize.
		send(traces[0], 1)
	})
	reportCache.Store(false)
	send(traces[1], 1) // explicitly reported zero on earlier rounds allowed exploration
	send(traces[2], 0) // missing evidence on the completed round stops further exploration
	require.Equal(t, 5, db.RequestExecution.Query().CountX(ctx))
}

type firstContentFlushRecorder struct {
	*httptest.ResponseRecorder
	onTerminal func()
}

func (r *firstContentFlushRecorder) Flush() {
	r.ResponseRecorder.Flush()
	if r.onTerminal != nil && strings.Contains(r.Body.String(), "response.completed") {
		run := r.onTerminal
		r.onTerminal = nil
		run()
	}
}

func TestResponsesProtocolIntegrationIsolation(t *testing.T) {
	upstreamRequests := make(chan []byte, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBody(r)
		require.NoError(t, err)
		upstreamRequests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, err = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"provider-ws-1\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"provider-ws-1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"provider-item-ws-1\"}]}}\n\n")
		require.NoError(t, err)
	}))
	t.Cleanup(upstream.Close)
	client, handlers, project := newResponsesIntegrationFixture(t, upstream.URL)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		requestContext := authz.WithTestBypass(ent.NewContext(c.Request.Context(), client))
		requestContext = contexts.WithAPIKey(requestContext, client.APIKey.Query().OnlyX(requestContext))
		c.Request = c.Request.WithContext(contexts.WithProjectID(requestContext, project.ID))
		c.Next()
	})
	router.GET("/v1/responses", handlers.CreateResponseWebSocket(5*time.Second))
	server := responsesIntegrationServer(t, router)
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"tenant-a","model":"synthetic-model","input":"synthetic-input"}`)))
	_, created, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "provider-ws-1", gjson.GetBytes(created, "response.id").String())
	_, completed, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "provider-item-ws-1", gjson.GetBytes(completed, "response.output.0.id").String())
	require.Equal(t, "tenant-a", gjson.GetBytes(completed, "stream_id").String())
	require.NotEmpty(t, <-upstreamRequests)
	require.NoError(t, conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done")))
	_, _, err = conn.ReadMessage()
	require.Error(t, err)
}

func TestAlphaSearchRoutingDistinguishesMissingEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name           string
		model          string
		enableSearch   bool
		excludeChannel bool
		errType        string
		errCode        string
	}{
		{name: "visible model with Responses only", model: "synthetic-model", errType: "invalid_request_error", errCode: "no_compatible_endpoint"},
		{name: "unknown model", model: "unknown", errType: "invalid_model_error"},
		{name: "channel outside key scope", model: "synthetic-model", excludeChannel: true, errType: "invalid_model_error"},
		{name: "configured search endpoint", model: "synthetic-model", enableSearch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, "/v1/alpha/search", r.URL.Path)
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, "test query", gjson.GetBytes(body, "commands.search_query.0.q").String())
				w.Header().Set("Content-Type", "application/json")
				_, err = io.WriteString(w, `{"results":["fixture"]}`)
				require.NoError(t, err)
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
				if tc.enableSearch {
					c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIAlphaSearch.String()}})
				}
			})
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			key := db.APIKey.Query().OnlyX(ctx)
			tag := "synthetic"
			if tc.excludeChannel {
				tag = "other"
			}
			key = key.Update().SetProfiles(&objects.APIKeyProfiles{
				ActiveProfile: "search", Profiles: []objects.APIKeyProfile{{Name: "search", ChannelTags: []string{tag}}},
			}).SaveX(ctx)
			ctx = contexts.WithProjectID(contexts.WithAPIKey(ctx, key), project.ID)
			body := fmt.Sprintf(`{"model":%q,"commands":{"search_query":[{"q":"test query"}]}}`, tc.model)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/alpha/search", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router := gin.New()
			router.POST("/v1/alpha/search", handlers.CreateAlphaSearch)
			router.ServeHTTP(recorder, req)

			if tc.errType == "" {
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.JSONEq(t, `{"results":["fixture"]}`, recorder.Body.String())
				require.EqualValues(t, 1, posts.Load())
				require.Equal(t, 1, db.RequestExecution.Query().CountX(ctx))
				return
			}
			require.Equal(t, http.StatusUnprocessableEntity, recorder.Code)
			reply := gjson.GetBytes(recorder.Body.Bytes(), "error")
			require.Equal(t, tc.errType, reply.Get("type").String())
			require.Equal(t, tc.errCode, reply.Get("code").String())
			require.Zero(t, posts.Load())
			require.Zero(t, db.RequestExecution.Query().CountX(ctx))
			if tc.errCode != "" {
				failure := db.Request.Query().OnlyX(ctx).Failure
				require.NotNil(t, failure)
				require.Equal(t, "routing", failure.Stage)
				require.Equal(t, tc.errCode, failure.Code)
				require.Equal(t, reply.Get("message").String(), failure.Message)
				require.Contains(t, failure.Message, "/v1/alpha/search")
			}
		})
	}
}

func newResponsesIntegrationFixture(t *testing.T, upstreamURL string, configure ...func(*ent.ChannelCreate)) (*ent.Client, *OpenAIHandlers, *ent.Project) {
	t.Helper()
	return newResponsesIntegrationFixtureWithClient(t, upstreamURL, httpclient.NewHttpClient(), configure...)
}

func newResponsesIntegrationFixtureWithClient(t *testing.T, upstreamURL string, upstreamClient *httpclient.HttpClient, configure ...func(*ent.ChannelCreate)) (*ent.Client, *OpenAIHandlers, *ent.Project) {
	t.Helper()
	client := enttest.NewEntClient(t, "sqlite3", "file:"+t.Name()+"?mode=memory&_fk=1")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	project, err := client.Project.Create().SetName("responses-integration-project").SetDescription("synthetic").SetStatus(project.StatusActive).Save(ctx)
	require.NoError(t, err)
	owner := client.User.Create().SetEmail("fixture@example.invalid").SetPassword("test").SaveX(ctx)
	client.APIKey.Create().SetName("fixture").SetKey("fixture-key").SetProjectID(project.ID).SetUserID(owner.ID).SetType("user").SaveX(ctx)
	create := client.Channel.Create().SetType(channel.TypeOpenaiResponses).SetName("responses-integration-channel").SetStatus(channel.StatusEnabled).SetTags([]string{"synthetic"}).SetBaseURL(upstreamURL).SetCredentials(objects.ChannelCredentials{APIKey: "synthetic-key"}).SetSupportedModels([]string{"synthetic-model"}).SetDefaultTestModel("synthetic-model")
	for _, apply := range configure {
		apply(create)
	}
	fixtureChannel, err := create.Save(ctx)
	require.NoError(t, err)

	cacheConfig := xcache.Config{Mode: xcache.ModeMemory}
	systemService := biz.NewSystemService(biz.SystemServiceParams{CacheConfig: cacheConfig, Ent: client})
	client.Model.Create().SetDeveloper("test").SetName("synthetic-model").SetModelID("synthetic-model").SetIcon("test").SetGroup("test").SetStatus("enabled").SetModelCard(&objects.ModelCard{}).SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: fixtureChannel.ID, ModelID: "synthetic-model"}}}}).SaveX(ctx)
	channelService := biz.NewChannelService(biz.ChannelServiceParams{CacheConfig: cacheConfig, Ent: client, SystemService: systemService, HttpClient: upstreamClient})
	usageLogService := biz.NewUsageLogService(client, systemService, channelService)
	storage := &biz.DataStorageService{AbstractService: &biz.AbstractService{}, SystemService: systemService, Cache: xcache.NewFromConfig[ent.DataStorage](cacheConfig)}
	requestService := biz.NewRequestService(client, cacheConfig, systemService, usageLogService, storage, biz.NewLiveStreamRegistry(), biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir()}))
	modelService := biz.NewModelService(biz.ModelServiceParams{ChannelService: channelService, SystemService: systemService, Ent: client})
	selector := orchestrator.NewDefaultSelector(channelService, modelService, systemService)
	candidates, err := selector.Select(ctx, &llm.Request{Model: "synthetic-model", RequestType: llm.RequestTypeChat})
	require.NoError(t, err)
	require.NotEmpty(t, candidates)
	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{CacheConfig: cacheConfig, Ent: client})
	t.Cleanup(protection.Stop)
	params := OpenAIHandlersParams{
		ChannelService: channelService, ModelService: modelService, DefaultSelector: selector, RequestService: requestService,
		SystemService: systemService, UsageLogService: usageLogService, PromptService: biz.NewPromptService(biz.PromptServiceParams{Ent: client}),
		PromptProtectionRuleService: protection, QuotaService: biz.NewQuotaService(client, systemService), HttpClient: upstreamClient,
		LiveStreamRegistry: biz.NewLiveStreamRegistry(), ChannelLimiterManager: orchestrator.NewChannelLimiterManager(), Client: client,
	}
	return client, NewOpenAIHandlers(params), project
}

func readRequestBody(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	return io.ReadAll(r.Body)
}

func stringsReader(value string) *strings.Reader { return strings.NewReader(value) }
