package responses

import (
	"encoding/json"

	"github.com/go-json-experiment/json/jsontext"
)

// historyMismatchDetail is diagnostic only. Never expose an unrecognized key or
// re-decode a large image or tool result just to label an already rejected item.
func historyMismatchDetail(previous, current json.RawMessage) string {
	if previous == nil || max(len(previous), len(current)) > webSocketHybridInlineItemLimit {
		return "digest_only"
	}
	if !jsontext.Value(previous).IsValid() || !jsontext.Value(current).IsValid() {
		return "ambiguous"
	}
	var before, after map[string]json.RawMessage
	if json.Unmarshal(previous, &before) != nil || json.Unmarshal(current, &after) != nil {
		return "other"
	}
	for _, key := range [...]string{"type", "role", "id", "call_id", "name", "arguments", "input", "output", "content", "status"} {
		if !jsonRawEqual(before[key], after[key]) {
			switch key {
			case "arguments":
				return "tool_arguments"
			case "input":
				return "tool_input"
			case "output":
				return "tool_output"
			default:
				return key
			}
		}
	}
	return "other"
}
