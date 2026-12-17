package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestAnthropicDiscoveryAllRespectsExplicitPagination(t *testing.T) {
	client, channels, system, router, ctx := setupOpenAIRetrieveTest(t)
	ids := make([]string, 31)
	for i := range ids {
		ids[i] = fmt.Sprintf("chat-%02d", i)
	}
	ch := client.Channel.Create().SetType("openai").SetName("dynamic").SetBaseURL("https://example.com/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "test"}).SetSupportedModels(ids).SetDefaultTestModel(ids[0]).SetStatus("enabled").SaveX(ctx)
	channels.SetEnabledChannelsForTest([]*biz.Channel{{Channel: ch}})
	client.Model.Create().SetDeveloper("openai").SetModelID("^chat-.*$").SetMatchType(objects.ModelMatchRegex).
		SetPublicModelIds(ids).SetName("Chat").SetIcon("openai").SetGroup("chat").SetModelCard(&objects.ModelCard{}).SetStatus(model.StatusEnabled).
		SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{Type: "channel_request", ChannelRequest: &objects.ChannelRequestAssociation{ChannelID: ch.ID}}}}).SaveX(ctx)
	handler := &AnthropicHandlers{ModelService: biz.NewModelService(biz.ModelServiceParams{Ent: client, ChannelService: channels, SystemService: system})}
	router.GET("/anthropic/v1/models", handler.ListModels)
	for _, tc := range []struct {
		query, header string
		count         int
		more          bool
	}{
		{"", "", 20, true},
		{"", "all", 31, false},
		{"?limit=3", "all", 3, true},
		{"?after_id=chat-00", "all", 20, true},
		{"?before_id=chat-30", "all", 20, true},
	} {
		req := httptest.NewRequest(http.MethodGet, "/anthropic/v1/models"+tc.query, nil)
		req.Header.Set("X-AxonHub-Model-List", tc.header)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		var page struct {
			Data    []AnthropicModel `json:"data"`
			HasMore bool             `json:"has_more"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		require.Len(t, page.Data, tc.count, tc.query)
		require.Equal(t, tc.more, page.HasMore, tc.query)
	}
}

func TestPublicModelAPIsPublishConcreteRuleIDs(t *testing.T) {
	client, channelService, system, router, ctx := setupOpenAIRetrieveTest(t)
	ch := client.Channel.Create().SetType("openai").SetName("dynamic").SetBaseURL("https://example.com/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "test"}).SetSupportedModels([]string{"old"}).SetDefaultTestModel("old").SetStatus("enabled").SaveX(ctx)
	channelService.SetEnabledChannelsForTest([]*biz.Channel{{Channel: ch}})
	rule := client.Model.Create().SetDeveloper("openai").SetModelID("^gpt-.*-luna$").SetMatchType(objects.ModelMatchRegex).
		SetPublicModelIds([]string{"gpt-6-luna", "gpt-6.1-luna"}).SetName("Luna family").SetIcon("openai").SetGroup("gpt").
		SetModelCard(&objects.ModelCard{Limit: objects.ModelCardLimit{Context: 12345}}).SetStatus(model.StatusEnabled).
		SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{Type: "channel_request", ChannelRequest: &objects.ChannelRequestAssociation{ChannelID: ch.ID}}}}).SaveX(ctx)
	service := biz.NewModelService(biz.ModelServiceParams{Ent: client, ChannelService: channelService, SystemService: system})
	anthropic := &AnthropicHandlers{ModelService: service}
	gemini := &GeminiHandlers{ModelService: service}
	router.GET("/anthropic/models", anthropic.ListModels)
	router.GET("/gemini/models", gemini.ListModels)
	for _, tc := range []struct {
		path, list, field string
		want              []string
	}{
		{"/v1/models", "data", "id", []string{"gpt-6-luna", "gpt-6.1-luna"}},
		{"/v1/models?include=all", "data", "id", []string{"gpt-6-luna", "gpt-6.1-luna"}},
		{"/anthropic/models", "data", "id", []string{"gpt-6-luna", "gpt-6.1-luna"}},
		{"/gemini/models", "models", "name", []string{"models/gpt-6-luna", "models/gpt-6.1-luna"}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.path, nil))
			require.Equal(t, http.StatusOK, response.Code)
			var body map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			var items []map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(body[tc.list], &items))
			var ids []string
			for _, item := range items {
				var id string
				require.NoError(t, json.Unmarshal(item[tc.field], &id))
				ids = append(ids, id)
			}
			require.ElementsMatch(t, tc.want, ids)
		})
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/models/gpt-6.1-luna?include=all", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var details OpenAIModel
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &details))
	require.Equal(t, "gpt-6.1-luna", details.ID)
	require.Equal(t, "Luna family", details.Name)
	require.Equal(t, 12345, details.ContextLength)
	client.Model.UpdateOne(rule).SetPublicModelIds([]string{}).SaveX(ctx)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/models/gpt-6.1-luna", nil))
	require.Equal(t, http.StatusNotFound, response.Code)
	_, err := service.ResolveModel(ctx, "gpt-6.1-luna")
	require.NoError(t, err)
}
