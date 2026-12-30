package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// maxAggregatedContentParts bounds provider-controlled content indexes before
// the aggregator expands its dense content-part storage.
const maxAggregatedContentParts = 1024

// AggregationError carries the final upstream usage when a non-streaming
// client cannot receive a reconstructed response.
type AggregationError struct {
	cause           error
	FinalUsage      *llm.Usage
	ServiceTier     string
	PeerBillingTier string
}

func (e *AggregationError) Error() string { return e.cause.Error() }
func (e *AggregationError) Unwrap() error { return e.cause }

// StreamAggregation holds the state for aggregating stream chunks.
type StreamAggregation struct {
	hasChunks      bool
	terminalOutput []Item
	nativeItems    bool
	conflict       bool
	// Response metadata
	responseID         string
	model              string
	createdAt          int64
	status             string
	previousResponseID *string
	serviceTier        *string

	// Output items - keyed by output_index.
	// Some streams may (unexpectedly) reuse output_index for multiple items, so we store a slice.
	outputItems map[int][]*aggregatedItem
	// Fast lookup by item.id (and a fallback for cases where an upstream sends call_id as item_id).
	outputItemsByID map[string]*aggregatedItem

	// Usage
	usage                       *Usage
	usageCachedReported         bool
	terminalUsage               *Usage
	terminalUsageCachedReported bool

	// Terminal response details
	responseError     *Error
	incompleteDetails *ResponseIncompleteDetails
	terminalSeen      bool
}

// aggregatedItem holds the accumulated state for an output item.
type aggregatedItem struct {
	snapshot              json.RawMessage
	done                  bool
	ID                    string
	Type                  string
	Status                string
	Role                  string
	Phase                 string
	CallID                string
	Name                  string
	Namespace             string
	Arguments             *strings.Builder
	EncryptedContent      *string
	EncryptedFunctionArgs *[]string

	// For custom_tool_call type
	Input *string

	// For image_generation_call type
	Result *string
	Size   *string

	// For message type
	Content []*aggregatedContentPart

	// For reasoning type
	SummaryParts map[int]*aggregatedSummaryPart
}

type aggregatedSummaryPart struct {
	Type  string
	Text  *strings.Builder
	Final bool
}

// aggregatedContentPart holds the accumulated state for a content part.
type aggregatedContentPart struct {
	Type        string
	Text        *strings.Builder
	Annotations []Annotation
}

func newAggregatedItem() *aggregatedItem {
	return &aggregatedItem{
		Arguments:    &strings.Builder{},
		SummaryParts: make(map[int]*aggregatedSummaryPart),
	}
}

func newAggregatedContentPart() *aggregatedContentPart {
	return &aggregatedContentPart{
		Text: &strings.Builder{},
	}
}

// validAggregatedContentIndex reports whether an upstream content index is safe
// to store in the aggregator's bounded dense representation.
func validAggregatedContentIndex(contentIndex int) bool {
	return contentIndex >= 0 && contentIndex < maxAggregatedContentParts
}

// ensureContentPart returns the content part at a validated bounded index.
func ensureContentPart(item *aggregatedItem, contentIndex int) *aggregatedContentPart {
	if item == nil || !validAggregatedContentIndex(contentIndex) {
		return nil
	}

	for len(item.Content) <= contentIndex {
		item.Content = append(item.Content, newAggregatedContentPart())
	}

	if item.Content[contentIndex] == nil {
		item.Content[contentIndex] = newAggregatedContentPart()
	}

	return item.Content[contentIndex]
}

func ensureSummaryPart(item *aggregatedItem, summaryIndex int) *aggregatedSummaryPart {
	if item == nil {
		return nil
	}

	if item.SummaryParts == nil {
		item.SummaryParts = make(map[int]*aggregatedSummaryPart)
	}

	if part, ok := item.SummaryParts[summaryIndex]; ok && part != nil {
		if part.Text == nil {
			part.Text = &strings.Builder{}
		}

		if part.Type == "" {
			part.Type = "summary_text"
		}

		return part
	}

	part := &aggregatedSummaryPart{
		Type: "summary_text",
		Text: &strings.Builder{},
	}
	item.SummaryParts[summaryIndex] = part

	return part
}

