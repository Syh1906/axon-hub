package llm

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

func isResponsesAPI(format APIFormat) bool {
	return format == APIFormatOpenAIResponse || format == APIFormatOpenAIResponseWebSocket || format == APIFormatOpenAIResponseCompact
}

func responsesToolModel(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	return model == "gpt-6.1-sol" || model == "gpt-6.1-terra" || CodexModelFamily(model) != ""
}

// CodexModelFamily 只用于匹配已知能力，发送请求时仍使用完整的模型名。
func CodexModelFamily(model string) string {
	for _, name := range []string{"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra"} {
		if model == name {
			return name
		}
		if date, ok := strings.CutPrefix(model, name+"-"); ok {
			if _, err := time.Parse(time.DateOnly, date); err == nil {
				return name
			}
		}
	}
	return ""
}

const EncryptedFunctionArgsMetadataKey = "openai_responses_encrypted_function_args"

type ResponsesMedia struct {
	VideoTool      bool
	LocalVideo     bool
	Audio          bool
	VideoExecution string
	Files          []string
	// 按输入顺序校验媒体块，避免请求改写时丢失或替换引用、调用和回执。
	ItemDigests [][32]byte
}

func (m ResponsesMedia) Feature() string {
	if m.VideoExecution != "" {
		return "video_read"
	}
	if m.Audio {
		return "input_audio"
	}
	return ""
}

// UseClientToolSearch 只识别有延迟声明或工具引用的客户端搜索，保留同名普通函数。
func (req *Request) UseClientToolSearch() bool {
	if req.APIFormat != APIFormatAnthropicMessage || !req.TransformOptions.CodexToolSearch || !responsesToolModel(req.Model) {
		return false
	}
	forced := ""
	if req.ToolChoice != nil && req.ToolChoice.NamedToolChoice != nil {
		forced = req.ToolChoice.NamedToolChoice.Function.Name
	}
	hasReferences := req.TransformerMetadata["anthropic_tool_reference"] == true
	found, deferred := false, false
	for _, tool := range req.Tools {
		if tool.Type != ToolTypeFunction {
			continue
		}
		if tool.DeferLoading != nil && *tool.DeferLoading {
			// 已有搜索回执时仍需转换历史，强制指定的函数单独公开声明。
			if tool.Function.Name == "ToolSearch" || forced == tool.Function.Name && !hasReferences {
				return false
			}
			deferred = true
		} else if tool.Function.Name == "ToolSearch" && tool.Function.Namespace == "" {
			if len(tool.Function.AllowedCallers) > 0 {
				return false
			}
			found = true
		}
	}
	return found && forced != "ToolSearch" && (deferred || hasReferences)
}

