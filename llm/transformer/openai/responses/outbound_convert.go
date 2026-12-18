package responses

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/internal/pkg/xmap"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func convertToTextOptions(chatReq *llm.Request) *TextOptions {
	if chatReq == nil {
		return nil
	}

	// Return nil if neither ResponseFormat nor TextVerbosity is set
	if chatReq.ResponseFormat == nil && chatReq.Verbosity == nil {
		return nil
	}

	result := &TextOptions{
		Verbosity: chatReq.Verbosity,
	}

	if chatReq.ResponseFormat != nil {
		result.Format = &TextFormat{
			Type: chatReq.ResponseFormat.Type,
		}

		// Extract name, schema, strict, and description from json_schema
		if chatReq.ResponseFormat.Type == "json_schema" && len(chatReq.ResponseFormat.JSONSchema) > 0 {
			var jsonSchema rawJSONSchema
			if err := json.Unmarshal(chatReq.ResponseFormat.JSONSchema, &jsonSchema); err == nil {
				result.Format.Name = jsonSchema.Name
				result.Format.Description = jsonSchema.Description
				result.Format.Schema = jsonSchema.Schema
				result.Format.Strict = jsonSchema.Strict
			}
		}
	}

	return result
}

// extractPromptFromMessages tries to extract a concise prompt string from the
// request messages, preferring the last user message. If multiple text parts
// exist, they are concatenated with newlines.
func convertInstructionsFromMessages(msgs []llm.Message) string {
	if len(msgs) == 0 {
		return ""
	}

	var instructions []string

	// find the last user message
	for _, msg := range msgs {
		if msg.Role != "system" {
			continue
		}
		// Collect text from either the simple string content or parts
		if msg.Content.Content != nil {
			instructions = append(instructions, *msg.Content.Content)
		}

		if len(msg.Content.MultipleContent) > 0 {
			var b strings.Builder

			for _, p := range msg.Content.MultipleContent {
				if p.Type == "text" && p.Text != nil {
					if b.Len() > 0 {
						b.WriteString("\n")
					}

					b.WriteString(*p.Text)
				}
			}

			if b.Len() > 0 {
				instructions = append(instructions, b.String())
			}
		}
	}

	return strings.Join(instructions, "\n")
}

// convertInputFromMessages converts LLM messages to Responses API Input format.
// User messages become items with content array containing input_text items.
// Assistant messages become items with type "message" and content array containing output_text items.
// Tool calls become function_call items, tool results become function_call_output items.
func convertInputFromMessages(msgs []llm.Message, transformOptions llm.TransformOptions) Input {
	if len(msgs) == 0 {
		return Input{}
	}

	wasArrayFormat := transformOptions.ArrayInputs != nil && *transformOptions.ArrayInputs

	if len(msgs) == 1 && msgs[0].Content.Content != nil && msgs[0].ResponsesPhase == "" && !wasArrayFormat {
		return Input{Text: msgs[0].Content.Content}
	}

	var items []Item

	// Track tool call types so tool result messages can be encoded correctly.
	// callID -> item type (function_call_output or custom_tool_call_output)
	toolResultItemTypeByCallID := map[string]string{}

	for _, msg := range msgs {
		if search := msg.ResponsesToolSearch; search != nil {
			items = append(items, Item{Type: search.Type, Raw: search.Raw})
			continue
		}
		switch msg.Role {
		case "user", "developer":
			items = append(items, convertUserMessage(msg))
		case "assistant":
			assistantItems := convertAssistantMessage(msg)
			items = append(items, assistantItems...)

			// Record tool call types for later tool result encoding.
			for _, it := range assistantItems {
				switch it.Type {
				case "function_call":
					if it.CallID != "" {
						toolResultItemTypeByCallID[it.CallID] = "function_call_output"
					}
				case "custom_tool_call":
					if it.CallID != "" {
						toolResultItemTypeByCallID[it.CallID] = "custom_tool_call_output"
					}
				}
			}
		case "tool":
			pairedType := toolResultItemTypeByCallID[lo.FromPtr(msg.ToolCallID)]
			items = append(items, convertToolMessageWithType(msg, pairedType))
		}
	}

	return Input{
		Items: items,
	}
}

