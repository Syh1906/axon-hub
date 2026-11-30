package httpclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/looplj/axonhub/llm/streams"
)

// MaxErrorBodySize is the maximum number of bytes read from an upstream error
// response body. Error bodies beyond this size are truncated to prevent OOM
// from pathological upstream responses that echo large request payloads in
// validation error messages, producing response bodies of 1+ GB.
const MaxErrorBodySize = 1 << 20 // 1 MB

// HttpClient implements the HttpClient interface.
type HttpClient struct {
	client               *http.Client
	proxyConfig          *ProxyConfig
	opts                 []ClientOption
	rejectHTTPSDowngrade bool
}

// ClientOption configures an HttpClient.
type ClientOption func(*clientOptions)

type clientOptions struct {
	insecureSkipVerify   bool
	rejectHTTPSDowngrade bool
}

// WithInsecureSkipVerify disables TLS certificate verification.
func WithInsecureSkipVerify(skip bool) ClientOption {
	return func(o *clientOptions) {
		o.insecureSkipVerify = skip
	}
}

// WithRejectHTTPSDowngrade rejects redirects from HTTPS to HTTP.
func WithRejectHTTPSDowngrade(reject bool) ClientOption {
	return func(o *clientOptions) {
		o.rejectHTTPSDowngrade = reject
	}
}

// NewHttpClientWithProxy creates a new HTTP client with proxy configuration.
func NewHttpClientWithProxy(proxyConfig *ProxyConfig, opts ...ClientOption) *HttpClient {
	var options clientOptions
	for _, opt := range opts {
		opt(&options)
	}
	disableConnectionReuse := proxyConfig != nil &&
		proxyConfig.Type == ProxyTypeURL &&
		proxyConfig.DisableConnectionReuse

	transport := &http.Transport{
		Proxy:             getProxyFunc(proxyConfig),
		DisableKeepAlives: disableConnectionReuse,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     !disableConnectionReuse,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	if options.insecureSkipVerify {
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // User-configured option for self-signed certificates
		}
	}

	client := &http.Client{Transport: newRecoveringTransport(transport)}
	if options.rejectHTTPSDowngrade {
		client.CheckRedirect = rejectHTTPSDowngrade
	}

	return &HttpClient{
		client:               client,
		proxyConfig:          proxyConfig,
		opts:                 opts,
		rejectHTTPSDowngrade: options.rejectHTTPSDowngrade,
	}
}

// WithProxy returns a new HttpClient that uses the given proxy configuration,
// while preserving all other options (e.g., InsecureSkipVerify) from the original client.
func (hc *HttpClient) WithProxy(proxyConfig *ProxyConfig) *HttpClient {
	opts := append([]ClientOption(nil), hc.opts...)
	if hc.rejectHTTPSDowngrade {
		opts = append(opts, WithRejectHTTPSDowngrade(true))
	}
	return NewHttpClientWithProxy(proxyConfig, opts...)
}

// WithRejectHTTPSDowngrade returns a client that preserves all current options
// and rejects redirects that would send a request from HTTPS to HTTP.
func (hc *HttpClient) WithRejectHTTPSDowngrade() *HttpClient {
	client := *hc.client
	previousCheckRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := rejectHTTPSDowngrade(req, via); err != nil {
			return err
		}
		if previousCheckRedirect != nil {
			return previousCheckRedirect(req, via)
		}
		return nil
	}
	return &HttpClient{
		client:               &client,
		proxyConfig:          hc.proxyConfig,
		opts:                 hc.opts,
		rejectHTTPSDowngrade: true,
	}
}

// WithRejectRedirects returns a client that refuses every redirect.
func (hc *HttpClient) WithRejectRedirects() *HttpClient {
	client := *hc.client
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return fmt.Errorf("refusing redirect for credential-bearing request")
	}
	return &HttpClient{
		client:               &client,
		proxyConfig:          hc.proxyConfig,
		opts:                 hc.opts,
		rejectHTTPSDowngrade: hc.rejectHTTPSDowngrade,
	}
}

