package anthropic

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestOutboundTransformer_CachedTokensReported(t *testing.T) {
	tr, err := NewOutboundTransformer("https://api.anthropic.com", "test-key")
	require.NoError(t, err)

	t.Run("explicit zero cache_read_input_tokens", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":20000,"output_tokens":100,"cache_read_input_tokens":0}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.True(t, resp.Usage.CachedTokensReported)
	})

	t.Run("omitted cache_read_input_tokens", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"msg_2","type":"message","role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":20000,"output_tokens":100}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})

	t.Run("cache_creation_input_tokens alone without cache_read_input_tokens is not reported", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"msg_3","type":"message","role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5000,"cache_creation_input_tokens":15000,"output_tokens":100}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})

	t.Run("cached_tokens alias ignored when cache_creation_input_tokens is positive", func(t *testing.T) {
		require.False(t, DetectCachedTokensReported([]byte(`{"usage":{"input_tokens":5000,"cache_creation_input_tokens":15000,"cached_tokens":0}}`), "usage"))
		require.True(t, DetectCachedTokensReported([]byte(`{"usage":{"input_tokens":5000,"cached_tokens":0}}`), "usage"))
		require.False(t, DetectCachedTokensReported([]byte(`{"usage":{"input_tokens":5000,"cache_read_input_tokens":-1}}`), "usage"))
	})

	t.Run("stream merge preserves message_start cache read when message_delta only reports write cache", func(t *testing.T) {
		evStream := streams.SliceStream([]*httpclient.StreamEvent{
			{
				Type: "message_start",
				Data: []byte(`{"type":"message_start","message":{"id":"msg_s1","type":"message","role":"assistant","model":"claude-sonnet-4","usage":{"input_tokens":5000,"cache_read_input_tokens":15000,"output_tokens":0}}}`),
			},
			{
				Type: "message_delta",
				Data: []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":100,"cache_creation_input_tokens":500}}`),
			},
			{
				Type: "message_stop",
				Data: []byte(`{"type":"message_stop"}`),
			},
		})
		outStream, err := tr.TransformStream(t.Context(), nil, evStream)
		require.NoError(t, err)
		var lastUsage *llm.Usage
		for outStream.Next() {
			chunk := outStream.Current()
			if chunk != nil && chunk.Usage != nil {
				lastUsage = chunk.Usage
			}
		}
		require.NoError(t, outStream.Err())
		require.NotNil(t, lastUsage)
		require.True(t, lastUsage.CachedTokensReported)
		require.Equal(t, int64(20500), lastUsage.PromptTokens)
		require.Equal(t, int64(100), lastUsage.CompletionTokens)
		require.Equal(t, int64(20600), lastUsage.TotalTokens)
		require.NotNil(t, lastUsage.PromptTokensDetails)
		require.Equal(t, int64(15000), lastUsage.PromptTokensDetails.CachedTokens)
		require.Equal(t, int64(500), lastUsage.PromptTokensDetails.WriteCachedTokens)
		// Round-tripping back to Anthropic format must never produce negative input_tokens.
		anthUsage := convertToAnthropicUsage(lastUsage)
		require.Equal(t, int64(5000), anthUsage.InputTokens)
	})

	t.Run("split-frame cached_tokens alias with cache_creation_input_tokens does not fabricate explicit zero", func(t *testing.T) {
		events := []*httpclient.StreamEvent{
			{
				Type: "message_start",
				Data: []byte(`{"type":"message_start","message":{"id":"msg_s2","type":"message","role":"assistant","model":"claude-sonnet-4","usage":{"input_tokens":20000,"cached_tokens":15000,"output_tokens":0}}}`),
			},
			{
				Type: "message_delta",
				Data: []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":100,"cache_creation_input_tokens":500}}`),
			},
			{
				Type: "message_stop",
				Data: []byte(`{"type":"message_stop"}`),
			},
		}
		_, meta, err := AggregateStreamChunks(t.Context(), events, PlatformDirect)
		require.NoError(t, err)
		require.NotNil(t, meta.Usage)
		require.False(t, meta.Usage.CachedTokensReported)
	})

	t.Run("message_delta explicit zero cache_read overwrites message_start positive cache_read", func(t *testing.T) {
		events := []*httpclient.StreamEvent{
			{
				Type: "message_start",
				Data: []byte(`{"type":"message_start","message":{"id":"msg_s3","type":"message","role":"assistant","model":"claude-sonnet-4","usage":{"input_tokens":5000,"cache_read_input_tokens":15000,"output_tokens":0}}}`),
			},
			{
				Type: "message_delta",
				Data: []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":20000,"cache_read_input_tokens":0,"cache_creation_input_tokens":500,"output_tokens":100}}`),
			},
			{
				Type: "message_stop",
				Data: []byte(`{"type":"message_stop"}`),
			},
		}

		// Verify AggregateStreamChunks
		_, meta, err := AggregateStreamChunks(t.Context(), events, PlatformDirect)
		require.NoError(t, err)
		require.NotNil(t, meta.Usage)
		require.True(t, meta.Usage.CachedTokensReported)
		require.Equal(t, int64(20500), meta.Usage.PromptTokens)
		require.Equal(t, int64(20600), meta.Usage.TotalTokens)
		require.NotNil(t, meta.Usage.PromptTokensDetails)
		require.Equal(t, int64(0), meta.Usage.PromptTokensDetails.CachedTokens)
		require.Equal(t, int64(500), meta.Usage.PromptTokensDetails.WriteCachedTokens)

		// Verify TransformStream
		outStream, err := tr.TransformStream(t.Context(), nil, streams.SliceStream(events))
		require.NoError(t, err)
		var lastUsage *llm.Usage
		for outStream.Next() {
			if c := outStream.Current(); c != nil && c.Usage != nil {
				lastUsage = c.Usage
			}
		}
		require.NoError(t, outStream.Err())
		require.NotNil(t, lastUsage)
		require.True(t, lastUsage.CachedTokensReported)
		require.Equal(t, int64(20500), lastUsage.PromptTokens)
		require.Equal(t, int64(20600), lastUsage.TotalTokens)
		require.NotNil(t, lastUsage.PromptTokensDetails)
		require.Equal(t, int64(0), lastUsage.PromptTokensDetails.CachedTokens)
		require.Equal(t, int64(500), lastUsage.PromptTokensDetails.WriteCachedTokens)
	})
}
