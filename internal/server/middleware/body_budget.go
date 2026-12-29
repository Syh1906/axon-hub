package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
)

// WithInferenceBody admits request bodies after authentication and before any
// trace hook inspects them.
func WithInferenceBody(payload *biz.RequestPayloadService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if payload == nil {
			c.Next()
			return
		}
		r := c.Request
		if r.Method == http.MethodGet && websocket.IsWebSocketUpgrade(r) {
			c.Request = r.WithContext(payload.BodyBudget.WithContext(r.Context()))
			c.Next()
			return
		}
		if r.Body == nil || r.Body == http.NoBody || r.Method == http.MethodGet {
			c.Next()
			return
		}
		encoding := r.Header.Get("Content-Encoding")
		peer := r.Header.Get(httpclient.PeerOffer) != "" || strings.EqualFold(encoding, httpclient.PeerEncoding)
		if !peer && payload.BodyBudget == nil {
			c.Next()
			return
		}
		if !peer && r.ContentLength >= 0 && r.ContentLength < httpclient.LargeBodyThreshold && encoding == "" {
			c.Next()
			return
		}
		lease, err := payload.BodyBudget.Admit(r.Context(), r.ContentLength)
		defer lease.Release()
		if err == nil && peer {
			err = payload.ReceiveDictionaries.Receive(r, c.Writer.Header(), biz.PeerDictionaryScope(r.Context()), lease)
		}
		if err == nil && lease != nil && (r.ContentLength < 0 || r.Header.Get("Content-Encoding") != "") {
			_, err = httpclient.InspectBudgetedBody(r, lease)
		}
		if err != nil {
			// Only POST inference routes consume the common body failure. DELETE
			// video handlers do not read a body and must not execute after a reject.
			if r.Method != http.MethodPost {
				if failure := RequestBodyResponse(c, err); failure != nil {
					c.AbortWithStatusJSON(failure.StatusCode, objects.ErrorResponse{Error: objects.Error{
						Type: http.StatusText(failure.StatusCode), Message: failure.Detail.Message,
					}})
				}
				return
			}
			c.Request = r.WithContext(httpclient.WithRequestBodyFailure(r.Context(), err))
		}
		c.Next()
	}
}
