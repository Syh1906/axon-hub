package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/internal/pkg/xurl"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// ErrStreamIncomplete is returned when the stream ends without a terminal event
// (response.completed, response.failed, response.cancelled, or response.incomplete).
// Keep this package alias for callers that already reference the Responses
// transformer sentinel; retry policy should depend on the shared llm error.
var ErrStreamIncomplete = llm.ErrStreamIncomplete

// TransformStream transforms OpenAI Responses API SSE events to unified llm.Response stream.
func (t *OutboundTransformer) TransformStream(
	ctx context.Context,
	req *httpclient.Request,
	stream streams.Stream[*httpclient.StreamEvent],
) (streams.Stream[*llm.Response], error) {
	var search *clientSearchResponse
	if req != nil && req.TransformerMetadata[clientSearchKey] == true {
		search = newClientSearchResponse(req.TransformerMetadata)
	}
	converted := newResponsesOutboundStream(stream)
	converted.search = search
	return streams.MapErr(streams.NoNil(converted), func(resp *llm.Response) (*llm.Response, error) {
		if search != nil && resp != llm.DoneResponse {
			search.convert(resp, true)
		}
		return mapResponseFunctionNames(resp, true), nil
	}), nil
}

// responsesOutboundStream wraps a stream and maintains state during processing.
type responsesOutboundStream struct {
	search *clientSearchResponse
	stream streams.Stream[*httpclient.StreamEvent]
	state  *outboundStreamState

	// Event queue
	eventQueue []*llm.Response
	queueIndex int
	err        error

	// Track whether the response reached a real terminal event. A synthetic or
	// provider `[DONE]` marker is valid only after this becomes true.
	responseCompleted bool
	doneEmitted       bool
	contentCommitted  bool
}

// outboundStreamState holds the state for a streaming session.
type outboundStreamState struct {
	responseID         string
	responseModel      string
	previousResponseID *string
	usage              *llm.Usage
	created            int64

	textEmitted bool

	// Tool call tracking
	outputKinds    map[int]string
	searchCalls    map[int]llm.ResponsesOutputItem
	toolCalls      map[string]*streamToolCall // callID -> tool call
	itemToCallID   map[string]string          // item.id -> call_id mapping
	outputToCallID map[int]string             // Responses output_index -> call_id

	// Reasoning signature tracking
	pendingReasoningEncryptedContent map[string]*string
	openReasoningIDs                 []string
	reasoningAdded                   bool

	// Transformer metadata tracking
	transformerMetadata        map[string]any
	transformerMetadataEmitted bool
	responseHeaders            http.Header
}

const responsesOpenReasoningIDsKey = "openai_responses_open_reasoning_ids"

func (s *outboundStreamState) toolID(event *StreamEvent) string {
	call := event.CallID
	if id := lo.FromPtr(event.ItemID); id != "" {
		mapped := s.itemToCallID[id]
		if mapped == "" {
			mapped = id
		}
		if call != "" && mapped != call {
			return ""
		}
		call = mapped
	}
	if !event.MissingOutputIndex {
		byIndex := s.outputToCallID[event.OutputIndex]
		if call == "" {
			return byIndex
		}
		if byIndex != "" && byIndex != call {
			return ""
		}
	}
	if call != "" {
		return call
	}
	if len(s.toolCalls) == 1 {
		for id := range s.toolCalls {
			return id
		}
	}
	return ""
}

// 工具调用的顺序由上游输出位置决定。分片和完成事件可以交错到达。
func (s *outboundStreamState) observePosition(event *StreamEvent) error {
	index := event.OutputIndex
	var kind string
	switch event.Type {
	case StreamEventTypeOutputItemAdded, StreamEventTypeOutputItemDone:
		if event.Item == nil || event.MissingOutputIndex {
			return nil
		}
		kind = event.Item.Type
	case StreamEventTypeOutputTextDelta:
		kind = "message"
	case StreamEventTypeReasoningSummaryTextDelta, StreamEventTypeReasoningTextDelta:
		kind = "reasoning"
	default:
		return nil
	}
	if index < 0 || index >= 1024 {
		return fmt.Errorf("%w: invalid Responses output index %d", httpclient.ErrRequestMayHaveExecuted, index)
	}
	if s.outputKinds == nil {
		s.outputKinds = make(map[int]string)
	}
	if prev := s.outputKinds[index]; prev != "" && prev != kind && (nativeCall(prev) || nativeCall(kind)) {
		return fmt.Errorf("%w: conflicting Responses output[%d] types", httpclient.ErrRequestMayHaveExecuted, index)
	}
	s.outputKinds[index] = kind
	if kind == "function_call" || kind == "custom_tool_call" {
		item := event.Item
		known := s.outputToCallID[index]
		if item.CallID == "" {
			item.CallID = known
		}
		if known != "" && known != item.CallID || item.ID != "" && s.itemToCallID[item.ID] != "" && s.itemToCallID[item.ID] != item.CallID {
			return fmt.Errorf("%w: conflicting call at Responses output[%d]", httpclient.ErrRequestMayHaveExecuted, index)
		}
		if prev := s.toolCalls[item.CallID]; prev != nil && prev.Responses != nil {
			details := prev.Responses
			if details.Position != nil && *details.Position != index || details.ItemID != "" && item.ID != "" && details.ItemID != item.ID {
				return fmt.Errorf("%w: conflicting item at Responses output[%d]", httpclient.ErrRequestMayHaveExecuted, index)
			}
		}
	}
	return nil
}

func streamCallFromItem(event *StreamEvent, index int) llm.ToolCall {
	call := toolCallFromItem(event.Item)
	call.Index = index
	if !event.MissingOutputIndex {
		if call.Responses == nil {
			call.Responses = &llm.ResponsesToolCall{}
		}
		call.Responses.Position = lo.ToPtr(event.OutputIndex)
	}
	return call
}

