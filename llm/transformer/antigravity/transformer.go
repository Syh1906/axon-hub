package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/internal/pkg/xjson"
	"github.com/looplj/axonhub/llm/oauth"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	geminioai "github.com/looplj/axonhub/llm/transformer/gemini/openai"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// Token exchange timeout - maximum time to wait for token refresh/retrieval.
const tokenExchangeTimeout = 30 * time.Second

// Option is a functional option for Transformer.
type Option func(*Transformer)

// WithHTTPClient sets the HTTP client.
func WithHTTPClient(client *httpclient.HttpClient) Option {
	return func(t *Transformer) {
		t.httpClient = client
	}
}

// WithOnTokenRefreshed sets the callback for token refresh events.
func WithOnTokenRefreshed(onRefreshed func(ctx context.Context, refreshed *oauth.OAuthCredentials) error) Option {
	return func(t *Transformer) {
		t.onTokenRefreshed = onRefreshed
	}
}

// GetTokenProvider returns the OAuth token provider.
func (t *Transformer) GetTokenProvider() *oauth.TokenProvider {
	return t.tokenProvider
}

// Config holds configuration for Antigravity transformer.
type Config struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Project string `json:"project"` // Google Cloud Project ID
}

// Transformer implements transformer.Outbound for Antigravity protocol.
type Transformer struct {
	config            Config
	geminiTransformer transformer.Outbound
	tokenProvider     *oauth.TokenProvider
	httpClient        *httpclient.HttpClient
	onTokenRefreshed  func(ctx context.Context, refreshed *oauth.OAuthCredentials) error
}

// NewTransformer creates a new Antigravity Transformer.
func NewTransformer(config Config, opts ...Option) (*Transformer, error) {
	// Initialize a Gemini transformer for internal use
	gt, err := gemini.NewOutboundTransformer(config.BaseURL, config.APIKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create internal gemini transformer: %w", err)
	}

	t := &Transformer{
		config:            config,
		geminiTransformer: gt,
	}

	for _, opt := range opts {
		opt(t)
	}

	if config.APIKey != "" {
		t.initTokenProvider(config.APIKey)
		// If Project is not explicitly set, try to extract it from credentials
		if t.config.Project == "" {
			_, projectID := parseCredentials(config.APIKey)
			if projectID != "" {
				t.config.Project = projectID
			}
		}
	}

	return t, nil
}

func (t *Transformer) initTokenProvider(apiKey string) {
	refreshToken, _ := parseCredentials(apiKey)
	if refreshToken == "" {
		return
	}

	httpClient := t.httpClient
	if httpClient == nil {
		// Create a new client with appropriate timeouts for token exchange
		httpClient = httpclient.NewHttpClientWithClient(&http.Client{
			Timeout: tokenExchangeTimeout,
			Transport: &http.Transport{
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			},
		})
	}

	t.tokenProvider = NewTokenProvider(oauth.TokenProviderParams{
		Credentials: &oauth.OAuthCredentials{
			RefreshToken: refreshToken,
			ClientID:     ClientID,
			Scopes:       Scopes,
		},
		HTTPClient:  httpClient,
		OnRefreshed: t.onTokenRefreshed,
	})
}

func parseCredentials(creds string) (string, string) {
	parts := strings.Split(creds, "|")
	if len(parts) >= 2 {
		return parts[0], parts[1]
	}

	return creds, ""
}

// APIFormat returns the API format of the transformer.
func (t *Transformer) APIFormat() llm.APIFormat {
	return llm.APIFormatGeminiContents
}