// convertUserMessage converts a user message to Responses API Item format.
func convertUserMessage(msg llm.Message) Item {
	var contentItems []Item

	if msg.Content.Content != nil {
		contentItems = append(contentItems, Item{
			Type: "input_text",
			Text: msg.Content.Content,
		})
	} else {
		for _, p := range msg.Content.MultipleContent {
			switch p.Type {
			case "input_audio", "input_video_reference":
				if len(p.ResponsesMedia) > 0 {
					contentItems = append(contentItems, Item{Type: p.Type, Raw: p.ResponsesMedia})
				}
			case "text":
				if p.Text != nil {
					contentItems = append(contentItems, Item{
						Type: "input_text",
						Text: p.Text,
					})
				}
			case "image_url":
				if p.ImageURL != nil {
					contentItems = append(contentItems, Item{
						Type:     "input_image",
						ImageURL: &p.ImageURL.URL,
						Detail:   p.ImageURL.Detail,
					})
				}
			case "document":
				if p.Document != nil {
					contentItems = append(contentItems, responseInputFile(p.Document))
				}
			case "compaction", "compaction_summary":
				if p.Compact != nil {
					contentItems = append(contentItems, compactionItemFromPart(p, p.Type))
				}
			}
		}
	}

	return Item{
		Type:    "message",
		Role:    msg.Role,
		Content: &Input{Items: contentItems},
	}
}

func responseInputFile(document *llm.DocumentURL) Item {
	item := Item{
		Type: "input_file",
	}
	if document.FileID != "" {
		item.FileID = &document.FileID
	}
	if document.Filename != "" {
		item.Filename = &document.Filename
	} else if document.MIMEType == "application/pdf" {
		item.Filename = lo.ToPtr("document.pdf")
	}
	if document.URL != "" {
		if strings.HasPrefix(document.URL, "data:") {
			item.FileData = &document.URL
		} else {
			item.FileURL = &document.URL
		}
	}

	return item
}