func rejectHTTPSDowngrade(req *http.Request, via []*http.Request) error {
	if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme == "http" {
		return fmt.Errorf("refusing HTTPS to HTTP redirect")
	}
	return nil
}

// GetNativeClient returns the underlying *http.Client for advanced use cases.
func (hc *HttpClient) GetNativeClient() *http.Client {
	return hc.client
}

// TLSConfig returns a copy of the native client's TLS policy, independent of
// connection-pool wrappers. Callers may adjust protocol negotiation locally.
func (hc *HttpClient) TLSConfig() *tls.Config {
	var transport *http.Transport
	switch native := hc.client.Transport.(type) {
	case *recoveringTransport:
		return native.tlsConfig.Clone()
	case *http.Transport:
		transport = native
	}
	if transport != nil && transport.TLSClientConfig != nil {
		return transport.TLSClientConfig.Clone()
	}
	return nil
}

// CloseIdleConnections closes idle connections held by the underlying HTTP transport.
func (hc *HttpClient) CloseIdleConnections() {
	hc.client.CloseIdleConnections()
}

func (hc *HttpClient) ProxyFunc() func(*http.Request) (*url.URL, error) {
	if hc == nil {
		return http.ProxyFromEnvironment
	}

	return getProxyFunc(hc.proxyConfig)
}

// getProxyFunc returns a proxy function based on the proxy configuration.
func getProxyFunc(config *ProxyConfig) func(*http.Request) (*url.URL, error) {
	// Handle nil config (backward compatibility) - default to environment
	if config == nil {
		return http.ProxyFromEnvironment
	}

	switch config.Type {
	case ProxyTypeDisabled:
		// No proxy - direct connection
		return func(*http.Request) (*url.URL, error) {
			return nil, nil
		}

	case ProxyTypeEnvironment:
		// Use environment variables (HTTP_PROXY, HTTPS_PROXY, NO_PROXY)
		return http.ProxyFromEnvironment

	case ProxyTypeURL:
		// Use configured URL with optional authentication
		if config.URL == "" {
			return func(*http.Request) (*url.URL, error) {
				return nil, errors.New("proxy URL is required when type is 'url'")
			}
		}

		proxyURL, err := url.Parse(config.URL)
		if err != nil {
			return func(_ *http.Request) (*url.URL, error) {
				return nil, fmt.Errorf("invalid proxy URL: %w", err)
			}
		}

		if config.Username != "" && config.Password != "" {
			proxyURL.User = url.UserPassword(config.Username, config.Password)
		}

		slog.DebugContext(context.Background(), "use custom proxy", slog.String("proxy_url", urlForLog(proxyURL)))

		return http.ProxyURL(proxyURL)

	default:
		// Unknown type - fall back to environment
		return http.ProxyFromEnvironment
	}
}

