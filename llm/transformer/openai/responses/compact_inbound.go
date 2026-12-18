package responses

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

var _ transformer.Inbound = (*CompactInboundTransformer)(nil)

// CompactInboundTransformer implements transformer.Inbound for the OpenAI Responses Compact API.
type CompactInboundTransformer struct{}

// NewCompactInboundTransformer creates a new CompactInboundTransformer.
func NewCompactInboundTransformer() *CompactInboundTransformer {
	return &CompactInboundTransformer{}
}

// APIFormat returns the API format of the transformer.
func (t *CompactInboundTransformer) APIFormat() llm.APIFormat {
	return llm.APIFormatOpenAIResponseCompact
}

// TransformRequest transforms HTTP compact request to llm.Request.
func (t *CompactInboundTransformer) TransformRequest(ctx context.Context, httpReq *httpclient.Request) (*llm.Request, error) {
	if httpReq == nil {
		return nil, fmt.Errorf("%w: http request is nil", transformer.ErrInvalidRequest)
	}

	if len(httpReq.Body) == 0 {
		return nil, fmt.Errorf("%w: request body is empty", transformer.ErrInvalidRequest)
	}

	contentType := httpReq.Headers.Get("Content-Type")
	if contentType != "" && !strings.Contains(strings.ToLower(contentType), "application/json") {
		return nil, fmt.Errorf("%w: unsupported content type: %s", transformer.ErrInvalidRequest, contentType)
	}

	var req struct {
		CompactAPIRequest
		PreviousResponseID   json.RawMessage `json:"previous_response_id"`
		PromptCacheOptions   json.RawMessage `json:"prompt_cache_options"`
		PromptCacheRetention json.RawMessage `json:"prompt_cache_retention"`
		ServiceTier          json.RawMessage `json:"service_tier"`
	}
	if err := json.Unmarshal(httpReq.Body, &req); err != nil {
		return nil, fmt.Errorf("%w: failed to decode compact request: %w", transformer.ErrInvalidRequest, err)
	}

	if req.Model == "" {
		return nil, fmt.Errorf("%w: model is required", transformer.ErrInvalidRequest)
	}

	// Compact 不恢复父响应，视频回执必须能在本次输入中找到对应调用。
	media, err := inspectMedia(req.Input, nil, false, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", transformer.ErrInvalidRequest, err)
	}
	// Convert compact input to unified messages with flat function names.
	inputMessages, err := convertCompactInputToMessages(&req.Input)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to convert input: %w", transformer.ErrInvalidRequest, err)
	}

	llmReq := &llm.Request{
		Model:          req.Model,
		ResponsesMedia: media,
		Messages:       []llm.Message{},
		RequestType:    llm.RequestTypeCompact,
		APIFormat:      llm.APIFormatOpenAIResponseCompact,
		Stream:         lo.ToPtr(false),
		Compact: &llm.CompactRequest{
			Input:          inputMessages,
			Instructions:   req.Instructions,
			PromptCacheKey: req.PromptCacheKey,
		},
	}
	// Compaction replays the same history as /responses. Preserve native agent
	// messages rather than dropping the items unknown to the common model.
	items, err := buildRawOnlyFragments(req.Input, httpReq.Body, "input")
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	addRawField(&fields, "previous_response_id", req.PreviousResponseID)
	addRawField(&fields, "prompt_cache_options", req.PromptCacheOptions)
	addRawField(&fields, "prompt_cache_retention", req.PromptCacheRetention)
	addRawField(&fields, "service_tier", req.ServiceTier)
	if len(items) > 0 || len(fields) > 0 {
		ext := llm.EnsureOpenAIResponsesProviderExtensions(llmReq)
		ext.Request = &llm.OpenAIResponsesRequestExtensions{RawInputItems: items, RawFields: fields}
		if err := recordAdditionalTools(ext.Request); err != nil {
			return nil, err
		}
	}

	return llmReq, nil
}

// convertCompactInputToMessages encodes local call names at the compact boundary.
// Compact shares item decoding with Responses, but has no tool declaration
// validation step. Preserve that behavior for both compact input and output.
func convertCompactInputToMessages(input *Input) ([]llm.Message, error) {
	messages, err := convertInputToMessages(input)
	if err != nil {
		return nil, err
	}
	for i := range messages {
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			if call.Type == llm.ToolTypeFunction || call.Type == "" {
				call.Function.Name = flatFunctionName(call.Function.Namespace, call.Function.Name)
			}
		}
	}
	return messages, nil
}