// convertAssistantMessage converts an assistant message to Responses API Item(s) format.
// Returns multiple items if the message contains tool calls.
func convertAssistantMessage(msg llm.Message) []Item {
	var (
		items         []Item
		toolCallItems []Item
	)

	// Handle reasoning content first.
	// For Requests, reasoning is represented as an `input` item with type="reasoning".
	// The Responses API uses the `summary` field to hold the reasoning summary text.
	reasoningItems := msg.ReasoningItems
	if len(reasoningItems) == 0 && msg.ReasoningSignature != nil {
		reasoningItems = []llm.ReasoningItem{{
			Content:   lo.FromPtr(msg.ReasoningContent),
			Signature: *msg.ReasoningSignature,
		}}
	}

	for _, reasoningItem := range reasoningItems {
		if reasoningItem.Responses != nil {
			// Native Responses reasoning must survive same-format replay, even
			// without an OpenAI-shaped blob (e.g. DeepSeek's plaintext content).
			items = append(items, nativeReasoningItem(reasoningItem))
			continue
		}
		encryptedContent := shared.DecodeOpenAIEncryptedContent(&reasoningItem.Signature)
		if encryptedContent == nil {
			continue
		}

		summary := []ReasoningSummary{}
		if reasoningItem.Content != "" {
			summary = append(summary, ReasoningSummary{
				Type: "summary_text",
				Text: reasoningItem.Content,
			})
		}

		items = append(items, Item{
			ID:               reasoningItem.ID,
			Type:             "reasoning",
			EncryptedContent: encryptedContent,
			Summary:          summary,
		})
	}

	// Native Anthropic searches are already executed. Preserve their history
	// as assistant text instead of replaying them as pending client functions.
	var searchHistory strings.Builder
	searchResults := make(map[string]bool)
	for _, tc := range msg.ToolCalls {
		if tc.Function.Name != "web_search" || tc.TransformerMetadata["anthropic_type"] != "server_tool_use" {
			continue
		}
		searchHistory.WriteString("Web search " + tc.ID + ": " + tc.Function.Arguments + "\n")
		for _, result := range msg.InlineToolResults {
			if result.ToolCallID == tc.ID && result.TransformerMetadata["anthropic_type"] == "web_search_tool_result" {
				searchHistory.WriteString("Web search result " + result.ToolCallID + ": " + result.Output + "\n")
				searchResults[result.ToolCallID] = true
			}
		}
	}
	for _, result := range msg.InlineToolResults {
		if result.TransformerMetadata["anthropic_type"] == "web_search_tool_result" && !searchResults[result.ToolCallID] {
			searchHistory.WriteString("Web search result " + result.ToolCallID + ": " + result.Output + "\n")
		}
	}
	if searchHistory.Len() > 0 {
		items = append(items, Item{
			Type: "message", Role: "assistant", Status: lo.ToPtr("completed"),
			Content: &Input{Items: []Item{{Type: "output_text", Text: lo.ToPtr(searchHistory.String())}}},
		})
	}

	// Messages 将工具调用和文本按块交错排列，搜索历史依赖该顺序。
	var callIndexes []int
	mixedSearch := len(msg.Content.MultipleContent) > 0 && lo.SomeBy(msg.ToolCalls, func(tc llm.ToolCall) bool { return tc.Function.Name == "ToolSearch" })
	// Handle client tool calls separately, including functions named web_search.
	for _, tc := range msg.ToolCalls {
		if tc.Function.Name == "web_search" && tc.TransformerMetadata["anthropic_type"] == "server_tool_use" {
			continue
		}
		item := toolCallItem(tc)
		if tc.ResponseCustomToolCall == nil {
			item.Name = localFunctionName(item.Namespace, item.Name)
		}
		toolCallItems = append(toolCallItems, item)
		if mixedSearch {
			callIndexes = append(callIndexes, anthropicBlockIndex(tc.TransformerMetadata))
		}
	}

	var contentItems []Item

	flushMessage := func() {
		if len(contentItems) == 0 {
			return
		}

		item := Item{
			Type:    "message",
			Role:    msg.Role,
			Status:  lo.ToPtr("completed"),
			Content: &Input{Items: contentItems},
		}
		if msg.ResponsesPhase != "" {
			item.ID, item.Phase = msg.ID, msg.ResponsesPhase
		}
		items = append(items, item)
		contentItems = nil
	}

	if msg.Content.Content != nil {
		contentItems = append(contentItems, Item{
			Type: "output_text",
			Text: msg.Content.Content,
		})
	} else {
		for _, p := range msg.Content.MultipleContent {
			if len(callIndexes) > 0 {
				pos := anthropicBlockIndex(p.TransformerMetadata)
				for len(callIndexes) > 0 && callIndexes[0] >= 0 && callIndexes[0] < pos {
					flushMessage()
					items = append(items, toolCallItems[0])
					toolCallItems = toolCallItems[1:]
					callIndexes = callIndexes[1:]
				}
			}
			switch p.Type {
			case "text":
				if p.Text != nil {
					contentItems = append(contentItems, Item{
						Type: "output_text",
						Text: p.Text,
					})
				}
			case "compaction", "compaction_summary":
				if p.Compact != nil {
					flushMessage()

					items = append(items, compactionItemFromPart(p, p.Type))
				}
			}
		}
	}

	// In the common assistant flow, the visible message content precedes any
	// subsequent tool calls. Flush message segments before appending tool-call
	// items so the encoded Responses item order matches that expectation.
	flushMessage()

	items = append(items, toolCallItems...)

	return items
}

func convertToolMessageWithType(msg llm.Message, pairedType string) Item {
	var output Input

	// Handle simple content first
	if msg.Content.Content != nil {
		output.Text = msg.Content.Content
	} else if len(msg.Content.MultipleContent) > 0 {
		for _, p := range msg.Content.MultipleContent {
			switch p.Type {
			case "input_audio":
				if len(p.ResponsesMedia) > 0 {
					output.Items = append(output.Items, Item{Type: p.Type, Raw: p.ResponsesMedia})
				}
			case "text":
				if p.Text != nil {
					output.Items = append(output.Items, Item{
						Type: "input_text",
						Text: p.Text,
					})
				}
			case "document":
				if p.Document != nil {
					output.Items = append(output.Items, responseInputFile(p.Document))
				}
			case "image_url":
				// Tool results can carry images (Codex's view_image, MCP screenshot
				// tools, ...); the Responses schema allows text/image/file content in
				// function_call_output and custom_tool_call_output. Skipping them left
				// output empty, which the fallback below turned into "" — a blank but
				// successful tool result the model cannot distinguish from a real one.
				if p.ImageURL != nil {
					// `detail` is required by InputImageContent, which is what a
					// custom_tool_call_output's content array resolves to; the
					// function_call_output param schema makes it optional. Both
					// document "auto" as the default, so always send one.
					output.Items = append(output.Items, Item{
						Type:     "input_image",
						ImageURL: &p.ImageURL.URL,
						Detail:   lo.ToPtr(lo.FromPtrOr(p.ImageURL.Detail, "auto")),
					})
				}
			}
		}
	}

	// Some times the tool result is empty, so we need to add an empty string.
	if output.Text == nil && len(output.Items) == 0 {
		output.Text = lo.ToPtr("")
	}

	item := Item{
		Type:   pairedType,
		ID:     msg.ID,
		CallID: lo.FromPtr(msg.ToolCallID),
		Name:   lo.FromPtr(msg.ToolCallName),
		Output: &output,
	}
	if original := msg.ResponsesToolOutput; original != nil {
		item.Type, item.ID, item.Namespace = original.Type, original.ID, original.Namespace
		item.ContextFields = original.ContextFields
	} else if item.Type == "" {
		item.Type = "function_call_output"
	}

	return item
}

