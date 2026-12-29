package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestOpenAIHandlers_BillingReceiptEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer func() { _ = client.Close() }()

	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	sysSvc := biz.NewSystemService(biz.SystemServiceParams{
		CacheConfig: xcache.Config{Mode: xcache.ModeMemory},
		Ent:         client,
	})
	dsSvc := biz.NewDataStorageService(biz.DataStorageServiceParams{
		SystemService: sysSvc,
		CacheConfig:   xcache.Config{Mode: xcache.ModeMemory},
		Client:        client,
	})
	payloadSvc := biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir()})
	reqSvc := biz.NewRequestService(client, xcache.Config{Mode: xcache.ModeMemory}, sysSvc, nil, dsSvc, nil, payloadSvc)
	handlers := &OpenAIHandlers{RequestService: reqSvc, SystemService: sysSvc}

	project := client.Project.Create().SetName("api-receipt-proj").SetDescription("test").SaveX(ctx)
	keyA := client.APIKey.Create().SetProjectID(project.ID).SetName("api-key-a").SetKey("ah-api-key-a").SaveX(ctx)
	keyB := client.APIKey.Create().SetProjectID(project.ID).SetName("api-key-b").SetKey("ah-api-key-b").SaveX(ctx)

	reqCtxA := contexts.WithAPIKey(contexts.WithProjectID(ctx, project.ID), keyA)
	reqEnt, err := reqSvc.CreateRequest(reqCtxA, &llm.Request{Model: "pilot-model"}, &httpclient.Request{
		Method:  http.MethodPost,
		Headers: http.Header{biz.BillingTransactionIDHeader: {"tx-http-1"}},
		Body:    []byte(`{"model":"pilot-model"}`),
	}, llm.APIFormatOpenAIChatCompletion)
	require.NoError(t, err)
	ex := client.RequestExecution.Create().SetRequestID(reqEnt.ID).SetProjectID(project.ID).SetChannelID(1).
		SetModelID("pilot-model").SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).SaveX(ctx)
	client.Request.UpdateOneID(reqEnt.ID).SetStatus(request.StatusCompleted).SetResultExecutionID(ex.ID).
		SetChannelID(1).SetClientStatusCode(http.StatusOK).ExecX(ctx)
	client.UsageLog.Create().
		SetProjectID(project.ID).
		SetRequestID(reqEnt.ID).
		SetExecutionID(ex.ID).
		SetChannelID(1).
		SetAPIKeyID(keyA.ID).
		SetModelID("pilot-model").
		SetPromptTokens(40).
		SetCompletionTokens(15).
		SetTotalTokens(55).
		SaveX(ctx)

	router := gin.New()
	router.GET("/v1/billing/receipts/:correlation_id", func(c *gin.Context) {
		switch c.GetHeader("X-Test-Key") {
		case "a":
			c.Request = c.Request.WithContext(contexts.WithAPIKey(ent.NewContext(c.Request.Context(), client), keyA))
		case "b":
			c.Request = c.Request.WithContext(contexts.WithAPIKey(ent.NewContext(c.Request.Context(), client), keyB))
		default:
			c.Request = c.Request.WithContext(ent.NewContext(c.Request.Context(), client))
		}
		handlers.GetBillingReceipt(c)
	})

	// 1. Missing API key returns 401.
	w1 := httptest.NewRecorder()
	router.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/v1/billing/receipts/tx-http-1", nil))
	require.Equal(t, http.StatusUnauthorized, w1.Code)

	// 2. Owner key reads completed receipt with actual usage.
	w2 := httptest.NewRecorder()
	r2 := httptest.NewRequest(http.MethodGet, "/v1/billing/receipts/tx-http-1", nil)
	r2.Header.Set("X-Test-Key", "a")
	router.ServeHTTP(w2, r2)
	require.Equal(t, http.StatusOK, w2.Code)
	var receipt biz.BillingReceipt
	require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &receipt))
	require.Equal(t, "tx-http-1", receipt.CorrelationID)
	require.Equal(t, "completed", receipt.Status)
	require.True(t, receipt.Confirmed)
	require.Equal(t, "actual", receipt.UsageSource)
	require.NotNil(t, receipt.Usage)
	require.EqualValues(t, 40, receipt.Usage.PromptTokens)
	require.EqualValues(t, 15, receipt.Usage.CompletionTokens)

	// 3. Different key cannot read keyA's receipt (404).
	w3 := httptest.NewRecorder()
	r3 := httptest.NewRequest(http.MethodGet, "/v1/billing/receipts/tx-http-1", nil)
	r3.Header.Set("X-Test-Key", "b")
	router.ServeHTTP(w3, r3)
	require.Equal(t, http.StatusNotFound, w3.Code)
}

