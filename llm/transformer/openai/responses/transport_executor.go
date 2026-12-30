package responses

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type transportSessionKey struct{}
type transportSession struct{ http sync.Map }

// WithTransportSession scopes WS downgrade decisions to one downstream connection.
func WithTransportSession(ctx context.Context) context.Context {
	return context.WithValue(ctx, transportSessionKey{}, &transportSession{})
}

type transportExecutor struct {
	http          pipeline.Executor
	ws            *WebSocketExecutor
	stripPrevious bool
}

// NewTransportExecutor follows the downstream transport. ws==nil declares HTTP only.
func NewTransportExecutor(http pipeline.Executor, ws *WebSocketExecutor, stripPrevious bool) pipeline.Executor {
	return &transportExecutor{http: http, ws: ws, stripPrevious: stripPrevious}
}

func (e *transportExecutor) Do(ctx context.Context, r *httpclient.Request) (*httpclient.Response, error) {
	native, err := e.selectTransport(ctx, r)
	if err != nil {
		return nil, err
	}
	if !native {
		return e.doHTTP(ctx, r)
	}
	result, err := e.nativeExecutor(r).Do(ctx, r)
	if !e.mayFallback(ctx, r, err) {
		return result, err
	}
	e.downgrade(ctx, r)
	reportTransport(r, TransportHTTP, webSocketFallbackReason(err))
	return e.doHTTP(ctx, r)
}

func (e *transportExecutor) DoStream(ctx context.Context, r *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	native, err := e.selectTransport(ctx, r)
	if err != nil {
		return nil, err
	}
	if !native {
		return e.streamHTTP(ctx, r)
	}
	result, err := e.nativeExecutor(r).DoStream(ctx, r)
	if !e.mayFallback(ctx, r, err) {
		return result, err
	}
	e.downgrade(ctx, r)
	reportTransport(r, TransportHTTP, webSocketFallbackReason(err))
	return e.streamHTTP(ctx, r)
}

func (e *transportExecutor) doHTTP(ctx context.Context, r *httpclient.Request) (*httpclient.Response, error) {
	r, err := e.prepareHTTP(ctx, r)
	if err != nil {
		return nil, err
	}
	return e.http.Do(ctx, r)
}

func (e *transportExecutor) streamHTTP(ctx context.Context, r *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	r, err := e.prepareHTTP(ctx, r)
	if err != nil {
		return nil, err
	}
	if run := r.RunResponsesHTTPStream; run != nil {
		return run(ctx, r, e.http.DoStream)
	}
	return e.http.DoStream(ctx, r)
}

func (e *transportExecutor) prepareHTTP(ctx context.Context, r *httpclient.Request) (*httpclient.Request, error) {
	if err := e.checkContinuation(ctx, r); err != nil {
		return nil, err
	}
	dispatch := PrepareHTTPDispatchRequest(r, e.stripPrevious)
	if policy := r.ResponsesWebSocket; policy != nil && policy.OptimizeHTTPBody != nil {
		dispatch = policy.OptimizeHTTPBody(ctx, dispatch)
	}
	// The channel's proxy override creates a fresh transport per attempt.
	// Never borrow evidence from the configured client behind that override.
	client, ok := e.http.(interface {
		EstimateUpload(*httpclient.Request) httpclient.UploadEstimate
	})
	if !ok {
		return dispatch, nil
	}
	dispatch, allowed := dispatch.PrepareHTTPUpload(ctx, client.EstimateUpload)
	if !allowed {
		return nil, &llm.ResponseError{
			StatusCode: http.StatusServiceUnavailable,
			Cause:      errors.Join(httpclient.ErrRequestNotSent, httpclient.ErrHTTPUploadBudget),
			Detail: llm.ErrorDetail{
				Type: "service_unavailable", Code: "http_upload_budget",
				Message: "Insufficient time to upload the Responses HTTP request",
			},
		}
	}
	return dispatch, nil
}

func (e *transportExecutor) checkContinuation(ctx context.Context, r *httpclient.Request) error {
	// The orchestrator removes previous_response_id only after restoring the history.
	if (e.stripPrevious || shared.IsResponsesWebSocket(ctx)) && gjson.GetBytes(r.Body, "previous_response_id").String() != "" {
		if err := shared.ResponsesRestoreError(ctx); err != nil {
			return fmt.Errorf("%w: %w", httpclient.ErrContinuationRestoreFailed, err)
		}
		return httpclient.ErrContinuationUnavailable
	}
	return nil
}

func (e *transportExecutor) selectTransport(ctx context.Context, r *httpclient.Request) (bool, error) {
	if e.useWebSocket(ctx, r) {
		reportTransport(r, TransportWebSocket, "")
		return true, nil
	}
	if policy := r.ResponsesWebSocket; policy != nil && policy.HTTPDisabled {
		return false, &llm.ResponseError{StatusCode: http.StatusUnprocessableEntity, Cause: httpclient.ErrRequestNotSent, Detail: llm.ErrorDetail{
			Type: "invalid_request_error", Code: "no_compatible_endpoint", Message: "Responses HTTP is unavailable for this request",
		}}
	}
	reportTransport(r, TransportHTTP, e.reason(ctx, r))
	return false, nil
}

