package gemini

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

func TestOutboundTransformer_CachedTokensReported(t *testing.T) {
	tr, err := NewOutboundTransformer("https://generativelanguage.googleapis.com", "test-key")
	require.NoError(t, err)

	t.Run("explicit zero cachedContentTokenCount", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20000,"candidatesTokenCount":100,"totalTokenCount":20100,"cachedContentTokenCount":0}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.True(t, resp.Usage.CachedTokensReported)
	})

	t.Run("omitted cachedContentTokenCount", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20000,"candidatesTokenCount":100,"totalTokenCount":20100}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})

	t.Run("negative sentinel cachedContentTokenCount is not reported", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20000,"candidatesTokenCount":100,"totalTokenCount":20100,"cachedContentTokenCount":-1}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})

	t.Run("stream aggregation does not latch reported flag from superseded chunk", func(t *testing.T) {
		chunks := []*httpclient.StreamEvent{
			{Data: []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"a"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11,"cachedContentTokenCount":0}}`)},
			{Data: []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"b"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20000,"candidatesTokenCount":100,"totalTokenCount":20100}}`)},
		}
		_, meta, err := AggregateStreamChunks(t.Context(), chunks)
		require.NoError(t, err)
		require.NotNil(t, meta.Usage)
		require.False(t, meta.Usage.CachedTokensReported)
	})

	t.Run("StreamUsageTracker distinguishes explicit zero from omitted", func(t *testing.T) {
		var tracker1 StreamUsageTracker
		u1, done1 := tracker1.Observe(&httpclient.StreamEvent{
			Data: []byte(`{"candidates":[{"index":0,"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20000,"candidatesTokenCount":100,"totalTokenCount":20100,"cachedContentTokenCount":0}}`),
		})
		require.True(t, done1)
		require.NotNil(t, u1)
		require.True(t, u1.CachedTokensReported)

		var tracker2 StreamUsageTracker
		u2, done2 := tracker2.Observe(&httpclient.StreamEvent{
			Data: []byte(`{"candidates":[{"index":0,"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20000,"candidatesTokenCount":100,"totalTokenCount":20100}}`),
		})
		require.True(t, done2)
		require.NotNil(t, u2)
		require.False(t, u2.CachedTokensReported)
	})
}