func TestModelDeliverableProtocols_IncludesProtocolsEndpointsAndPricing(t *testing.T) {
	inPrice := decimal.RequireFromString("0.5")
	outPrice := decimal.RequireFromString("1.5")
	chChat := &ent.Channel{
		ID:              1,
		Name:            "native-chat",
		Type:            channel.TypeOpenai,
		Status:          channel.StatusEnabled,
		SupportedModels: []string{"pilot-model"},
		Settings: &objects.ChannelSettings{
			DisabledEndpoints: []string{
				string(llm.APIFormatOpenAIResponse),
				string(llm.APIFormatOpenAIResponseWebSocket),
			},
			ProtocolPolicy: &objects.ChannelProtocolPolicy{SameProtocolOnly: true},
		},
	}
	chResp := &ent.Channel{
		ID:              2,
		Name:            "native-responses",
		Type:            channel.TypeOpenaiResponses,
		Status:          channel.StatusEnabled,
		SupportedModels: []string{"pilot-model"},
		Settings: &objects.ChannelSettings{
			ProtocolPolicy: &objects.ChannelProtocolPolicy{SameProtocolOnly: true},
		},
	}

	m := &ent.Model{
		ID:        1,
		ModelID:   "pilot-model",
		Name:      "Pilot Model",
		Developer: "pilot",
		Type:      model.TypeChat,
		Status:    model.StatusEnabled,
		ModelCard: &objects.ModelCard{
			Limit: objects.ModelCardLimit{Context: 128000, Output: 8192},
			Price: &objects.ModelPrice{
				Items: []objects.ModelPriceItem{
					{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &inPrice}},
					{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &outPrice}},
				},
			},
		},
	}
	facade := biz.ModelFacade{
		ID:              "pilot-model",
		TargetID:        "pilot-model",
		OwnedBy:         "pilot",
		ConfiguredModel: m,
		Connections: []*biz.ModelChannelConnection{
			{Channel: chChat, Models: []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "pilot-model"}}},
			{Channel: chResp, Models: []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "pilot-model"}}},
		},
	}

	extended := convertModelToOpenAIExtended(context.Background(), facade, openAIModelSelection{
		fields: map[string]bool{"protocols": true, "pricing": true},
	})
	require.Equal(t, []string{"chat_completions", "responses"}, extended.SupportedProtocols)
	require.Equal(t, []string{"/v1/chat/completions", "/v1/responses"}, extended.SupportedEndpoints)
	require.Empty(t, extended.ConditionalProtocols)
	require.NotNil(t, extended.Pricing)
	require.Equal(t, "per_1m_tokens", extended.Pricing.Unit)
	require.Equal(t, "USD", extended.Pricing.Currency)
	require.NotNil(t, extended.Pricing.Input)
	require.InDelta(t, 0.5, *extended.Pricing.Input, 1e-9)
	require.InDelta(t, 1.5, extended.Pricing.Output, 1e-9)
}