// NewHttpClient creates a new HTTP client.
func NewHttpClient(opts ...ClientOption) *HttpClient {
	var options clientOptions
	for _, opt := range opts {
		opt(&options)
	}

	client := &http.Client{}

	if options.insecureSkipVerify {
		var transport *http.Transport
		if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok {
			transport = defaultTransport.Clone()
		} else {
			// Fall back to a transport close to http.DefaultTransport when it has been replaced.
			transport = (&http.Transport{
				Proxy: getProxyFunc(nil),
				DialContext: (&net.Dialer{
					Timeout:   30 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          100,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			})
		}

		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
		}

		transport.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // User-configured option for self-signed certificates
		client.Transport = transport
	}

	if transport, ok := client.Transport.(*http.Transport); ok {
		client.Transport = managedNativeTransport(transport)
	} else if client.Transport == nil {
		if transport, ok := http.DefaultTransport.(*http.Transport); ok {
			client.Transport = managedNativeTransport(transport)
		}
	}
	return &HttpClient{
		client: client,
		opts:   opts,
	}
}

func managedNativeTransport(transport *http.Transport) http.RoundTripper {
	// Externally supplied TLS dialers own the TLS connection (and its ALPN).
	// Preserve that contract instead of wrapping it and losing *tls.Conn.
	if transport.DialTLSContext != nil || transport.DialTLS != nil {
		return transport
	}
	return newRecoveringTransport(transport)
}

// NewHttpClientWithClient creates a new HTTP client with a custom http.Client.
func NewHttpClientWithClient(client *http.Client) *HttpClient {
	return &HttpClient{
		client: client,
	}
}

// Do executes the HTTP request.
func (hc *HttpClient) Do(ctx context.Context, request *Request) (*Response, error) {
	rawReq, err := hc.BuildHttpRequest(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("failed to build HTTP request: %w", err)
	}
	slog.DebugContext(ctx, "execute http request",
		slog.String("method", rawReq.Method),
		slog.String("url", urlForLog(rawReq.URL)),
		slog.Int("body_size", len(request.Body)))

	// Only set the default Accept when the transformer did not specify one
	// (e.g. TTS sets Accept: */* to receive binary audio).
	if rawReq.Header.Get("Accept") == "" {
		rawReq.Header.Set("Accept", "application/json")
	}

	rawResp, err := hc.client.Do(traceHTTPRequest(request, rawReq))
	if rawResp != nil {
		request.ReportHTTPProgress(TransportHeaders, time.Now())
		request.ObserveResponseHeaders(ctx, rawResp.Header)
	}
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	rawResp.Body = ObserveFirstByte(rawResp.Body, request.observeFirstByte)

	defer func() {
		err := rawResp.Body.Close()
		if err != nil {
			slog.WarnContext(ctx, "failed to close HTTP response body", slog.Any("error", err))
		}
	}()

	var body []byte
	// Cap error response bodies at 1 MB to prevent OOM from pathological
	// upstream error bodies (e.g., vLLM echoing multi-MB input in validation
	// errors). Successful responses are read in full because they are
	// typically small JSON payloads.
	if rawResp.StatusCode >= 400 {
		body, err = io.ReadAll(io.LimitReader(rawResp.Body, MaxErrorBodySize))
		if err != nil {
			return nil, fmt.Errorf("failed to read error response body: %w", err)
		}

		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.DebugContext(ctx, "HTTP request failed",
				slog.String("method", rawReq.Method),
				slog.String("url", urlForLog(rawReq.URL)),
				slog.Int("status_code", rawResp.StatusCode),
				slog.Int("body_size", len(body)))
		}

		return nil, &Error{
			Method:     rawReq.Method,
			URL:        rawReq.URL.String(),
			StatusCode: rawResp.StatusCode,
			Status:     rawResp.Status,
			Body:       body,
			Headers:    rawResp.Header,
		}
	}

	body, err = io.ReadAll(rawResp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.DebugContext(ctx, "HTTP request success",
			slog.String("method", rawReq.Method),
			slog.String("url", urlForLog(rawReq.URL)),
			slog.Int("status_code", rawResp.StatusCode),
			slog.Int("body_size", len(body)))
	}

	// Build generic response
	response := &Response{
		StatusCode:  rawResp.StatusCode,
		Headers:     rawResp.Header,
		Body:        body,
		RawResponse: rawResp,
		Stream:      nil,
		Request:     request,
		RawRequest:  rawReq,
	}

	return response, nil
}

