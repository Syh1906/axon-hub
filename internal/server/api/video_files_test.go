package api

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
)

func videoTestFile() []byte {
	box := func(kind string, b []byte) []byte {
		data := make([]byte, 8)
		binary.BigEndian.PutUint32(data, uint32(8+len(b)))
		copy(data[4:], kind)
		return append(data, b...)
	}
	handler := make([]byte, 24)
	copy(handler[8:], "vide")
	data := box("ftyp", []byte("isom0000"))
	data = append(data, box("mdat", []byte("synthetic"))...)
	return append(data, box("moov", box("trak", box("mdia", box("hdlr", handler))))...)
}

func TestNativeMediaContinuation(t *testing.T) {
	for _, swap := range []bool{false, true} {
		t.Run(fmt.Sprintf("switch=%v", swap), func(t *testing.T) {
			var calls atomic.Int32
			var restored atomic.Bool
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := readRequestBody(r)
				if err != nil {
					t.Error(err)
					return
				}
				n := calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				output := `{"type":"video_metadata_call","execution":"client","id":"vm1","video_id":"clip","call_id":"read1","status":"completed"}`
				if n > 1 {
					restored.Store(gjson.GetBytes(data, "input.0.content.1.video_id").Str == "clip" &&
						gjson.GetBytes(data, "input.1.call_id").Str == "read1" &&
						gjson.GetBytes(data, "input.2.output.duration_seconds").Int() == 12)
					output = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
				}
				fmt.Fprintf(w, `{"id":"media-%d","model":"gpt-6.3-astra","status":"completed","output":[%s],"usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}`, n, output)
			}))
			client, h, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
				c.SetSupportedModels([]string{"gpt-6.3-astra"}).SetDefaultTestModel("gpt-6.3-astra").
					SetSettings(&objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: "synthetic-model", To: "gpt-6.3-astra"}}, TransformOptions: objects.TransformOptions{ResponsesClientVideo: true}})
			})
			gateway := responsesIntegrationGateway(t, client, h, project)
			const header = `{"model":"synthetic-model","tools":[{"type":"video_read","execution":"client"}],`
			const first = header + `"input":[{"role":"user","content":[{"type":"input_text","text":"watch"},{"type":"input_video_reference","execution":"client","video_id":"clip"}]}]}`
			const second = header + `"previous_response_id":"media-1","input":[{"type":"video_metadata_call_output","call_id":"read1","execution":"client","output":{"duration_seconds":12,"width":320,"height":200,"source_fps":30,"has_audio":false}}]}`
			status, reply := responsesIntegrationPost(t, gateway, "/v1/responses", first)
			require.Equal(t, 200, status, string(reply))
			require.Equal(t, "read1", gjson.GetBytes(reply, "output.0.call_id").Str)
			if swap {
				ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
				var other, full atomic.Bool
				replacement := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					other.Store(true)
					input, err := readRequestBody(r)
					if err != nil {
						t.Error(err)
						return
					}
					full.Store(gjson.GetBytes(input, "input.0.content.1.video_id").Str == "clip" && gjson.GetBytes(input, "input.1.call_id").Str == "read1" && gjson.GetBytes(input, "input.2.output.duration_seconds").Int() == 12)
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"id":"other","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`)
				}))
				a := client.Channel.Query().OnlyX(ctx)
				b := client.Channel.Create().SetType(channel.TypeOpenaiResponses).SetName("B").SetStatus(channel.StatusEnabled).SetBaseURL(replacement.URL).SetSupportedModels([]string{"gpt-6.3-astra"}).SetDefaultTestModel("gpt-6.3-astra").SetSettings(a.Settings).SetCredentials(objects.ChannelCredentials{APIKey: "fixture-b"}).SaveX(ctx)
				model := client.Model.Query().OnlyX(ctx)
				settings := *model.Settings
				settings.Associations = append(settings.Associations, &objects.ModelAssociation{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: b.ID, ModelID: "synthetic-model"}})
				model.Update().SetSettings(&settings).SaveX(ctx)
				client.APIKey.Update().SetProfiles(&objects.APIKeyProfiles{ActiveProfile: "restricted", Profiles: []objects.APIKeyProfile{{Name: "restricted", ChannelIDs: []int{b.ID}}}}).ExecX(ctx)
				require.NoError(t, h.ResponseCompletionHandlers.ChatCompletionOrchestrator.ChannelService.ReloadEnabledChannelsCache(ctx))
				status, _ = responsesIntegrationPost(t, gateway, "/v1/responses", second)
				require.NotEqual(t, http.StatusOK, status)
				require.False(t, full.Load())
				require.False(t, other.Load())

				return
			}
			status, reply = responsesIntegrationPost(t, gateway, "/v1/responses", second)
			require.Equal(t, 200, status, string(reply))
			require.True(t, restored.Load())
			status, _ = responsesIntegrationPost(t, gateway, "/v1/responses", strings.Replace(second, "media-1", "unknown-parent", 1))
			require.NotEqual(t, 200, status)
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestNativeMediaWebSocketPair(t *testing.T) {
	for _, id := range []string{"read1", "wrong", "missing"} {
		t.Run(id, func(t *testing.T) {
			var calls atomic.Int32
			var sawParent, sawWrong atomic.Bool
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				for {
					c.SetReadDeadline(time.Now().Add(5 * time.Second))
					_, data, err := c.ReadMessage()
					if err != nil {
						return
					}
					n := calls.Add(1)
					output := `{"type":"video_metadata_call","execution":"client","id":"vm1","video_id":"clip","call_id":"read1","status":"completed"}`
					if n > 1 {
						sawParent.Store(gjson.GetBytes(data, "previous_response_id").Str == "media-1")
						sawWrong.Store(gjson.GetBytes(data, "input.0.call_id").Str == "wrong")
						output = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
					}
					event := fmt.Sprintf(`{"type":"response.completed","response":{"id":"media-%d","model":"gpt-6.3-astra","status":"completed","output":[%s],"usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}}`, n, output)
					if c.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
						return
					}
				}
			}))
			db, h, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
				c.SetSupportedModels([]string{"gpt-6.3-astra"}).SetDefaultTestModel("gpt-6.3-astra").SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws"}}).
					SetSettings(&objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: "synthetic-model", To: "gpt-6.3-astra"}}, TransformOptions: objects.TransformOptions{ResponsesClientVideo: true}, ResponsesTransportMode: objects.ResponsesTransportWSOnly})
			})
			gateway := responsesIntegrationGateway(t, db, h, project)
			c := responsesIntegrationDial(t, gateway)
			const head = `{"type":"response.create","store":false,"model":"synthetic-model","tools":[{"type":"video_read","execution":"client"}],`
			first := responsesIntegrationTurn(t, c, head+`"input":[{"role":"user","content":[{"type":"input_text","text":"watch"},{"type":"input_video_reference","execution":"client","video_id":"clip"}]}]}`)
			if gjson.GetBytes(first, "response.id").Str != "media-1" {
				t.Fatalf("first response=%s", first)
			}
			followup := head + `"previous_response_id":"media-1","input":[{"type":"video_metadata_call_output","call_id":"` + id + `","execution":"client","output":{"duration_seconds":12,"width":320,"height":200,"source_fps":30,"has_audio":false}}]}`
			if id == "missing" {
				followup = `{"type":"response.create","store":false,"model":"synthetic-model","previous_response_id":"media-1","input":"skip"}`
			}
			next := responsesIntegrationTurn(t, c, followup)
			if id == "read1" {
				require.True(t, sawParent.Load())
				require.Equal(t, "response.completed", gjson.GetBytes(next, "type").Str)
			} else {
				require.False(t, sawWrong.Load())
				require.NotEqual(t, "response.completed", gjson.GetBytes(next, "type").Str)
			}
			if id == "read1" && calls.Load() != 2 {
				t.Errorf("positive control failed: %s", next)
			}
			if id != "read1" && calls.Load() != 1 {
				t.Error("unpaired result should stop before upstream")
			}
		})
	}
}