func TestListModelsCrossProtocolDiscovery(t *testing.T) {
	db, channels, system, router, ctx := setupOpenAIRetrieveTest(t)
	addChannel := func(kind channel.Type, ids []string, restrict string) *ent.Channel {
		t.Helper()
		return db.Channel.Create().SetName(string(kind)).SetType(kind).
			SetBaseURL("https://example.invalid").SetCredentials(objects.ChannelCredentials{}).
			SetSupportedModels(ids).SetDefaultTestModel(ids[0]).SetStatus(channel.StatusEnabled).
			SetSettings(&objects.ChannelSettings{
				ProtocolPolicy:   &objects.ChannelProtocolPolicy{SameProtocolOnly: true},
				TransformOptions: objects.TransformOptions{ReasoningEffortMapping: []llm.ReasoningEffortMapping{{From: restrict, To: "unlisted"}}},
			}).SaveX(ctx)
	}
	messages := addChannel(channel.TypeAnthropic, []string{"messages-only", "mixed"}, "high")
	gemini := addChannel(channel.TypeGemini, []string{"gemini-only"}, "high")
	openai := addChannel(channel.TypeOpenai, []string{"mixed"}, "medium")
	// SameProtocolOnly excludes the Ollama outbound for all four client protocols.
	excluded := addChannel(channel.TypeOllama, []string{"mixed"}, "low")
	channels.SetEnabledChannelsForTest([]*biz.Channel{{Channel: messages}, {Channel: gemini}, {Channel: openai}, {Channel: excluded}})

	price := decimal.RequireFromString("0.5")
	addModel := func(id string, sources ...*ent.Channel) *ent.Model {
		t.Helper()
		settings := &objects.ModelSettings{}
		for _, ch := range sources {
			settings.Associations = append(settings.Associations, &objects.ModelAssociation{
				Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: ch.ID, ModelID: id},
			})
		}
		return db.Model.Create().SetDeveloper("fixture").SetName(id).SetModelID(id).SetType(model.TypeChat).
			SetGroup("chat").SetIcon("test").SetStatus(model.StatusEnabled).SetSettings(settings).
			SetModelCard(&objects.ModelCard{
				Modalities:       objects.ModelCardModalities{Input: []string{"text", "image"}},
				Reasoning:        objects.ModelCardReasoning{Supported: true},
				ReasoningEfforts: []string{"low", "medium", "high"},
				Limit:            objects.ModelCardLimit{Context: 1000, Output: 100},
				Price: &objects.ModelPrice{Items: []objects.ModelPriceItem{
					{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &price}},
				}},
			}).SaveX(ctx)
	}
	addModel("messages-only", messages)
	geminiModel := addModel("gemini-only", gemini)
	addModel("mixed", openai, messages, excluded)

	get := func(query string) map[string]OpenAIModel {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models"+query, nil))
		require.Equal(t, http.StatusOK, w.Code)
		var list struct{ Data []OpenAIModel }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
		require.Len(t, list.Data, 3, query)
		rows := make(map[string]OpenAIModel)
		for _, row := range list.Data {
			rows[row.ID] = row
		}
		return rows
	}
	const fields = "context_length,max_output_tokens,input_modalities,reasoning,supported_reasoning_levels,capabilities,modalities"
	for _, tc := range []struct{ query, wantName string }{
		{"?include_protocols=1", ""},
		{"?include_protocols=1&include=" + fields, ""},
		{"?include_protocols=true&include=all", "gemini-only"},
	} {
		rows := get(tc.query)
		require.Equal(t, tc.wantName, rows["gemini-only"].Name, tc.query)
		require.Equal(t, []string{"messages"}, rows["messages-only"].SupportedProtocols)
		require.Equal(t, []string{"gemini"}, rows["gemini-only"].SupportedProtocols)
		require.Contains(t, rows["mixed"].SupportedProtocols, "messages")
		require.Contains(t, rows["mixed"].SupportedProtocols, "chat_completions")
		for _, row := range rows {
			require.Equal(t, []string{"text", "image"}, row.InputModalities, row.ID)
			require.NotNil(t, row.Reasoning, row.ID)
			require.True(t, *row.Reasoning, row.ID)
			require.Equal(t, 1000, row.ContextLength)
		}
		require.Equal(t, []string{"low", "medium"}, rows["messages-only"].SupportedReasoningLevels)
		require.Equal(t, []string{"low", "medium"}, rows["gemini-only"].SupportedReasoningLevels)
		require.Equal(t, []string{"low"}, rows["mixed"].SupportedReasoningLevels)
	}
	row := get("?include_protocols=1&include=reasoning")["messages-only"]
	require.Equal(t, []string{"messages"}, row.SupportedProtocols)
	require.NotNil(t, row.Reasoning)
	require.True(t, *row.Reasoning)
	require.NotNil(t, row.Pricing)
	require.NotNil(t, row.Pricing.Input)
	require.Equal(t, 0.5, *row.Pricing.Input)
	require.Nil(t, row.InputModalities)
	require.Nil(t, row.SupportedReasoningLevels)
	require.Zero(t, row.ContextLength)
	require.Nil(t, row.Capabilities)
	require.Nil(t, row.Modalities)

	for _, query := range []string{"", "?include=all", "?include=protocols," + fields} {
		rows := get(query)
		for _, id := range []string{"messages-only", "gemini-only"} {
			require.Nil(t, rows[id].InputModalities, query)
			require.Nil(t, rows[id].Reasoning, query)
			require.Nil(t, rows[id].SupportedReasoningLevels, query)
		}
		require.Equal(t, []string{"low", "high"}, rows["mixed"].SupportedReasoningLevels, query)
	}
	for _, id := range []string{"messages-only", "gemini-only", "mixed"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models/"+id+"?include=all&include_protocols=1", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var detail OpenAIModel
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detail))
		require.Equal(t, id, detail.Name)
		if id == "mixed" {
			require.Equal(t, []string{"low", "high"}, detail.SupportedReasoningLevels)
		} else {
			require.Nil(t, detail.InputModalities)
			require.Nil(t, detail.Reasoning)
			require.Nil(t, detail.SupportedReasoningLevels)
		}
	}
	require.NoError(t, system.SetModelSettings(ctx, biz.SystemModelSettings{DefaultModelAPIIncludeAll: true}))
	full := get("?include_protocols=1")["gemini-only"]
	require.Equal(t, "gemini-only", full.Name)
	require.Equal(t, []string{"low", "medium"}, full.SupportedReasoningLevels)
	require.Nil(t, get("")["gemini-only"].Reasoning)

	geminiModel.Settings.Associations[0].When = &objects.ModelAssociationWhen{
		Enabled:   true,
		Condition: &objects.Condition{Type: objects.ConditionTypeCondition, Field: "stream", Operator: "eq", Value: true},
	}
	db.Model.UpdateOne(geminiModel).SetSettings(geminiModel.Settings).ExecX(ctx)
	conditional := get("?include_protocols=1")["gemini-only"]
	require.Empty(t, conditional.SupportedProtocols)
	require.Equal(t, []string{"gemini"}, conditional.ConditionalProtocols)
	require.Equal(t, []string{"text", "image"}, conditional.InputModalities)
	require.NotNil(t, conditional.Reasoning)
	require.True(t, *conditional.Reasoning)
	require.Equal(t, []string{"low", "medium"}, conditional.SupportedReasoningLevels)
}