func (s *outboundStreamState) alignTerminalTools(response *Response) error {
	if len(s.toolCalls) == 0 && len(s.searchCalls) == 0 {
		return nil
	}
	var items []Item
	if response != nil {
		items = response.Output
	}
	count := len(items)
	for i, kind := range s.outputKinds {
		if nativeCall(kind) {
			count = max(count, i+1)
		}
	}
	if count == len(items) {
		return nil
	}
	if len(items) > 0 {
		positions := make(map[string]int)
		for _, call := range s.toolCalls {
			if call.Responses != nil && call.Responses.Position != nil && call.Responses.ItemID != "" {
				positions[call.Responses.ItemID] = *call.Responses.Position
			}
		}
		for i, search := range s.searchCalls {
			if id := gjson.GetBytes(search.Raw, "id").String(); id != "" {
				positions[id] = i
			}
		}
		var ok bool
		items, ok = alignSparseOutput(items, count, positions, func(item Item) string { return item.ID })
		if !ok {
			return fmt.Errorf("%w: inconsistent Responses item order", httpclient.ErrRequestMayHaveExecuted)
		}
		response.Output = items
	}
	for i := 0; i < count; i++ {
		if s.outputKinds[i] == "" && (i >= len(items) || items[i].Type == "") {
			return fmt.Errorf("%w: missing Responses output[%d]", httpclient.ErrRequestMayHaveExecuted, i)
		}
	}
	return nil
}

func (s *outboundStreamState) inputCall(event *StreamEvent, custom bool) (*streamToolCall, error) {
	call := s.toolCalls[s.toolID(event)]
	if call == nil || custom != (call.ResponseCustomToolCall != nil) {
		return nil, fmt.Errorf("%w: inconsistent Responses tool input at index %d", httpclient.ErrRequestMayHaveExecuted, event.OutputIndex)
	}
	return call, nil
}

func (s *outboundStreamState) startReasoning(id string, encrypted *string) {
	if _, exists := s.pendingReasoningEncryptedContent[id]; !exists {
		s.openReasoningIDs = append(s.openReasoningIDs, id)
		s.reasoningAdded = true
		s.pendingReasoningEncryptedContent[id] = encrypted
	} else if encrypted != nil {
		s.pendingReasoningEncryptedContent[id] = encrypted
	}
}

func (s *outboundStreamState) finishReasoning(id string) {
	delete(s.pendingReasoningEncryptedContent, id)
	if i := slices.Index(s.openReasoningIDs, id); i >= 0 {
		s.openReasoningIDs = slices.Delete(s.openReasoningIDs, i, i+1)
	}
}

// 有些思考项直到结束才携带签名。把开始顺序附在下一个实际分片上，
// 正文分片也需标明哪些思考项仍在等待签名。
func (s *outboundStreamState) attachOpenReasoning(resp *llm.Response) {
	if len(s.openReasoningIDs) == 0 || len(resp.Choices) == 0 || resp.Choices[0].Delta == nil {
		return
	}
	delta := resp.Choices[0].Delta
	if !s.reasoningAdded && delta.Content.Content == nil {
		return
	}
	s.reasoningAdded = false
	if len(s.openReasoningIDs) == 1 {
		if item, ok := getResponsesReasoningItemMetadata(resp.TransformerMetadata); ok && item.ID == s.openReasoningIDs[0] {
			return
		}
	}
	metadata := make(map[string]any, len(resp.TransformerMetadata)+1)
	maps.Copy(metadata, resp.TransformerMetadata)
	resp.TransformerMetadata = metadata
	resp.TransformerMetadata[responsesOpenReasoningIDsKey] = slices.Clone(s.openReasoningIDs)
}

func newResponsesOutboundStream(stream streams.Stream[*httpclient.StreamEvent]) *responsesOutboundStream {
	return &responsesOutboundStream{
		stream: stream,
		state: &outboundStreamState{
			toolCalls:                        make(map[string]*streamToolCall),
			itemToCallID:                     make(map[string]string),
			outputToCallID:                   make(map[int]string),
			pendingReasoningEncryptedContent: make(map[string]*string),
			transformerMetadata:              make(map[string]any),
		},
	}
}

func (s *responsesOutboundStream) enqueue(resp *llm.Response) {
	if resp.HasResponsesClientCall() || responseHasMeaningfulContent(resp) {
		s.contentCommitted = true
	}
	s.eventQueue = append(s.eventQueue, resp)
}

func responseHasMeaningfulContent(resp *llm.Response) bool {
	if resp == nil {
		return false
	}

	for _, choice := range resp.Choices {
		if choice.Delta == nil {
			continue
		}

		message := choice.Delta
		if message.Content.Content != nil && *message.Content.Content != "" {
			return true
		}
		if len(message.Content.MultipleContent) > 0 || len(message.ToolCalls) > 0 || message.Refusal != "" {
			return true
		}
		if (message.ReasoningContent != nil && *message.ReasoningContent != "") ||
			(message.Reasoning != nil && *message.Reasoning != "") ||
			(message.ReasoningSignature != nil && *message.ReasoningSignature != "") {
			return true
		}
	}

	return false
}

func (s *responsesOutboundStream) Next() bool {
	// If we have events in the queue, return them first
	if s.queueIndex < len(s.eventQueue) {
		return true
	}

	// Clear the queue and reset index for new events
	s.eventQueue = nil
	s.queueIndex = 0

	// The terminal event contains the final outcome and any usage. Once its
	// queued chunks are drained, finish without reading a later transport error.
	if s.responseCompleted {
		if !s.doneEmitted {
			s.doneEmitted = true
			s.enqueue(llm.DoneResponse)
			return true
		}
		return false
	}
	if s.err != nil {
		return false
	}

	// Try to get the next chunk from source
	if !s.stream.Next() {
		if s.err == nil && s.stream.Err() == nil {
			s.err = ErrStreamIncomplete
		}
		return false
	}

	event := s.stream.Current()

	err := s.transformStreamChunk(event)
	if err != nil {
		s.err = err
		return s.Next()
	}

	// Continue to the next event if no events were enqueued
	return s.Next()
}

