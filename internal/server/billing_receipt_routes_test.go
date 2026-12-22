package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestBillingReceiptRoutesRequireExplicitKey(t *testing.T) {
	h := newCodexRouteHarness(t)
	auth := biz.NewAuthService(biz.AuthServiceParams{Ent: h.db, SystemService: h.system, APIKeyService: h.keys, AllowNoAuth: true})
	h.openAI.RequestService = h.requests
	registerBillingReceiptRoutes(&Server{Engine: h.router, Config: Config{RequestTimeout: time.Second}}, h.openAI, Services{AuthService: auth, SystemService: h.system})

	const path = "/v1/billing/receipts/tx_lookup"
	for _, key := range []string{"", "invalid", biz.NoAuthAPIKeyValue} {
		require.Equal(t, http.StatusUnauthorized, h.request(http.MethodGet, path, key).Code)
	}
	require.Equal(t, http.StatusNotFound, h.request(http.MethodGet, path, h.key.Key).Code)
	h.db.Request.Create().SetProjectID(h.key.ProjectID).SetAPIKeyID(h.key.ID).SetModelID("pilot").
		SetCorrelationID("tx_lookup").SetStatus(request.StatusProcessing).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(h.ctx)
	result := h.request(http.MethodGet, path, h.key.Key)
	require.Equal(t, http.StatusOK, result.Code)
	require.Contains(t, result.Body.String(), `"confirmed":false`)
	require.Equal(t, 1, h.db.Request.Query().CountX(h.ctx))
}
