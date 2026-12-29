package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestIsUpstreamTransportError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "unexpected EOF", err: io.ErrUnexpectedEOF, want: true},
		{name: "wrapped unexpected EOF", err: fmt.Errorf("HTTP stream request failed: %w", io.ErrUnexpectedEOF), want: true},
		{name: "EOF", err: io.EOF, want: true},
		{name: "websocket internal error", err: &websocket.CloseError{Code: websocket.CloseInternalServerErr, Text: "private"}, want: true},
		{name: "websocket normal closure", err: &websocket.CloseError{Code: websocket.CloseNormalClosure}, want: false},
		{name: "canceled websocket", err: errors.Join(context.Canceled, &websocket.CloseError{Code: websocket.CloseInternalServerErr}), want: false},
		{name: "llm stream incomplete", err: llm.ErrStreamIncomplete, want: true},
		{name: "orchestrator stream incomplete", err: ErrStreamIncomplete, want: true},
		{name: "context canceled", err: context.Canceled, want: false},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: false},
		{name: "plain error", err: errors.New("boom"), want: false},
		{name: "http error", err: &httpclient.Error{StatusCode: http.StatusBadGateway, Body: []byte(`{}`)}, want: false},
		{name: "response error", err: &llm.ResponseError{StatusCode: http.StatusTooManyRequests}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, IsUpstreamTransportError(tt.err))
		})
	}
}

func TestClassifyUpstreamTransportError(t *testing.T) {
	cause := fmt.Errorf("read body: %w", io.ErrUnexpectedEOF)

	err := ClassifyUpstreamTransportError(cause)

	respErr := &llm.ResponseError{}
	require.True(t, errors.As(err, &respErr))
	require.Equal(t, http.StatusBadGateway, respErr.StatusCode)
	require.Equal(t, ErrTypeUpstreamError, respErr.Detail.Type)
	require.Equal(t, ErrCodeUpstreamStreamInterrupted, respErr.Detail.Code)
	require.Contains(t, respErr.Detail.Message, "unexpected EOF")
	require.True(t, errors.Is(err, io.ErrUnexpectedEOF), "the cause must stay matchable through the classified error")

	// Idempotent for already classified errors, transparent for everything else.
	require.Same(t, err, ClassifyUpstreamTransportError(err))

	plain := errors.New("boom")
	require.Equal(t, plain, ClassifyUpstreamTransportError(plain))
	require.Equal(t, context.Canceled, ClassifyUpstreamTransportError(context.Canceled))
}

func TestClassifyUpstreamTransportErrorHeartbeat(t *testing.T) {
	cause := errors.Join(httpclient.ErrRequestMayHaveExecuted, httpclient.ErrWebSocketHeartbeatTimeout)
	for _, err := range []error{ClassifyUpstreamTransportError(cause), classifyRequestFailure(t.Context(), cause)} {
		var response *llm.ResponseError
		require.ErrorAs(t, err, &response)
		require.Equal(t, http.StatusGatewayTimeout, response.StatusCode)
		require.Equal(t, "upstream_websocket_heartbeat_timeout", response.Detail.Code)
		require.Same(t, err, ClassifyUpstreamTransportError(err))
		require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
		require.Equal(t, "transport", ExtractErrorInfo(err).Failure.Source)
	}
}

func TestClassifyUpstreamTransportErrorWebSocket1011(t *testing.T) {
	for _, marker := range []error{httpclient.ErrRequestMayHaveExecuted, httpclient.ErrRequestNotSent} {
		t.Run(marker.Error(), func(t *testing.T) {
			closeErr := &websocket.CloseError{Code: websocket.CloseInternalServerErr, Text: "private-token https://private.invalid request-body"}
			cause := fmt.Errorf("read upstream: %w", errors.Join(marker, closeErr))
			err := ClassifyUpstreamTransportError(cause)
			responseErr, ok := errors.AsType[*llm.ResponseError](err)
			require.True(t, ok)
			require.Equal(t, http.StatusBadGateway, responseErr.StatusCode)
			require.Equal(t, ErrTypeUpstreamError, responseErr.Detail.Type)
			require.Equal(t, httpclient.ErrCodeUpstreamWebSocketClosed1011, responseErr.Detail.Code)
			require.Equal(t, "Upstream provider closed the WebSocket connection before the response completed (1011).", responseErr.Detail.Message)
			require.NotContains(t, responseErr.Error(), closeErr.Text)
			require.Same(t, cause, responseErr.Cause)
			actualClose, ok := errors.AsType[*websocket.CloseError](err)
			require.True(t, ok)
			require.Same(t, closeErr, actualClose)
			require.ErrorIs(t, err, marker)
			require.Same(t, err, ClassifyUpstreamTransportError(err))
		})
	}
}

func TestExtractErrorMessageAndInfo_ClassifiedTransportError(t *testing.T) {
	err := ClassifyUpstreamTransportError(io.ErrUnexpectedEOF)

	require.Equal(t,
		"Upstream provider closed the connection before the response completed: unexpected EOF",
		ExtractErrorMessage(err))

	info := ExtractErrorInfo(err)
	require.NotNil(t, info)
	require.NotNil(t, info.StatusCode)
	require.Equal(t, http.StatusBadGateway, *info.StatusCode)

	// Plain errors are recorded as gateway failures without an upstream status.
	require.Equal(t, "boom", ExtractErrorMessage(errors.New("boom")))
	plain := ExtractErrorInfo(errors.New("boom"))
	require.Nil(t, plain.StatusCode)
	require.Equal(t, "gateway", plain.Failure.Source)
}