// transformStreamChunk transforms a single OpenAI Responses API streaming chunk to unified llm.Response.
// Events are enqueued via s.enqueue() instead of being returned.
//
//nolint:maintidx,gocognit // It is complex and hard to split.
func (s *responsesOutboundStream) transformStreamChunk(event *httpclient.StreamEvent) error {
	if event == nil {
		return nil
	}
	if len(event.Headers) > 0 {
		s.state.responseHeaders = event.Headers.Clone()
	}
	if len(event.Data) == 0 {
		return nil
	}

	// A bare [DONE] is only a transport marker. It never proves semantic
	// completion, and it must not stop source consumption: a decoder/network
	// error may only become visible when the source is advanced to exhaustion.
	// Clean EOF without a semantic terminal is classified by Next().
	if string(event.Data) == "[DONE]" {
		return nil
	}

	// Parse the streaming event
	var streamEvent StreamEvent

	err := json.Unmarshal(event.Data, &streamEvent)
	if err != nil {
		return fmt.Errorf("failed to unmarshal responses api stream event: %w", err)
	}
	if streamEvent.Type == "" && event.Type == string(StreamEventTypeResponseMetadata) {
		streamEvent.Type = StreamEventTypeResponseMetadata
	}

	if err := s.state.observePosition(&streamEvent); err != nil {
		return err
	}
	if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		slog.DebugContext(context.Background(), "received response stream event", slog.String("type", string(streamEvent.Type)), slog.Int("output_index", streamEvent.OutputIndex))
	}

	// Build base response
	resp := &llm.Response{
		Object:             "chat.completion.chunk",
		ID:                 s.state.responseID,
		Model:              s.state.responseModel,
		Created:            s.state.created,
		PreviousResponseID: s.state.previousResponseID,
	}
	if len(s.state.responseHeaders) > 0 {
		resp.TransformerMetadata = map[string]any{
			responseHeadersTransformerMetadataKey: s.state.responseHeaders.Clone(),
		}
	}

	if streamEvent.Type == StreamEventTypeResponseMetadata {
		if resp.TransformerMetadata == nil {
			resp.TransformerMetadata = make(map[string]any)
		}
		resp.TransformerMetadata[responseMetadataTransformerMetadataKey] = json.RawMessage(append([]byte(nil), event.Data...))
		s.enqueue(resp)
		return nil
	}

	// A terminal snapshot may be the first place final sources appear, even
	// when the answer is truncated, cancelled, or fails after emitting content.
	switch streamEvent.Type {
	case StreamEventTypeResponseCompleted, StreamEventTypeResponseIncomplete,
		StreamEventTypeResponseFailed, StreamEventTypeResponseCancelled:
		if !s.responseCompleted {
			if streamEvent.Response != nil {
				for _, item := range streamEvent.Response.Output {
					if item.Type == "web_search_call" {
						appendResponseWebSearchCallMetadata(s.state.transformerMetadata, item)
						s.state.transformerMetadataEmitted = false
					}
				}
			}
			if len(s.state.transformerMetadata) > 0 && !s.state.transformerMetadataEmitted {
				resp.TransformerMetadata = s.state.transformerMetadata
				s.state.transformerMetadataEmitted = true
			}
		}
	}

	if (streamEvent.Type == StreamEventTypeResponseCompleted || streamEvent.Type == "response.done" || streamEvent.Type == StreamEventTypeResponseFailed || streamEvent.Type == StreamEventTypeResponseIncomplete || streamEvent.Type == StreamEventTypeResponseCancelled) && streamEvent.Response != nil && streamEvent.Response.ServiceTier != nil {
		resp.ServiceTier = *streamEvent.Response.ServiceTier
	}

	//nolint:exhaustive //Only process events we care about.
	switch streamEvent.Type {
	case StreamEventTypeResponseCreated:
		if streamEvent.Response != nil {
			s.state.responseID = streamEvent.Response.ID
			s.state.responseModel = streamEvent.Response.Model
			s.state.created = streamEvent.Response.CreatedAt
			s.state.previousResponseID = streamEvent.Response.PreviousResponseID

			resp.ID = s.state.responseID
			resp.Model = s.state.responseModel
			resp.Created = s.state.created
			resp.PreviousResponseID = s.state.previousResponseID

			if streamEvent.Response.Usage != nil {
				s.state.usage = streamEvent.Response.Usage.ToUsage()
				resp.Usage = s.state.usage
			}
		}

		resp.Choices = []llm.Choice{
			{
				Index: 0,
				Delta: &llm.Message{
					Role: "assistant",
				},
			},
		}

	case StreamEventTypeResponseInProgress:
		// Update state but don't emit an event
		if streamEvent.Response != nil {
			s.state.responseID = streamEvent.Response.ID
			s.state.responseModel = streamEvent.Response.Model
			s.state.created = streamEvent.Response.CreatedAt
			s.state.previousResponseID = streamEvent.Response.PreviousResponseID

			if streamEvent.Response.Usage != nil {
				s.state.usage = streamEvent.Response.Usage.ToUsage()
			}
		}

		return nil // Intentionally skip this event
	case StreamEventTypeOutputItemAdded:
		// Output item added - check type to determine how to handle
		if streamEvent.Item == nil {
			// No item data, skip
			return nil // Intentionally skip this event
		}

		item := streamEvent.Item
		switch item.Type {
		case "reasoning":
			if item.ID == "" {
				return nil // Intentionally skip this event
			}

			// Responses streams may send a provisional encrypted_content on item.added
			// and the final blob on item.done. Hold the value until item.done so the
			// final blob replaces the provisional one instead of being concatenated.
			s.state.startReasoning(item.ID, shared.EncodeOpenAIEncryptedContent(item.EncryptedContent))
			return nil

		case "web_search_call":
			appendResponseWebSearchCallMetadata(s.state.transformerMetadata, *item)
			resp.TransformerMetadata = map[string]any{responsesWebSearchCallsTransformerMetadataKey: s.state.transformerMetadata[responsesWebSearchCallsTransformerMetadataKey]}

		case "function_call", "custom_tool_call":
			call := streamCallFromItem(&streamEvent, len(s.state.toolCalls))
			start := call
			if call.ResponseCustomToolCall != nil {
				custom := *call.ResponseCustomToolCall
				start.ResponseCustomToolCall = &custom
			}
			stored := &streamToolCall{ToolCall: call, hasInput: item.Input != nil}
			if item.Input != nil {
				stored.input.WriteString(*item.Input)
			} else {
				stored.input.WriteString(item.Arguments)
			}
			s.state.toolCalls[item.CallID] = stored
			s.state.itemToCallID[item.ID] = item.CallID
			s.state.outputToCallID[streamEvent.OutputIndex] = item.CallID
			resp.Choices = []llm.Choice{{Index: 0, Delta: &llm.Message{ToolCalls: []llm.ToolCall{start}}}}
		default:
			if !opaqueOutput(item.Type) {
				return nil
			}
			native := nativeOutputItem(streamEvent.OutputIndex, *item, streamEvent.Type)
			if item.Type == "tool_search_call" {
				native, _, err = s.state.observeSearch(streamEvent.OutputIndex, *item, streamEvent.Type, streamEvent.MissingOutputIndex)
				if err != nil {
					return err
				}
			}
			resp.ResponsesOutput = []llm.ResponsesOutputItem{native}
		}

	case StreamEventTypeFunctionCallArgumentsDelta, StreamEventTypeCustomToolCallInputDelta:
		custom := streamEvent.Type == StreamEventTypeCustomToolCallInputDelta
		tc, err := s.state.inputCall(&streamEvent, custom)
		if err != nil {
			return err
		}
		callID := tc.ID
		tc.appendInput(streamEvent.Delta)
		delta := llm.ToolCall{Index: tc.Index}
		if custom {
			delta.Type = llm.ToolTypeResponsesCustomTool
			delta.ResponseCustomToolCall = &llm.ResponseCustomToolCall{CallID: callID, Name: tc.ResponseCustomToolCall.Name, Input: streamEvent.Delta}
		} else {
			delta.Function.Arguments = streamEvent.Delta
		}
		resp.Choices = []llm.Choice{{Index: 0, Delta: &llm.Message{ToolCalls: []llm.ToolCall{delta}}}}

	case StreamEventTypeFunctionCallArgumentsDone:
		tc, err := s.state.inputCall(&streamEvent, false)
		if err != nil {
			return err
		}
		callID := tc.ID
		nameChanged := streamEvent.Name != "" && streamEvent.Name != tc.Function.Name
		if nameChanged {
			tc.Function.Name = streamEvent.Name
		}
		namespaceChanged := streamEvent.Namespace != "" && streamEvent.Namespace != tc.Function.Namespace
		if namespaceChanged {
			tc.Function.Namespace = streamEvent.Namespace
		}
		identityChanged := nameChanged || namespaceChanged

		delta, err := s.finalToolInputDelta(callID, streamEvent.Arguments)
		if err != nil {
			return err
		}
		if delta.Function.Arguments == "" && !identityChanged {
			return nil
		}
		delta.ID, delta.Type = "", ""
		if !nameChanged {
			delta.Function.Name = ""
		}
		if !identityChanged {
			delta.Function.Namespace = ""
		}
		resp.Choices = []llm.Choice{{Index: 0, Delta: &llm.Message{ToolCalls: []llm.ToolCall{*delta}}}}

	case StreamEventTypeCustomToolCallInputDone:
		tc, err := s.state.inputCall(&streamEvent, true)
		if err != nil {
			return err
		}
		if streamEvent.MissingInput {
			return nil
		}
		tc.hasInput = true
		emitted, err := s.reconcileCustomToolCallInput(resp, tc.ID, streamEvent.Input)
		if err != nil {
			return err
		}
		if !emitted {
			return nil
		}

	case StreamEventTypeContentPartAdded:
		// Content part added - skip, no meaningful content to emit
		return nil // Intentionally skip this event

	case StreamEventTypeOutputTextDelta:
		// Text content delta
		s.state.textEmitted = true

		resp.Choices = []llm.Choice{
			{
				Index: 0,
				Delta: &llm.Message{
					Content: llm.MessageContent{
						Content: &streamEvent.Delta,
					},
				},
			},
		}

	case StreamEventTypeReasoningSummaryTextDelta, StreamEventTypeReasoningTextDelta:
		itemID := lo.FromPtr(streamEvent.ItemID)
		if itemID == "" {
			return nil // Intentionally skip an unassociated reasoning delta
		}
		s.state.startReasoning(itemID, nil)
		resp.TransformerMetadata = map[string]any{
			responsesReasoningItemTransformerMetadataKey: map[string]any{
				"id": itemID,
			},
		}

		resp.Choices = []llm.Choice{
			{
				Index: 0,
				Delta: &llm.Message{
					ID:               itemID,
					ReasoningContent: &streamEvent.Delta,
				},
			},
		}

	case StreamEventTypeOutputTextDone:
		// Text content completed - skip, content was already streamed via deltas
		return nil // Intentionally skip this event

	case StreamEventTypeReasoningSummaryTextDone, StreamEventTypeReasoningTextDone:
		// Reasoning content completed - skip, content was already streamed via deltas
		return nil // Intentionally skip this event

	case StreamEventTypeOutputItemDone:
		if streamEvent.Item == nil {
			return nil // Intentionally skip this event
		}
		if streamEvent.Item.Type == "tool_search_call" {
			native, emit, err := s.state.observeSearch(streamEvent.OutputIndex, *streamEvent.Item, streamEvent.Type, streamEvent.MissingOutputIndex)
			if err != nil || !emit {
				return err
			}
			resp.ResponsesOutput = []llm.ResponsesOutputItem{native}
			break
		}
		if opaqueOutput(streamEvent.Item.Type) {
			resp.ResponsesOutput = []llm.ResponsesOutputItem{nativeOutputItem(streamEvent.OutputIndex, *streamEvent.Item, streamEvent.Type)}
			break
		}
		if streamEvent.Item.Type == "function_call" || streamEvent.Item.Type == "custom_tool_call" {
			callID := streamEvent.Item.CallID
			if callID == "" {
				callID = s.state.itemToCallID[streamEvent.Item.ID]
			}
			stored := s.state.toolCalls[callID]
			if stored == nil {
				if streamEvent.Item.Status != nil && *streamEvent.Item.Status != "completed" {
					return nil
				}
				call := streamCallFromItem(&streamEvent, len(s.state.toolCalls))
				s.state.toolCalls[call.ID] = &streamToolCall{ToolCall: call, hasInput: streamEvent.Item.Input != nil}
				s.state.itemToCallID[streamEvent.Item.ID] = call.ID
				s.state.outputToCallID[streamEvent.OutputIndex] = call.ID
				resp.Choices = []llm.Choice{{Delta: &llm.Message{ToolCalls: []llm.ToolCall{call}}}}
				break
			}
			if streamEvent.Item.Input != nil {
				stored.hasInput = true
			}
			mergeCallDetails(&stored.ToolCall, callDetails(streamEvent.Item))
			if streamEvent.Item.Type == "function_call" {
				retainEncryptedFunctionArgs(&stored.ToolCall, streamEvent.Item.EncryptedFunctionArgs)
			}
			if streamEvent.Item.Status != nil && *streamEvent.Item.Status != "completed" {
				return nil
			}
			if streamEvent.Item.Status == nil && streamEvent.Item.Arguments == "" && streamEvent.Item.Input == nil {
				// The Responses protocol permits item.done without status. Keep
				// its final metadata while leaving completion to the terminal event.
				if streamEvent.Item.EncryptedFunctionArgs != nil || streamEvent.Item.EncryptedContent != nil {
					resp.Choices = []llm.Choice{{Index: 0, Delta: &llm.Message{ToolCalls: []llm.ToolCall{{
						Index: stored.Index, Responses: stored.Responses, TransformerMetadata: encryptedFunctionArgsMetadata(streamEvent.Item.EncryptedFunctionArgs),
					}}}}}
					break
				}
				return nil
			}
			previousName, previousNamespace := stored.Function.Name, stored.Function.Namespace
			if streamEvent.Item.Type == "function_call" {
				if streamEvent.Item.Name != "" {
					stored.Function.Name = streamEvent.Item.Name
				}
				if streamEvent.Item.Namespace != "" {
					stored.Function.Namespace = streamEvent.Item.Namespace
				}
			}
			input := streamEvent.Item.Arguments
			if streamEvent.Item.Type == "custom_tool_call" {
				input = lo.FromPtr(streamEvent.Item.Input)
			}
			delta, err := s.finalToolInputDelta(callID, input)
			if err != nil {
				return err
			}
			if delta == nil {
				return nil
			}
			// The added event already delivered the identity. Repeating it in a
			// completion-only delta would concatenate names/IDs in chat clients.
			delta.ID = ""
			if streamEvent.Item.Type == "function_call" {
				delta.Type = ""
				if delta.Function.Name == previousName {
					delta.Function.Name = ""
				}
				if delta.Function.Namespace == previousNamespace {
					delta.Function.Namespace = ""
				}
			}
			if streamEvent.Item.Status == nil || !stored.valid() {
				resp.Choices = []llm.Choice{{Delta: &llm.Message{ToolCalls: []llm.ToolCall{*delta}}}}
				break
			}
			if delta.TransformerMetadata == nil {
				delta.TransformerMetadata = make(map[string]any)
			}
			delta.TransformerMetadata[responsesToolCallCompletedMetadataKey] = true
			if stored.TransformerMetadata == nil {
				stored.TransformerMetadata = make(map[string]any)
			}
			stored.TransformerMetadata[responsesToolCallCompletedMetadataKey] = true
			resp.Choices = []llm.Choice{{Index: 0, Delta: &llm.Message{ToolCalls: []llm.ToolCall{*delta}}}}
			break
		}
		if streamEvent.Item.Type == "compaction" || streamEvent.Item.Type == "compaction_summary" {
			resp.Choices = []llm.Choice{{
				Index: 0,
				Delta: lo.ToPtr(convertOutputToMessage([]Item{*streamEvent.Item}, s.state.transformerMetadata)),
			}}
			break
		}
		if streamEvent.Item.Type == "web_search_call" {
			appendResponseWebSearchCallMetadata(s.state.transformerMetadata, *streamEvent.Item)
			resp.TransformerMetadata = map[string]any{responsesWebSearchCallsTransformerMetadataKey: s.state.transformerMetadata[responsesWebSearchCallsTransformerMetadataKey]}
			break
		}
		if streamEvent.Item.Type == "reasoning" {
			if streamEvent.Item.ID == "" {
				return nil // Intentionally skip this event
			}

			encryptedContent := shared.EncodeOpenAIEncryptedContent(streamEvent.Item.EncryptedContent)
			if encryptedContent == nil || *encryptedContent == "" {
				encryptedContent = s.state.pendingReasoningEncryptedContent[streamEvent.Item.ID]
			}
			defer s.state.finishReasoning(streamEvent.Item.ID)
			if encryptedContent == nil || *encryptedContent == "" {
				return nil // Intentionally skip this event
			}

			resp.TransformerMetadata = map[string]any{
				responsesReasoningItemTransformerMetadataKey: map[string]any{
					"id":   streamEvent.Item.ID,
					"done": true,
				},
			}
			resp.Choices = []llm.Choice{
				{
					Index: 0,
					Delta: &llm.Message{
						ReasoningSignature: encryptedContent,
					},
				},
			}
			break
		}
		if streamEvent.Item.Type != "message" {
			return nil // Intentionally skip this event
		}

		msg := convertOutputToMessage([]Item{*streamEvent.Item}, s.state.transformerMetadata)
		if !s.state.textEmitted && msg.Content.Content != nil && *msg.Content.Content != "" {
			s.state.textEmitted = true
		} else if len(msg.Annotations) > 0 {
			msg = llm.Message{Annotations: msg.Annotations}
		} else {
			return nil
		}
		if len(s.state.transformerMetadata) > 0 {
			resp.TransformerMetadata = s.state.transformerMetadata
			s.state.transformerMetadataEmitted = true
		}
		resp.Choices = []llm.Choice{{Delta: &msg}}

	case StreamEventTypeContentPartDone,
		StreamEventTypeReasoningSummaryPartAdded, StreamEventTypeReasoningSummaryPartDone:
		// These events don't need special handling - skip
		return nil // Intentionally skip this event

	case StreamEventTypeResponseCompleted, "response.done", StreamEventTypeResponseFailed,
		StreamEventTypeResponseIncomplete, StreamEventTypeResponseCancelled, "response.canceled":
		if s.responseCompleted {
			return nil
		}
		if streamEvent.Type == StreamEventTypeResponseFailed && !s.contentCommitted && streamEvent.Response != nil && streamEvent.Response.Error != nil && streamEvent.Response.Error.Code != "" {
			if streamEvent.Response.Usage != nil {
				s.enqueue(&llm.Response{Object: "chat.completion.chunk", ID: s.state.responseID, Model: s.state.responseModel, Created: s.state.created, Choices: []llm.Choice{}, Usage: streamEvent.Response.Usage.ToUsage()})
			}
			return responseFailedError(streamEvent)
		}
		completed := (streamEvent.Type == StreamEventTypeResponseCompleted || streamEvent.Type == "response.done") && (streamEvent.Response == nil || streamEvent.Response.Status == nil || *streamEvent.Response.Status == "completed")
		if completed {
			if err := s.state.alignTerminalTools(streamEvent.Response); err != nil {
				return err
			}
		}
		// Response completed - emit two events: one with finish_reason, one with usage
		if streamEvent.Response != nil {
			s.state.previousResponseID = streamEvent.Response.PreviousResponseID
			resp.PreviousResponseID = s.state.previousResponseID
			if streamEvent.Response.ID != "" {
				resp.ID = streamEvent.Response.ID
				s.state.responseID = resp.ID
			}
			if streamEvent.Response.Model != "" {
				resp.Model = streamEvent.Response.Model
				s.state.responseModel = resp.Model
			}
			if streamEvent.Response.CreatedAt != 0 {
				resp.Created = streamEvent.Response.CreatedAt
				s.state.created = resp.Created
			}
			for i, item := range streamEvent.Response.Output {
				if item.Type == "tool_search_call" && completed {
					native, _, err := s.state.observeSearch(i, item, "", false)
					if err != nil {
						return err
					}
					resp.ResponsesOutput = append(resp.ResponsesOutput, native)
				} else if opaqueOutput(item.Type) {
					resp.ResponsesOutput = append(resp.ResponsesOutput, nativeOutputItem(i, item, ""))
				}
			}
		}

		// Providers can send a dedicated terminal event or attach the outcome to
		// response.completed. Preserve the same status, error and usage in either form.
		finishReason := ""
		status := strings.TrimPrefix(string(streamEvent.Type), "response.")
		if streamEvent.Response != nil && streamEvent.Response.Status != nil {
			status = *streamEvent.Response.Status
		}
		switch status {
		case "incomplete":
			// Distinguish truncation from content-filter rejection via the
			// incomplete details the upstream attached to the response.
			reason := ""
			if streamEvent.Response != nil && streamEvent.Response.IncompleteDetails != nil {
				reason = streamEvent.Response.IncompleteDetails.Reason
			}
			switch reason {
			case "content_filter":
				finishReason = "content_filter"
			default:
				finishReason = "length"
			}
		case "failed":
			finishReason = "error"
			resp.Error = failedResponseError(streamEvent.Response)
		case "cancelled", "canceled":
			finishReason = "cancelled"
		}
		if finishReason == "" {
			for index, search := range s.state.searchCalls {
				if search.Event == string(StreamEventTypeOutputItemAdded) {
					raw, err := completedSearch(search.Raw)
					if err != nil {
						return err
					}
					search = nativeOutputItem(index, Item{Type: "tool_search_call", Raw: raw}, StreamEventTypeOutputItemDone)
					resp.ResponsesOutput = append(resp.ResponsesOutput, search)
				}
				if !validNativeCall(search.Raw) {
					return fmt.Errorf("%w: incomplete Responses search output[%d]", httpclient.ErrRequestMayHaveExecuted, index)
				}
			}
			if len(s.state.toolCalls) > 0 {
				finishReason = "tool_calls"
			} else {
				finishReason = "stop"
			}
		}

		var finalCalls []llm.ToolCall
		emitTerminalItem := func(msg *llm.Message) {
			s.enqueue(&llm.Response{ID: resp.ID, Model: resp.Model, Object: resp.Object, Created: resp.Created, Choices: []llm.Choice{{Delta: msg}}})
		}
		if streamEvent.Response != nil && (finishReason == "stop" || finishReason == "tool_calls") {
			for i, item := range streamEvent.Response.Output {
				if item.Type == "tool_search_call" && s.search != nil {
					if call, ok := s.search.takeCall(s.state.searchCalls[i]); ok {
						finalCalls = append(finalCalls, call)
						finishReason = "tool_calls"
					}
					continue
				}
				if item.Type == "message" && !s.state.textEmitted {
					msg := convertOutputToMessage([]Item{item}, s.state.transformerMetadata)
					if msg.Content.Content != nil {
						if len(finalCalls) > 0 {
							emitTerminalItem(&llm.Message{ToolCalls: finalCalls})
							finalCalls = nil
						}
						emitTerminalItem(&msg)
					}
					continue
				}
				if item.Type != "function_call" && item.Type != "custom_tool_call" {
					continue
				}
				if item.Status != nil && *item.Status != "completed" && s.state.toolCalls[item.CallID] == nil {
					raw, err := json.Marshal(item)
					if err != nil {
						return err
					}
					resp.ResponsesOutput = append(resp.ResponsesOutput, llm.ResponsesOutputItem{Index: i, Raw: raw})
					continue
				}
				if item.CallID == "" {
					item.CallID = s.state.itemToCallID[item.ID]
				}
				if stored := s.state.toolCalls[item.CallID]; stored != nil {
					if item.Input != nil {
						stored.hasInput = true
					}
					mergeCallDetails(&stored.ToolCall, callDetails(&item))
					retainEncryptedFunctionArgs(&stored.ToolCall, item.EncryptedFunctionArgs)
					if stored.TransformerMetadata[responsesToolCallCompletedMetadataKey] == true {
						if item.EncryptedContent != nil || item.EncryptedFunctionArgs != nil || item.Status != nil && *item.Status != "completed" {
							finalCalls = append(finalCalls, llm.ToolCall{Index: stored.Index, Responses: stored.Responses, TransformerMetadata: encryptedFunctionArgsMetadata(item.EncryptedFunctionArgs)})
						}
						continue
					}
					lateName := stored.Function.Name == "" && item.Name != "" && item.Type == "function_call"
					lateNamespace := stored.Function.Namespace == "" && item.Namespace != "" && item.Type == "function_call"
					if lateName {
						stored.Function.Name = item.Name
					}
					if lateNamespace {
						stored.Function.Namespace = item.Namespace
					}
					value := item.Arguments
					if item.Input != nil {
						value = *item.Input
					}
					delta, err := s.finalToolInputDelta(item.CallID, value)
					if err != nil {
						return err
					}
					delta.ID = ""
					if !lateName {
						delta.Function.Name = ""
					}
					if !lateNamespace && !lateName {
						delta.Function.Namespace = ""
					}
					if !lateName && !lateNamespace && delta.Function.Arguments == "" && (delta.ResponseCustomToolCall == nil || delta.ResponseCustomToolCall.Input == "") && delta.Responses == nil && len(delta.TransformerMetadata) == 0 {
						continue
					}
					finalCalls = append(finalCalls, *delta)
					continue
				}
				call := toolCallFromItem(&item)
				call.Index = len(s.state.toolCalls)
				s.state.toolCalls[call.ID] = &streamToolCall{ToolCall: call, hasInput: item.Input != nil}
				finalCalls = append(finalCalls, call)
				finishReason = "tool_calls"
			}
		}
		if finishReason == "tool_calls" {
			for _, call := range s.state.toolCalls {
				if !call.valid() {
					return fmt.Errorf("%w: incomplete Responses tool call at index %d", httpclient.ErrRequestMayHaveExecuted, call.Index)
				}
			}
		}
		s.responseCompleted = true
		resp.Choices = []llm.Choice{
			{
				Index:        0,
				Delta:        &llm.Message{ToolCalls: finalCalls},
				FinishReason: &finishReason,
			},
		}

	case StreamEventTypeError:
		detail := llm.ErrorDetail{
			Code:    streamEvent.Code,
			Message: streamEvent.Message,
			Type:    string(streamEvent.Type),
			Param:   lo.FromPtr(streamEvent.Param),
		}
		if streamEvent.Error != nil {
			if streamEvent.Error.Type != "" {
				detail.Type = streamEvent.Error.Type
			}
			if streamEvent.Error.Code != "" {
				detail.Code = streamEvent.Error.Code
			}
			if streamEvent.Error.Message != "" {
				detail.Message = streamEvent.Error.Message
			}
			if streamEvent.Error.Param != "" {
				detail.Param = streamEvent.Error.Param
			}
		}
		return &llm.ResponseError{
			StatusCode: streamEvent.Status,
			Detail:     detail,
		}

	case StreamEventTypeImageGenerationPartialImage,
		StreamEventTypeImageGenerationGenerating,
		StreamEventTypeImageGenerationInProgress,
		StreamEventTypeImageGenerationCompleted:
		// Handle image generation events
		if streamEvent.PartialImageB64 != "" {
			imageURL := xurl.BuildDataURL("image/png", streamEvent.PartialImageB64, true)
			resp.Choices = []llm.Choice{
				{
					Index: 0,
					Delta: &llm.Message{
						Content: llm.MessageContent{
							MultipleContent: []llm.MessageContentPart{
								{
									Type: "image_url",
									ImageURL: &llm.ImageURL{
										URL: imageURL,
									},
								},
							},
						},
					},
				},
			}
		} else {
			resp.Choices = []llm.Choice{
				{
					Index: 0,
					Delta: &llm.Message{},
				},
			}
		}

	default:
		// Unknown event type - skip
		return nil // Intentionally skip this event
	}

	if s.responseCompleted && streamEvent.Response != nil &&
		(streamEvent.Response.Error != nil || streamEvent.Response.IncompleteDetails != nil) {
		if resp.TransformerMetadata == nil {
			resp.TransformerMetadata = make(map[string]any)
		}
		resp.TransformerMetadata[responsesTerminalDetailsTransformerMetadataKey] = responsesTerminalDetails{
			Error:             streamEvent.Response.Error,
			IncompleteDetails: streamEvent.Response.IncompleteDetails,
		}
	}

	s.state.attachOpenReasoning(resp)
	s.enqueue(resp)

	// Preserve usage on every terminal outcome, after its finish_reason chunk.
	if s.responseCompleted && streamEvent.Response != nil && streamEvent.Response.Usage != nil {
		s.state.usage = streamEvent.Response.Usage.ToUsage()
		s.enqueue(&llm.Response{
			Object:             "chat.completion.chunk",
			ID:                 s.state.responseID,
			Model:              s.state.responseModel,
			Created:            s.state.created,
			PreviousResponseID: s.state.previousResponseID,
			Choices:            []llm.Choice{},
			Usage:              s.state.usage,
			ServiceTier:        resp.ServiceTier,
		})
	}

	return nil
}