// ResponsesOnlyFeature identifies native data with no implemented equivalent
// in another protocol. Known function namespaces and web-search history retain
// their existing cross-protocol mapping.
func ResponsesOnlyFeature(req *Request) string {
	if req == nil {
		return ""
	}
	if feature := req.ResponsesMedia.Feature(); feature != "" {
		return feature
	}
	toolModel := responsesToolModel(req.Model)
	for _, tool := range req.Tools {
		if tool.DeferLoading != nil && req.APIFormat != APIFormatAnthropicMessage {
			return "tools[].defer_loading"
		}
		if tool.Type == ToolTypeResponsesCustomTool || tool.ResponseCustomTool != nil {
			return "custom tool"
		}
	}
	if toolModel && len(req.Tools) > 0 {
		return "tools"
	}
	for _, message := range req.Messages {
		if message.ResponsesToolSearch != nil {
			return message.ResponsesToolSearch.Type
		}
		if message.ResponsesToolOutput != nil && message.ResponsesToolOutput.Type == "custom_tool_call_output" {
			return "custom tool output"
		}
		if message.ResponsesToolOutput != nil && message.ToolCallID == nil {
			return "standalone function_call_output"
		}
		for _, call := range message.ToolCalls {
			if call.Responses != nil && call.Responses.EncryptedContent != nil {
				return "input[].encrypted_content"
			}
			if _, ok := call.TransformerMetadata[EncryptedFunctionArgsMetadataKey]; ok {
				return "input[].encrypted_function_args"
			}
			if call.Type == ToolTypeResponsesCustomTool || call.ResponseCustomToolCall != nil {
				return "custom tool history"
			}
		}
		if toolModel && (len(message.ToolCalls) > 0 || message.Role == "tool" || message.ToolCallID != nil) {
			return "tool history"
		}
	}
	if req.ProviderExtensions == nil || req.ProviderExtensions.OpenAIResponses == nil || req.ProviderExtensions.OpenAIResponses.Request == nil {
		return ""
	}
	ext := req.ProviderExtensions.OpenAIResponses.Request
	if len(ext.ReasoningExperimental) != 0 {
		return "reasoning.experimental"
	}
	// RawFields holds the validated array, including its brackets.
	if raw := ext.RawFields["additional_tools"]; len(raw) > 1 && len(bytes.TrimSpace(raw[1:len(raw)-1])) > 0 {
		return "additional_tools"
	}
	// These fields refer to server-managed history, prompt resources, or
	// processing controls; another protocol cannot reproduce them from messages.
	for _, key := range []string{"conversation", "context_management", "prompt", "moderation"} {
		if raw := ext.RawFields[key]; len(raw) > 0 && string(raw) != "null" {
			return key
		}
	}
	for _, tool := range ext.RawTools {
		if tool.Type == "namespace" {
			var namespace struct {
				DeferLoading *bool `json:"defer_loading"`
				Tools        []struct {
					Type string `json:"type"`
				} `json:"tools"`
			}
			if json.Unmarshal(tool.Raw, &namespace) == nil {
				if namespace.DeferLoading != nil {
					return "tools[].defer_loading"
				}
				allFunctions := true
				for _, sub := range namespace.Tools {
					if sub.Type != "function" {
						allFunctions = false
					}
				}
				if allFunctions {
					continue
				}
			}
		}
		return tool.Type
	}
	for _, item := range ext.RawInputItems {
		if item.Type != "web_search_call" && item.Type != "message" {
			return item.Type
		}
	}
	return ""
}

// AnthropicNativeToolFeature identifies native tool definitions or completed
// server-tool history without an implemented cross-protocol representation.
func AnthropicNativeToolFeature(req *Request) string {
	if req == nil {
		return ""
	}
	if req.TransformerMetadata["anthropic_native_tools"] != nil {
		return "anthropic_native_tools"
	}
	for _, msg := range req.Messages {
		for _, call := range msg.ToolCalls {
			kind, _ := call.TransformerMetadata["anthropic_type"].(string)
			if kind != "tool_use" && strings.HasSuffix(kind, "_tool_use") && !(kind == "server_tool_use" && call.Function.Name == "web_search") {
				return kind
			}
		}
		for _, result := range msg.InlineToolResults {
			kind, _ := result.TransformerMetadata["anthropic_type"].(string)
			if kind != "tool_result" && kind != "web_search_tool_result" && strings.HasSuffix(kind, "_tool_result") {
				return kind
			}
		}
	}
	return ""
}

func HasAllowedTools(req *Request) bool {
	return req.ToolChoice != nil && req.ToolChoice.NamedToolChoice != nil && req.ToolChoice.NamedToolChoice.Type == "allowed_tools"
}

// Gemini 的 ANY 模式可限制函数名，AUTO 模式会丢弃该限制。
func supportsAllowedTools(choice *ToolChoice, target APIFormat) bool {
	if isResponsesAPI(target) || target == APIFormatOpenAIChatCompletion {
		return true
	}
	if target != APIFormatGeminiContents || choice.ToolChoice == nil || *choice.ToolChoice != "required" || len(choice.Tools) == 0 {
		return false
	}
	for _, option := range choice.Tools {
		if option.Type != ToolTypeFunction || option.Name == "" {
			return false
		}
	}
	return true
}