// DoStream executes a streaming HTTP request using Server-Sent Events.
func (hc *HttpClient) DoStream(ctx context.Context, request *Request) (streams.Stream[*StreamEvent], error) {
	rawReq, err := BuildStreamHTTPRequest(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("failed to build HTTP request: %w", err)
	}
	slog.DebugContext(ctx, "execute stream request",
		slog.String("method", rawReq.Method),
		slog.String("url", urlForLog(rawReq.URL)),
		slog.Int("body_size", len(request.Body)))

	// Execute request
	rawResp, err := streamDispatchClient(hc.client, ctx).Do(traceHTTPRequest(request, rawReq))
	if rawResp != nil {
		request.ReportHTTPProgress(TransportHeaders, time.Now())
		request.ObserveResponseHeaders(ctx, rawResp.Header)
	}
	if err != nil {
		return nil, fmt.Errorf("HTTP stream request failed: %w", err)
	}
	start := request.TransportTrace.startStream(rawResp)
	if start != nil {
		rawResp.Body = &streamStartBody{ReadCloser: rawResp.Body, trace: start}
	}
	rawResp.Body = ObserveFirstByte(rawResp.Body, request.observeFirstByte)

	// Check for HTTP errors before creating stream
	if rawResp.StatusCode >= 400 {
		defer func() {
			err := rawResp.Body.Close()
			if err != nil {
				slog.WarnContext(ctx, "failed to close HTTP response body", slog.Any("error", err))
			}
		}()

		// Read error body for streaming requests
		body, err := io.ReadAll(io.LimitReader(rawResp.Body, MaxErrorBodySize))
		if err != nil {
			return nil, err
		}

		if slog.Default().Enabled(ctx, slog.LevelDebug) {
			slog.DebugContext(ctx, "HTTP stream request failed",
				slog.String("method", rawReq.Method),
				slog.String("url", urlForLog(rawReq.URL)),
				slog.Int("status_code", rawResp.StatusCode),
				slog.Int("body_size", len(body)))
		}

		return nil, &Error{
			Method:     rawReq.Method,
			URL:        rawReq.URL.String(),
			StatusCode: rawResp.StatusCode,
			Status:     rawResp.Status,
			Body:       body,
			Headers:    rawResp.Header,
		}
	}

	// Determine content type and select appropriate decoder
	contentType := rawResp.Header.Get("Content-Type")
	audio := request.RequestType == "speech" || request.RequestType == "transcription" || request.RequestType == "translation"
	if audio {
		media, _, _ := mime.ParseMediaType(contentType)
		binary := false
		if request.RequestType == "speech" {
			var speech struct {
				StreamFormat string `json:"stream_format"`
			}
			if err := json.Unmarshal(request.Body, &speech); err != nil {
				_ = rawResp.Body.Close()
				return nil, fmt.Errorf("invalid speech stream request: %w", err)
			}
			binary = strings.EqualFold(strings.TrimSpace(speech.StreamFormat), "audio")
		}
		if rawResp.StatusCode != http.StatusOK || (binary && !strings.HasPrefix(media, "audio/") && media != "application/octet-stream") || (!binary && media != "text/event-stream") {
			_ = rawResp.Body.Close()
			return nil, fmt.Errorf("invalid audio stream response: HTTP %d, media type %q", rawResp.StatusCode, media)
		}
		if !binary {
			rawResp.Body = newAudioSSEFrameReader(rawResp.Body)
		}
	}
	if contentType == "" {
		contentType = "text/event-stream" // Default to SSE
	}

	// Try to get a registered decoder for the content type
	decoderFactory, exists := GetDecoder(contentType)
	if !exists {
		if mediaType, _, err := mime.ParseMediaType(contentType); err == nil {
			decoderFactory, exists = GetDecoder(mediaType)
		}
	}
	if !exists && audio && strings.HasPrefix(strings.ToLower(contentType), "audio/") {
		decoderFactory, exists = NewBinaryChunkDecoder(contentType), true
	}
	if !exists {
		// Fallback to default SSE decoder
		slog.DebugContext(ctx, "no decoder found for content type, using default SSE", slog.String("content_type", contentType))

		decoderFactory = NewDefaultSSEDecoder
	}

	stream := decoderFactory(ctx, rawResp.Body)
	if start != nil {
		stream = &streamStartDecoder{StreamDecoder: stream, trace: start}
	}
	responseHeaders := make(http.Header)
	if value := rawResp.Header.Get("X-Codex-Turn-State"); value != "" {
		responseHeaders.Set("X-Codex-Turn-State", value)
	}
	first := true
	stream = streams.Map(stream, func(event *StreamEvent) *StreamEvent {
		if event != nil && first {
			event.Headers = responseHeaders
			first = false
		}
		return event
	})

	return WithResponseHeaders(stream, MergeForwardResponseHeaders(nil, rawResp.Header)), nil
}

