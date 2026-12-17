package responses

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

// TransformStream transforms the unified llm.Response stream to OpenAI Responses API SSE events.
func (t *InboundTransformer) TransformStream(
	ctx context.Context,
	stream streams.Stream[*llm.Response],
) (streams.Stream[*httpclient.StreamEvent], error) {
	stream = streams.MapErr(stream, func(resp *llm.Response) (*llm.Response, error) {
		return mapResponseFunctionNames(resp, false), nil
	})
	return &responsesInboundStream{
		source:              stream,
		ctx:                 ctx,
		toolCalls:           make(map[int]*streamToolCall),
		transformerMetadata: make(map[string]any),
		reasoningItems:      make(map[string]*reasoningItemState),
	}, nil
}

// 思考摘要可能交错到达，每项的输出位置由首次出现顺序决定。
type reasoningItemState struct {
	id          string
	legacyID    string // 没有 Responses 元数据时用于区分签名分片。
	outputIndex int
	summary     strings.Builder
	signature   strings.Builder
}

// responsesInboundStream implements the stateful stream transformation.
//
//nolint:containedctx // Checked.
type responsesInboundStream struct {
	source streams.Stream[*llm.Response]
	ctx    context.Context

	// State tracking
	hasStarted            bool
	hasResponseCreated    bool
	hasMessageItemStarted bool
	hasContentPartStarted bool
	hasFinished           bool
	responseCompleted     bool
	pendingAnnotations    []llm.Annotation

	// Response metadata
	responseID string
	model      string
	createdAt  int64

	// Content tracking
	outputIndex    int
	contentIndex   int
	sequenceNumber int
	currentItemID  string

	// Content accumulation for items (used for emitting done events)
	accumulatedText strings.Builder
	reasoningItems  map[string]*reasoningItemState

	// Tool call tracking
	nativeIndexes       map[int]int
	terminalItems       []llm.ResponsesOutputItem
	toolCalls           map[int]*streamToolCall
	currentToolCallIdx  int
	toolCallItemStarted map[int]bool
	toolCallOutputIndex map[int]int // Maps tool call index to output index

	// Response accumulation using StreamAggregation
	usage               *llm.Usage
	aggregator          *StreamAggregation
	transformerMetadata map[string]any
	responseHeaders     http.Header
	responseHeadersSent bool

	// Event queue
	eventQueue []*httpclient.StreamEvent
	queueIndex int
	err        error

	// An emitted error or abnormal terminal already tells the client the outcome.
	// Suppress a second error event from the source stream or SSE writer.
	errorEventEmitted bool
}

func (s *responsesInboundStream) enqueueEvent(ev *StreamEvent) error {
	ev.SequenceNumber = s.sequenceNumber
	s.sequenceNumber++

	eventData, err := MarshalStreamEvent(ev)
	if err != nil {
		return err
	}

	streamEvent := &httpclient.StreamEvent{
		Type: string(ev.Type),
		Data: eventData,
	}
	s.attachResponseHeaders(streamEvent)

	s.eventQueue = append(s.eventQueue, streamEvent)

	// Use aggregator to accumulate state for response.completed
	if s.aggregator == nil {
		s.aggregator = NewStreamAggregation()
	}

	s.aggregator.processEvent(ev)

	return nil
}