// TransformResponse transforms llm.Response to HTTP compact response.
func (t *CompactInboundTransformer) TransformResponse(ctx context.Context, llmResp *llm.Response) (*httpclient.Response, error) {
	if llmResp == nil {
		return nil, fmt.Errorf("compact response is nil")
	}

	if llmResp.Compact == nil {
		return nil, fmt.Errorf("compact response missing compact data")
	}

	outputItems := convertCompactMessagesToItems(llmResp.Compact.Output)
	outputItems = insertNativeOutput(outputItems, llmResp.ResponsesOutput)

	var usage *Usage
	if llmResp.Usage != nil {
		usage = ConvertLLMUsageToResponsesUsage(llmResp.Usage)
	}

	body, err := json.Marshal(CompactAPIResponse{
		ID:           llmResp.Compact.ID,
		CreatedAt:    llmResp.Compact.CreatedAt,
		Object:       llmResp.Compact.Object,
		Model:        llmResp.Model,
		Instructions: llmResp.Compact.Instructions,
		Output:       outputItems,
		Usage:        usage,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal compact response: %w", err)
	}

	return &httpclient.Response{
		StatusCode: http.StatusOK,
		Body:       body,
		Headers: http.Header{
			"Content-Type":  []string{"application/json"},
			"Cache-Control": []string{"no-cache"},
		},
	}, nil
}

func convertCompactMessagesToItems(msgs []llm.Message) []Item {
	items := make([]Item, 0, len(msgs))

	for _, msg := range msgs {
		if msg.ResponsesToolSearch != nil || msg.Role == "tool" || len(msg.ToolCalls) > 0 {
			items = append(items, convertInputFromMessages([]llm.Message{msg}, llm.TransformOptions{ArrayInputs: lo.ToPtr(true)}).Items...)
			continue
		}
		items = append(items, buildReasoningItems(msg)...)
		items = append(items, convertCompactMessageToItems(msg)...)
	}

	return items
}

func convertCompactMessageToItems(msg llm.Message) []Item {
	role := msg.Role
	if role == "" {
		role = "assistant"
	}

	var items []Item
	var contentItems []Item
	annotationsAttached := false

	textItemType := "input_text"
	if role == "assistant" {
		textItemType = "output_text"
	}

	flushMessage := func() {
		if len(contentItems) == 0 {
			return
		}
		if !annotationsAttached {
			var attached bool
			contentItems, attached = attachAnnotationsToFirstTextItem(contentItems, msg.Annotations)
			annotationsAttached = attached
		}
		items = append(items, Item{
			ID:      msg.ID,
			Phase:   msg.ResponsesPhase,
			Type:    "message",
			Role:    role,
			Content: &Input{Items: contentItems},
			Status:  lo.ToPtr("completed"),
		})
		contentItems = nil
	}

	if msg.Content.Content != nil {
		contentItems = append(contentItems, Item{
			Type:        textItemType,
			Text:        msg.Content.Content,
			Annotations: []Annotation{},
		})
	}

	for _, part := range msg.Content.MultipleContent {
		switch part.Type {
		case "input_audio", "input_video_reference":
			if len(part.ResponsesMedia) > 0 {
				contentItems = append(contentItems, Item{Type: part.Type, Raw: part.ResponsesMedia})
			}
		case "text":
			if part.Text != nil {
				contentItems = append(contentItems, Item{
					Type:        textItemType,
					Text:        part.Text,
					Annotations: []Annotation{},
				})
			}
		case "image_url":
			if part.ImageURL != nil {
				contentItems = append(contentItems, Item{
					Type:     "input_image",
					ImageURL: lo.ToPtr(part.ImageURL.URL),
					Detail:   part.ImageURL.Detail,
				})
			}
		case "compaction", "compaction_summary":
			if part.Compact != nil {
				flushMessage()

				items = append(items, compactionItemFromPart(part, part.Type))
			}
		}
	}

	flushMessage()

	return items
}

// TransformStream is not supported for compact requests.
func (t *CompactInboundTransformer) TransformStream(
	ctx context.Context,
	stream streams.Stream[*llm.Response],
) (streams.Stream[*httpclient.StreamEvent], error) {
	return nil, fmt.Errorf("%w: compact does not support streaming", transformer.ErrInvalidRequest)
}

// AggregateStreamChunks is not supported for compact requests.
func (t *CompactInboundTransformer) AggregateStreamChunks(
	ctx context.Context,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return nil, llm.ResponseMeta{}, fmt.Errorf("compact does not support streaming")
}

// TransformError transforms errors to HTTP error responses.
func (t *CompactInboundTransformer) TransformError(ctx context.Context, rawErr error) *httpclient.Error {
	inbound := NewInboundTransformer()
	return inbound.TransformError(ctx, rawErr)
}