func convertImageGenerationToTool(src llm.Tool) Tool {
	tool := Tool{
		Type: "image_generation",
	}
	if src.ImageGeneration != nil {
		tool.Model = src.ImageGeneration.Model
		tool.Background = src.ImageGeneration.Background
		tool.InputFidelity = src.ImageGeneration.InputFidelity
		tool.InputImageMask = src.ImageGeneration.InputImageMask
		tool.Moderation = src.ImageGeneration.Moderation
		tool.OutputCompression = src.ImageGeneration.OutputCompression
		tool.OutputFormat = src.ImageGeneration.OutputFormat
		tool.PartialImages = src.ImageGeneration.PartialImages
		tool.Quality = src.ImageGeneration.Quality
		tool.Size = src.ImageGeneration.Size
	}

	return tool
}

func convertWebSearchToTool(src llm.Tool) Tool {
	tool := Tool{
		Type: "web_search",
	}

	if src.WebSearch == nil {
		return tool
	}

	if len(src.WebSearch.AllowedDomains) > 0 {
		tool.Filters = &WebSearchFilters{
			AllowedDomains: append([]string(nil), src.WebSearch.AllowedDomains...),
		}
	}

	location := src.WebSearch.UserLocation
	if location.Type != "" || location.City != "" || location.Country != "" || location.Region != "" || location.Timezone != "" {
		locationType := location.Type
		if locationType == "" {
			locationType = "approximate"
		}
		tool.UserLocation = &WebSearchUserLocation{
			Type:     locationType,
			City:     location.City,
			Country:  location.Country,
			Region:   location.Region,
			Timezone: location.Timezone,
		}
	}

	return tool
}

// convertCustomToTool converts an llm.Tool custom tool to Responses API Tool format.
func convertCustomToTool(src llm.Tool) Tool {
	tool := Tool{
		Type: "custom",
	}
	tool.DeferLoading = src.DeferLoading
	if src.ResponseCustomTool != nil {
		tool.Name = src.ResponseCustomTool.Name

		tool.Description = src.ResponseCustomTool.Description
		if src.ResponseCustomTool.Format != nil {
			tool.Format = &CustomToolFormat{
				Type:       src.ResponseCustomTool.Format.Type,
				Syntax:     src.ResponseCustomTool.Format.Syntax,
				Definition: src.ResponseCustomTool.Format.Definition,
			}
		}
	}

	return tool
}

