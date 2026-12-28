package responses

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesTransformErrorRetainsExplicitContinuationFailureStatus(t *testing.T) {
	for _, status := range []int{400, 401, 403, 429, 500, 502, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			converted := new(OutboundTransformer).TransformError(t.Context(), &httpclient.Error{StatusCode: status, Body: []byte(`{"error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"original upstream detail"}}`)})
			require.Equal(t, status, converted.StatusCode)
			require.Equal(t, "previous_response_not_found", converted.Detail.Code)
			require.Nil(t, converted.RawUpstream, "exercise the non-pass-through conversion")
			require.Nil(t, converted.Cause)
			require.Equal(t, status == http.StatusBadRequest, shared.IsResponsesRecoveryError(converted))
		})
	}
}

func TestResponsesOutboundFailedContinuationStatus(t *testing.T) {
	for _, kind := range []string{"response.failed", "response.completed", "response.done"} {
		for _, code := range []string{"previous_response_not_found", "server_error"} {
			for _, status := range []int{0, 400, 401, 429, 500, 502, 503} {
				t.Run(fmt.Sprintf("%s/%s/status=%d", kind, code, status), func(t *testing.T) {
					statusField := ""
					if status != 0 {
						statusField = fmt.Sprintf(`,"status":%d`, status)
					}
					body := fmt.Sprintf(`{"type":%q%s,"response":{"status":"failed","error":{"type":"invalid_request_error","code":%q,"message":"original detail"},"output":[]}}`, kind, statusField, code)
					stream := newResponsesOutboundStream(streams.SliceStream([]*httpclient.StreamEvent{{Type: kind, Data: []byte(body)}}))
					chunks, err := streams.All(stream)
					var failure *llm.ResponseError
					if kind == "response.failed" {
						require.ErrorAs(t, err, &failure)
					} else {
						require.NoError(t, err)
						for _, chunk := range chunks {
							if chunk.Error != nil {
								failure = chunk.Error
							}
						}
						require.NotNil(t, failure)
					}
					wantStatus := status
					if wantStatus == 0 {
						wantStatus = http.StatusBadGateway
						if code == "previous_response_not_found" {
							wantStatus = http.StatusBadRequest
						}
					}
					require.Equal(t, wantStatus, failure.StatusCode)
					require.Equal(t, code, failure.Detail.Code)
					require.Equal(t, "original detail", failure.Detail.Message)
					require.Equal(t, code == "previous_response_not_found" && wantStatus == http.StatusBadRequest, shared.IsResponsesRecoveryError(failure))
				})
			}
		}
	}
}

func TestResponsesAggregatedFailedContinuationDefaultsToClientStatus(t *testing.T) {
	response, err := new(OutboundTransformer).TransformResponse(t.Context(), &httpclient.Response{StatusCode: 200, Body: []byte(`{"status":"failed","error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"original detail"},"output":[]}`)})
	require.NoError(t, err)
	require.NotNil(t, response.Error)
	require.Equal(t, http.StatusBadRequest, response.Error.StatusCode)
	require.True(t, shared.IsResponsesRecoveryError(response.Error))
}

func TestResponsesOutboundStreamResponseFailedStatus(t *testing.T) {
	for _, tt := range []struct {
		status string
		want   int
	}{
		{"null", http.StatusBadGateway},
		{"0", http.StatusBadGateway},
		{"200", http.StatusBadGateway},
		{"399", http.StatusBadGateway},
		{"600", http.StatusBadGateway},
		{"-1", http.StatusBadGateway},
		{`"failed"`, http.StatusBadGateway},
		{"400", 400},
		{"429", 429},
		{"500", 500},
		{"599", 599},
	} {
		t.Run(tt.status, func(t *testing.T) {
			// Given
			stream := newResponsesOutboundStream(streams.SliceStream([]*httpclient.StreamEvent{{
				Data: fmt.Appendf(nil, `{"type":"response.failed","status":%s,"response":{"error":{"type":"server_error","code":"server_is_overloaded","message":"server overloaded"}}}`, tt.status),
			}}))

			// When
			chunks, err := streams.All(stream)

			// Then
			require.Empty(t, chunks)
			var responseErr *llm.ResponseError
			require.ErrorAs(t, err, &responseErr)
			require.Equal(t, tt.want, responseErr.StatusCode)
			require.ErrorIs(t, err, llm.ErrEmptyResponse)
		})
	}
}

func TestResponsesOutboundStreamResponseFailedUsageBeforeError(t *testing.T) {
	// Given: a later content event must not override the failed attempt.
	source := &responsesErrorAfterStream{items: []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.failed","response":{"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12,"input_tokens_details":{"cached_tokens":3},"output_tokens_details":{"reasoning_tokens":1}},"error":{"type":"server_error","code":"server_is_overloaded","message":"server overloaded"}}}`)},
		{Data: []byte(`{"type":"response.output_text.delta","delta":"late content"}`)},
	}}
	stream := newResponsesOutboundStream(source)

	// When
	require.True(t, stream.Next(), "usage must be available before stream termination")
	chunk := stream.Current()

	// Then
	require.Empty(t, chunk.Choices)
	require.NotNil(t, chunk.Usage)
	require.Equal(t, int64(10), chunk.Usage.PromptTokens)
	require.Equal(t, int64(2), chunk.Usage.CompletionTokens)
	require.Equal(t, int64(12), chunk.Usage.TotalTokens)
	require.Equal(t, int64(3), chunk.Usage.PromptTokensDetails.CachedTokens)
	require.Equal(t, int64(1), chunk.Usage.CompletionTokensDetails.ReasoningTokens)
	require.False(t, stream.contentCommitted)
	require.False(t, stream.Next())
	require.ErrorIs(t, stream.Err(), llm.ErrEmptyResponse)
	require.EqualError(t, stream.Err(), "error: server overloaded, code: server_is_overloaded, type: server_error")
	require.False(t, stream.Next(), "the failure must remain terminal after usage drains")
	require.Equal(t, 1, source.index, "do not consume events after the failure")
}