func urlForLog(value *url.URL) string {
	if value == nil {
		return ""
	}
	redacted := *value
	redacted.User = nil
	redacted.RawQuery = ""
	redacted.ForceQuery = false
	redacted.Fragment = ""
	return redacted.String()
}

// BuildStreamHTTPRequest applies the same wire headers used for streaming admission and dispatch.
func BuildStreamHTTPRequest(ctx context.Context, request *Request) (*http.Request, error) {
	req, err := buildHTTPRequest(ctx, request, true)
	if err != nil {
		return nil, err
	}
	// Add streaming headers. Force SSE Accept unless the outbound transformer
	// explicitly opted into a non-JSON Accept (e.g. "*/*" for binary TTS chunks),
	// so chat-style outbounds whose default Accept is application/json still
	// negotiate SSE for streaming requests.
	accept := req.Header.Get("Accept")
	if accept == "" || strings.EqualFold(accept, "application/json") {
		req.Header.Set("Accept", "text/event-stream")
	}
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Connection", "keep-alive")

	return req, nil
}

// BuildHttpRequest builds an HTTP request from Request.
func BuildHttpRequest(
	ctx context.Context,
	request *Request,
) (*http.Request, error) {
	return buildHTTPRequest(ctx, request, false)
}

func buildHTTPRequest(ctx context.Context, request *Request, requireHTTP bool) (*http.Request, error) {
	if requireHTTP && request != nil && request.ResponsesWebSocket != nil && request.ResponsesWebSocket.Probe {
		return nil, fmt.Errorf("model WebSocket verification requires the native transport")
	}
	var body io.Reader
	if len(request.Body) > 0 {
		body = bytes.NewReader(request.Body)
	}

	httpReq, err := http.NewRequestWithContext(ctx, request.Method, request.URL, body)
	if err != nil {
		return nil, err
	}

	httpReq.Header = request.Headers
	// Disable net/http body replay on 307/308 or a reused connection for paid video creates.
	if request.IsVideoCreate() {
		httpReq.GetBody = nil
	}
	if httpReq.Header == nil {
		httpReq.Header = make(http.Header)
	}
	// Handle User-Agent header - only set default if not already present
	if httpReq.Header.Get("User-Agent") == "" {
		// No User-Agent set, use default
		httpReq.Header.Set("User-Agent", "axonhub/1.0")
	}

	for k := range libManagedHeaders {
		httpReq.Header.Del(k)
	}

	// Set Content-Type header if specified in request
	if request.ContentType != "" {
		httpReq.Header.Set("Content-Type", request.ContentType)
	}

	if request.Auth != nil {
		err = applyAuth(httpReq.Header, request.Auth)
		if err != nil {
			return nil, fmt.Errorf("failed to apply authentication: %w", err)
		}
	}

	if len(request.Query) > 0 {
		if httpReq.URL.RawQuery != "" {
			httpReq.URL.RawQuery += "&"
		}

		httpReq.URL.RawQuery += request.Query.Encode()
	}

	return httpReq, nil
}

// BuildHttpRequest builds an HTTP request from Request.
func (hc *HttpClient) BuildHttpRequest(
	ctx context.Context,
	request *Request,
) (*http.Request, error) {
	return buildHTTPRequest(ctx, request, true)
}

// applyAuth applies authentication to the HTTP request.
func applyAuth(headers http.Header, auth *AuthConfig) error {
	switch auth.Type {
	case "bearer":
		if auth.APIKey == "" {
			return fmt.Errorf("bearer token is required")
		}

		headers.Set("Authorization", "Bearer "+auth.APIKey)
	case "api_key":
		if auth.HeaderKey == "" {
			return fmt.Errorf("header key is required")
		}

		headers.Set(auth.HeaderKey, auth.APIKey)
	default:
		return fmt.Errorf("unsupported auth type: %s", auth.Type)
	}

	return nil
}

// extractHeaders extracts headers from HTTP response.
func (hc *HttpClient) extractHeaders(headers http.Header) map[string]string {
	result := make(map[string]string)

	for key, values := range headers {
		if len(values) > 0 {
			result[key] = values[0] // Take the first value
		}
	}

	return result
}