//nolint:maintidx,gocognit // It is complex and hard to split.
func (s *responsesInboundStream) Next() bool {
	// If we have events in the queue, return them first
	if s.queueIndex < len(s.eventQueue) {
		return true
	}

	// Once a terminal outcome is emitted, do not convert a later source error
	// into a second terminal event.
	if s.responseCompleted {
		return false
	}

	// Clear the queue and reset index for new events
	s.eventQueue = nil
	s.queueIndex = 0

	// Try to get the next chunk from source
	if !s.source.Next() {
		knownAbnormalEnd := s.hasFinished && s.aggregator.status != "" && s.aggregator.status != "in_progress" && s.aggregator.status != "completed"
		if s.err == nil && !s.errorEventEmitted && (s.source.Err() == nil || knownAbnormalEnd) && s.hasFinished && !s.responseCompleted {
			if err := s.enqueueTerminalResponse(); err != nil {
				s.err = err
				return false
			}
			if s.aggregator.status != "completed" {
				s.errorEventEmitted = true
			}

			return s.Next()
		}

		// Source stream ended - check if we need to emit an error event
		if s.err == nil && !s.errorEventEmitted && s.source.Err() != nil {
			sourceErr := s.source.Err()
			// Don't emit error event for client cancellation
			if errors.Is(sourceErr, context.Canceled) {
				slog.DebugContext(s.ctx, "stream canceled by client")
				return false
			}
			if errors.Is(sourceErr, context.DeadlineExceeded) {
				slog.DebugContext(s.ctx, "stream deadline exceeded")
				return false
			}
			// Emit an error event for upstream failures
			if err := s.emitStreamErrorEvent(sourceErr); err != nil {
				s.err = fmt.Errorf("failed to enqueue stream error event: %w", err)
				return false
			}

			return s.Next()
		}

		return false
	}

	chunk := s.source.Current()
	if chunk == nil {
		return s.Next() // Try next chunk
	}

	// Handle [DONE] marker
	if chunk.Object == "[DONE]" {
		return s.Next() // Try next chunk
	}

	if headers, ok := responseTransportHeaders(chunk.TransformerMetadata); ok {
		s.responseHeaders = headers
	}
	if raw, ok := rawResponseMetadataEvent(chunk.TransformerMetadata); ok {
		event := &httpclient.StreamEvent{
			Type: string(StreamEventTypeResponseMetadata),
			Data: raw,
		}
		s.attachResponseHeaders(event)
		s.eventQueue = append(s.eventQueue, event)
		return s.Next()
	}

	// Initialize response metadata from first chunk
	if s.responseID == "" && chunk.ID != "" {
		s.responseID = chunk.ID
	}

	if s.model == "" && chunk.Model != "" {
		s.model = chunk.Model
	}

	// Track createdAt
	if s.createdAt == 0 && chunk.Created != 0 {
		s.createdAt = chunk.Created
	}

	// Track usage
	if chunk.Usage != nil {
		s.usage = chunk.Usage
	}

	if len(chunk.TransformerMetadata) > 0 {
		s.mergeTransformerMetadata(chunk.TransformerMetadata)
	}

	// Generate response.created event if this is the first chunk
	if !s.hasResponseCreated {
		s.hasResponseCreated = true

		response := &Response{
			Object:    "response",
			ID:        s.responseID,
			Model:     s.model,
			CreatedAt: s.createdAt,
			Status:    lo.ToPtr("in_progress"),
			Output:    []Item{},
		}

		if s.usage != nil {
			response.Usage = ConvertLLMUsageToResponsesUsage(s.usage)
		}
		err := s.enqueueEvent(&StreamEvent{
			Type:     StreamEventTypeResponseCreated,
			Response: response,
		})
		if err != nil {
			s.err = fmt.Errorf("failed to enqueue response.created event: %w", err)
			return false
		}

		// Also emit response.in_progress
		err = s.enqueueEvent(&StreamEvent{
			Type:     StreamEventTypeResponseInProgress,
			Response: response,
		})
		if err != nil {
			s.err = fmt.Errorf("failed to enqueue response.in_progress event: %w", err)
			return false
		}
	}

	if chunk.Error != nil {
		s.aggregator.responseError = responseStreamError(chunk.Error)
	}

	if err := s.handleNativeOutput(chunk.ResponsesOutput); err != nil {
		s.err = err
		return false
	}
	// Process choices
	if len(chunk.Choices) > 0 {
		choice := chunk.Choices[0]

		openIDs, _ := chunk.TransformerMetadata[responsesOpenReasoningIDsKey].([]string)
		for _, id := range openIDs {
			if _, err := s.ensureReasoningItem(id, ""); err != nil {
				s.err = err
				return false
			}
		}
		if choice.Delta != nil {
			if err := s.handleReasoningDelta(choice.Delta, chunk.TransformerMetadata); err != nil {
				s.err = err
				return false
			}
		}

		if choice.Message != nil && len(choice.Message.Annotations) > 0 {
			s.pendingAnnotations = append(s.pendingAnnotations, choice.Message.Annotations...)
		}
		if choice.Delta != nil && len(choice.Delta.Annotations) > 0 {
			s.pendingAnnotations = append(s.pendingAnnotations, choice.Delta.Annotations...)
		}

		// Handle text content delta
		if choice.Delta != nil && choice.Delta.Content.Content != nil && *choice.Delta.Content.Content != "" {
			if err := s.handleTextContent(choice.Delta.ID, choice.Delta.Content.Content, openIDs); err != nil {
				s.err = err
				return false
			}
		}
		if choice.Delta != nil && len(choice.Delta.Content.MultipleContent) > 0 {
			if err := s.handleCompactionContent(choice.Delta.Content.MultipleContent); err != nil {
				s.err = err
				return false
			}
		}

		// Handle tool calls
		if choice.Delta != nil && len(choice.Delta.ToolCalls) > 0 {
			if err := s.handleToolCalls(choice.Delta.ToolCalls); err != nil {
				s.err = err
				return false
			}
		}

		// Handle finish reason
		if choice.FinishReason != nil && !s.hasFinished {
			s.hasFinished = true
			// 中转可能省略 response.created，或仅在终态返回真实的响应编号。
			if chunk.ID != "" {
				s.aggregator.responseID = chunk.ID
			}
			if chunk.Model != "" {
				s.aggregator.model = chunk.Model
			}
			if chunk.Created != 0 {
				s.aggregator.createdAt = chunk.Created
			}
			if chunk.PreviousResponseID != nil {
				s.aggregator.previousResponseID = chunk.PreviousResponseID
			}

			// Map the finish_reason to the final Responses status and event type.
			switch *choice.FinishReason {
			case "length":
				s.aggregator.status = "incomplete"
				s.aggregator.incompleteDetails = &ResponseIncompleteDetails{Reason: "max_output_tokens"}
			case "content_filter":
				s.aggregator.status = "incomplete"
				s.aggregator.incompleteDetails = &ResponseIncompleteDetails{Reason: "content_filter"}
			case "error":
				s.aggregator.status = "failed"
			case "cancelled", "canceled":
				s.aggregator.status = "cancelled"
			}

			// Close any open content parts
			if err := s.closeCurrentContentPart(); err != nil {
				s.err = err
				return false
			}

			// Close any open output items
			if err := s.closeCurrentOutputItem(); err != nil {
				s.err = err
				return false
			}
		}
	}

	if chunk.ServiceTier != "" && s.aggregator != nil {
		s.aggregator.serviceTier = lo.ToPtr(chunk.ServiceTier)
	}
	// Emit after finish only when usage carries real counts. Zero placeholders
	// must not hide a later authoritative usage chunk.
	if chunk.Usage.HasRealCounts() && s.hasFinished && !s.responseCompleted {
		if err := s.enqueueTerminalResponse(); err != nil {
			s.err = err
			return false
		}
		if s.aggregator.status != "completed" {
			s.errorEventEmitted = true
		}
	}

	// Continue to the next event
	return s.Next()
}