// UnsupportedRequestFeature returns the first feature that would be silently
// lost by the implemented target converter. It is shared by routing and the
// final conversion boundary; ordinary text/function requests are unaffected.
func UnsupportedRequestFeature(req *Request, target APIFormat) string {
	if req == nil || (req.RequestType != "" && req.RequestType != RequestTypeChat && req.RequestType != RequestTypeCompact) {
		return ""
	}
	if HasAllowedTools(req) && !supportsAllowedTools(req.ToolChoice, target) {
		return "allowed_tools"
	}
	if HasStopSequences(req) && isResponsesAPI(target) {
		return "stop"
	}
	if req.HasPersistentReasoning() {
		if family := CodexModelFamily(req.Model); family != "" && family != "gpt-6.3-astra" {
			return "reasoning.experimental.persistent"
		}
	}
	if RequiresLogprobs(req) && (target == APIFormatAnthropicMessage || target == APIFormatOllamaChat || target == APIFormatGeminiContents) {
		return "logprobs"
	}
	// Chat and Responses express probabilities differently, and the current
	// cross-protocol response converters do not map them. Native Responses
	// (including HTTP/WS adaptation) retains the raw provider response/events.
	if RequiresLogprobs(req) && ((req.APIFormat == APIFormatOpenAIChatCompletion && isResponsesAPI(target)) ||
		(isResponsesAPI(req.APIFormat) && target == APIFormatOpenAIChatCompletion)) {
		return "logprobs"
	}
	if !isResponsesAPI(target) {
		if feature := ResponsesOnlyFeature(req); feature != "" {
			return feature
		}
	}
	if target != APIFormatAnthropicMessage {
		if req.TransformerMetadata["anthropic_tool_reference"] == true && (!isResponsesAPI(target) || !req.UseClientToolSearch()) {
			return "tool_reference"
		}
		for _, key := range []string{"anthropic_thinking_block_binding", "anthropic_container"} {
			if req.TransformerMetadata[key] != nil {
				return key
			}
		}
		if feature := AnthropicNativeToolFeature(req); feature != "" {
			return feature
		}
	}
	if req.ResponseFormat != nil && req.ResponseFormat.Type != "text" {
		if target == APIFormatOllamaChat || (target == APIFormatAnthropicMessage && req.ResponseFormat.Type != "json_schema") {
			return "response_format"
		}
	}
	for _, tool := range req.Tools {
		supported := true
		switch tool.Type {
		case ToolTypeWebSearch:
			supported = isResponsesAPI(target) || target == APIFormatAnthropicMessage || target == APIFormatGeminiContents
		case ToolTypeGoogleSearch:
			supported = isResponsesAPI(target) || target == APIFormatGeminiContents
		case ToolTypeGoogleCodeExecution, ToolTypeGoogleUrlContext:
			supported = target == APIFormatGeminiContents
		case ToolTypeImageGeneration:
			supported = isResponsesAPI(target)
		}
		if !supported {
			return tool.Type
		}
	}
	return ""
}

// HasConversionRequirements determines whether selecting no compatible endpoint
// must remove a candidate instead of falling back to its primary protocol.
func HasConversionRequirements(req *Request) bool {
	if req == nil {
		return false
	}
	if HasStopSequences(req) || RequiresLogprobs(req) || HasAllowedTools(req) || req.TransformerMetadata["anthropic_tool_reference"] == true {
		return true
	}
	if ResponsesOnlyFeature(req) != "" {
		return true
	}
	if AnthropicNativeToolFeature(req) != "" {
		return true
	}
	for _, key := range []string{"anthropic_thinking_block_binding", "anthropic_container"} {
		if req.TransformerMetadata[key] != nil {
			return true
		}
	}
	if req.ResponseFormat != nil && req.ResponseFormat.Type != "text" {
		return true
	}
	for _, tool := range req.Tools {
		switch tool.Type {
		case ToolTypeWebSearch, ToolTypeGoogleSearch, ToolTypeGoogleCodeExecution, ToolTypeGoogleUrlContext, ToolTypeImageGeneration:
			return true
		}
	}
	return false
}

func HasStopSequences(req *Request) bool {
	return req != nil && req.Stop != nil && ((req.Stop.Stop != nil && *req.Stop.Stop != "") || len(req.Stop.MultipleStop) > 0)
}

func RequiresLogprobs(req *Request) bool {
	if req == nil {
		return false
	}
	if (req.Logprobs != nil && *req.Logprobs) || req.TopLogprobs != nil {
		return true
	}
	// Responses can request probabilities with include alone. Metadata becomes
	// []any after persistence, so recognize both native and decoded forms.
	switch include := req.TransformerMetadata["include"].(type) {
	case []string:
		for _, field := range include {
			if field == "message.output_text.logprobs" {
				return true
			}
		}
	case []any:
		for _, field := range include {
			if field == "message.output_text.logprobs" {
				return true
			}
		}
	}
	return false
}
