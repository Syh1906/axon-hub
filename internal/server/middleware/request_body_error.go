package middleware

import (
	"context"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

type requestBodyCanceledKey struct{}

// RequestBodyResponse records the ingress failure and supplies sanitized detail
// to the endpoint's existing protocol transformer. A canceled upload has no
// response: the socket may already be gone, and 499 is not an HTTP response.
func RequestBodyResponse(c *gin.Context, err error) *llm.ResponseError {
	failure := httpclient.ClassifyRequestBodyError(c.Request.Context(), err)
	_ = c.Error(err)
	if failure.Canceled {
		ctx := context.WithValue(c.Request.Context(), requestBodyCanceledKey{}, failure)
		c.Request = c.Request.WithContext(ctx)
		c.Abort()
		return nil
	}
	errorType := "invalid_request_error"
	if failure.StatusCode >= 500 {
		errorType = "server_error"
	}
	return &llm.ResponseError{
		StatusCode: failure.StatusCode,
		Detail: llm.ErrorDetail{
			Type: errorType, Code: failure.Code, Message: failure.Message,
		},
	}
}