func (s *responsesInboundStream) handleNativeOutput(items []llm.ResponsesOutputItem) error {
	for _, native := range items {
		index, seen := s.nativeIndexes[native.Index]
		if native.Event == "" && !seen {
			s.terminalItems = append(s.terminalItems, native)
			continue
		}
		if !seen {
			if err := s.closeMessageItem(); err != nil {
				return err
			}
			if s.nativeIndexes == nil {
				s.nativeIndexes = make(map[int]int)
			}
			index = s.reserveOutputIndex(native.Index)
			s.nativeIndexes[native.Index] = index
		}
		if native.Event == "" {
			observed := s.aggregator.lastItemByOutputIndex(index)
			if observed == nil {
				return fmt.Errorf("missing native output at index %d", index)
			}
			observed.snapshot, _ = mergeOutputItem(observed.snapshot, native.Raw, !observed.done)
			continue
		}
		var item Item
		if err := json.Unmarshal(native.Raw, &item); err != nil {
			return err
		}
		if err := s.enqueueEvent(&StreamEvent{Type: StreamEventType(native.Event), OutputIndex: index, Item: &item}); err != nil {
			return err
		}
	}
	return nil
}

// enqueueTerminalResponse serves both the final usage chunk and clean stream end.
func (s *responsesInboundStream) enqueueTerminalResponse() error {
	if s.aggregator.status == "" || s.aggregator.status == "in_progress" {
		s.aggregator.status = "completed"
	}
	response := s.aggregator.buildResponse()
	response.Output = insertNativeOutput(response.Output, s.terminalItems)
	for _, item := range response.Output {
		if item.Type == "message" && item.Content != nil {
			for i := range item.Content.Items {
				part := &item.Content.Items[i]
				if part.Type == "output_text" && part.Annotations == nil {
					part.Annotations = []Annotation{}
				}
			}
		}
	}
	if s.usage != nil {
		response.Usage = ConvertLLMUsageToResponsesUsage(s.usage)
	}
	if calls := getResponseWebSearchCallsFromMetadata(s.transformerMetadata); len(calls) > 0 {
		response.Output = append(append([]Item(nil), calls...), response.Output...)
	}

	if raw, ok := s.transformerMetadata[responsesTerminalDetailsTransformerMetadataKey]; ok {
		// Metadata may have crossed a JSON serialization boundary.
		data, err := json.Marshal(raw)
		if err != nil {
			return fmt.Errorf("failed to encode terminal details: %w", err)
		}
		var details responsesTerminalDetails
		if err := json.Unmarshal(data, &details); err != nil {
			return fmt.Errorf("failed to decode terminal details: %w", err)
		}
		if details.Error != nil {
			response.Error = details.Error
		}
		if details.IncompleteDetails != nil {
			response.IncompleteDetails = details.IncompleteDetails
		}
	}

	eventType := responseTerminalEventType(response.Status)
	if err := s.enqueueEvent(&StreamEvent{Type: eventType, Response: response}); err != nil {
		return fmt.Errorf("failed to enqueue terminal response: %w", err)
	}
	s.responseCompleted = true
	return nil
}

func (s *responsesInboundStream) mergeTransformerMetadata(metadata map[string]any) {
	if len(metadata) == 0 {
		return
	}

	if details, ok := metadata[responsesTerminalDetailsTransformerMetadataKey]; ok {
		s.transformerMetadata[responsesTerminalDetailsTransformerMetadataKey] = details
	}

	if calls := getResponseWebSearchCallsFromMetadata(metadata); len(calls) > 0 {
		for _, call := range calls {
			appendResponseWebSearchCallMetadata(s.transformerMetadata, call)
		}
	}
}

func rawResponseMetadataEvent(metadata map[string]any) ([]byte, bool) {
	if len(metadata) == 0 {
		return nil, false
	}

	value := metadata[responseMetadataTransformerMetadataKey]
	switch raw := value.(type) {
	case json.RawMessage:
		return append([]byte(nil), raw...), len(raw) > 0
	case []byte:
		return append([]byte(nil), raw...), len(raw) > 0
	default:
		return nil, false
	}
}

func responseTransportHeaders(metadata map[string]any) (http.Header, bool) {
	if len(metadata) == 0 {
		return nil, false
	}

	headers, ok := metadata[responseHeadersTransformerMetadataKey].(http.Header)
	if !ok || len(headers) == 0 {
		return nil, false
	}

	return headers.Clone(), true
}