// NewStreamAggregation starts one Responses stream in the in-progress state.
func NewStreamAggregation() *StreamAggregation {
	return &StreamAggregation{
		outputItems:     make(map[int][]*aggregatedItem),
		outputItemsByID: make(map[string]*aggregatedItem),
		status:          "in_progress",
	}
}

func (a *StreamAggregation) lastItemByOutputIndex(outputIndex int) *aggregatedItem {
	items := a.outputItems[outputIndex]
	if len(items) == 0 {
		return nil
	}

	return items[len(items)-1]
}

func (a *StreamAggregation) getItemForEvent(outputIndex int, itemID *string) *aggregatedItem {
	if itemID != nil && *itemID != "" {
		if item, ok := a.outputItemsByID[*itemID]; ok {
			return item
		}

		// Some upstream implementations might use call_id as item_id in delta events.
		for _, items := range a.outputItems {
			for _, it := range items {
				if it.CallID == *itemID {
					return it
				}
			}
		}
	}

	return a.lastItemByOutputIndex(outputIndex)
}

func applyDoneText(dst *strings.Builder, doneText string) {
	if doneText == "" {
		return
	}

	existing := dst.String()
	if existing == "" || len(doneText) >= len(existing) {
		dst.Reset()
		dst.WriteString(doneText)
	}
}

// AggregateStreamChunks aggregates OpenAI Responses API streaming chunks into a complete Response.
// This is a shared implementation used by both InboundTransformer and OutboundTransformer.
func AggregateStreamChunks(ctx context.Context, chunks []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
	agg := NewStreamAggregation()
	for _, chunk := range chunks {
		agg.Add(ctx, chunk)
	}
	return agg.Result()
}

func (agg *StreamAggregation) Add(_ context.Context, chunk *httpclient.StreamEvent) {
	agg.hasChunks = true
	if agg.terminalSeen || chunk == nil || len(chunk.Data) == 0 || string(chunk.Data) == "[DONE]" {
		return
	}
	var ev StreamEvent
	if json.Unmarshal(chunk.Data, &ev) == nil {
		agg.observeSnapshot(&ev, chunk.Data)
		agg.processEventWithRaw(&ev, chunk.Data)
		if agg.terminalSeen && agg.status == "failed" && agg.responseError != nil {
			status := ErrorStatus(0, chunk.Data, gjson.GetBytes(chunk.Data, "response.error"))
			if status != 0 {
				agg.responseError.Status = strconv.AppendInt(nil, int64(status), 10)
				agg.responseError.StatusCode = nil
			}
		}
	}
}

func (agg *StreamAggregation) Result() ([]byte, llm.ResponseMeta, error) {
	if !agg.hasChunks {
		return nil, llm.ResponseMeta{}, errors.New("empty stream chunks")
	}
	meta := llm.ResponseMeta{
		ID:                 agg.responseID,
		Completed:          agg.status == "completed",
		AccountingEvidence: llm.AccountingEvidenceUnavailable,
		Status:             agg.status,
	}

	adoptedReported := false
	if agg.usage != nil {
		meta.Usage = agg.usage.ToUsage()
		adoptedReported = agg.usageCachedReported
	}
	if agg.terminalSeen && agg.terminalUsage != nil {
		meta.Usage = agg.terminalUsage.ToUsage()
		meta.AccountingEvidence = llm.AccountingEvidenceExplicitFinal
		adoptedReported = agg.terminalUsageCachedReported
	}
	if meta.Usage != nil {
		meta.Usage.CachedTokensReported = adoptedReported
	}

	resp := agg.buildResponse()
	bodyReported := agg.usageCachedReported
	if agg.status == "failed" && agg.responseError != nil && agg.responseError.Code == "previous_response_not_found" {
		// Intermediate counters remain diagnostic metadata, not a final receipt
		// that non-streaming consumers may turn into an authoritative charge.
		resp.Usage = agg.terminalUsage
		bodyReported = agg.terminalUsageCachedReported
	} else if agg.terminalSeen && agg.terminalUsage != nil {
		bodyReported = agg.terminalUsageCachedReported
	}
	output, err := agg.resolveOutput(resp.Output)
	if err != nil {
		meta.Completed = false
		return nil, meta, err
	}
	if agg.status == "completed" {
		for i, item := range output {
			if nativeCall(item.Type) && !validNativeCall(item.Raw) {
				meta.Completed = false
				return nil, meta, fmt.Errorf("%w: incomplete Responses output[%d] %s", httpclient.ErrRequestMayHaveExecuted, i, item.Type)
			}
		}
	}
	resp.Output = output
	body, err := MarshalWireJSON(resp)
	// Avoid fabricating an explicit cached_tokens: 0 when upstream omitted it;
	// non-streaming executors (Codex, WebSocket) re-parse this body via TransformResponse.
	if err == nil && resp.Usage != nil && !bodyReported && resp.Usage.InputTokenDetails.CachedTokens == 0 {
		if stripped, stripErr := sjson.DeleteBytes(body, "usage.input_tokens_details.cached_tokens"); stripErr == nil {
			body = stripped
		}
	}
	return body, meta, err
}