// TransformRequest transforms the unified request to Antigravity HTTP request.
func (t *Transformer) TransformRequest(ctx context.Context, llmReq *llm.Request) (*httpclient.Request, error) {
	if llmReq == nil {
		return nil, fmt.Errorf("request is nil")
	}

	// Aggressively strip client headers that shouldn't leak or be merged back by the pipeline
	if llmReq.RawRequest != nil && llmReq.RawRequest.Headers != nil {
		headersToStrip := []string{
			"User-Agent",
			"Authorization",
			"Content-Type",
			"Accept",
			"Content-Length",
			"Host",
			"Connection",
			"Pragma",
			"Cache-Control",
			"Client-Metadata",
			"X-Goog-Api-Client",
			"X-Goog-Api-Key",
		}
		for _, h := range headersToStrip {
			llmReq.RawRequest.Headers.Del(h)
		}
	}

	// 先按实际模型转换请求，封装时再加回 Antigravity 的档位后缀。
	geminiInput, claudeThinking := antigravityGeminiInput(llmReq)

	geminiHttpReq, err := t.geminiTransformer.TransformRequest(ctx, &geminiInput)
	if err != nil {
		return nil, fmt.Errorf("gemini conversion failed: %w", err)
	}

	// 2. Unmarshal back to GenerateContentRequest struct to patch it
	var geminiReq gemini.GenerateContentRequest
	if err := json.Unmarshal(geminiHttpReq.Body, &geminiReq); err != nil {
		return nil, fmt.Errorf("failed to unmarshal gemini request body: %w", err)
	}

	if claudeThinking != nil {
		if geminiReq.GenerationConfig == nil {
			geminiReq.GenerationConfig = &gemini.GenerationConfig{}
		}

		geminiReq.GenerationConfig.ThinkingConfig = claudeThinking
	}

	// 3. Patch Gemini request for Antigravity
	if err := t.patchGeminiRequest(ctx, &geminiReq, llmReq); err != nil {
		return nil, err
	}

	// Gemini 3 Pro 文本型号未指定后缀时，使用转换后的档位。
	var thinkingLevel string
	if geminiReq.GenerationConfig != nil && geminiReq.GenerationConfig.ThinkingConfig != nil {
		thinkingLevel = geminiReq.GenerationConfig.ThinkingConfig.ThinkingLevel
	}

	transformedModel := transformModelForAntigravity(llmReq.Model, thinkingLevel)

	// 5. Wrap in Antigravity Envelope
	envelope := NewAntigravityEnvelope(t.config.Project, transformedModel, geminiReq)

	body, err := json.Marshal(envelope)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal antigravity envelope: %w", err)
	}

	// 5. Build new Headers
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	SetClientHeaders(headers)
	headers.Set("X-Opencode-Tools-Debug", "1")
	// DO NOT set X-Goog-Api-Key header when using OAuth - it must be absent entirely
	// Setting it to empty string triggers license error #3501

	if llmReq.Stream != nil && *llmReq.Stream {
		headers.Set("Accept", "text/event-stream")
	} else {
		headers.Set("Accept", "application/json")
	}

	// Auth - OAuth only, no API key fallback
	var authConfig *httpclient.AuthConfig

	if t.tokenProvider != nil {
		creds, err := t.tokenProvider.Get(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get OAuth token: %w", err)
		}

		authConfig = &httpclient.AuthConfig{
			Type:   httpclient.AuthTypeBearer,
			APIKey: creds.AccessToken,
		}
	} else {
		return nil, fmt.Errorf("no OAuth token provider configured")
	}

	// URL
	url := t.buildURL(llmReq)

	httpReq := &httpclient.Request{
		Method:  http.MethodPost,
		URL:     url,
		Headers: headers,
		Body:    body,
		Auth:    authConfig,
	}

	// Store the original model name in metadata for executor routing
	if httpReq.Metadata == nil {
		httpReq.Metadata = make(map[string]string)
	}

	httpReq.Metadata["antigravity_model"] = llmReq.Model

	return httpReq, nil
}

