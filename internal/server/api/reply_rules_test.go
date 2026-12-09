package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/pkg/replyrule"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestReplyRuleErrorAtClientBoundary(t *testing.T) {
	action := replyrule.Action{Kind: "error", Status: 502, Code: "upstream_reply_rejected", Message: "Service unavailable"}
	ruled := &orchestrator.ReplyRuleError{Action: action, Original: &httpclient.Error{StatusCode: 403, Body: []byte(`{"error":{"message":"provider-only detail"}}`)}}
	var failure error = &llm.ResponseError{StatusCode: action.Status, Detail: llm.ErrorDetail{Message: action.Message, Code: action.Code}, Cause: ruled}
	for _, tc := range []struct {
		name  string
		write func(*gin.Context, streams.Stream[*httpclient.StreamEvent])
	}{
		{"gemini-array", WriteGeminiStream}, {"gemini-sse", writeGeminiSSEStream}, {"sse", WriteSSEStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			stream := streams.MapErr(streams.SliceStream([]int{0, 1}), func(i int) (*httpclient.StreamEvent, error) {
				if i > 0 {
					return nil, failure
				}
				return &httpclient.StreamEvent{Data: []byte(`{"candidates":[{"content":{"parts":[{"text":"previous"}]}}]}`)}, nil
			})
			tc.write(c, stream)
			require.Equal(t, 200, rec.Code)
			require.Contains(t, rec.Body.String(), "previous")
			require.Contains(t, rec.Body.String(), action.Message)
			require.NotContains(t, rec.Body.String(), "provider-only detail")
			if tc.name == "gemini-sse" {
				require.Contains(t, rec.Body.String(), `"code":502`)
			}
			if tc.name == "gemini-array" {
				var events []json.RawMessage
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &events))
				require.Len(t, events, 2)
				require.Contains(t, string(events[1]), `"code":502`)
			}
			t.Run("custom final JSON", func(t *testing.T) {
				body := json.RawMessage(`{"error":{"message":"maintenance","code":"scheduled"}}`)
				custom := &orchestrator.ReplyRuleError{Action: replyrule.Action{Kind: "error", Status: 503, Message: "fallback", Body: body}}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
				stream := streams.MapErr(streams.SliceStream([]int{0, 1}), func(i int) (*httpclient.StreamEvent, error) {
					if i == 1 {
						return nil, &llm.ResponseError{StatusCode: 503, Detail: llm.ErrorDetail{Message: "fallback"}, Cause: custom}
					}
					return &httpclient.StreamEvent{Data: []byte(`{"candidates":[{"content":{"parts":[{"text":"previous"}]}}]}`)}, nil
				})
				tc.write(c, stream)
				require.Equal(t, 200, rec.Code)
				require.Contains(t, rec.Body.String(), "previous")
				require.Contains(t, rec.Body.String(), string(body))
				require.NotContains(t, rec.Body.String(), "fallback")
			})
		})
	}
	ruled.Action.Body = json.RawMessage(`{"error":{"code":"provider_unavailable","message":"Unavailable"}}`)
	res := transformOrchestratorError(t.Context(), fmt.Errorf("upstream request: %w", failure), nil)
	require.Equal(t, 502, res.StatusCode)
	require.JSONEq(t, string(ruled.Action.Body), string(res.Body))
}