func TestListModelsPublishesOnlyPublicProtocolConditions(t *testing.T) {
	db, channels, _, router, ctx := setupOpenAIRetrieveTest(t)
	ch := db.Channel.Create().SetName("test").SetType(channel.TypeOpenai).
		SetBaseURL("https://example.invalid/v1").SetCredentials(objects.ChannelCredentials{}).
		SetSupportedModels([]string{"chat"}).SetDefaultTestModel("chat").SetStatus(channel.StatusEnabled).
		SetSettings(&objects.ChannelSettings{ProtocolPolicy: &objects.ChannelProtocolPolicy{SameProtocolOnly: true}}).
		SaveX(ctx)
	channels.SetEnabledChannelsForTest([]*biz.Channel{{Channel: ch}})
	stream := objects.Condition{Type: objects.ConditionTypeCondition, Field: "stream", Operator: "eq", Value: true}
	configure := func(condition objects.Condition) *objects.ModelSettings {
		return &objects.ModelSettings{Associations: []*objects.ModelAssociation{{
			Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: ch.ID, ModelID: "chat"},
			When: &objects.ModelAssociationWhen{Enabled: true, Condition: &condition},
		}}}
	}
	m := db.Model.Create().SetDeveloper("fixture").SetName("Chat").SetModelID("chat").SetType(model.TypeChat).
		SetGroup("pilot").SetIcon("test").
		SetModelCard(&objects.ModelCard{
			Limit:      objects.ModelCardLimit{Context: 1000, Output: 100},
			Modalities: objects.ModelCardModalities{Input: []string{"text"}},
		}).
		SetStatus(model.StatusEnabled).SetSettings(configure(stream)).SaveX(ctx)
	get := func() OpenAIModel {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models?include=all&include_protocols=1", nil))
		require.Equal(t, http.StatusOK, w.Code)
		require.NotContains(t, w.Body.String(), "internal-test-rule")
		var list struct{ Data []OpenAIModel }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
		require.Len(t, list.Data, 1)
		row := list.Data[0]
		require.Equal(t, "Chat", row.Name)
		require.Equal(t, []string{"text"}, row.InputModalities)
		require.Contains(t, row.ConditionalProtocols, "chat_completions")
		require.NotContains(t, row.SupportedProtocols, "chat_completions")
		return row
	}
	require.Equal(t, []objects.Condition{stream}, get().ProtocolConditions["chat_completions"])
	private := objects.Condition{Type: objects.ConditionTypeGroup, Logic: "and", Conditions: []objects.Condition{
		stream, {Type: objects.ConditionTypeCondition, Field: "request_header.x-test", Operator: "eq", Value: "internal-test-rule"},
	}}
	db.Model.UpdateOne(m).SetSettings(configure(private)).ExecX(ctx)
	require.Empty(t, get().ProtocolConditions)
}