func (s *responsesInboundStream) attachResponseHeaders(event *httpclient.StreamEvent) {
	if event == nil || s.responseHeadersSent || len(s.responseHeaders) == 0 {
		return
	}

	event.Headers = s.responseHeaders.Clone()
	s.responseHeadersSent = true
}

func getResponsesReasoningItemMetadata(metadata map[string]any) (responsesReasoningItemMetadata, bool) {
	if len(metadata) == 0 {
		return responsesReasoningItemMetadata{}, false
	}

	raw, ok := metadata[responsesReasoningItemTransformerMetadataKey]
	if !ok || raw == nil {
		return responsesReasoningItemMetadata{}, false
	}

	if item, ok := raw.(responsesReasoningItemMetadata); ok {
		return item, item.ID != ""
	}

	data, err := json.Marshal(raw)
	if err != nil {
		return responsesReasoningItemMetadata{}, false
	}

	var item responsesReasoningItemMetadata
	if err := json.Unmarshal(data, &item); err != nil {
		return responsesReasoningItemMetadata{}, false
	}

	return item, item.ID != ""
}

func (s *responsesInboundStream) handleReasoningDelta(delta *llm.Message, metadata map[string]any) error {
	content := lo.FromPtr(delta.ReasoningContent)
	signature := lo.FromPtr(delta.ReasoningSignature)
	if content == "" && signature == "" {
		return nil
	}

	meta, scoped := getResponsesReasoningItemMetadata(metadata)
	legacyID := ""
	if !scoped && signature != "" {
		legacyID = delta.ID
	}
	item, err := s.ensureReasoningItem(meta.ID, legacyID)
	if err != nil {
		return err
	}

	if content != "" {
		if err := s.emitReasoningContent(item, content); err != nil {
			return err
		}
	}

	if signature == "" {
		return nil
	}
	if scoped {
		// 完整签名替换同一项的临时值。
		item.signature.Reset()
	}
	item.signature.WriteString(signature)
	standalone := !scoped && delta.ID == "" && delta.ReasoningContent == nil
	if (scoped && meta.Done) || standalone {
		return s.closeReasoningItem(meta.ID)
	}
	return nil
}