func (a *StreamAggregation) processEvent(ev *StreamEvent) {
	a.processEventWithRaw(ev, nil)
}

//nolint:gocognit,maintidx // Event processing is inherently complex.
func (a *StreamAggregation) processEventWithRaw(ev *StreamEvent, raw []byte) {
	if ev.OutputIndex < 0 || ev.OutputIndex >= 1024 || ev.SummaryIndex != nil && !validAggregatedContentIndex(*ev.SummaryIndex) {
		a.conflict = true
		return
	}
	//nolint:exhaustive //Only process events we care about.
	switch ev.Type {
	case StreamEventTypeResponseCreated, StreamEventTypeResponseInProgress:
		if ev.Response != nil {
			a.responseID = ev.Response.ID
			a.model = ev.Response.Model
			a.createdAt = ev.Response.CreatedAt
			a.previousResponseID = ev.Response.PreviousResponseID

			if ev.Response.Usage != nil {
				a.usage = ev.Response.Usage
				a.usageCachedReported = DetectCachedTokensReported(raw, "response.usage")
			}
		}

	case StreamEventTypeOutputItemAdded:
		// Initialize a new output item, or merge into an existing placeholder if present.
		var item *aggregatedItem
		if ev.Item != nil && ev.Item.ID != "" {
			item = a.outputItemsByID[ev.Item.ID]
		}

		if ev.Item != nil && (nativeCall(ev.Item.Type) || opaqueOutput(ev.Item.Type)) {
			a.nativeItems = true
			if item != nil || a.lastItemByOutputIndex(ev.OutputIndex) != nil {
				if item != nil && item == a.lastItemByOutputIndex(ev.OutputIndex) && string(item.snapshot) == string(ev.Item.Raw) {
					return
				}
				a.conflict = true
				return
			}
		}
		if item == nil {
			item = newAggregatedItem()
			item.Status = "in_progress"
			a.outputItems[ev.OutputIndex] = append(a.outputItems[ev.OutputIndex], item)
		}

		if ev.Item != nil {
			item.ID = ev.Item.ID
			item.Type = ev.Item.Type
			item.Role = ev.Item.Role
			item.Phase = ev.Item.Phase
			item.CallID = ev.Item.CallID
			item.Name = ev.Item.Name
			item.Namespace = ev.Item.Namespace
			item.snapshot = ev.Item.Raw
			if ev.Item.Type == "custom_tool_call" {
				item.Arguments.WriteString(lo.FromPtr(ev.Item.Input))
			} else {
				item.Arguments.WriteString(ev.Item.Arguments)
			}
			item.EncryptedContent = ev.Item.EncryptedContent
			item.EncryptedFunctionArgs = ev.Item.EncryptedFunctionArgs
			item.Input = ev.Item.Input

			if len(ev.Item.Summary) > 0 {
				for idx, s := range ev.Item.Summary {
					part := ensureSummaryPart(item, idx)
					part.Type = s.Type
					applyDoneText(part.Text, s.Text)
					part.Final = true
				}
			}
		}

		if item.ID != "" {
			a.outputItemsByID[item.ID] = item
		}

	case StreamEventTypeContentPartAdded:
		item := a.getItemForEvent(ev.OutputIndex, ev.ItemID)
		if item != nil {
			contentPart := newAggregatedContentPart()

			if ev.Part != nil {
				contentPart.Type = ev.Part.Type
				if ev.Part.Text != "" {
					contentPart.Text.WriteString(ev.Part.Text)
				}
				contentPart.Annotations = append([]Annotation(nil), ev.Part.Annotations...)
			}

			item.Content = append(item.Content, contentPart)
		}

	case StreamEventTypeOutputTextDelta:
		item := a.getItemForEvent(ev.OutputIndex, ev.ItemID)
		if item != nil {
			if ev.ContentIndex != nil && *ev.ContentIndex >= 0 && *ev.ContentIndex < len(item.Content) {
				item.Content[*ev.ContentIndex].Text.WriteString(ev.Delta)
			}
		}

	case StreamEventTypeOutputTextDone:
		item := a.getItemForEvent(ev.OutputIndex, ev.ItemID)
		if item != nil {
			if ev.ContentIndex != nil && *ev.ContentIndex >= 0 && *ev.ContentIndex < len(item.Content) && ev.Text != "" {
				applyDoneText(item.Content[*ev.ContentIndex].Text, ev.Text)
			}
		}

	case StreamEventTypeFunctionCallArgumentsDelta, StreamEventTypeFunctionCallArgumentsDone,
		StreamEventTypeCustomToolCallInputDelta, StreamEventTypeCustomToolCallInputDone:
		a.appendToolInput(ev)

	case StreamEventTypeReasoningSummaryPartAdded:
		item := a.getItemForEvent(ev.OutputIndex, ev.ItemID)
		if item == nil {
			item = newAggregatedItem()
			item.Type = "reasoning"

			item.Status = "in_progress"
			if ev.ItemID != nil && *ev.ItemID != "" {
				item.ID = *ev.ItemID
				a.outputItemsByID[item.ID] = item
			}

			a.outputItems[ev.OutputIndex] = append(a.outputItems[ev.OutputIndex], item)
		}

		summaryIndex := lo.FromPtr(ev.SummaryIndex)
		part := ensureSummaryPart(item, summaryIndex)

		if ev.Part != nil {
			if ev.Part.Type != "" {
				part.Type = ev.Part.Type
			}

			if ev.Part.Text != "" {
				part.Text.WriteString(ev.Part.Text)
			}
		}

	case StreamEventTypeReasoningSummaryPartDone:
		item := a.getItemForEvent(ev.OutputIndex, ev.ItemID)
		if item == nil {
			item = newAggregatedItem()
			item.Type = "reasoning"

			item.Status = "in_progress"
			if ev.ItemID != nil && *ev.ItemID != "" {
				item.ID = *ev.ItemID
				a.outputItemsByID[item.ID] = item
			}

			a.outputItems[ev.OutputIndex] = append(a.outputItems[ev.OutputIndex], item)
		}

		summaryIndex := lo.FromPtr(ev.SummaryIndex)
		part := ensureSummaryPart(item, summaryIndex)

		if ev.Part != nil {
			if ev.Part.Type != "" {
				part.Type = ev.Part.Type
			}

			if ev.Part.Text != "" {
				applyDoneText(part.Text, ev.Part.Text)
			}
		}

		part.Final = true

	case StreamEventTypeReasoningSummaryTextDelta:
		item := a.getItemForEvent(ev.OutputIndex, ev.ItemID)
		if item == nil {
			item = newAggregatedItem()
			item.Type = "reasoning"

			item.Status = "in_progress"
			if ev.ItemID != nil && *ev.ItemID != "" {
				item.ID = *ev.ItemID
				a.outputItemsByID[item.ID] = item
			}

			a.outputItems[ev.OutputIndex] = append(a.outputItems[ev.OutputIndex], item)
		}

		summaryIndex := lo.FromPtr(ev.SummaryIndex)
		part := ensureSummaryPart(item, summaryIndex)
		part.Text.WriteString(ev.Delta)

	case StreamEventTypeReasoningSummaryTextDone:
		item := a.getItemForEvent(ev.OutputIndex, ev.ItemID)
		if item == nil {
			item = newAggregatedItem()
			item.Type = "reasoning"

			item.Status = "in_progress"
			if ev.ItemID != nil && *ev.ItemID != "" {
				item.ID = *ev.ItemID
				a.outputItemsByID[item.ID] = item
			}

			a.outputItems[ev.OutputIndex] = append(a.outputItems[ev.OutputIndex], item)
		}

		summaryIndex := lo.FromPtr(ev.SummaryIndex)
		part := ensureSummaryPart(item, summaryIndex)
		applyDoneText(part.Text, ev.Text)
		part.Final = true

	case StreamEventTypeReasoningTextDelta:
		contentIndex := lo.FromPtr(ev.ContentIndex)
		if !validAggregatedContentIndex(contentIndex) {
			return
		}

		item := a.getItemForEvent(ev.OutputIndex, ev.ItemID)
		if item == nil {
			item = newAggregatedItem()
			item.Type = "reasoning"
			item.Status = "in_progress"
			if ev.ItemID != nil && *ev.ItemID != "" {
				item.ID = *ev.ItemID
				a.outputItemsByID[item.ID] = item
			}
			a.outputItems[ev.OutputIndex] = append(a.outputItems[ev.OutputIndex], item)
		}

		part := ensureContentPart(item, contentIndex)
		if part == nil {
			return
		}
		part.Type = "reasoning_text"
		part.Text.WriteString(ev.Delta)

	case StreamEventTypeReasoningTextDone:
		contentIndex := lo.FromPtr(ev.ContentIndex)
		if !validAggregatedContentIndex(contentIndex) {
			return
		}

		item := a.getItemForEvent(ev.OutputIndex, ev.ItemID)
		if item == nil {
			item = newAggregatedItem()
			item.Type = "reasoning"
			item.Status = "in_progress"
			if ev.ItemID != nil && *ev.ItemID != "" {
				item.ID = *ev.ItemID
				a.outputItemsByID[item.ID] = item
			}
			a.outputItems[ev.OutputIndex] = append(a.outputItems[ev.OutputIndex], item)
		}

		part := ensureContentPart(item, contentIndex)
		if part == nil {
			return
		}
		part.Type = "reasoning_text"
		applyDoneText(part.Text, ev.Text)

	case StreamEventTypeOutputItemDone:
		// Mark item as completed and update with final data
		if ev.Item != nil {
			item := a.outputItemsByID[ev.Item.ID]
			if item == nil {
				item = a.lastItemByOutputIndex(ev.OutputIndex)
			}
			if item == nil {
				a.processEventWithRaw(&StreamEvent{Type: StreamEventTypeOutputItemAdded, OutputIndex: ev.OutputIndex, Item: ev.Item}, nil)
				item = a.lastItemByOutputIndex(ev.OutputIndex)
			}
			if item != nil {
				if nativeCall(item.Type) || opaqueOutput(item.Type) {
					if !ev.MissingOutputIndex && item != a.lastItemByOutputIndex(ev.OutputIndex) || ev.MissingOutputIndex && ev.Item.ID == "" && len(a.outputItems) > 1 {
						a.conflict = true
						return
					}
					var ok bool
					if item.done {
						item.snapshot, ok = mergeOutputItem(item.snapshot, ev.Item.Raw, false)
					} else {
						item.snapshot, ok = completeOutputItem(item.Type, item.snapshot, ev.Item.Raw, item.Arguments)
					}
					if !ok {
						a.conflict = true
						return
					}
					item.done = true
					if ev.Item.Input != nil {
						item.Input = ev.Item.Input
					}
				}
				if ev.Item.Status != nil {
					item.Status = *ev.Item.Status
				}

				if item.Status == "" || item.Status == "in_progress" && nativeCall(item.Type) {
					item.Status = "completed"
				}

				// Update with final data if provided
				if ev.Item.Role != "" {
					item.Role = ev.Item.Role
				}
				if ev.Item.Phase != "" {
					item.Phase = ev.Item.Phase
				}
				if ev.Item.Arguments != "" {
					item.Arguments.Reset()
					item.Arguments.WriteString(ev.Item.Arguments)
				}
				if ev.Item.EncryptedFunctionArgs != nil {
					item.EncryptedFunctionArgs = ev.Item.EncryptedFunctionArgs
				}

				if ev.Item.Content != nil {
					for idx, contentItem := range ev.Item.Content.Items {
						part := ensureContentPart(item, idx)
						if part == nil {
							continue
						}
						if contentItem.Type != "" {
							part.Type = contentItem.Type
						}
						if contentItem.Text != nil {
							applyDoneText(part.Text, *contentItem.Text)
						}
						if contentItem.Annotations != nil {
							part.Annotations = append([]Annotation(nil), contentItem.Annotations...)
						}
					}
				}

				if len(ev.Item.Summary) > 0 {
					for idx, s := range ev.Item.Summary {
						part := ensureSummaryPart(item, idx)
						part.Type = s.Type
						applyDoneText(part.Text, s.Text)
						part.Final = true
					}
				}

				if ev.Item.EncryptedContent != nil {
					item.EncryptedContent = ev.Item.EncryptedContent
				}

				if ev.Item.Result != nil {
					item.Result = ev.Item.Result
				}
				if ev.Item.Size != nil {
					item.Size = ev.Item.Size
				}
			}
		}

	case StreamEventTypeResponseCompleted, "response.done":
		a.applyTerminalEvent(ev.Response, raw, "completed")

	case StreamEventTypeResponseFailed:
		a.applyTerminalEvent(ev.Response, raw, "failed")

	case StreamEventTypeResponseCancelled, "response.canceled":
		a.applyTerminalEvent(ev.Response, raw, "canceled")

	case StreamEventTypeResponseIncomplete:
		a.applyTerminalEvent(ev.Response, raw, "incomplete")
	}
}

