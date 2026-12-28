package responses

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer"
)

// Decode extension fields alongside the request so a long input is never
// copied into a second top-level map.
type inboundRequest struct {
	Request
	AdditionalTools    json.RawMessage `json:"additional_tools"`
	ClientMetadata     json.RawMessage `json:"client_metadata"`
	ContextManagement  json.RawMessage `json:"context_management"`
	Conversation       json.RawMessage `json:"conversation"`
	Moderation         json.RawMessage `json:"moderation"`
	Prompt             json.RawMessage `json:"prompt"`
	PromptCacheOptions json.RawMessage `json:"prompt_cache_options"`
}

func (req *inboundRequest) attachExtensions(chatReq *llm.Request, body []byte) error {
	var fields map[string]json.RawMessage
	if len(req.AdditionalTools) > 0 && req.AdditionalTools[0] != '[' {
		return fmt.Errorf("%w: additional_tools must be an array", transformer.ErrInvalidRequest)
	}
	addRawField(&fields, "additional_tools", req.AdditionalTools)
	addRawField(&fields, "client_metadata", req.ClientMetadata)
	addRawField(&fields, "context_management", req.ContextManagement)
	addRawField(&fields, "conversation", req.Conversation)
	addRawField(&fields, "moderation", req.Moderation)
	addRawField(&fields, "prompt", req.Prompt)
	addRawField(&fields, "prompt_cache_options", req.PromptCacheOptions)
	inputItems, err := buildRawOnlyFragments(req.Input, body, "input")
	if err != nil {
		return err
	}
	requestExt := &llm.OpenAIResponsesRequestExtensions{
		RawFields:     fields,
		RawTools:      buildRawOnlyToolFragments(req.Tools, body),
		RawToolChoice: rawUnsupportedToolChoice(req.ToolChoice, body),
		RawInputItems: inputItems,
	}

	if req.Reasoning != nil {
		requestExt.ReasoningContext = req.Reasoning.Context
		requestExt.ReasoningExperimental = req.Reasoning.Experimental
		requestExt.InitialEffort = req.Reasoning.Effort
		requestExt.PersistentReasoning = gjson.GetBytes(req.Reasoning.Experimental, "persistent").Exists()
	}
	for i, item := range inputItems {
		if item.Type != "configuration_update" {
			continue
		}
		update := req.Input.Items[item.InputIndex].Reasoning
		if update == nil {
			continue
		}
		if update.Effort != "" {
			requestExt.EffortUpdate = i + 1
		}
		if gjson.GetBytes(update.Experimental, "persistent").Exists() {
			requestExt.PersistentReasoning = true
		}
	}
	if requestExt.PersistentReasoning {
		if _, err := ValidatePersistentReasoning(body, true); err != nil {
			return err
		}
	}
	if err := recordAdditionalTools(requestExt); err != nil {
		return err
	}
	if len(requestExt.RawTools) > 0 {
		requestExt.ToolSignatures = buildRepresentedToolSignatures(req.Tools)
	}
	if requestExt.ReasoningContext == "" && len(requestExt.ReasoningExperimental) == 0 && len(requestExt.RawFields) == 0 && len(requestExt.RawTools) == 0 && len(requestExt.RawToolChoice) == 0 && len(requestExt.RawInputItems) == 0 {
		return nil
	}

	ext := llm.EnsureOpenAIResponsesProviderExtensions(chatReq)
	if ext == nil {
		return nil
	}
	ext.Request = requestExt
	return nil
}

// 只检查实际声明的工具类型，避免把同名函数或参数中的示例当成内置工具。
func recordAdditionalTools(ext *llm.OpenAIResponsesRequestExtensions) error {
	if raw := ext.RawFields["additional_tools"]; len(raw) > 0 {
		if err := recordToolTypes(ext, gjson.ParseBytes(raw)); err != nil {
			return err
		}
	}
	for _, item := range ext.RawInputItems {
		if item.Type == "additional_tools" {
			if err := recordToolTypes(ext, gjson.GetBytes(item.Raw, "tools")); err != nil {
				return err
			}
		}
	}
	for _, tool := range ext.RawTools {
		if tool.Type == "namespace" {
			if err := recordToolTypes(ext, gjson.GetBytes(tool.Raw, "tools")); err != nil {
				return err
			}
		}
	}
	return nil
}