// 模型名的档位优先于请求体。Claude 思考型号只转发明确指定的数字预算。
func antigravityGeminiInput(llmReq *llm.Request) (llm.Request, *gemini.ThinkingConfig) {
	geminiInput := *llmReq
	model := NormalizeModelName(llmReq.Model)
	lowerModel := strings.ToLower(model)

	var tier string
	geminiInput.Model, tier = splitAntigravityTier(model)

	var explicitConfig *geminioai.ThinkingConfig
	if extraBody := geminioai.ParseExtraBody(llmReq.ExtraBody); extraBody != nil && extraBody.Google != nil {
		explicitConfig = extraBody.Google.ThinkingConfig
	}

	switch {
	case strings.HasPrefix(lowerModel, "claude"):
		geminiInput.ReasoningEffort, geminiInput.ReasoningBudget, geminiInput.ExtraBody = "", nil, nil
		if !strings.Contains(lowerModel, "thinking") {
			return geminiInput, nil
		}

		input := shared.GeminiThinkingInput{Budget: llmReq.ReasoningBudget}
		if explicitConfig != nil {
			input = explicitConfig.ThinkingInput(input)
		}

		if input.Budget == nil {
			return geminiInput, nil
		}

		return geminiInput, &gemini.ThinkingConfig{
			IncludeThoughts: input.IncludeThoughts == nil || *input.IncludeThoughts,
			ThinkingBudget:  input.Budget,
		}
	case tier != "":
		geminiInput.ReasoningEffort, geminiInput.ReasoningBudget, geminiInput.ExtraBody = tier, nil, nil
		if explicitConfig != nil {
			geminiInput.ExtraBody = xjson.MustMarshal(geminioai.ExtraBody{Google: &geminioai.GoogleExtraBody{
				ThinkingConfig: &geminioai.ThinkingConfig{IncludeThoughts: explicitConfig.IncludeThoughts},
			}})
		}
	case llmReq.ReasoningEffort == "" && llmReq.ReasoningBudget == nil && explicitConfig == nil &&
		strings.HasPrefix(lowerModel, "gemini-3") && shared.GeminiUsesThinkingLevel(geminiInput.Model):
		geminiInput.ReasoningEffort = "low"
	}

	return geminiInput, nil
}