func (a *StreamAggregation) applyTerminalEvent(response *Response, raw []byte, defaultStatus string) {
	a.terminalSeen = true
	a.terminalUsage = nil
	a.terminalUsageCachedReported = false
	a.applyResponseSnapshot(response, raw)
	if response != nil && response.Usage != nil {
		a.terminalUsage = response.Usage
		a.terminalUsageCachedReported = a.usageCachedReported
	}
	if defaultStatus == "completed" {
		// The terminal event wins over a missing or stale in-progress status,
		// while explicit failed, incomplete, and canceled outcomes are preserved.
		if response == nil || response.Status == nil || a.status == "" || a.status == "in_progress" {
			a.status = "completed"
		}
		return
	}
	if response == nil || response.Status == nil {
		a.status = defaultStatus
	}
}

func (a *StreamAggregation) applyResponseSnapshot(response *Response, raw []byte) {
	if response == nil {
		return
	}

	if response.ID != "" {
		a.responseID = response.ID
	}
	if response.Model != "" {
		a.model = response.Model
	}
	if response.CreatedAt != 0 {
		a.createdAt = response.CreatedAt
	}
	if response.PreviousResponseID != nil {
		a.previousResponseID = response.PreviousResponseID
	}
	if response.Status != nil {
		a.status = *response.Status
	}
	a.serviceTier = response.ServiceTier
	if len(response.Output) > 0 {
		a.terminalOutput = response.Output
	}
	if response.Usage != nil {
		a.usage = response.Usage
		a.usageCachedReported = DetectCachedTokensReported(raw, "response.usage")
	}
	if response.Error != nil {
		a.responseError = response.Error
	}
	if response.IncompleteDetails != nil {
		a.incompleteDetails = response.IncompleteDetails
	}
}