func TestNativeMediaFinalReference(t *testing.T) {
	for _, drop := range []bool{false, true} {
		t.Run(fmt.Sprint("drop=", drop), func(t *testing.T) {
			var calls atomic.Int32
			var video atomic.Bool
			server := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := readRequestBody(r)
				if err != nil {
					t.Error(err)
					return
				}
				calls.Add(1)
				video.Store(gjson.GetBytes(body, "input.0.content.1.video_id").Str == "clip")
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"fake","model":"gpt-6.3-astra","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}`)
			}))
			settings := &objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: "synthetic-model", To: "gpt-6.3-astra"}}, TransformOptions: objects.TransformOptions{ResponsesClientVideo: true}}
			if drop {
				settings.BodyOverrideOperations = []objects.OverrideOperation{{Op: objects.OverrideOpDelete, Path: "input.0.content.1"}}
			}
			db, h, project := newResponsesIntegrationFixture(t, server.URL, func(c *ent.ChannelCreate) {
				c.SetSupportedModels([]string{"gpt-6.3-astra"}).SetDefaultTestModel("gpt-6.3-astra").SetSettings(settings)
			})
			gw := responsesIntegrationGateway(t, db, h, project)
			code, reply := responsesIntegrationPost(t, gw, "/v1/responses", `{"model":"synthetic-model","tools":[{"type":"video_read","execution":"client"}],"input":[{"role":"user","content":[{"type":"input_text","text":"watch"},{"type":"input_video_reference","execution":"client","video_id":"clip"}]}]}`)
			if !drop && (code != 200 || !video.Load()) {
				t.Fatalf("positive control %s", reply)
			}
			if drop {
				require.Zero(t, calls.Load())
				require.NotEqual(t, http.StatusOK, code)
			}
		})
	}
}