func (t *Transformer) patchGeminiRequest(ctx context.Context, req *gemini.GenerateContentRequest, llmReq *llm.Request) error {
	// A. Schema Sanitization
	// Priority: ResponseJsonSchema first (set by Gemini transformer), then ResponseSchema
	if req.GenerationConfig != nil {
		var schemaData json.RawMessage
		if len(req.GenerationConfig.ResponseJsonSchema) > 0 {
			schemaData = req.GenerationConfig.ResponseJsonSchema
		} else if len(req.GenerationConfig.ResponseSchema) > 0 {
			schemaData = req.GenerationConfig.ResponseSchema
		}

		if len(schemaData) > 0 {
			var schema map[string]any
			if err := json.Unmarshal(schemaData, &schema); err == nil {
				sanitized := SanitizeJSONSchema(schema)
				// CRITICAL: Uppercase all type values for Antigravity API
				sanitized = UppercaseSchemaTypes(sanitized)
				// Set to ResponseSchema field (what Antigravity expects)
				req.GenerationConfig.ResponseSchema = xjson.MustMarshal(sanitized)
				// Clear ResponseJsonSchema to avoid sending both
				req.GenerationConfig.ResponseJsonSchema = nil
			} else {
				slog.DebugContext(ctx, "failed to unmarshal response schema", slog.Any("error", err))
			}
		}
	}

	// Sanitize tool schemas and convert to Antigravity format
	hasTools := false

	for _, tool := range req.Tools {
		for _, fd := range tool.FunctionDeclarations {
			hasTools = true

			// CRITICAL: Antigravity API expects "parameters" field, not "parametersJsonSchema"
			// The Gemini transformer sets ParametersJsonSchema, but Antigravity uses strict
			// protobuf validation and only accepts "parameters" (lowercase, no camelCase)

			// Priority: ParametersJsonSchema first (set by Gemini transformer), then Parameters
			var schemaData json.RawMessage
			if len(fd.ParametersJsonSchema) > 0 {
				schemaData = fd.ParametersJsonSchema
			} else if len(fd.Parameters) > 0 {
				schemaData = fd.Parameters
			}

			if len(schemaData) > 0 {
				var schema map[string]any
				if err := json.Unmarshal(schemaData, &schema); err == nil {
					// Apply sanitization transformations
					sanitized := SanitizeJSONSchema(schema)
					// CRITICAL: Uppercase all type values (object -> OBJECT, string -> STRING)
					// Antigravity API expects uppercase types per protobuf spec
					// Reference: opencode-antigravity-auth/src/plugin/transform/gemini.ts toGeminiSchema()
					sanitized = UppercaseSchemaTypes(sanitized)
					// Set to Parameters field (what Antigravity expects)
					fd.Parameters = xjson.MustMarshal(sanitized)
					// Clear ParametersJsonSchema to avoid sending both
					fd.ParametersJsonSchema = nil
				} else {
					slog.DebugContext(ctx, "failed to unmarshal tool parameters", slog.String("tool", fd.Name), slog.Any("error", err))
				}
			}
		}
	}

	// B. Tool Config (VALIDATED mode for Claude/Antigravity)
	if hasTools {
		// Enforce VALIDATED mode
		if req.ToolConfig == nil {
			req.ToolConfig = &gemini.ToolConfig{}
		}

		if req.ToolConfig.FunctionCallingConfig == nil {
			req.ToolConfig.FunctionCallingConfig = &gemini.FunctionCallingConfig{}
		}

		req.ToolConfig.FunctionCallingConfig.Mode = "VALIDATED"

		// C. Tool Hardening Instruction
		hardeningMsg := "CRITICAL: DO NOT guess tool parameters. ONLY use the exact parameter structure defined in the tool schema. Parameter names are EXACT."

		if req.SystemInstruction == nil {
			req.SystemInstruction = &gemini.Content{
				Parts: []*gemini.Part{{Text: hardeningMsg}},
			}
		} else {
			// Append to existing system instruction
			req.SystemInstruction.Parts = append(req.SystemInstruction.Parts, &gemini.Part{Text: "\n\n" + hardeningMsg})
		}
	}

	// Inject Antigravity System Instruction (required for CLIProxy compatibility)
	// Sets role to "user" and prepends the instruction.
	if req.SystemInstruction == nil {
		req.SystemInstruction = &gemini.Content{
			Parts: []*gemini.Part{{Text: ANTIGRAVITY_SYSTEM_INSTRUCTION}},
		}
	} else if len(req.SystemInstruction.Parts) > 0 {
		firstPart := req.SystemInstruction.Parts[0]
		firstPart.Text = ANTIGRAVITY_SYSTEM_INSTRUCTION + "\n\n" + firstPart.Text
	} else {
		req.SystemInstruction.Parts = append([]*gemini.Part{{Text: ANTIGRAVITY_SYSTEM_INSTRUCTION}}, req.SystemInstruction.Parts...)
	}
	// Crucial: Set role to "user" for system instruction
	req.SystemInstruction.Role = "user"

	isClaude := strings.Contains(strings.ToLower(llmReq.Model), "claude")

	if isClaude {
		for _, content := range req.Contents {
			// Filter parts
			var newParts []*gemini.Part

			for _, part := range content.Parts {
				// Strip thinking parts
				if part.Thought {
					continue
				}

				newParts = append(newParts, part)
			}

			content.Parts = newParts
		}
	}

	return nil
}

func (t *Transformer) buildURL(llmReq *llm.Request) string {
	action := "generateContent"
	if llmReq.Stream != nil && *llmReq.Stream {
		action = "streamGenerateContent?alt=sse"
	}

	return fmt.Sprintf("%s/v1internal:%s", strings.TrimSuffix(t.config.BaseURL, "/"), action)
}