func (s *responsesInboundStream) ensureReasoningItem(sourceID, legacyID string) (*reasoningItemState, error) {
	// 没有 Responses 项目编号的分片共用空键，只有明确换了签名编号才分块。
	if item := s.reasoningItems[sourceID]; item != nil {
		if item.legacyID == "" {
			item.legacyID = legacyID
		}
		if legacyID == "" || item.legacyID == legacyID {
			return item, nil
		}
		if err := s.closeReasoningItem(sourceID); err != nil {
			return nil, err
		}
	}

	if err := s.closeMessageItem(); err != nil {
		return nil, err
	}

	// 先分配输出位置，签名可以乱序到达。
	item := &reasoningItemState{id: sourceID, legacyID: legacyID, outputIndex: s.outputIndex}
	if item.id == "" {
		item.id = legacyID
	}
	if item.id == "" {
		item.id = generateItemID()
	}
	s.outputIndex++
	s.reasoningItems[sourceID] = item

	err := s.enqueueEvent(&StreamEvent{
		Type:        StreamEventTypeOutputItemAdded,
		OutputIndex: item.outputIndex,
		Item: &Item{
			ID:      item.id,
			Type:    "reasoning",
			Status:  lo.ToPtr("in_progress"),
			Summary: []ReasoningSummary{},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to enqueue output_item.added event: %w", err)
	}
	return item, nil
}

func (s *responsesInboundStream) emitReasoningContent(item *reasoningItemState, content string) error {
	if item.summary.Len() == 0 {
		err := s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeReasoningSummaryPartAdded,
			ItemID:       &item.id,
			OutputIndex:  item.outputIndex,
			SummaryIndex: lo.ToPtr(0),
			Part:         &StreamEventContentPart{Type: "summary_text"},
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue reasoning_summary_part.added event: %w", err)
		}
	}

	item.summary.WriteString(content)
	err := s.enqueueEvent(&StreamEvent{
		Type:         StreamEventTypeReasoningSummaryTextDelta,
		ItemID:       &item.id,
		OutputIndex:  item.outputIndex,
		SummaryIndex: lo.ToPtr(0),
		Delta:        content,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue reasoning_summary_text.delta event: %w", err)
	}
	return nil
}

func (s *responsesInboundStream) closeOpenReasoningItems(keepOpen []string) error {
	// 按首次出现顺序关闭已结束的思考项。
	ids := lo.Keys(s.reasoningItems)
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Compare(s.reasoningItems[a].outputIndex, s.reasoningItems[b].outputIndex)
	})
	for _, id := range ids {
		if slices.Contains(keepOpen, id) {
			continue
		}
		if err := s.closeReasoningItem(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *responsesInboundStream) handleTextContent(id string, content *string, openIDs []string) error {
	if err := s.closeOpenReasoningItems(openIDs); err != nil {
		return err
	}

	// Start message output item if not started
	if !s.hasMessageItemStarted {
		s.hasMessageItemStarted = true

		s.currentItemID = id
		if id == "" {
			s.currentItemID = generateItemID()
		}

		err := s.enqueueEvent(&StreamEvent{
			Type:        StreamEventTypeOutputItemAdded,
			OutputIndex: s.outputIndex,
			Item: &Item{
				ID:      s.currentItemID,
				Type:    "message",
				Status:  lo.ToPtr("in_progress"),
				Role:    "assistant",
				Content: &Input{Items: []Item{}},
			},
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue output_item.added event: %w", err)
		}
	}

	// Start content part if not started
	if !s.hasContentPartStarted {
		s.hasContentPartStarted = true

		textPartItems, _ := attachAnnotationsToFirstTextItem([]Item{{
			Type:        "output_text",
			Annotations: []Annotation{},
		}}, s.pendingAnnotations)

		err := s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeContentPartAdded,
			ItemID:       &s.currentItemID,
			OutputIndex:  s.outputIndex,
			ContentIndex: &s.contentIndex,
			Part: &StreamEventContentPart{
				Type:        "output_text",
				Text:        "",
				Annotations: textPartItems[0].Annotations,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue content_part.added event: %w", err)
		}
		// Keep pendingAnnotations until output_item.done so the final message item preserves them.
	}

	// Accumulate text content
	s.accumulatedText.WriteString(*content)

	// Emit output_text.delta
	err := s.enqueueEvent(&StreamEvent{
		Type:         StreamEventTypeOutputTextDelta,
		ItemID:       &s.currentItemID,
		OutputIndex:  s.outputIndex,
		ContentIndex: &s.contentIndex,
		Delta:        *content,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue output_text.delta event: %w", err)
	}

	return nil
}

func (s *responsesInboundStream) handleCompactionContent(parts []llm.MessageContentPart) error {
	for _, part := range parts {
		if (part.Type != "compaction" && part.Type != "compaction_summary") || part.Compact == nil {
			continue
		}

		if err := s.closeCurrentOutputItem(); err != nil {
			return err
		}

		item := compactionItemFromPart(part, part.Type)
		if item.ID == "" {
			item.ID = generateItemID()
		}

		for _, eventType := range []StreamEventType{StreamEventTypeOutputItemAdded, StreamEventTypeOutputItemDone} {
			if err := s.enqueueEvent(&StreamEvent{
				Type:        eventType,
				OutputIndex: s.outputIndex,
				Item:        &item,
			}); err != nil {
				return fmt.Errorf("failed to enqueue compaction %s event: %w", eventType, err)
			}
		}

		s.outputIndex++
	}

	return nil
}

func (s *responsesInboundStream) handleToolCalls(toolCalls []llm.ToolCall) error {
	if err := s.closeMessageItem(); err != nil {
		return err
	}

	// 有编号的思考项可能在工具参数之后才收到签名。无编号的分片需要在此处分块。
	if s.reasoningItems[""] != nil {
		if err := s.closeReasoningItem(""); err != nil {
			return err
		}
	}

	if s.toolCallItemStarted == nil {
		s.toolCallItemStarted = make(map[int]bool)
	}

	if s.toolCallOutputIndex == nil {
		s.toolCallOutputIndex = make(map[int]int)
	}

	for _, tc := range toolCalls {
		toolCallIndex := tc.Index
		completed, _ := tc.TransformerMetadata[responsesToolCallCompletedMetadataKey].(bool)
		if stored := s.toolCalls[toolCallIndex]; stored != nil && stored.TransformerMetadata[responsesToolCallCompletedMetadataKey] == true {
			// 完整终态可以补充加密标记，但不能再次发送已完成的调用。
			if item := s.aggregator.lastItemByOutputIndex(s.toolCallOutputIndex[toolCallIndex]); item != nil {
				if tc.Responses != nil {
					if tc.Responses.EncryptedContent != nil {
						item.EncryptedContent = tc.Responses.EncryptedContent
					}
					if tc.Responses.Status != nil {
						item.Status = *tc.Responses.Status
					}
				}
				if args := encryptedFunctionArgs(tc); args != nil {
					item.EncryptedFunctionArgs = args
				}
			}
			continue
		}

		// Initialize tool call tracking if needed
		if _, ok := s.toolCalls[toolCallIndex]; !ok {
			if err := s.initToolCall(tc); err != nil {
				return err
			}
		}
		mergeCallDetails(&s.toolCalls[toolCallIndex].ToolCall, tc.Responses)
		retainEncryptedFunctionArgs(&s.toolCalls[toolCallIndex].ToolCall, encryptedFunctionArgs(tc))

		// Process delta based on tool type
		switch {
		case tc.ResponseCustomToolCall != nil:
			if err := s.handleCustomToolCallDelta(tc); err != nil {
				return err
			}
		default:
			if err := s.handleFunctionCallDelta(tc); err != nil {
				return err
			}
		}
		if completed {
			if err := s.closeToolCallItem(toolCallIndex); err != nil {
				return err
			}
		}
	}

	return nil
}

func (s *responsesInboundStream) initToolCall(tc llm.ToolCall) error {
	toolCallIndex := tc.Index

	s.toolCalls[toolCallIndex] = &streamToolCall{ToolCall: llm.ToolCall{
		Index:               toolCallIndex,
		ID:                  tc.ID,
		Type:                tc.Type,
		Responses:           tc.Responses,
		TransformerMetadata: encryptedFunctionArgsMetadata(encryptedFunctionArgs(tc)),
		Function: llm.FunctionCall{
			Name:      tc.Function.Name,
			Namespace: tc.Function.Namespace,
			Arguments: "",
		},
	}}

	if custom := tc.ResponseCustomToolCall; custom != nil {
		copy := *custom
		copy.Input = ""
		s.toolCalls[toolCallIndex].ResponseCustomToolCall = &copy
	}

	// A Responses function_call must include its name in output_item.added for
	// clients to route it. Some upstreams provide that identity only in a later
	// arguments delta or done event, so retain the call until it is known.
	if tc.ResponseCustomToolCall == nil && tc.Function.Name == "" {
		return nil
	}

	return s.startToolCallItem(toolCallIndex)
}

// 保留工具的原始位置，其他输出仍按先后顺序占用空位。
func (s *responsesInboundStream) reserveOutputIndex(preferred int) int {
	index := s.outputIndex
	if preferred >= 0 && preferred < 1024 && s.aggregator.lastItemByOutputIndex(preferred) == nil {
		index = preferred
	}
	for s.outputIndex == index || s.aggregator.lastItemByOutputIndex(s.outputIndex) != nil {
		s.outputIndex++
	}
	return index
}

func (s *responsesInboundStream) startToolCallItem(toolCallIndex int) error {
	if s.toolCallItemStarted[toolCallIndex] {
		return nil
	}

	tc := s.toolCalls[toolCallIndex]

	itemID := tc.itemID()
	if itemID == "" {
		itemID = generateItemID()
	}

	item := toolCallItem(tc.ToolCall)
	item.ID = itemID
	item.Status = lo.ToPtr("in_progress")
	item.Arguments = ""
	if item.Input != nil {
		item.Input = lo.ToPtr("")
	}
	preferred := s.outputIndex
	if tc.Responses != nil && tc.Responses.Position != nil {
		preferred = *tc.Responses.Position
	}
	index := s.reserveOutputIndex(preferred)
	if err := s.enqueueEvent(&StreamEvent{Type: StreamEventTypeOutputItemAdded, OutputIndex: index, Item: &item}); err != nil {
		return fmt.Errorf("failed to enqueue output_item.added event: %w", err)
	}

	s.toolCallItemStarted[toolCallIndex] = true
	s.toolCallOutputIndex[toolCallIndex] = index
	s.currentItemID = itemID

	return nil
}

func (s *responsesInboundStream) handleFunctionCallDelta(tc llm.ToolCall) error {
	toolCallIndex := tc.Index
	storedToolCall := s.toolCalls[toolCallIndex]
	if tc.ID != "" {
		storedToolCall.ID = tc.ID
	}
	if tc.Type != "" {
		storedToolCall.Type = tc.Type
	}
	if tc.Function.Name != "" {
		storedToolCall.Function.Name = tc.Function.Name
	}
	if tc.Function.Namespace != "" {
		storedToolCall.Function.Namespace = tc.Function.Namespace
	}
	storedToolCall.appendInput(tc.Function.Arguments)

	argumentsToEmit := tc.Function.Arguments
	if !s.toolCallItemStarted[toolCallIndex] {
		if storedToolCall.Function.Name == "" {
			return nil
		}

		if err := s.startToolCallItem(toolCallIndex); err != nil {
			return err
		}

		// Arguments received before the identity became available have not been
		// emitted. Replay the complete buffered payload after output_item.added.
		argumentsToEmit = storedToolCall.Function.Arguments
	}

	if argumentsToEmit != "" {
		itemID := storedToolCall.itemID()
		if itemID == "" {
			itemID = s.currentItemID
		}

		err := s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeFunctionCallArgumentsDelta,
			ItemID:       &itemID,
			OutputIndex:  s.toolCallOutputIndex[toolCallIndex],
			ContentIndex: lo.ToPtr(0),
			Delta:        argumentsToEmit,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue function_call_arguments.delta event: %w", err)
		}
	}

	return nil
}

func (s *responsesInboundStream) handleCustomToolCallDelta(tc llm.ToolCall) error {
	toolCallIndex := tc.Index
	s.toolCalls[toolCallIndex].appendInput(tc.ResponseCustomToolCall.Input)

	if tc.ResponseCustomToolCall.Input != "" {
		itemID := s.toolCalls[toolCallIndex].itemID()
		if itemID == "" {
			itemID = s.currentItemID
		}

		err := s.enqueueEvent(&StreamEvent{
			Type:        StreamEventTypeCustomToolCallInputDelta,
			ItemID:      &itemID,
			OutputIndex: s.toolCallOutputIndex[toolCallIndex],
			Delta:       tc.ResponseCustomToolCall.Input,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue custom_tool_call_input.delta event: %w", err)
		}
	}

	return nil
}

func (s *responsesInboundStream) closeReasoningItem(sourceID string) error {
	state := s.reasoningItems[sourceID]
	fullReasoning := state.summary.String()
	hadSummaryPart := fullReasoning != ""

	// Emit reasoning summary done events only if we started the summary part.
	if hadSummaryPart {
		// Emit reasoning_summary_text.done with accumulated text
		err := s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeReasoningSummaryTextDone,
			ItemID:       &state.id,
			OutputIndex:  state.outputIndex,
			SummaryIndex: lo.ToPtr(0),
			Text:         fullReasoning,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue reasoning_summary_text.done event: %w", err)
		}

		// Emit reasoning_summary_part.done
		err = s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeReasoningSummaryPartDone,
			ItemID:       &state.id,
			OutputIndex:  state.outputIndex,
			SummaryIndex: lo.ToPtr(0),
			Part: &StreamEventContentPart{
				Type: "summary_text",
				Text: fullReasoning,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue reasoning_summary_part.done event: %w", err)
		}
	}

	var encryptedContent *string
	if state.signature.Len() > 0 {
		encryptedContent = lo.ToPtr(state.signature.String())
	}

	var summary []ReasoningSummary
	if hadSummaryPart {
		summary = []ReasoningSummary{{
			Type: "summary_text",
			Text: fullReasoning,
		}}
	} else {
		summary = []ReasoningSummary{}
	}

	item := Item{
		ID:               state.id,
		Type:             "reasoning",
		Summary:          summary,
		EncryptedContent: encryptedContent,
	}

	err := s.enqueueEvent(&StreamEvent{
		Type:        StreamEventTypeOutputItemDone,
		OutputIndex: state.outputIndex,
		Item:        &item,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue output_item.done event: %w", err)
	}

	delete(s.reasoningItems, sourceID)
	return nil
}

func (s *responsesInboundStream) closeMessageItem() error {
	if !s.hasMessageItemStarted {
		return nil
	}

	s.hasMessageItemStarted = false
	fullText := s.accumulatedText.String()

	// Close content part first
	if err := s.closeCurrentContentPart(); err != nil {
		return err
	}

	// Emit output_item.done with complete message content
	item := Item{
		ID:     s.currentItemID,
		Type:   "message",
		Status: lo.ToPtr("completed"),
		Role:   "assistant",
		Content: &Input{
			Items: []Item{{
				Type:        "output_text",
				Text:        &fullText,
				Annotations: []Annotation{},
			}},
		},
	}
	item.Content.Items, _ = attachAnnotationsToFirstTextItem(item.Content.Items, s.pendingAnnotations)
	s.pendingAnnotations = nil

	err := s.enqueueEvent(&StreamEvent{
		Type:        StreamEventTypeOutputItemDone,
		OutputIndex: s.outputIndex,
		Item:        &item,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue output_item.done event: %w", err)
	}

	s.outputIndex++
	s.contentIndex = 0
	s.accumulatedText.Reset()

	return nil
}

func (s *responsesInboundStream) closeCurrentContentPart() error {
	if !s.hasContentPartStarted {
		return nil
	}

	s.hasContentPartStarted = false
	fullText := s.accumulatedText.String()

	// Emit output_text.done with accumulated text
	err := s.enqueueEvent(&StreamEvent{
		Type:         StreamEventTypeOutputTextDone,
		ItemID:       &s.currentItemID,
		OutputIndex:  s.outputIndex,
		ContentIndex: &s.contentIndex,
		Text:         fullText,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue output_text.done event: %w", err)
	}

	// Emit content_part.done with full text
	contentPartItems, _ := attachAnnotationsToFirstTextItem([]Item{{
		Type:        "output_text",
		Text:        lo.ToPtr(fullText),
		Annotations: []Annotation{},
	}}, s.pendingAnnotations)

	err = s.enqueueEvent(&StreamEvent{
		Type:         StreamEventTypeContentPartDone,
		ItemID:       &s.currentItemID,
		OutputIndex:  s.outputIndex,
		ContentIndex: &s.contentIndex,
		Part: &StreamEventContentPart{
			Type:        "output_text",
			Text:        fullText,
			Annotations: contentPartItems[0].Annotations,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue content_part.done event: %w", err)
	}

	return nil
}

func (s *responsesInboundStream) closeCurrentOutputItem() error {
	if err := s.closeMessageItem(); err != nil {
		return err
	}
	if err := s.closeOpenReasoningItems(nil); err != nil {
		return err
	}

	// A later item can arrive while an earlier tool is still receiving arguments.
	// Only a successful response finish certifies all accumulated tool inputs.
	if !s.hasFinished || (s.aggregator.status != "" && s.aggregator.status != "in_progress" && s.aggregator.status != "completed") {
		return nil
	}
	indices := lo.Keys(s.toolCalls)
	slices.Sort(indices)
	for _, idx := range indices {
		if err := s.closeToolCallItem(idx); err != nil {
			return err
		}
	}
	return nil
}

func (s *responsesInboundStream) closeToolCallItem(idx int) error {
	if !s.toolCallItemStarted[idx] {
		return nil
	}
	tc := s.toolCalls[idx]
	itemID := tc.itemID()
	if itemID == "" {
		itemID = s.currentItemID
	}

	switch {
	case tc.ResponseCustomToolCall != nil:
		// Custom tool call - emit custom_tool_call_input.done then output_item.done
		fullInput := tc.ResponseCustomToolCall.Input

		err := s.enqueueEvent(&StreamEvent{
			Type:        StreamEventTypeCustomToolCallInputDone,
			ItemID:      &itemID,
			OutputIndex: s.toolCallOutputIndex[idx],
			Input:       fullInput,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue custom_tool_call_input.done event: %w", err)
		}

	default:
		// Function call - emit function_call_arguments.done then output_item.done
		err := s.enqueueEvent(&StreamEvent{
			Type:        StreamEventTypeFunctionCallArgumentsDone,
			ItemID:      &itemID,
			OutputIndex: s.toolCallOutputIndex[idx],
			CallID:      tc.ID,
			Name:        tc.Function.Name,
			Namespace:   tc.Function.Namespace,
			Arguments:   tc.Function.Arguments,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue function_call_arguments.done event: %w", err)
		}

	}
	item := toolCallItem(tc.ToolCall)
	item.ID = itemID
	item.Status = lo.ToPtr("completed")
	if tc.Responses != nil && tc.Responses.Status != nil && *tc.Responses.Status != "in_progress" {
		item.Status = tc.Responses.Status
	}
	if err := s.enqueueEvent(&StreamEvent{Type: StreamEventTypeOutputItemDone, OutputIndex: s.toolCallOutputIndex[idx], Item: &item}); err != nil {
		return fmt.Errorf("failed to enqueue output_item.done event: %w", err)
	}

	s.toolCallItemStarted[idx] = false
	if tc.TransformerMetadata == nil {
		tc.TransformerMetadata = make(map[string]any)
	}
	tc.TransformerMetadata[responsesToolCallCompletedMetadataKey] = true

	return nil
}

func (s *responsesInboundStream) emitStreamErrorEvent(err error) error {
	code, message := classifyStreamError(err)
	var responseErr *llm.ResponseError
	errors.As(err, &responseErr)

	if s.hasResponseCreated {
		response := s.buildFailedResponse(code, message)
		if responseErr != nil {
			if responseErr.Detail.Type != "" {
				response.Error.Type = responseErr.Detail.Type
			}
			response.Error.Param = responseErr.Detail.Param
		}
		if err := s.enqueueEvent(&StreamEvent{
			Type:     StreamEventTypeResponseFailed,
			Response: response,
		}); err != nil {
			return err
		}
	} else {
		if err := s.enqueueEvent(&StreamEvent{
			Type:    StreamEventTypeError,
			Code:    code,
			Message: message,
			Error:   responseStreamError(responseErr),
		}); err != nil {
			return err
		}
	}

	s.errorEventEmitted = true

	return nil
}

func responseStreamError(err *llm.ResponseError) *Error {
	if err == nil {
		return nil
	}
	return &Error{Type: err.Detail.Type, Code: err.Detail.Code, Message: err.Detail.Message, Param: err.Detail.Param}
}

func classifyStreamError(err error) (code, message string) {
	code = "stream_error"
	message = err.Error()

	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		code = "upstream_eof"
		message = "upstream connection closed unexpectedly"
		return code, message
	}

	if errors.Is(err, context.Canceled) {
		code = "client_cancel"
		message = "client disconnected"
		return code, message
	}

	if errors.Is(err, context.DeadlineExceeded) {
		code = "timeout"
		message = "request timeout"
		return code, message
	}

	var responseErr *llm.ResponseError
	if errors.As(err, &responseErr) {
		if responseErr.Detail.Code != "" {
			code = responseErr.Detail.Code
		}
		if responseErr.Detail.Message != "" {
			message = responseErr.Detail.Message
		}
		return code, message
	}

	var httpErr *httpclient.Error
	if errors.As(err, &httpErr) {
		code = "api_error"
		message = string(httpErr.Body)
		if message == "" {
			message = httpErr.Status
		}
		return code, message
	}

	if errors.Is(err, ErrStreamIncomplete) {
		code = "incomplete_stream"
		message = "stream ended without terminal event"
		return code, message
	}

	return code, message
}

func (s *responsesInboundStream) buildFailedResponse(code, message string) *Response {
	response := &Response{
		Object:    "response",
		ID:        s.responseID,
		Model:     s.model,
		CreatedAt: s.createdAt,
		Status:    lo.ToPtr("failed"),
		Output:    []Item{},
		Error: &Error{
			Type:    "server_error",
			Code:    code,
			Message: message,
		},
	}

	if s.aggregator != nil {
		aggregated := s.aggregator.buildResponse()
		response.Output = aggregated.Output
	}

	return response
}

func (s *responsesInboundStream) Current() *httpclient.StreamEvent {
	if s.queueIndex < len(s.eventQueue) {
		event := s.eventQueue[s.queueIndex]
		s.queueIndex++

		return event
	}

	return nil
}

func (s *responsesInboundStream) Err() error {
	// If we've already emitted an error event to the client, return nil
	// to avoid double error emission by the SSE writer
	if s.errorEventEmitted {
		return nil
	}

	if s.err != nil {
		return s.err
	}

	// A source error after a terminal response must not become a second outcome.
	if s.responseCompleted {
		return nil
	}

	return s.source.Err()
}

func (s *responsesInboundStream) Close() error {
	return s.source.Close()
}

// AggregateStreamChunks aggregates streaming chunks into a complete response body.
func (t *InboundTransformer) AggregateStreamChunks(
	ctx context.Context,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return AggregateStreamChunks(ctx, chunks)
}

func (t *InboundTransformer) NewStreamAggregation(_ *httpclient.Request) transformer.StreamAggregation {
	return NewStreamAggregation()
}