// buildResponse builds the final Response object from aggregated state.
// This is used by responsesInboundStream to build the response.completed event.
func (a *StreamAggregation) buildResponse() *Response {
	// Build output items
	output := make([]Item, 0, len(a.outputItems))

	// Sort by output index
	maxIndex := 0
	for idx := range a.outputItems {
		if idx > maxIndex {
			maxIndex = idx
		}
	}

	for i := 0; i <= maxIndex; i++ {
		items, ok := a.outputItems[i]
		if !ok || len(items) == 0 {
			continue
		}

		for _, item := range items {
			switch item.Type {
			case "message":
				// Convert aggregated content parts to []Item for Content.Items
				contentItems := make([]Item, 0, len(item.Content))
				for _, cp := range item.Content {
					text := cp.Text.String()
					contentItems = append(contentItems, Item{
						Type:        cp.Type,
						Text:        &text,
						Annotations: append([]Annotation(nil), cp.Annotations...),
					})
				}

				output = append(output, Item{
					ID:     item.ID,
					Type:   item.Type,
					Role:   item.Role,
					Phase:  item.Phase,
					Status: lo.ToPtr(item.Status),
					Content: &Input{
						Items: contentItems,
					},
				})

			case "function_call":
				output = append(output, Item{
					ID:                    item.ID,
					Type:                  item.Type,
					Status:                lo.ToPtr(item.Status),
					CallID:                item.CallID,
					Name:                  item.Name,
					Namespace:             item.Namespace,
					Arguments:             item.Arguments.String(),
					EncryptedFunctionArgs: item.EncryptedFunctionArgs,
					EncryptedContent:      item.EncryptedContent,
				})

			case "custom_tool_call":
				input := item.Input
				if !item.done && input != nil {
					input = lo.ToPtr(item.Arguments.String())
				}
				output = append(output, Item{
					ID:               item.ID,
					Type:             item.Type,
					Status:           lo.ToPtr(item.Status),
					CallID:           item.CallID,
					Name:             item.Name,
					Input:            input,
					Namespace:        item.Namespace,
					EncryptedContent: item.EncryptedContent,
				})

			case "reasoning":
				{
					var summary []ReasoningSummary
					var content *Input

					if len(item.SummaryParts) > 0 {
						maxSummaryIndex := -1
						for idx := range item.SummaryParts {
							if idx > maxSummaryIndex {
								maxSummaryIndex = idx
							}
						}

						summary = make([]ReasoningSummary, 0, maxSummaryIndex+1)
						for idx := 0; idx <= maxSummaryIndex; idx++ {
							sp, ok := item.SummaryParts[idx]
							if !ok || sp == nil {
								summary = append(summary, ReasoningSummary{Type: "summary_text", Text: ""})
								continue
							}

							summaryType := sp.Type
							if summaryType == "" {
								summaryType = "summary_text"
							}

							var text string
							if sp.Text != nil {
								text = sp.Text.String()
							}

							summary = append(summary, ReasoningSummary{Type: summaryType, Text: text})
						}
					}

					if len(item.Content) > 0 {
						contentItems := make([]Item, 0, len(item.Content))
						for _, part := range item.Content {
							text := part.Text.String()
							contentType := part.Type
							if contentType == "" {
								contentType = "reasoning_text"
							}
							contentItems = append(contentItems, Item{Type: contentType, Text: &text})
						}
						content = &Input{Items: contentItems}
					}

					output = append(output, Item{
						ID:               item.ID,
						Type:             item.Type,
						Status:           lo.ToPtr(item.Status),
						Summary:          summary,
						Content:          content,
						EncryptedContent: item.EncryptedContent,
					})
				}

			case "image_generation_call":
				output = append(output, Item{
					ID:     item.ID,
					Type:   item.Type,
					Status: lo.ToPtr(item.Status),
					CallID: item.CallID,
					Result: item.Result,
					Size:   item.Size,
				})

			case "compaction", "compaction_summary":
				output = append(output, Item{
					ID:               item.ID,
					Type:             item.Type,
					EncryptedContent: item.EncryptedContent,
				})

			default:
				// Generic item
				output = append(output, Item{Raw: item.snapshot,
					ID:     item.ID,
					Type:   item.Type,
					Status: lo.ToPtr(item.Status),
					Role:   item.Role,
				})
			}
		}
	}

	return &Response{
		Object:             "response",
		ID:                 a.responseID,
		Model:              a.model,
		CreatedAt:          a.createdAt,
		Status:             lo.ToPtr(a.status),
		Output:             output,
		Usage:              a.usage,
		PreviousResponseID: a.previousResponseID,
		ServiceTier:        a.serviceTier,
		Error:              a.responseError,
		IncompleteDetails:  a.incompleteDetails,
	}
}
