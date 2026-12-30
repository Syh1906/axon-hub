package responses

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestOutboundTransformer_CachedTokensReported(t *testing.T) {
	tr, err := NewOutboundTransformer("https://api.openai.com/v1", "test-key")
	require.NoError(t, err)

	t.Run("explicit zero cached_tokens in input_tokens_details", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"resp_1","object":"response","model":"gpt-5","status":"completed","output":[],"usage":{"input_tokens":20000,"output_tokens":100,"total_tokens":20100,"input_tokens_details":{"cached_tokens":0}}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.True(t, resp.Usage.CachedTokensReported)
	})

	t.Run("omitted input_tokens_details", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"resp_2","object":"response","model":"gpt-5","status":"completed","output":[],"usage":{"input_tokens":20000,"output_tokens":100,"total_tokens":20100}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})

	t.Run("negative sentinel cached_tokens is not reported", func(t *testing.T) {
		resp, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"resp_3","object":"response","model":"gpt-5","status":"completed","output":[],"usage":{"input_tokens":20000,"output_tokens":100,"total_tokens":20100,"input_tokens_details":{"cached_tokens":-1}}}`),
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		require.False(t, resp.Usage.CachedTokensReported)
	})

	t.Run("stream aggregation round-trip does not fabricate cached_tokens zero when omitted", func(t *testing.T) {
		events := []*httpclient.StreamEvent{
			{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_s1","model":"gpt-5","status":"in_progress","usage":{"input_tokens":10,"output_tokens":0,"total_tokens":10,"input_tokens_details":{"cached_tokens":0}}}}`)},
			{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_s1","model":"gpt-5","status":"completed","output":[],"usage":{"input_tokens":20000,"output_tokens":100,"total_tokens":20100}}}`)},
		}
		agg := NewStreamAggregation()
		for _, ev := range events {
			agg.Add(t.Context(), ev)
		}
		body, meta, err := agg.Result()
		require.NoError(t, err)
		require.NotNil(t, meta.Usage)
		require.False(t, meta.Usage.CachedTokensReported)

		// Round-trip through AggregateStream -> TransformResponse (Codex / WS non-stream path).
		aggBody, err := AggregateStream(t.Context(), streams.SliceStream(events))
		require.NoError(t, err)
		require.Equal(t, string(body), string(aggBody))

		roundTrip, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       aggBody,
		})
		require.NoError(t, err)
		require.NotNil(t, roundTrip.Usage)
		require.False(t, roundTrip.Usage.CachedTokensReported)
	})

	t.Run("stream aggregation round-trip preserves explicit zero cached_tokens", func(t *testing.T) {
		events := []*httpclient.StreamEvent{
			{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_s2","model":"gpt-5","status":"completed","output":[],"usage":{"input_tokens":20000,"output_tokens":100,"total_tokens":20100,"input_tokens_details":{"cached_tokens":0}}}}`)},
		}
		aggBody, err := AggregateStream(t.Context(), streams.SliceStream(events))
		require.NoError(t, err)

		roundTrip, err := tr.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Body:       aggBody,
		})
		require.NoError(t, err)
		require.NotNil(t, roundTrip.Usage)
		require.True(t, roundTrip.Usage.CachedTokensReported)
	})
}
