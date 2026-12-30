package openai

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

func TestOutboundTransformer_CachedTokensReported(t *testing.T) {
	tr, err := NewOutboundTransformer("https://api.openai.com/v1", "test-key")
	require.NoError(t, err)

	t.Run("explicit zero cached_tokens in prompt_tokens_details", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20000,"completion_tokens":100,"total_tokens":20100,"prompt_tokens_details":{"cached_tokens":0}}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.True(t, resp.Usage.CachedTokensReported)
		require.Nil(t, resp.Usage.PromptTokensDetails)
	})

	t.Run("omitted prompt_tokens_details", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"chatcmpl-2","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20000,"completion_tokens":100,"total_tokens":20100}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
		require.Nil(t, resp.Usage.PromptTokensDetails)
	})

	t.Run("explicit null cached_tokens is not reported", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"chatcmpl-3","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20000,"prompt_tokens_details":{"cached_tokens":null}}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})

	t.Run("negative sentinel cached_tokens is not reported", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"chatcmpl-4","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20000,"prompt_tokens_details":{"cached_tokens":-1}}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})

	t.Run("unparsed input_tokens_details does not fabricate explicit zero on chat completions", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"chatcmpl-5","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20000,"completion_tokens":100,"total_tokens":20100,"input_tokens_details":{"cached_tokens":15000}}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})

	t.Run("stream aggregation does not latch reported flag from superseded chunk", func(t *testing.T) {
		chunks := []*httpclient.StreamEvent{
			{Data: []byte(`{"id":"chatcmpl-s1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}}`)},
			{Data: []byte(`{"id":"chatcmpl-s1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)},
			{Data: []byte(`{"id":"chatcmpl-s1","object":"chat.completion.chunk","model":"gpt-4o","choices":[],"usage":{"prompt_tokens":20000,"completion_tokens":100,"total_tokens":20100}}`)},
		}
		_, meta, err := tr.AggregateStreamChunks(t.Context(), nil, chunks)
		require.NoError(t, err)
		require.NotNil(t, meta.Usage)
		require.False(t, meta.Usage.CachedTokensReported)
	})
}
