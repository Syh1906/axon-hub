package openrouter

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

func TestOutboundTransformer_CachedTokensReported(t *testing.T) {
	tr, err := NewOutboundTransformer("https://openrouter.ai/api/v1", "test-key")
	require.NoError(t, err)

	t.Run("explicit zero cached_tokens", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"gen-1","object":"chat.completion","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":15604,"completion_tokens":50,"total_tokens":15654,"prompt_tokens_details":{"cached_tokens":0}}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.True(t, resp.Usage.CachedTokensReported)
	})

	t.Run("omitted prompt_tokens_details", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"gen-2","object":"chat.completion","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":15604,"completion_tokens":50,"total_tokens":15654}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})
}