func recordToolTypes(ext *llm.OpenAIResponsesRequestExtensions, tools gjson.Result) error {
	var err error
	tools.ForEach(func(_, tool gjson.Result) bool {
		kind := tool.Get("type").String()
		switch {
		case kind == "web_search" || kind == "web_search_preview" || strings.HasPrefix(kind, "web_search_preview_"):
			ext.AdditionalWebSearch = true
		case kind == "image_generation":
			ext.AdditionalImageGeneration = true
		case kind == "video_read":
			err = fmt.Errorf("%w: declare video_read in top-level tools", transformer.ErrInvalidRequest)
		case kind == "namespace":
			err = recordToolTypes(ext, tool.Get("tools"))
		}
		return err == nil
	})
	return err
}

func addRawField(fields *map[string]json.RawMessage, key string, value json.RawMessage) {
	if len(value) == 0 {
		return
	}
	if *fields == nil {
		*fields = make(map[string]json.RawMessage)
	}
	(*fields)[key] = value
}

// The typed decoder already validated the array. Only copy the elements
// that lack a portable representation.
func rawArray(body []byte, key string) []gjson.Result {
	return gjson.GetBytes(body, key).Array()
}

func buildRepresentedToolSignatures(tools []Tool) []string {
	if len(tools) == 0 {
		return nil
	}

	signatures := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Type == "namespace" {
			represented := Tool{Type: "namespace", Name: tool.Name}
			for _, subTool := range tool.Tools {
				if subTool.Type == "function" {
					represented.Tools = append(represented.Tools, subTool)
				}
			}
			if len(represented.Tools) > 0 {
				signatures = append(signatures, responseToolSignature(represented))
			}
			continue
		}
		if !isStructurallyRepresentedToolType(tool.Type) {
			continue
		}
		signatures = append(signatures, responseToolSignature(tool))
	}

	return signatures
}

func buildRawOnlyToolFragments(tools []Tool, body []byte) []llm.OpenAIResponsesRawFragment {
	if len(tools) == 0 {
		return nil
	}

	var fragments []llm.OpenAIResponsesRawFragment
	var rawTools []gjson.Result
	for i := range tools {
		if isStructurallyRepresentedToolType(tools[i].Type) {
			continue
		}
		if rawTools == nil {
			rawTools = rawArray(body, "tools")
		}
		if i >= len(rawTools) {
			continue
		}

		fragments = append(fragments, llm.OpenAIResponsesRawFragment{
			Type:                 tools[i].Type,
			Name:                 tools[i].Name,
			OriginalIndex:        i,
			RepresentedToolCount: representedNamespaceToolCount(tools[i]),
			Raw:                  json.RawMessage(rawTools[i].Raw),
		})
	}

	return fragments
}

func representedNamespaceToolCount(tool Tool) int {
	if tool.Type != "namespace" {
		return 0
	}

	// A namespace is now represented by one grouped Responses tool.
	for _, subTool := range tool.Tools {
		if subTool.Type == "function" {
			return 1
		}
	}

	return 0
}

func isStructurallyRepresentedToolType(toolType string) bool {
	switch toolType {
	case "function", "image_generation", "web_search", "custom":
		return true
	default:
		return false
	}
}

func responseToolSignature(tool Tool) string {
	switch tool.Type {
	case "namespace":
		names := []string{tool.Name}
		for _, fn := range tool.Tools {
			names = append(names, fn.Name)
		}
		encoded, _ := json.Marshal(names)
		return "namespace:" + string(encoded)
	case "function", "custom":
		return tool.Type + ":" + tool.Name
	default:
		return tool.Type
	}
}

func rawUnsupportedToolChoice(choice *ToolChoice, body []byte) json.RawMessage {
	if choice == nil || len(choice.Tools) == 0 {
		return nil
	}
	return json.RawMessage(gjson.GetBytes(body, "tool_choice").Raw)
}