func responseFailedError(streamEvent StreamEvent) *llm.ResponseError {
	detail := llm.ErrorDetail{}
	if streamEvent.Response != nil && streamEvent.Response.Error != nil {
		detail = llm.ErrorDetail{
			Code:    streamEvent.Response.Error.Code,
			Message: streamEvent.Response.Error.Message,
			Type:    streamEvent.Response.Error.Type,
			Param:   streamEvent.Response.Error.Param,
		}
	}

	return &llm.ResponseError{
		StatusCode:         failedResponseStatus(streamEvent.Status),
		Detail:             detail,
		SuppressStatusText: true,
		Cause:              llm.ErrEmptyResponse,
	}
}

func failedResponseStatus(status int) int {
	if status >= http.StatusBadRequest && status < 600 {
		return status
	}

	return http.StatusBadGateway
}

func (s *responsesOutboundStream) reconcileCustomToolCallInput(resp *llm.Response, callID, finalInput string) (bool, error) {
	delta, err := s.finalToolInputDelta(callID, finalInput)
	if err != nil {
		return false, err
	}
	if delta == nil || delta.ResponseCustomToolCall == nil || delta.ResponseCustomToolCall.Input == "" {
		return false, nil
	}
	resp.Choices = []llm.Choice{{Index: 0, Delta: &llm.Message{ToolCalls: []llm.ToolCall{*delta}}}}
	return true, nil
}