// convertFunctionToTool converts an llm.Tool function to Responses API Tool format.
func convertFunctionToTool(src llm.Tool, native bool) Tool {
	tool := Tool{
		Type: "function", DeferLoading: src.DeferLoading,
		Name:        localFunctionName(src.Function.Namespace, src.Function.Name),
		Description: src.Function.Description,
		Strict:      src.Function.Strict,
	}

	// Convert parameters from json.RawMessage to map[string]any
	if len(src.Function.Parameters) > 0 {
		var params map[string]any
		if err := json.Unmarshal(src.Function.Parameters, &params); err == nil {
			if native {
				tool.Parameters = params
				return tool
			}
			// Handle nil map panic - initialize if nil
			if params == nil {
				params = map[string]any{}
			}

			// OpenAI rejects object schemas that omit properties entirely.
			// Anthropic clients may send {"type":"object"} for no-arg tools, so normalize that here.
			if typeName, ok := params["type"].(string); ok && typeName == "object" {
				if _, ok := params["properties"].(map[string]any); !ok {
					params["properties"] = map[string]any{}
				}
			}

			// For strict mode, additionalProperties must be false and all properties must be required
			// See: https://platform.openai.com/docs/guides/function-calling#strict-mode
			if src.Function.Strict != nil && *src.Function.Strict {
				// Always set additionalProperties: false for strict validation
				// Overwrite any existing value (including true) to ensure false
				params["additionalProperties"] = false

				// When strict mode is enabled, ALL properties must be listed in "required"
				if props, ok := params["properties"].(map[string]any); ok && len(props) > 0 {
					required := make([]string, 0, len(props))
					// First, check if there's an existing required array and preserve it
					if existingRequired, ok := params["required"].([]any); ok {
						for _, r := range existingRequired {
							if s, ok := r.(string); ok {
								required = append(required, s)
							}
						}
					}
					// Add any missing property keys to required
					requiredSet := make(map[string]bool)
					for _, r := range required {
						requiredSet[r] = true
					}

					for key := range props {
						if !requiredSet[key] {
							required = append(required, key)
						}
					}

					params["required"] = required
				}
			}

			tool.Parameters = params
		}
	}

	return tool
}

// convertToolChoice converts llm.ToolChoice to Responses API ToolChoice.
func convertToolChoice(src *llm.ToolChoice, tools []llm.Tool) *ToolChoice {
	if src == nil {
		return nil
	}

	result := &ToolChoice{}

	if src.ToolChoice != nil {
		// String mode like "none", "auto", "required"
		result.Mode = src.ToolChoice
	}
	if src.NamedToolChoice != nil {
		// Anthropic names both native tools and functions in tool_choice.
		// Resolve the declaration before emitting a Responses function choice.
		if src.NamedToolChoice.Type == "function" && src.NamedToolChoice.Function.Name == "web_search" {
			for _, tool := range tools {
				if tool.Type == llm.ToolTypeFunction && tool.Function.Name == "web_search" {
					return &ToolChoice{Type: lo.ToPtr("function"), Name: lo.ToPtr("web_search")}
				}
			}
			for _, tool := range tools {
				if tool.Type == llm.ToolTypeWebSearch {
					return &ToolChoice{Type: lo.ToPtr(llm.ToolTypeWebSearch)}
				}
			}
		}
		// Specific tool choice
		result.Type = &src.NamedToolChoice.Type
		if src.NamedToolChoice.Function.Name != "" {
			result.Namespace = src.NamedToolChoice.Function.Namespace
			name := localFunctionName(result.Namespace, src.NamedToolChoice.Function.Name)
			result.Name = &name
		}
	}

	for _, opt := range src.Tools {
		result.Tools = append(result.Tools, ToolOption{Type: opt.Type, Name: localFunctionName(opt.Namespace, opt.Name), Namespace: opt.Namespace})
	}

	return result
}

// convertStreamOptions converts llm.StreamOptions to Responses API StreamOptions.
// IncludeObfuscation is read from TransformerMetadata since it's a Responses API specific field.
func convertStreamOptions(src *llm.StreamOptions, metadata map[string]any) *StreamOptions {
	if src == nil {
		return nil
	}

	includeObfuscation := xmap.GetBoolPtr(metadata, "include_obfuscation")
	if includeObfuscation == nil {
		return nil
	}

	return &StreamOptions{
		IncludeObfuscation: includeObfuscation,
	}
}

// convertReasoning converts llm.Request reasoning fields to Responses API Reasoning.
// Only one of "reasoning.effort" and "reasoning.max_tokens" can be specified.
// Priority is given to effort when both are present.
func convertReasoning(req *llm.Request) *Reasoning {
	reasoning := &Reasoning{Effort: req.ReasoningEffort, MaxTokens: req.ReasoningBudget}
	if requestExt := openAIResponsesRequestExtensions(req); requestExt != nil {
		reasoning.Context = requestExt.ReasoningContext
		reasoning.Experimental = requestExt.ReasoningExperimental
		if requestExt.EffortUpdate > 0 {
			reasoning.Effort = requestExt.InitialEffort
		}
	}

	if reasoning.Context == "" && len(reasoning.Experimental) == 0 && reasoning.Effort == "" && reasoning.MaxTokens == nil && req.ReasoningSummary == nil {
		return nil
	}

	// Handle summary field (generate_summary is already merged at inbound)
	if req.ReasoningSummary != nil {
		reasoning.Summary = *req.ReasoningSummary
	}

	// If both effort and budget are specified, prioritize effort as per requirement
	if req.ReasoningEffort != "" && req.ReasoningBudget != nil {
		reasoning.MaxTokens = nil // Ignore max_tokens when effort is specified
	}

	return reasoning
}