func (e *transportExecutor) useWebSocket(ctx context.Context, r *httpclient.Request) bool {
	if policy := r.ResponsesWebSocket; policy != nil {
		if policy.Probe {
			return true
		}
		if policy.HTTPReason != "" {
			return false
		}
		// The gateway's model/identity-scoped decision supersedes the legacy
		// URL-only connection memory. An existing bound continuation stays native.
		return e.ws != nil && (shared.IsResponsesWebSocket(ctx) || policy.VerifiedHTTP)
	}
	return e.ws != nil && shared.IsResponsesWebSocket(ctx) && !e.downgraded(ctx, r)
}

func (e *transportExecutor) nativeExecutor(r *httpclient.Request) *WebSocketExecutor {
	if e.ws == nil && r.ResponsesWebSocket != nil && r.ResponsesWebSocket.Probe {
		// Probes never enter the connection pool, even when testing an HTTP-only configuration.
		return NewWebSocketExecutor(e.http)
	}
	return e.ws
}

func dialProtectionDelay(err error) time.Duration {
	if delay, ok := errors.AsType[interface {
		error
		RetryAfter() time.Duration
	}](err); ok {
		return delay.RetryAfter()
	}
	return 0
}

func webSocketFallbackReason(err error) string {
	if !errors.Is(err, httpclient.ErrWebSocketDialProtected) {
		return "websocket_handshake_failed"
	}
	if dialProtectionDelay(err) > 0 {
		return "websocket_dial_protected"
	}
	return "websocket_discovery_in_progress"
}

func (e *transportExecutor) mayFallback(ctx context.Context, r *httpclient.Request, err error) bool {
	policy := r.ResponsesWebSocket
	if ctx.Err() != nil || !errors.Is(err, httpclient.ErrRequestNotSent) || errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
		return false
	}
	if policy != nil && (policy.Probe || policy.NativeOnly || policy.HTTPDisabled) {
		return false
	}
	return errors.Is(err, httpclient.ErrWebSocketDialProtected) || canFallbackWebSocket(ctx, err, policy)
}

func (e *transportExecutor) downgraded(ctx context.Context, r *httpclient.Request) bool {
	if session, ok := ctx.Value(transportSessionKey{}).(*transportSession); ok {
		_, found := session.http.Load(r.URL)
		return found
	}
	return false
}

func (e *transportExecutor) downgrade(ctx context.Context, r *httpclient.Request) {
	if r.ResponsesWebSocket != nil {
		return
	}
	if session, ok := ctx.Value(transportSessionKey{}).(*transportSession); ok {
		session.http.Store(r.URL, true)
	}
}

func (e *transportExecutor) reason(ctx context.Context, r *httpclient.Request) string {
	if policy := r.ResponsesWebSocket; policy != nil && policy.HTTPReason != "" {
		return policy.HTTPReason
	}
	if !shared.IsResponsesWebSocket(ctx) {
		return ""
	}
	if e.ws == nil {
		return "websocket_not_enabled"
	}
	if e.downgraded(ctx, r) {
		return "connection_uses_http_fallback"
	}
	return ""
}

// PrepareHTTPDispatchRequest returns the exact outgoing request after Responses
// protocol adaptation, including the effective HTTP URL.
func PrepareHTTPDispatchRequest(r *httpclient.Request, stripPrevious bool) *httpclient.Request {
	result := PrepareHTTPTransportRequest(r, stripPrevious)
	if policy := r.ResponsesWebSocket; policy != nil && policy.HTTPURL != "" {
		copy := *result
		copy.URL = policy.HTTPURL
		result = &copy
		if policy.PrepareHTTP != nil {
			result = policy.PrepareHTTP(result)
		}
	}
	u, err := url.Parse(result.URL)
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") {
		return result
	}
	copy := *result
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	}
	copy.URL = u.String()
	return &copy
}

func reportTransport(r *httpclient.Request, protocol, reason string) {
	if policy := r.ResponsesWebSocket; protocol == TransportHTTP && policy != nil && policy.ObserveFailure != nil {
		// A successful protocol fallback shares this execution. Its eventual
		// HTTP failure must not inherit the abandoned handshake's diagnostics.
		policy.ObserveFailure(nil)
	}
	if r.OnTransportSelected != nil {
		r.OnTransportSelected(protocol, reason)
	}
}

// Only a failed handshake is replayable. A write error is NOT proof of non-delivery.
type webSocketHandshakeError struct{ cause error }

func (e *webSocketHandshakeError) Error() string {
	return fmt.Sprintf("websocket handshake failed: %v", e.cause)
}
func (e *webSocketHandshakeError) Unwrap() error { return e.cause }

func canFallbackWebSocket(ctx context.Context, err error, policy *httpclient.ResponsesWebSocketPolicy) bool {
	var handshake *webSocketHandshakeError
	if err == nil || ctx.Err() != nil || !errors.As(err, &handshake) {
		return false
	}
	var upstream *httpclient.Error
	if !errors.As(err, &upstream) {
		return true
	}
	// Authentication, rate limits and ordinary parameter errors retain their semantics.
	switch upstream.StatusCode {
	case http.StatusBadRequest:
		return policy != nil && policy.HTTPURL != "" && plainBadRequest(upstream)
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return isUpgradeRejection(upstream)
}