// TransformResponse transforms Antigravity response to unified response.
func (t *Transformer) TransformResponse(ctx context.Context, httpResp *httpclient.Response) (*llm.Response, error) {
	if httpResp == nil {
		return nil, fmt.Errorf("http response is nil")
	}

	if httpResp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP error %d: %s", httpResp.StatusCode, string(httpResp.Body))
	}

	// Antigravity returns { "response": { "candidates": [...] } }
	// We need to unwrap it before passing to Gemini transformer
	var envelope struct {
		Response json.RawMessage `json:"response"`
	}

	if err := json.Unmarshal(httpResp.Body, &envelope); err != nil {
		return nil, fmt.Errorf("failed to unmarshal antigravity response envelope: %w", err)
	}

	if len(envelope.Response) == 0 {
		return nil, fmt.Errorf("empty response field in antigravity response")
	}

	// Create a fake HTTP response with the unwrapped body
	fakeResp := &httpclient.Response{
		StatusCode: httpResp.StatusCode,
		Headers:    httpResp.Headers,
		Body:       envelope.Response,
	}

	// Use Gemini transformer to convert response
	return t.geminiTransformer.TransformResponse(ctx, fakeResp)
}

// TransformError transforms HTTP error.
func (t *Transformer) TransformError(ctx context.Context, rawErr *httpclient.Error) *llm.ResponseError {
	// Delegate to Gemini transformer
	return t.geminiTransformer.TransformError(ctx, rawErr)
}

// SetAPIKey updates the API key.
func (t *Transformer) SetAPIKey(apiKey string) {
	t.config.APIKey = apiKey
	t.initTokenProvider(apiKey)

	// Also update internal gemini transformer?
	// geminiTransformer interface doesn't expose SetAPIKey directly unless we assert it.
	if gt, ok := t.geminiTransformer.(*gemini.OutboundTransformer); ok {
		gt.SetAPIKey(apiKey)
	}
}

// SetBaseURL updates the base URL.
func (t *Transformer) SetBaseURL(baseURL string) {
	t.config.BaseURL = baseURL
	if gt, ok := t.geminiTransformer.(*gemini.OutboundTransformer); ok {
		gt.SetBaseURL(baseURL)
	}
}

// AggregateStreamChunks implements transformer.Outbound.
func (t *Transformer) AggregateStreamChunks(ctx context.Context, req *httpclient.Request, chunks []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
	mapped := make([]*httpclient.StreamEvent, len(chunks))
	for i, e := range chunks {
		mapped[i] = unwrapGeminiEvent(e)
	}
	return t.geminiTransformer.AggregateStreamChunks(ctx, req, mapped)
}

// TransformStream implements transformer.Outbound.
func (t *Transformer) TransformStream(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
	unwrappedStream := streams.Map(stream, unwrapGeminiEvent)
	return t.geminiTransformer.TransformStream(ctx, req, unwrappedStream)
}

// CustomizeExecutor implements pipeline.ChannelCustomizedExecutor.
// It wraps the standard executor with Antigravity-specific endpoint fallback logic.
func (t *Transformer) CustomizeExecutor(executor pipeline.Executor) pipeline.Executor {
	exec := NewExecutor(executor)
	if t.config.BaseURL != "" {
		exec.SetBaseURL(t.config.BaseURL)
	}

	return exec
}

func (t *Transformer) NewStreamAggregation(req *httpclient.Request) transformer.StreamAggregation {
	a := transformer.NewStreamAggregation(t.geminiTransformer, req)
	if a == nil {
		return nil
	}
	return &transformer.MappedStreamAggregation{StreamAggregation: a, Map: unwrapGeminiEvent}
}

func unwrapGeminiEvent(e *httpclient.StreamEvent) *httpclient.StreamEvent {
	if e == nil || len(e.Data) == 0 || string(e.Data) == "[DONE]" {
		return e
	}
	var wrapper struct {
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(e.Data, &wrapper) != nil || len(wrapper.Response) == 0 {
		return e
	}
	copy := *e
	copy.Data = wrapper.Response
	return &copy
}