func buildRawOnlyFragments(input Input, body []byte, field string) ([]llm.OpenAIResponsesRawFragment, error) {
	var fragments []llm.OpenAIResponsesRawFragment
	var rawItems []gjson.Result
	segmentStart, replayIndex := 0, 0
	for i := range input.Items {
		item := input.Items[i]
		if isStructurallyRepresentedInputItem(item.Type) {
			continue
		}
		raw := item.Raw
		if len(raw) == 0 {
			if rawItems == nil {
				rawItems = rawArray(body, field)
			}
			if i >= len(rawItems) {
				continue
			}
			raw = json.RawMessage(rawItems[i].Raw)
		}
		// A structured input is not necessarily one replayed item: system
		// messages move to instructions, and empty reasoning placeholders are omitted.
		// Project each contiguous segment through the existing converters once
		// so native items retain their position relative to what is replayed.
		messages, err := convertInputToMessages(&Input{Items: input.Items[segmentStart:i]})
		if err != nil {
			return nil, err
		}
		if field == "output" {
			replayIndex += len(convertCompactMessagesToItems(messages))
		} else {
			replayIndex += len(convertInputFromMessages(messages, llm.TransformOptions{ArrayInputs: lo.ToPtr(true)}).Items)
		}

		fragments = append(fragments, llm.OpenAIResponsesRawFragment{
			Type:          item.Type,
			Name:          item.Name,
			CallID:        item.CallID,
			InputIndex:    i,
			OriginalIndex: replayIndex,
			Raw:           raw,
		})
		replayIndex++
		segmentStart = i + 1
	}

	return fragments, nil
}

// isStructurallyRepresentedInputItem reports whether an input item type is
// rebuilt from the unified request. Types that are not rebuilt are replayed
// verbatim from the raw body; see buildRawOnlyFragments.
func isStructurallyRepresentedInputItem(itemType string) bool {
	switch itemType {
	case "", "message", "input_text", "input_image", "function_call", "function_call_output",
		"custom_tool_call", "custom_tool_call_output", "tool_search_call", "tool_search_output", "reasoning", "compaction", "compaction_summary":
		return true
	default:
		return false
	}
}

func openAIResponsesRequestExtensions(llmReq *llm.Request) *llm.OpenAIResponsesRequestExtensions {
	if llmReq == nil || llmReq.ProviderExtensions == nil || llmReq.ProviderExtensions.OpenAIResponses == nil {
		return nil
	}
	requestExt := llmReq.ProviderExtensions.OpenAIResponses.Request

	return requestExt
}

