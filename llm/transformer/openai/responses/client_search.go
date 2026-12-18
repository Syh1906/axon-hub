package responses

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
)

const clientSearchKey = "anthropic_client_tool_search"
const clientPythonKey = "anthropic_client_python"

func anthropicBlockIndex(meta map[string]any) int {
	switch n := meta["anthropic_block_index"].(type) {
	case int:
		return n
	case float64:
		return int(n)
	default:
		return -1
	}
}

// python 是上游保留名。别名只在本次搜索请求内有效，不能覆盖客户端已有工具。
func clientPythonAlias(tools []llm.Tool) string {
	if !slices.ContainsFunc(tools, func(t llm.Tool) bool { return t.Function.Name == "python" && t.Function.Namespace == "" }) {
		return ""
	}
	alias := "axon_client_python"
	for i := 1; slices.ContainsFunc(tools, func(t llm.Tool) bool { return t.Function.Name == alias }); i++ {
		alias = fmt.Sprintf("axon_client_python_%d", i)
	}
	return alias
}

// 工具可见范围由当前候选的最终声明决定。未被引用的延迟工具无需解析参数 schema。
func bridgeSearchHistory(payload *Request, req *llm.Request, alias string) error {
	definitions := make(map[string]*llm.Tool, len(req.Tools))
	for i := range req.Tools {
		tool := &req.Tools[i]
		if tool.Type != llm.ToolTypeFunction {
			continue
		}
		name := tool.Function.Name
		if definitions[name] != nil {
			return fmt.Errorf("ambiguous function %q", name)
		}
		if name == "ToolSearch" && !gjson.ParseBytes(tool.Function.Parameters).IsObject() {
			return fmt.Errorf("tools[%d].input_schema must be an object", i)
		}
		definitions[name] = tool
	}
	if alias != "" && payload.ToolChoice != nil && lo.FromPtr(payload.ToolChoice.Name) == "python" {
		payload.ToolChoice.Name = &alias
	}
	results := make(map[string]*llm.Message)
	for i := range req.Messages {
		m := &req.Messages[i]
		if m.Role == "tool" && m.ToolCallID != nil {
			if results[*m.ToolCallID] != nil {
				return fmt.Errorf("duplicate tool_result.tool_use_id at messages[%d]", i)
			}
			results[*m.ToolCallID] = m
		}
	}
	pending := make(map[string]bool)
	var rewritten []Item
	for i, item := range payload.Input.Items {
		switch {
		case item.Type == "function_call" && item.Name == "ToolSearch":
			if item.CallID == "" || pending[item.CallID] || results[item.CallID] == nil || !json.Valid([]byte(item.Arguments)) || !gjson.Parse(item.Arguments).IsObject() {
				return fmt.Errorf("input[%d] requires unique call_id, object input and paired tool_result", i)
			}
			pending[item.CallID] = true
			raw, err := json.Marshal(map[string]any{"type": "tool_search_call", "execution": "client", "call_id": item.CallID, "status": "completed", "arguments": json.RawMessage(item.Arguments)})
			if err != nil {
				return err
			}
			rewritten = append(rewritten, Item{Type: "tool_search_call", Raw: raw})
		case item.Type == "function_call_output" && pending[item.CallID]:
			result := results[item.CallID]
			output, text, err := searchOutput(result, definitions, alias)
			if err != nil {
				return fmt.Errorf("input[%d]: %w", i, err)
			}
			rewritten = append(rewritten, output)
			if text != "" {
				rewritten = append(rewritten, Item{Type: "message", Role: "user", Content: &Input{Items: []Item{{Type: "input_text", Text: &text}}}})
			}
			delete(pending, item.CallID)
			delete(results, item.CallID)
		default:
			if alias != "" && item.Type == "function_call" && item.Name == "python" && item.Namespace == "" {
				item.Name = alias
			}
			if item.Type == "function_call_output" {
				if result := results[item.CallID]; result != nil && slices.ContainsFunc(result.Content.MultipleContent, func(p llm.MessageContentPart) bool { return p.Type == "tool_reference" }) {
					return fmt.Errorf("input[%d].tool_reference has no preceding ToolSearch call", i)
				}
			}
			rewritten = append(rewritten, item)
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("missing ToolSearch result")
	}
	payload.Input.Items = rewritten
	return nil
}

func searchOutput(result *llm.Message, definitions map[string]*llm.Tool, alias string) (Item, string, error) {
	tools := []Tool{}
	seen := make(map[string]bool)
	failed := lo.FromPtr(result.ToolCallIsError)
	var texts []string
	if result.Content.Content != nil {
		texts = append(texts, *result.Content.Content)
	}
	for _, p := range result.Content.MultipleContent {
		switch p.Type {
		case "text":
			texts = append(texts, lo.FromPtr(p.Text))
		case "tool_reference":
			name := lo.FromPtr(p.Text)
			def := definitions[name]
			if failed || seen[name] {
				continue
			}
			if name == "" || name == "ToolSearch" || def == nil || len(def.Function.AllowedCallers) > 0 {
				return Item{}, "", fmt.Errorf("tool_reference.tool_name does not identify an available client function")
			}
			seen[name] = true
			tool := convertFunctionToTool(*def, false)
			if alias != "" && name == "python" {
				tool.Name = alias
			}
			if tool.Parameters == nil {
				return Item{}, "", fmt.Errorf("invalid tool_reference input_schema")
			}
			tool.DeferLoading = nil
			if tool.Strict == nil {
				tool.Strict = lo.ToPtr(false)
			}
			if ns := def.Function.Namespace; ns != "" {
				tool = Tool{Type: "namespace", Name: ns, Tools: []Tool{tool}}
			}
			tools = append(tools, tool)
		default:
			return Item{}, "", fmt.Errorf("unsupported ToolSearch result block %q", p.Type)
		}
	}
	raw, err := json.Marshal(map[string]any{"type": "tool_search_output", "execution": "client", "status": "completed", "call_id": *result.ToolCallID, "tools": tools})
	if err != nil {
		return Item{}, "", err
	}
	text := strings.Join(texts, "\n")
	if failed || text != "" {
		text = fmt.Sprintf("ToolSearch result (call_id=%q, is_error=%t)\n%s", *result.ToolCallID, failed, text)
	}
	return Item{Type: "tool_search_output", Raw: raw}, text, nil
}

type clientSearchResponse struct {
	pythonAlias string
	delivered   map[string]bool
}

func newClientSearchResponse(metadata map[string]any) *clientSearchResponse {
	alias, _ := metadata[clientPythonKey].(string)
	return &clientSearchResponse{pythonAlias: alias}
}

func (s *clientSearchResponse) takeCall(item llm.ResponsesOutputItem) (llm.ToolCall, bool) {
	if !item.ClientCall || gjson.GetBytes(item.Raw, "type").Str != "tool_search_call" {
		return llm.ToolCall{}, false
	}
	id := gjson.GetBytes(item.Raw, "call_id").Str
	if s.delivered[id] {
		return llm.ToolCall{}, false
	}
	if s.delivered == nil {
		s.delivered = make(map[string]bool)
	}
	s.delivered[id] = true
	// 常规函数使用从零递增的索引，搜索使用独立区间。
	return llm.ToolCall{ID: id, Index: 1024 + item.Index, Type: "function", Function: llm.FunctionCall{Name: "ToolSearch", Arguments: gjson.GetBytes(item.Raw, "arguments").Raw}}, true
}

// done 和 completed 可能包含同一次调用。只在参数完整时生成一次 Anthropic 工具块。
func (s *clientSearchResponse) convert(resp *llm.Response, streaming bool) {
	if s.pythonAlias != "" {
		for _, choice := range resp.Choices {
			msg := choice.Message
			if streaming {
				msg = choice.Delta
			}
			if msg == nil {
				continue
			}
			for i := range msg.ToolCalls {
				if msg.ToolCalls[i].Function.Name == s.pythonAlias {
					msg.ToolCalls[i].Function.Name = "python"
				}
			}
		}
	}
	for _, item := range resp.ResponsesOutput {
		call, ok := s.takeCall(item)
		if !ok {
			continue
		}
		if len(resp.Choices) == 0 {
			resp.Choices = []llm.Choice{{}}
		}
		c := &resp.Choices[0]
		if !streaming && c.Message == nil {
			c.Message = &llm.Message{Role: "assistant"}
		}
		msg := c.Message
		if streaming {
			if c.Delta == nil {
				c.Delta = &llm.Message{}
			}
			msg = c.Delta
		}
		msg.ToolCalls = append(msg.ToolCalls, call)
	}
	if len(s.delivered) > 0 && len(resp.Choices) > 0 {
		c := &resp.Choices[0]
		if !streaming && c.FinishReason == nil || lo.FromPtr(c.FinishReason) == "stop" {
			c.FinishReason = lo.ToPtr("tool_calls")
		}
	}
}