func TestListModelsChatProtocolsSkipNonChatCards(t *testing.T) {
	db, channels, _, router, ctx := setupOpenAIRetrieveTest(t)
	ch := db.Channel.Create().SetName("mixed").SetType(channel.TypeOpenai).
		SetBaseURL("https://example.invalid/v1").SetCredentials(objects.ChannelCredentials{}).
		SetSupportedModels([]string{"chat", "embedding", "image_generation"}).SetDefaultTestModel("chat").
		SetStatus(channel.StatusEnabled).SaveX(ctx)
	channels.SetEnabledChannelsForTest([]*biz.Channel{{Channel: ch}})
	for _, kind := range []model.Type{model.TypeChat, model.TypeEmbedding, model.TypeImageGeneration} {
		id := kind.String()
		db.Model.Create().SetDeveloper("fixture").SetName(id).SetModelID(id).SetType(kind).
			SetGroup("mixed").SetIcon("test").SetModelCard(&objects.ModelCard{}).
			SetStatus(model.StatusEnabled).SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{
			Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: ch.ID, ModelID: id},
		}}}).SaveX(ctx)
	}
	get := func(path string) []OpenAIModel {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, w.Code)
		var list struct{ Data []OpenAIModel }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
		return list.Data
	}
	rows := get("/v1/models?include_protocols=1")
	require.Len(t, rows, 1)
	require.Equal(t, "chat", rows[0].ID)
	require.Contains(t, rows[0].SupportedProtocols, "chat_completions")
	require.Len(t, get("/v1/models"), 3)
	extended := get("/v1/models?include=all")
	require.Len(t, extended, 3)
	for _, row := range extended {
		if row.Type != "chat" {
			require.Empty(t, row.SupportedProtocols)
			require.Empty(t, row.ConditionalProtocols)
		}
	}
}
