package orchestrator

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

const (
	// ErrTypeUpstreamError is the error type reported when the upstream connection breaks.
	ErrTypeUpstreamError = "upstream_error"
	// ErrCodeUpstreamStreamInterrupted is the stable code for an upstream connection that
	// ended before the response completed: EOF, reset, timeout or a missing terminal event.
	ErrCodeUpstreamStreamInterrupted = "upstream_stream_interrupted"
)

// IsUpstreamTransportError reports whether err is a transport-level failure of the
// upstream connection rather than an HTTP error body or a local cancellation: the
// connection ended early (io.EOF / io.ErrUnexpectedEOF), the stream never delivered a
// terminal event, WebSocket close 1011, or the network reported a reset or timeout.
func IsUpstreamTransportError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	// Already carries a status code or structured detail: nothing to classify.
	if _, ok := errors.AsType[*httpclient.Error](err); ok {
		return false
	}

	if _, ok := errors.AsType[*llm.ResponseError](err); ok {
		return false
	}

	if closeErr, ok := errors.AsType[*websocket.CloseError](err); ok && closeErr.Code == websocket.CloseInternalServerErr {
		return true
	}

	if errors.Is(err, httpclient.ErrWebSocketHeartbeatTimeout) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, llm.ErrStreamIncomplete) ||
		errors.Is(err, ErrStreamIncomplete) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}

	var netErr net.Error

	return errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary())
}

// ClassifyUpstreamTransportError converts a transport-level upstream failure into a
// *llm.ResponseError with a stable status, code and original cause, so
// clients and the request log see a classifiable error instead of a bare
// "unexpected EOF". Any other error is returned unchanged.
func ClassifyUpstreamTransportError(err error) error {
	if !IsUpstreamTransportError(err) {
		return err
	}

	if errors.Is(err, httpclient.ErrWebSocketHeartbeatTimeout) {
		return &llm.ResponseError{StatusCode: http.StatusGatewayTimeout, Cause: err, Detail: llm.ErrorDetail{
			Code: requestFailureCode(err), Type: "timeout_error", Message: "The upstream WebSocket stopped responding. The request may have executed; do not retry automatically.",
		}}
	}

	code := ErrCodeUpstreamStreamInterrupted
	message := "Upstream provider closed the connection before the response completed"
	if closeErr, ok := errors.AsType[*websocket.CloseError](err); ok && closeErr.Code == websocket.CloseInternalServerErr {
		code = httpclient.ErrCodeUpstreamWebSocketClosed1011
		// Close text is provider-controlled and can contain credentials or request data.
		message = "Upstream provider closed the WebSocket connection before the response completed (1011)."
	} else {
		message += ": " + err.Error()
	}

	return &llm.ResponseError{
		StatusCode: http.StatusBadGateway,
		Detail: llm.ErrorDetail{
			Message: message,
			Type:    ErrTypeUpstreamError,
			Code:    code,
		},
		Cause: err,
	}
}

// persistRequestExecutionFailure marks an execution failed (or canceled) with a classified
// error message and status code, keeping any latency metrics captured before the failure.
func persistRequestExecutionFailure(
	ctx context.Context,
	requestService *biz.RequestService,
	execution *ent.RequestExecution,
	rawErr error,
	metrics *biz.LatencyMetrics,
	response *httpclient.Response,
	upstreamModelID string,
	responseHeaders http.Header,
	chunks ...*httpclient.StreamEvent,
) error {
	status := requestexecution.StatusFailed
	if errors.Is(rawErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		status = requestexecution.StatusCanceled
	}

	failure := ClassifyUpstreamTransportError(rawErr)
	key, _ := contexts.GetChannelAPIKey(ctx)
	info := extractExecutionErrorInfo(failure, key)
	info.Failure.WebSocket = execution.Selection.WebSocketFailure()
	if response != nil {
		info.ResponseBody = response.Body
		info.ExternalID = gjson.GetBytes(response.Body, "id").String()
	}

	return requestService.UpdateRequestExecutionStatusWithMetrics(
		ctx,
		execution,
		status,
		sanitizeDiagnosticText(ExtractErrorMessage(failure), key),
		info,
		metrics,
		upstreamModelID,
		responseHeaders, chunks...,
	)
}