func TestNativeMediaRejectsDifferentHTTPFallback(t *testing.T) {
	var upgrades, posts atomic.Int32
	ws := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			upgrades.Add(1)
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	other := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	db, h, project := newResponsesIntegrationFixture(t, ws.URL, func(c *ent.ChannelCreate) {
		c.SetSupportedModels([]string{"gpt-6.3-astra"}).SetDefaultTestModel("gpt-6.3-astra").
			SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws", BaseURL: ws.URL}, {APIFormat: "openai/responses", BaseURL: other.URL}}).
			SetSettings(&objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: "synthetic-model", To: "gpt-6.3-astra"}}, ResponsesTransportMode: objects.ResponsesTransportPreferWS, TransformOptions: objects.TransformOptions{ResponsesClientVideo: true}})
	})
	gateway := responsesIntegrationGateway(t, db, h, project)
	code, _ := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","tools":[{"type":"video_read","execution":"client"}],"input":[{"role":"user","content":[{"type":"input_text","text":"watch"},{"type":"input_video_reference","execution":"client","video_id":"clip"}]}]}`)
	require.NotEqual(t, http.StatusOK, code)
	require.Positive(t, upgrades.Load())
	require.Zero(t, posts.Load())
}

func TestVideoReadGateway(t *testing.T) {
	var uploads, reads, rounds, closed atomic.Int32
	var rejectFrame atomic.Bool
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var data []byte
		var err error
		if r.Body != nil {
			data, err = io.ReadAll(r.Body)
		}
		if err != nil {
			return nil, err
		}
		h := http.Header{"Content-Type": {"application/json"}}
		reply := "{}"
		switch r.URL.Path {
		case "/backend-api/files":
			uploads.Add(1)
			reply = `{"file_id":"file-abc","upload_url":"https://test.blob.core.windows.net/media"}`
		case "/media":
			if r.Header.Get("Authorization") != "" || r.Header.Get("Chatgpt-Account-Id") != "" || !bytes.Equal(data, videoTestFile()) {
				return nil, fmt.Errorf("unexpected blob request")
			}
		case "/backend-api/files/file-abc/uploaded":
			reply = `{"status":"success","download_url":"synthetic"}`
		case "/backend-api/ps/mcp":
			if r.Method == "DELETE" {
				closed.Add(1)
				break
			}
			switch gjson.GetBytes(data, "method").Str {
			case "initialize":
				h.Set("Mcp-Session-Id", "sample")
				reply = `{"id":0,"result":{"protocolVersion":"2025-06-18"}}`
			case "tools/call":
				reads.Add(1)
				if rejectFrame.Load() {
					reply = `{"id":1,"result":{"content":[{"type":"image","mimeType":"image/png","data":"aW1hZ2U="}]}}`
					break
				}
				reply = fmt.Sprintf(`{"id":%d,"result":{"content":[{"type":"image","mimeType":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}]}}`, gjson.GetBytes(data, "id").Int())
				if reads.Load() == 2 {
					h.Set("Content-Type", "text/event-stream")
					reply = "data: " + reply + "\n\n"
				}
			}
		case "/backend-api/codex/responses":
			i := rounds.Add(1)
			if bytes.Contains(data, []byte("file-axon-video-")) || gjson.GetBytes(data, "parallel_tool_calls").Bool() || gjson.GetBytes(data, "tools.0.name").Str != "video_read" {
				return nil, fmt.Errorf("bad internal tools")
			}
			if (i == 2 || i == 3) && (!bytes.Contains(data, []byte("cipher")) || !bytes.Contains(data, []byte("data:image/png"))) {
				return nil, fmt.Errorf("history missing")
			}
			output := fmt.Sprintf(`{"type":"reasoning","id":"rs%d","encrypted_content":"cipher","summary":[]},{"type":"function_call","id":"fc%d","name":"video_read","call_id":"c%d","arguments":"{\"start_seconds\":0,\"end_seconds\":1,\"fps\":1}"}`, i, i, i)
			if i == 3 {
				output = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"finished"}]}`
			}
			h.Set("Content-Type", "text/event-stream")
			reply = fmt.Sprintf(`data: {"type":"response.completed","response":{"id":"resp_%d","model":"gpt-6.3-astra","status":"completed","output":[%s],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`+"\n\n", i, output)
		default:
			return nil, fmt.Errorf("unrecognized mock path")
		}
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
	})
	client, h, project := newResponsesIntegrationFixtureWithClient(t, "https://chatgpt.com/backend-api/codex#", httpclient.NewHttpClientWithClient(&http.Client{Transport: transport}), func(c *ent.ChannelCreate) {
		c.SetType(channel.TypeCodex).SetCredentials(objects.ChannelCredentials{OAuth: &objects.OAuthCredentials{AccessToken: "synthetic", ExpiresAt: time.Now().Add(time.Hour)}}).
			SetSupportedModels([]string{"gpt-6.3-astra"}).SetDefaultTestModel("gpt-6.3-astra").SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}}).
			SetSettings(&objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: "synthetic-model", To: "gpt-6.3-astra"}}, ResponsesTransportMode: objects.ResponsesTransportPreferWS, TransformOptions: objects.TransformOptions{CodexVideoRead: lo.ToPtr(true)}})
	})
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	require.NoError(t, h.SystemService.SetInjectUsageCostEnabled(ctx, true))
	channels := h.ResponseCompletionHandlers.ChatCompletionOrchestrator.ChannelService
	ch := channels.GetEnabledChannels()[0]
	rate := decimal.NewFromInt(10)
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{
		{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &rate}},
	}}
	client.ChannelModelPrice.Create().SetChannelID(ch.ID).SetModelID("gpt-6.3-astra").SetPrice(price).SetReferenceID("video-read").SaveX(ctx)
	channels.PreloadModelPricesForTest(ctx, ch)
	router := responsesFixtureRouter(client, project)
	router.POST("/v1/files", h.UploadVideoFile)
	router.DELETE("/v1/files/:file_id", h.DeleteVideoFile)
	files := responsesIntegrationServer(t, router)
	gateway := responsesIntegrationGateway(t, client, h, project)
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	require.NoError(t, w.WriteField("purpose", "user_data"))
	f, err := w.CreateFormFile("file", "test.mp4")
	require.NoError(t, err)
	_, err = f.Write(videoTestFile())
	require.NoError(t, err)
	require.NoError(t, w.Close())
	res, err := files.Client().Post(files.URL+"/v1/files", w.FormDataContentType(), bytes.NewReader(b.Bytes()))
	require.NoError(t, err)
	raw, err := io.ReadAll(res.Body)
	res.Body.Close()
	require.NoError(t, err)
	require.Equal(t, 200, res.StatusCode, string(raw))
	id := gjson.GetBytes(raw, "id").Str
	require.Zero(t, uploads.Load())
	body := fmt.Sprintf(`{"model":"synthetic-model","input":[{"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_video_reference","execution":"server","file_id":%q}]}],"tools":[{"type":"video_read","execution":"server"}]}`, id)
	status, data := responsesIntegrationPost(t, gateway, "/v1/responses", body)
	require.Equal(t, 200, status, "uploads=%d reads=%d rounds=%d %s", uploads.Load(), reads.Load(), rounds.Load(), data)
	require.EqualValues(t, 1, uploads.Load())
	require.EqualValues(t, 2, reads.Load())
	require.EqualValues(t, 3, rounds.Load())
	require.EqualValues(t, 1, closed.Load())
	require.Equal(t, "finished", gjson.GetBytes(data, "output.2.content.0.text").Str)
	require.Equal(t, "synthetic-model", gjson.GetBytes(data, "model").Str)
	require.EqualValues(t, 36, gjson.GetBytes(data, "usage.total_tokens").Int())
	require.NotContains(t, string(data), "sediment://")
	require.Equal(t, 1, client.Request.Query().CountX(ctx))
	require.Equal(t, 3, client.RequestExecution.Query().CountX(ctx))
	require.Equal(t, 3, client.UsageLog.Query().CountX(ctx))
	var cost float64
	for _, row := range client.UsageLog.Query().AllX(ctx) {
		require.NotNil(t, row.TotalCost)
		require.InDelta(t, 2*10/1e6, *row.TotalCost, 1e-12)
		cost += *row.TotalCost
	}
	require.InDelta(t, 6*10/1e6, cost, 1e-12)
	require.InDelta(t, cost, gjson.GetBytes(data, "usage.cost").Float(), 1e-12)
	for _, field := range []string{`"stream":true`, `"background":true`, `"functions":[]`, `"tool_choice":"none"`} {
		status, _ := responsesIntegrationPost(t, gateway, "/v1/responses", "{"+field+","+body[1:])
		require.Equal(t, 400, status, field)
	}
	rejectFrame.Store(true)
	status, _ = responsesIntegrationPost(t, gateway, "/v1/responses", body)
	require.NotEqual(t, 200, status)
	require.Equal(t, 4, client.UsageLog.Query().CountX(ctx))
	require.EqualValues(t, 3, reads.Load())
	require.EqualValues(t, 2, closed.Load())
	rejectFrame.Store(false)
	key := client.APIKey.Query().OnlyX(ctx)
	state := budget.NewState()
	state.Policy.StartedAt = time.Now().Add(-time.Second)
	state.Policy.Rules = []budget.Rule{{Period: budget.Total, Mode: budget.Fixed, Limit: 3000}}
	account := client.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindKey), budgetaccount.OwnerIDEQ(key.ID)).OnlyX(ctx)
	account.Update().SetState(state).SaveX(ctx)
	postings := client.BudgetPosting.Query().CountX(ctx)
	status, data = responsesIntegrationPost(t, gateway, "/v1/responses", `{"max_output_tokens":2,`+body[1:])
	require.Equal(t, 429, status, string(data))
	require.Equal(t, "insufficient_budget", gjson.GetBytes(data, "error.code").Str)
	require.EqualValues(t, 5, rounds.Load())
	require.EqualValues(t, 4, reads.Load())
	require.Equal(t, 5, client.UsageLog.Query().CountX(ctx))
	require.Equal(t, postings+1, client.BudgetPosting.Query().CountX(ctx))
	require.Zero(t, client.BudgetAccount.GetX(ctx, account.ID).Reserved)
	require.EqualValues(t, 3, closed.Load())
	account.Update().SetState(budget.NewState()).SaveX(ctx)
	for i, quota := range []*objects.APIKeyQuota{
		{Requests: lo.ToPtr(int64(6))},
		{TotalTokens: lo.ToPtr(int64(7 * 12))},
	} {
		quota.Period.Type = objects.APIKeyQuotaPeriodTypeAllTime
		key.Update().SetProfiles(&objects.APIKeyProfiles{ActiveProfile: "limited", Profiles: []objects.APIKeyProfile{{Name: "limited", Quota: quota}}}).SaveX(ctx)
		status, data = responsesIntegrationPost(t, gateway, "/v1/responses", body)
		require.Equal(t, http.StatusForbidden, status, string(data))
		require.Equal(t, "quota_exceeded", gjson.GetBytes(data, "error.code").Str)
		require.EqualValues(t, 6+i, rounds.Load())
		require.EqualValues(t, 4, reads.Load())
		require.Equal(t, 6+i, client.UsageLog.Query().CountX(ctx))
		require.Zero(t, client.BudgetAccount.GetX(ctx, account.ID).Reserved)
	}
	key.Update().ClearProfiles().SaveX(ctx)
	require.NoError(t, h.SystemService.UpdateChannelSetting(ctx, biz.UpdateSystemChannelSettings{CodexVideoReadSuspended: lo.ToPtr(true)}))
	res, err = files.Client().Post(files.URL+"/v1/files", w.FormDataContentType(), &b)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 404, res.StatusCode)
	status, _ = responsesIntegrationPost(t, gateway, "/v1/responses", body)
	require.NotEqual(t, 200, status)
	require.EqualValues(t, 5, uploads.Load())
	require.EqualValues(t, 7, rounds.Load())
	for _, code := range []int{200, 404} {
		req, err := http.NewRequestWithContext(ctx, "DELETE", files.URL+"/v1/files/"+id, nil)
		require.NoError(t, err)
		deleted, err := files.Client().Do(req)
		require.NoError(t, err)
		deleted.Body.Close()
		require.Equal(t, code, deleted.StatusCode)
	}
}
