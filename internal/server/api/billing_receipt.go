package api

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// GetBillingReceipt handles GET /v1/billing/receipts/:correlation_id.
// It returns the read-only execution status and settled usage for a request
// created under the authenticated API key with the matching X-Billing-Transaction-Id.
func (handlers *OpenAIHandlers) GetBillingReceipt(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx := c.Request.Context()
	requestID, _ := contexts.GetRequestID(ctx)

	apiKey, ok := contexts.GetAPIKey(ctx)
	if !ok || apiKey == nil || apiKey.ID <= 0 {
		c.JSON(http.StatusUnauthorized, openai.OpenAIError{
			StatusCode: http.StatusUnauthorized,
			Detail: llm.ErrorDetail{
				Code:      "unauthorized",
				Message:   "API key authentication is required.",
				Type:      "authentication_error",
				RequestID: requestID,
			},
		})
		return
	}

	correlationID := strings.TrimSpace(c.Param("correlation_id"))
	if correlationID == "" || len(correlationID) > 128 {
		c.JSON(http.StatusBadRequest, openai.OpenAIError{
			StatusCode: http.StatusBadRequest,
			Detail: llm.ErrorDetail{
				Code:      "invalid_correlation_id",
				Message:   "correlation_id must be between 1 and 128 characters.",
				Type:      openAIErrorTypeInvalidRequest,
				Param:     "correlation_id",
				RequestID: requestID,
			},
		})
		return
	}

	receipt, err := handlers.RequestService.GetBillingReceiptByCorrelationID(ctx, apiKey.ID, correlationID)
	if err != nil {
		if ent.IsNotFound(err) {
			c.JSON(http.StatusNotFound, openai.OpenAIError{
				StatusCode: http.StatusNotFound,
				Detail: llm.ErrorDetail{
					Code:      "receipt_not_found",
					Message:   "No request found for this correlation_id.",
					Type:      "not_found_error",
					RequestID: requestID,
				},
			})
			return
		}
		handlers.writeOpenAIInternalError(c, requestID, err)
		return
	}

	c.JSON(http.StatusOK, receipt)
}
