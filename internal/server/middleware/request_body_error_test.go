package middleware

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestRequestBodyCancellationDoesNotWriteResponse(t *testing.T) {
	for _, stage := range []httpclient.RequestBodyStage{httpclient.RequestBodyRead, httpclient.RequestBodyAdmission} {
		t.Run(string(stage), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
			cause := &httpclient.RequestBodyError{Stage: stage, Cause: context.Canceled}
			require.Nil(t, RequestBodyResponse(c, cause))
			require.False(t, c.Writer.Written(), "a canceled upload must not write 499 or a JSON body")
			require.True(t, c.IsAborted())
			failure, ok := c.Request.Context().Value(requestBodyCanceledKey{}).(httpclient.RequestBodyFailure)
			require.True(t, ok)
			require.True(t, failure.Canceled)
			require.Equal(t, stage, failure.Stage)
			require.ErrorIs(t, c.Errors.Last().Err, context.Canceled)
		})
	}
}

func TestAccessLogOnlyDowngradesIngressCancellation(t *testing.T) {
	logger := log.GetGlobalLogger()
	original := *logger
	t.Cleanup(func() { *logger = original })
	var captured [][]log.Field
	install := func(level zapcore.Level) {
		logger.SetLevel(level)
		logger.AddHook(log.HookFunc(func(ctx context.Context, msg string, fields ...log.Field) []log.Field {
			if msg == "[ACCESS]" {
				captured = append(captured, fields)
			}
			return fields
		}))
	}
	run := func(ingress bool) {
		router := gin.New()
		router.Use(AccessLog())
		router.POST("/", func(c *gin.Context) {
			if ingress {
				RequestBodyResponse(c, &httpclient.RequestBodyError{Stage: httpclient.RequestBodyRead, Cause: context.Canceled})
				return
			}
			_ = c.Error(context.Canceled)
			c.Status(http.StatusBadGateway)
		})
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
	}
	install(zapcore.InfoLevel)
	run(true)
	require.Len(t, captured, 1, "default status 200 must not hide canceled ingress")
	fields := make(map[string]log.Field)
	for _, field := range captured[0] {
		fields[field.Key] = field
	}
	require.Equal(t, "request_body_canceled", fields["request_body_error"].String)
	require.Equal(t, "read", fields["request_body_stage"].String)
	require.EqualValues(t, 1, fields["request_body_canceled"].Integer)
	captured = nil
	install(zapcore.ErrorLevel)
	run(true)
	require.Empty(t, captured, "ingress cancellation must not be logged at Error")
	run(false)
	require.Len(t, captured, 1, "upstream cancellation must retain Error logging")
}

func TestRequestBodyResponseSanitizesIncompleteAndInternalErrors(t *testing.T) {
	for _, tt := range []struct {
		cause  error
		status int
		code   string
	}{
		{io.ErrUnexpectedEOF, http.StatusBadRequest, "request_body_incomplete"},
		{errors.New("private internal detail"), http.StatusInternalServerError, "request_body_internal_error"},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader("private body"))
		cause := &httpclient.RequestBodyError{Stage: httpclient.RequestBodyRead, Cause: tt.cause}
		failure := RequestBodyResponse(c, cause)
		require.Equal(t, tt.status, failure.StatusCode)
		require.Equal(t, tt.code, failure.Detail.Code)
		require.NotContains(t, failure.Detail.Message, "private")
		require.ErrorIs(t, c.Errors.Last().Err, tt.cause)
		require.Nil(t, c.Request.Context().Value(requestBodyCanceledKey{}))
	}
}
