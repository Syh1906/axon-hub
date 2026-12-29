package gql

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestWebSocketUpgradeRejectionGraphQL(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer db.Close()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	ctx = contexts.WithUser(ctx, &ent.User{ID: 1, IsOwner: true})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer upstream.Close()
	service := biz.NewChannelServiceForTest(db)
	defer service.Stop()
	row := db.Channel.Create().SetName("ws-rejected").SetType(channel.TypeOpenai).SetBaseURL(upstream.URL).SetStatus(channel.StatusEnabled).
		SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetSupportedModels([]string{"actual"}).SetDefaultTestModel("actual").
		SetSettings(&objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: "alias", To: "actual"}}}).SaveX(ctx)
	ch, err := service.GetChannel(ctx, row.ID)
	require.NoError(t, err)
	key := biz.WebSocketScope{ChannelID: row.ID, Profile: ch.WebSocketProfile(), Model: "actual", EndpointRef: "endpoint", CredentialRef: "credential"}
	executor := responses.NewWebSocketExecutor(nil)
	defer executor.Close()
	started := time.Now()
	_, err = executor.Do(ctx, &httpclient.Request{URL: upstream.URL, Body: []byte(`{"input":"hello"}`), ResponsesWebSocket: &httpclient.ResponsesWebSocketPolicy{
		Observe: func(o httpclient.WebSocketObservation) {
			service.RecordWebSocketObservation(key, "actual", upstream.URL, "fixture", "traffic", started, 1, o)
		},
	}})
	require.ErrorIs(t, err, httpclient.ErrRequestNotSent)

	tester := orchestrator.NewTestChannelOrchestrator(service, nil, nil, nil, nil, nil, 0)
	server := handler.NewDefaultServer(NewExecutableSchema(Config{Resolvers: &Resolver{client: db, channelService: service, TestChannelOrchestrator: tester}}))
	var id bytes.Buffer
	objects.GUID{Type: "Channel", ID: row.ID}.MarshalGQL(&id)
	body := []byte(`{"query":"query($id:ID!){channelWebSocketEvidence(channelID:$id,modelID:\"alias\"){state reason model statusCode}}","variables":{"id":` + id.String() + `}}`)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/admin/graphql", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	server.ServeHTTP(res, req)
	require.Equal(t, http.StatusOK, res.Code)
	require.JSONEq(t, `{"data":{"channelWebSocketEvidence":{"state":"unavailable","reason":"upgrade_rejected","model":"actual","statusCode":405}}}`, res.Body.String())
}