func annotationToLLM(a Annotation, textRuneOffset int64) llm.Annotation {
	annotation := llm.Annotation{
		Type: a.Type,
	}

	if a.StartIndex != nil {
		annotation.StartIndex = lo.ToPtr(*a.StartIndex + textRuneOffset)
	}

	if a.EndIndex != nil {
		annotation.EndIndex = lo.ToPtr(*a.EndIndex + textRuneOffset)
	}

	if a.URLCitation != nil {
		annotation.URLCitation = &llm.URLCitation{
			URL:   a.URLCitation.URL,
			Title: a.URLCitation.Title,
		}
	}

	return annotation
}

func appendOutputText(textContent *strings.Builder, visibleTextRuneCount *int64, annotations []llm.Annotation, outputItem Item) []llm.Annotation {
	if outputItem.Text == nil {
		return annotations
	}

	textRuneOffset := *visibleTextRuneCount
	textContent.WriteString(*outputItem.Text)
	*visibleTextRuneCount += int64(utf8.RuneCountInString(*outputItem.Text))

	if len(outputItem.Annotations) == 0 {
		return annotations
	}

	for _, annotation := range outputItem.Annotations {
		annotations = append(annotations, annotationToLLM(annotation, textRuneOffset))
	}

	return annotations
}

func appendResponseWebSearchCallMetadata(metadata map[string]any, item Item) {
	if metadata == nil || item.ID == "" {
		return
	}
	call := Item{ID: item.ID, Type: item.Type, Status: item.Status}
	if item.Action != nil && item.Action.WebSearch != nil {
		action := *item.Action.WebSearch
		action.Queries = append([]string(nil), action.Queries...)
		action.Sources = append([]WebSearchSource(nil), action.Sources...)
		call.Action = NewWebSearchAction(&action)
	}
	// Keep metadata snapshots immutable and update by ID: added, done and the
	// terminal response can all describe the same server-side invocation.
	previous, _ := metadata[responsesWebSearchCallsTransformerMetadataKey].([]Item)
	calls := append([]Item(nil), previous...)
	for i, existing := range calls {
		if existing.ID != call.ID {
			continue
		}
		if call.Action == nil {
			call.Action = existing.Action
		} else if existing.Action != nil && existing.Action.WebSearch != nil {
			earlier := existing.Action.WebSearch
			action := call.Action.WebSearch
			if action.Type == "" {
				action.Type = earlier.Type
			}
			if action.Query == "" {
				action.Query = earlier.Query
			}
			if len(action.Queries) == 0 {
				action.Queries = append([]string(nil), earlier.Queries...)
			}
			sources := append([]WebSearchSource(nil), earlier.Sources...)
			for _, source := range action.Sources {
				index := -1
				for j, old := range sources {
					if old.URL == source.URL {
						index = j
						break
					}
				}
				if index < 0 {
					sources = append(sources, source)
				} else {
					if source.Title != "" {
						sources[index].Title = source.Title
					}
					if source.Type != "" {
						sources[index].Type = source.Type
					}
				}
			}
			action.Sources = sources
		}
		if call.Status == nil || (existing.Status != nil && (*existing.Status == "completed" || *existing.Status == "failed")) {
			call.Status = existing.Status
		}
		calls[i] = call
		metadata[responsesWebSearchCallsTransformerMetadataKey] = calls
		return
	}
	metadata[responsesWebSearchCallsTransformerMetadataKey] = append(calls, call)
}