// marshalRequestPayload marshals the unified request and replays the raw fields,
// tools and input items the caller sent so they survive the round trip.
func marshalRequestPayload(payload Request, llmReq *llm.Request) ([]byte, error) {
	requestExt := openAIResponsesRequestExtensions(llmReq)
	if requestExt == nil {
		if len(payload.Tools) == 0 {
			// Providers reject tool_choice when no tools are sent; omitting it
			// is equivalent to the default "auto".
			payload.ToolChoice = nil
		}

		return MarshalWireJSON(payload)
	}

	body, err := MarshalWireJSON(payload)
	if err != nil {
		return nil, err
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	mergeRawRequestFields(obj, requestExt)

	if tools, ok := mergeRawOnlyTools(obj["tools"], requestExt); ok {
		toolsRaw, err := MarshalWireJSON(tools)
		if err != nil {
			return nil, err
		}
		obj["tools"] = toolsRaw
	}

	if (payload.ToolChoice != nil || len(requestExt.RawToolChoice) > 0) && !hasNonEmptyTools(obj["tools"]) && !hasAdditionalTools(requestExt) {
		// A Lite request can declare its callable tools inside input.
		delete(obj, "tool_choice")
	} else if len(requestExt.RawToolChoice) > 0 &&
		rawToolChoiceMatchesCurrentTools(requestExt.RawToolChoice, payload.ToolChoice) {
		obj["tool_choice"] = cloneRaw(requestExt.RawToolChoice)
	}

	if input, ok := mergeRawOnlyInputItems(obj["input"], requestExt); ok {
		if requestExt.EffortUpdate > 0 {
			index := requestExt.RawInputItems[requestExt.EffortUpdate-1].OriginalIndex
			if index >= len(input) || gjson.GetBytes(input[index], "type").Str != "configuration_update" {
				return nil, fmt.Errorf("%w: missing reasoning configuration_update", transformer.ErrInvalidRequest)
			}
			if gjson.GetBytes(input[index], "reasoning.effort").Str != llmReq.ReasoningEffort {
				input[index], err = sjson.SetBytes(input[index], "reasoning.effort", llmReq.ReasoningEffort)
				if err != nil {
					return nil, err
				}
			}
		}
		inputRaw, err := MarshalWireJSON(input)
		if err != nil {
			return nil, err
		}
		obj["input"] = inputRaw
	} else if requestExt.EffortUpdate > 0 || requestExt.PersistentReasoning && len(requestExt.RawInputItems) > 0 {
		return nil, fmt.Errorf("%w: cannot replay reasoning history", transformer.ErrInvalidRequest)
	}

	body, err = MarshalWireJSON(obj)
	if err != nil {
		return nil, err
	}
	return NormalizeAgentMessageHistory(body)
}

func mergeRawRequestFields(obj map[string]json.RawMessage, requestExt *llm.OpenAIResponsesRequestExtensions) {
	if obj == nil || requestExt == nil {
		return
	}

	for key, value := range requestExt.RawFields {
		if _, exists := obj[key]; !exists && len(value) > 0 {
			obj[key] = cloneRaw(value)
		}
	}
}

func marshalCompactRequestPayload(payload CompactAPIRequest, llmReq *llm.Request) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	requestExt := openAIResponsesRequestExtensions(llmReq)
	if requestExt == nil || len(requestExt.RawFields) == 0 && len(requestExt.RawInputItems) == 0 {
		return NormalizeAgentMessageHistory(body)
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	mergeRawRequestFields(obj, requestExt)
	if input, ok := mergeRawOnlyInputItems(obj["input"], requestExt); ok {
		inputRaw, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		obj["input"] = inputRaw
	}

	body, err = json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return NormalizeAgentMessageHistory(body)
}

// mergeRawOnlyInputItems rebuilds the outgoing `input` array from the merged
// request: items rebuilt from messages and raw items that had no representation
// are interleaved back into the positions they were sent in.
func mergeRawOnlyInputItems(structuredRaw json.RawMessage, requestExt *llm.OpenAIResponsesRequestExtensions) ([]json.RawMessage, bool) {
	if requestExt == nil || len(requestExt.RawInputItems) == 0 {
		return nil, false
	}

	var structuredItems []json.RawMessage
	if len(structuredRaw) > 0 {
		if err := json.Unmarshal(structuredRaw, &structuredItems); err != nil {
			return nil, false
		}
	}

	total := len(structuredItems) + len(requestExt.RawInputItems)
	items := make([]json.RawMessage, 0, total)
	structuredIndex := 0
	rawByIndex := make(map[int]json.RawMessage, len(requestExt.RawInputItems))
	for _, fragment := range requestExt.RawInputItems {
		if len(fragment.Raw) == 0 || fragment.OriginalIndex < 0 {
			return nil, false
		}
		rawByIndex[fragment.OriginalIndex] = cloneRaw(fragment.Raw)
	}

	for i := 0; i < total; i++ {
		if raw, ok := rawByIndex[i]; ok {
			items = append(items, raw)
			continue
		}
		if structuredIndex >= len(structuredItems) {
			return nil, false
		}
		items = append(items, cloneRaw(structuredItems[structuredIndex]))
		structuredIndex++
	}

	if structuredIndex != len(structuredItems) {
		return nil, false
	}

	return items, true
}

func mergeRawOnlyTools(structuredRaw json.RawMessage, requestExt *llm.OpenAIResponsesRequestExtensions) ([]json.RawMessage, bool) {
	if requestExt == nil || len(requestExt.RawTools) == 0 {
		return nil, false
	}

	var structuredTools []json.RawMessage
	if len(structuredRaw) > 0 {
		if err := json.Unmarshal(structuredRaw, &structuredTools); err != nil {
			return nil, false
		}
	}
	if !structuredToolSignaturesMatch(structuredTools, requestExt.ToolSignatures) {
		return nil, false
	}

	representedCount := 0
	for _, fragment := range requestExt.RawTools {
		if fragment.RepresentedToolCount < 0 {
			return nil, false
		}
		representedCount += fragment.RepresentedToolCount
	}
	if representedCount > len(structuredTools) {
		return nil, false
	}

	total := len(structuredTools) - representedCount + len(requestExt.RawTools)
	tools := make([]json.RawMessage, 0, total)
	structuredIndex := 0
	rawByIndex := make(map[int]llm.OpenAIResponsesRawFragment, len(requestExt.RawTools))
	for _, fragment := range requestExt.RawTools {
		if len(fragment.Raw) == 0 || fragment.OriginalIndex < 0 {
			return nil, false
		}
		rawByIndex[fragment.OriginalIndex] = fragment
	}

	for i := 0; i < total; i++ {
		if fragment, ok := rawByIndex[i]; ok {
			raw := fragment.Raw
			if fragment.RepresentedToolCount == 1 && structuredIndex < len(structuredTools) {
				var ok bool
				raw, ok = mergeNamespaceFunctions(raw, structuredTools[structuredIndex])
				if !ok {
					return nil, false
				}
			}
			tools = append(tools, raw)
			structuredIndex += fragment.RepresentedToolCount
			if structuredIndex > len(structuredTools) {
				return nil, false
			}
			continue
		}
		if structuredIndex >= len(structuredTools) {
			return nil, false
		}
		tools = append(tools, cloneRaw(structuredTools[structuredIndex]))
		structuredIndex++
	}

	if structuredIndex != len(structuredTools) {
		return nil, false
	}

	return tools, true
}

// 名称和顺序已匹配。只替换被改写的函数，保留命名空间及其他原生声明。
func mergeNamespaceFunctions(raw, structured json.RawMessage) (json.RawMessage, bool) {
	current := gjson.GetBytes(structured, "tools").Array()
	next := 0
	for i, old := range gjson.GetBytes(raw, "tools").Array() {
		if old.Get("type").String() != "function" {
			continue
		}
		if next >= len(current) {
			return nil, false
		}
		var projected Tool
		if json.Unmarshal([]byte(old.Raw), &projected) != nil {
			return nil, false
		}
		before, err := json.Marshal(projected)
		if err != nil {
			return nil, false
		}
		if !equalJSONValues(string(before), current[next].Raw) {
			raw, err = sjson.SetRawBytes(raw, fmt.Sprintf("tools.%d", i), []byte(current[next].Raw))
			if err != nil {
				return nil, false
			}
		}
		next++
	}
	return raw, next == len(current)
}

func structuredToolSignaturesMatch(structuredTools []json.RawMessage, expected []string) bool {
	if len(structuredTools) != len(expected) {
		return false
	}

	for i, rawTool := range structuredTools {
		var tool Tool
		if err := json.Unmarshal(rawTool, &tool); err != nil {
			return false
		}
		if responseToolSignature(tool) != expected[i] {
			return false
		}
	}

	return true
}

// hasNonEmptyTools reports whether the marshaled request carries at least one
// tool. tool_choice must not be sent when the request has no tools.
func hasNonEmptyTools(raw json.RawMessage) bool {
	return gjson.GetBytes(raw, "0").Exists()
}

func hasAdditionalTools(ext *llm.OpenAIResponsesRequestExtensions) bool {
	if hasNonEmptyTools(ext.RawFields["additional_tools"]) {
		return true
	}
	for _, item := range ext.RawInputItems {
		if item.Type == "additional_tools" && gjson.GetBytes(item.Raw, "tools.0").Exists() {
			return true
		}
	}
	return false
}

func rawToolChoiceMatchesCurrentTools(raw json.RawMessage, current *ToolChoice) bool {
	var rawChoice ToolChoice
	if err := json.Unmarshal(raw, &rawChoice); err != nil {
		return false
	}

	if (rawChoice.Type != nil && *rawChoice.Type == "allowed_tools") ||
		(current != nil && current.Type != nil && *current.Type == "allowed_tools") {
		if current == nil {
			return false
		}
		// Matching only mode would restore a stale allowlist after a caller
		// changed its members or replaced it with an unrestricted string mode.
		expected, err := json.Marshal(&rawChoice)
		if err != nil {
			return false
		}
		actual, err := json.Marshal(current)
		return err == nil && bytes.Equal(expected, actual)
	}
	if current == nil {
		return true
	}

	currentSignature := toolChoiceSignature(current)
	if currentSignature == "" {
		return true
	}

	return toolChoiceSignature(&rawChoice) == currentSignature
}

func toolChoiceSignature(choice *ToolChoice) string {
	if choice == nil {
		return ""
	}

	if choice.Mode != nil {
		return "mode:" + *choice.Mode
	}

	if choice.Type != nil && choice.Name != nil {
		return "named:" + *choice.Type + ":" + *choice.Name
	}

	if len(choice.Tools) > 0 {
		return "tools"
	}

	return ""
}

func cloneRaw(src json.RawMessage) json.RawMessage {
	if len(src) == 0 {
		return nil
	}

	return append(json.RawMessage(nil), src...)
}
