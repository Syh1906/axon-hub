package responses

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/llm"
)

// Each stream direction owns its buffer. Deltas can borrow the accumulated
// string without copying the whole prefix on every append.
type streamToolCall struct {
	llm.ToolCall
	input    strings.Builder
	hasInput bool
}

func (c *streamToolCall) appendInput(delta string) {
	c.hasInput = true
	c.input.WriteString(delta)
	if c.ResponseCustomToolCall != nil {
		c.ResponseCustomToolCall.Input = c.input.String()
	} else {
		c.Function.Arguments = c.input.String()
	}
}

func (c *streamToolCall) valid() bool {
	if c.ID == "" {
		return false
	}
	if c.ResponseCustomToolCall != nil {
		return c.hasInput && c.ResponseCustomToolCall.Name != ""
	}
	return c.Function.Name != "" && json.Valid([]byte(c.Function.Arguments))
}

func callDetails(item *Item) *llm.ResponsesToolCall {
	if item.ID == "" && item.Status == nil && item.EncryptedContent == nil && (item.Type != "custom_tool_call" || item.Namespace == "") {
		return nil
	}
	details := &llm.ResponsesToolCall{ItemID: item.ID, Status: item.Status, EncryptedContent: item.EncryptedContent}
	if item.Type == "custom_tool_call" {
		details.Namespace = item.Namespace
	}
	return details
}

func mergeCallDetails(call *llm.ToolCall, details *llm.ResponsesToolCall) {
	if details == nil {
		return
	}
	if call.Responses == nil {
		call.Responses = details
		return
	}
	copy := *call.Responses
	if details.ItemID != "" {
		copy.ItemID = details.ItemID
	}
	if details.Status != nil {
		copy.Status = details.Status
	}
	if details.EncryptedContent != nil {
		copy.EncryptedContent = details.EncryptedContent
	}
	if details.Namespace != "" {
		copy.Namespace = details.Namespace
	}
	call.Responses = &copy
}

func (call *streamToolCall) itemID() string {
	if call.Responses != nil && call.Responses.ItemID != "" {
		return call.Responses.ItemID
	}
	return call.ID
}

func toolCallFromItem(item *Item) llm.ToolCall {
	call := llm.ToolCall{ID: item.CallID, Responses: callDetails(item)}
	if item.Type == "custom_tool_call" {
		call.Type = llm.ToolTypeResponsesCustomTool
		call.ResponseCustomToolCall = &llm.ResponseCustomToolCall{CallID: item.CallID, Name: item.Name, Input: lo.FromPtr(item.Input)}
	} else {
		call.Type = llm.ToolTypeFunction
		call.Function = llm.FunctionCall{Name: item.Name, Namespace: item.Namespace, Arguments: item.Arguments}
		call.TransformerMetadata = encryptedFunctionArgsMetadata(item.EncryptedFunctionArgs)
	}
	return call
}

func toolCallItem(tc llm.ToolCall) Item {
	item := Item{Type: "function_call", CallID: tc.ID, Name: tc.Function.Name, Namespace: tc.Function.Namespace, Arguments: tc.Function.Arguments, EncryptedFunctionArgs: encryptedFunctionArgs(tc)}
	if custom := tc.ResponseCustomToolCall; custom != nil {
		item = Item{Type: "custom_tool_call", CallID: custom.CallID, Name: custom.Name, Input: &custom.Input}
	}
	if tc.Responses != nil {
		item.ID = tc.Responses.ItemID
		item.EncryptedContent = tc.Responses.EncryptedContent
		if tc.ResponseCustomToolCall != nil {
			item.Namespace = tc.Responses.Namespace
		}
	}
	return item
}

// Keep Responses-only metadata out of the common function-call wire format.
func encryptedFunctionArgsMetadata(args *[]string) map[string]any {
	if args == nil {
		return nil
	}
	return map[string]any{llm.EncryptedFunctionArgsMetadataKey: slices.Clone(*args)}
}

func encryptedFunctionArgs(tc llm.ToolCall) *[]string {
	value, exists := tc.TransformerMetadata[llm.EncryptedFunctionArgsMetadataKey]
	if !exists {
		return nil
	}
	if value == nil {
		return new([]string)
	}
	switch args := value.(type) {
	case []string:
		return lo.ToPtr(slices.Clone(args))
	case []any: // Metadata may have passed through JSON aggregation/storage.
		result := make([]string, 0, len(args))
		for _, arg := range args {
			name, ok := arg.(string)
			if !ok {
				return nil
			}
			result = append(result, name)
		}
		return &result
	default:
		return nil
	}
}

func retainEncryptedFunctionArgs(tc *llm.ToolCall, args *[]string) {
	if args == nil {
		return
	}
	if tc.TransformerMetadata == nil {
		tc.TransformerMetadata = make(map[string]any)
	}
	tc.TransformerMetadata[llm.EncryptedFunctionArgsMetadataKey] = slices.Clone(*args)
}