// convertOutputToMessage converts Responses API output items into an llm.Message.
// It aggregates text, reasoning, tool calls, image generation,
// compaction and compaction_summary items from the response output.
func convertOutputToMessage(output []Item, transformerMetadata map[string]any) llm.Message {
	var (
		contentParts         []llm.MessageContentPart
		textContent          strings.Builder
		reasoningContent     strings.Builder
		reasoningSignature   *string
		reasoningItems       []llm.ReasoningItem
		messageID            string
		phase                string
		toolCalls            []llm.ToolCall
		annotations          []llm.Annotation
		visibleTextRuneCount int64
	)

	preserveOrder := transformerMetadata[clientSearchKey] == true
	var textIndex int
	flushText := func() {
		if textContent.Len() == 0 {
			return
		}

		contentParts = append(contentParts, llm.MessageContentPart{
			Type: "text",
			Text: lo.ToPtr(textContent.String()),
		})
		if preserveOrder {
			contentParts[len(contentParts)-1].TransformerMetadata = map[string]any{"anthropic_block_index": textIndex}
		}
		textContent.Reset()
	}

	for i, outputItem := range output {
		if preserveOrder {
			flushText()
			textIndex = i
		}
		switch outputItem.Type {
		case "message":
			if messageID == "" {
				messageID = outputItem.ID
				phase = outputItem.Phase
			}

			if outputItem.Content == nil {
				continue
			}
			for _, contentItem := range outputItem.Content.Items {
				if contentItem.Type == "output_text" {
					annotations = appendOutputText(&textContent, &visibleTextRuneCount, annotations, contentItem)
				}
			}
		case "output_text":
			annotations = appendOutputText(&textContent, &visibleTextRuneCount, annotations, outputItem)
		case "function_call", "custom_tool_call":
			call := toolCallFromItem(&outputItem)
			call.Function.Name = flatFunctionName(call.Function.Namespace, call.Function.Name)
			toolCalls = append(toolCalls, call)
		case "reasoning":
			reasoningItem := reasoningFromItem(outputItem)
			reasoningContent.WriteString(reasoningItem.Content)
			if reasoningItem.Signature != "" {
				reasoningSignature = lo.ToPtr(reasoningItem.Signature)
			}
			if reasoningItem.Responses != nil {
				reasoningItems = append(reasoningItems, reasoningItem)
			}
		case "image_generation_call":
			flushText()

			imageOutputFormat := "png"

			if transformerMetadata != nil {
				if imgFmt, ok := transformerMetadata["image_output_format"].(string); ok && imgFmt != "" {
					imageOutputFormat = imgFmt
				}
			}

			if outputItem.Result != nil && *outputItem.Result != "" {
				contentParts = append(contentParts, llm.MessageContentPart{
					Type: "image_url",
					ImageURL: &llm.ImageURL{
						URL: `data:image/` + imageOutputFormat + `;base64,` + *outputItem.Result,
					},
					TransformerMetadata: map[string]any{
						"background":    outputItem.Background,
						"output_format": outputItem.OutputFormat,
						"quality":       outputItem.Quality,
						"size":          outputItem.Size,
					},
				})
			}
		case "web_search_call":
			appendResponseWebSearchCallMetadata(transformerMetadata, outputItem)
		case "compaction", "compaction_summary":
			flushText()

			encryptedContent := ""
			if outputItem.EncryptedContent != nil {
				encryptedContent = *outputItem.EncryptedContent
			}

			contentParts = append(contentParts, llm.MessageContentPart{
				Type: outputItem.Type,
				Compact: &llm.CompactContent{
					ID:               outputItem.ID,
					EncryptedContent: encryptedContent,
					CreatedBy:        outputItem.CreatedBy,
				},
			})
		case "input_image":
			flushText()

			if outputItem.ImageURL != nil && *outputItem.ImageURL != "" {
				contentParts = append(contentParts, llm.MessageContentPart{
					Type: "image_url",
					ImageURL: &llm.ImageURL{
						URL: *outputItem.ImageURL,
					},
				})
			}
		}
	}

	flushText()

	msg := llm.Message{
		ID:             messageID,
		ResponsesPhase: phase,
		Role:           "assistant",
		ToolCalls:      toolCalls,
		Annotations:    annotations,
	}

	if reasoningContent.Len() > 0 {
		msg.ReasoningContent = lo.ToPtr(reasoningContent.String())
	}

	if reasoningSignature != nil {
		msg.ReasoningSignature = reasoningSignature
	}
	if len(reasoningItems) > 0 {
		msg.ReasoningItems = reasoningItems
	}

	if !preserveOrder && len(contentParts) == 1 && contentParts[0].Type == "text" && len(toolCalls) == 0 {
		msg.Content = llm.MessageContent{
			Content: contentParts[0].Text,
		}
	} else if len(contentParts) > 0 {
		msg.Content = llm.MessageContent{
			MultipleContent: contentParts,
		}
	}

	return msg
}