func equalJSONValues(left, right string) bool {
	leftValue, err := decodeJSONValue(left)
	if err != nil {
		return false
	}

	rightValue, err := decodeJSONValue(right)
	if err != nil {
		return false
	}

	return reflect.DeepEqual(leftValue, rightValue)
}

// decodeJSONValue preserves numeric lexemes so semantic comparisons do not
// lose precision for integers that cannot be represented exactly as float64.
func decodeJSONValue(value string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.UseNumber()

	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}

	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("unexpected trailing JSON value: %w", err)
	}

	return decoded, nil
}

// finalToolInputDelta forwards only input not already emitted by delta events.
func (s *responsesOutboundStream) finalToolInputDelta(callID, finalInput string) (*llm.ToolCall, error) {
	stored := s.state.toolCalls[callID]
	if stored == nil {
		return nil, nil
	}
	forwarded := stored.Function.Arguments
	custom := stored.ResponseCustomToolCall != nil
	if custom {
		forwarded = stored.ResponseCustomToolCall.Input
	}
	missing := ""
	if finalInput != "" {
		switch {
		case strings.HasPrefix(finalInput, forwarded):
			missing = strings.TrimPrefix(finalInput, forwarded)
		case !custom && equalJSONValues(forwarded, finalInput):
			// JSON formatting can change while the argument value stays the same.
		default:
			if custom {
				return nil, fmt.Errorf("%w: custom tool input mismatch for call_id %q", httpclient.ErrRequestMayHaveExecuted, callID)
			}
			return nil, fmt.Errorf("%w: function call arguments mismatch for call_id %q", httpclient.ErrRequestMayHaveExecuted, callID)
		}
		if custom {
			stored.ResponseCustomToolCall.Input = finalInput
		} else {
			stored.Function.Arguments = finalInput
		}
	}
	delta := &llm.ToolCall{
		ID: stored.ID, Type: stored.Type, Responses: stored.Responses, Index: stored.Index,
		Function:            llm.FunctionCall{Name: stored.Function.Name, Namespace: stored.Function.Namespace, Arguments: missing},
		TransformerMetadata: encryptedFunctionArgsMetadata(encryptedFunctionArgs(stored.ToolCall)),
	}
	if custom {
		delta.Function = llm.FunctionCall{}
		delta.ResponseCustomToolCall = &llm.ResponseCustomToolCall{
			CallID: callID, Name: stored.ResponseCustomToolCall.Name, Input: missing,
		}
	}
	return delta, nil
}

func (s *responsesOutboundStream) Current() *llm.Response {
	if s.queueIndex < len(s.eventQueue) {
		event := s.eventQueue[s.queueIndex]
		s.queueIndex++

		return event
	}

	return nil
}

func (s *responsesOutboundStream) Err() error {
	if s.err != nil {
		return s.err
	}

	if s.responseCompleted {
		return nil
	}

	return s.stream.Err()
}

func (s *responsesOutboundStream) Close() error {
	return s.stream.Close()
}

// AggregateStreamChunks aggregates OpenAI Responses API streaming chunks into a complete response.
func (t *OutboundTransformer) AggregateStreamChunks(
	ctx context.Context, _ *httpclient.Request,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return AggregateStreamChunks(ctx, chunks)
}

func (t *OutboundTransformer) NewStreamAggregation(_ *httpclient.Request) transformer.StreamAggregation {
	return NewStreamAggregation()
}
