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
	"github.com/looplj/axonhub/llm/httpclient"
)

func nativeOutputItem(index int, item Item, event StreamEventType) llm.ResponsesOutputItem {
	client := (item.Type == "tool_search_call" || isVideoCall(item.Type)) && event != StreamEventTypeOutputItemAdded &&
		gjson.GetBytes(item.Raw, "execution").String() == "client" && validNativeCall(item.Raw) &&
		(item.Status == nil || *item.Status == "completed")
	return llm.ResponsesOutputItem{Index: index, Raw: item.Raw, Event: string(event), ClientCall: client}
}

// 搜索调用的身份、参数和完成状态可能分布在不同事件中。
// 预读和下游转码必须使用同一份合并结果，重复 done 不再次交付。
func (s *outboundStreamState) observeSearch(index int, item Item, event StreamEventType, missingIndex bool) (llm.ResponsesOutputItem, bool, error) {
	if s.searchCalls == nil {
		s.searchCalls = make(map[int]llm.ResponsesOutputItem)
	}
	if missingIndex || event == "" {
		for i, prev := range s.searchCalls {
			if item.ID != "" && gjson.GetBytes(prev.Raw, "id").String() == item.ID {
				index = i
				break
			}
		}
	}
	if index < 0 || index >= 1024 {
		return llm.ResponsesOutputItem{}, false, fmt.Errorf("%w: invalid search output index %d", httpclient.ErrRequestMayHaveExecuted, index)
	}
	prev, seen := s.searchCalls[index]
	if seen {
		raw, ok := mergeOutputItem(prev.Raw, item.Raw, prev.Event == string(StreamEventTypeOutputItemAdded))
		if !ok {
			return llm.ResponsesOutputItem{}, false, fmt.Errorf("%w: conflicting search output[%d]", httpclient.ErrRequestMayHaveExecuted, index)
		}
		if event == StreamEventTypeOutputItemDone && prev.Event == string(event) && equalJSONValues(string(prev.Raw), string(raw)) {
			return prev, false, nil
		}
		item.Raw = raw
	}
	current := nativeOutputItem(index, item, event)
	s.searchCalls[index] = current
	return current, true, nil
}

func opaqueOutput(kind string) bool {
	switch kind {
	case "", "message", "input_text", "input_image", "input_file", "text", "output_text", "reasoning", "reasoning_text", "compaction", "compaction_summary", "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output", "web_search_call", "image_generation_call", "configuration_update":
		return false
	default:
		return true
	}
}

func nativeCall(kind string) bool {
	return kind == "function_call" || kind == "custom_tool_call" || kind == "tool_search_call" || isVideoCall(kind)
}

// The last snapshot owns every field it supplies, including null and empty
// arrays. Only identity-compatible snapshots can fill omissions. Conflicting
// completed values also disqualify the merged item from history replay.
func mergeOutputItem(earlier, later json.RawMessage, provisional bool) (json.RawMessage, bool) {
	if len(earlier) == 0 || bytes.Equal(earlier, later) {
		return later, true
	}
	if len(later) == 0 {
		return earlier, true
	}
	var old, current map[string]json.RawMessage
	if json.Unmarshal(earlier, &old) != nil || json.Unmarshal(later, &current) != nil || current == nil {
		return later, false
	}
	consistent, changed := true, false
	for key, prev := range old {
		if provisional && (key == "status" && string(prev) == `"in_progress"` || key == "arguments" && string(prev) == `""`) {
			continue
		}
		value, ok := current[key]
		if !ok {
			current[key] = prev
			changed = true
			continue
		}
		if bytes.Equal(value, prev) {
			continue
		}
		switch key {
		case "type", "id", "call_id", "name", "namespace", "execution":
			return later, false
		}
		if provisional && (key == "arguments" || key == "input") {
			prefix, final := gjson.ParseBytes(prev), gjson.ParseBytes(value)
			if prefix.Type == gjson.String && final.Type == gjson.String {
				if !strings.HasPrefix(final.String(), prefix.String()) && (key != "arguments" || !equalJSONValues(prefix.String(), final.String())) {
					consistent = false
				}
			}
		} else if !provisional && !equalJSONValues(string(prev), string(value)) {
			consistent = false
		}
	}
	if !changed {
		return later, consistent
	}
	merged, err := MarshalWireJSON(current)
	return merged, consistent && err == nil
}

// sjson marshals composite values and strings containing quotes or newlines
// with HTML escaping. A later RawMessage encode cannot undo those escapes.
func setOutputField(raw []byte, field string, value any) ([]byte, error) {
	encoded, err := MarshalWireJSON(value)
	if err != nil {
		return nil, err
	}
	return sjson.SetRawBytes(raw, field, encoded)
}

// 参数完成事件可能首次提供函数身份。保留这些字段供后续精简的条目和终态使用。
func completeCallIdentity(raw json.RawMessage, name, namespace, callID string) (json.RawMessage, bool) {
	for _, field := range [...]struct{ key, value string }{
		{"name", name}, {"namespace", namespace}, {"call_id", callID},
	} {
		key, value := field.key, field.value
		if value == "" {
			continue
		}
		if old := gjson.GetBytes(raw, key).String(); old != "" {
			if old != value {
				return nil, false
			}
			continue
		}
		var err error
		raw, err = setOutputField(raw, key, value)
		if err != nil {
			return nil, false
		}
	}
	return raw, true
}

// A sparse item.done may omit the very input that was streamed earlier.
func completeOutputItem(kind string, added, done json.RawMessage, input *strings.Builder) (json.RawMessage, bool) {
	merged, ok := mergeOutputItem(added, done, true)
	if !ok || input == nil || len(merged) == 0 || (kind != "function_call" && kind != "custom_tool_call") {
		return merged, ok
	}
	field := "arguments"
	if kind == "custom_tool_call" {
		field = "input"
	}
	if final := gjson.GetBytes(done, field); final.Exists() {
		prefix := input.String()
		return merged, final.Type == gjson.String && (strings.HasPrefix(final.String(), prefix) || kind == "function_call" && equalJSONValues(prefix, final.String()))
	}
	if input.Len() == 0 && (kind == "function_call" || !gjson.GetBytes(added, field).Exists()) {
		return merged, true
	}
	raw, err := setOutputField(merged, field, input.String())
	return raw, err == nil
}

func validNativeCall(raw json.RawMessage) bool {
	item := gjson.ParseBytes(raw)
	if isVideoCall(item.Get("type").Str) {
		return new(mediaInput).videoItem(item, true) == nil
	}
	if kind := item.Get("type").String(); kind == "tool_search_call" {
		execution := item.Get("execution").String()
		return (execution == "server" || execution == "client" && item.Get("call_id").String() != "") && item.Get("arguments").IsObject()
	}
	if item.Get("call_id").String() == "" || item.Get("name").String() == "" {
		return false
	}
	if item.Get("type").String() == "custom_tool_call" {
		return item.Get("input").Type == gjson.String
	}
	args := item.Get("arguments")
	return args.Type == gjson.String && json.Valid([]byte(args.String()))
}

func (a *StreamAggregation) observeSnapshot(ev *StreamEvent, data []byte) {
	if ev.Response != nil && len(ev.Response.Output) > 0 && ev.Type != StreamEventTypeResponseCreated && ev.Type != StreamEventTypeResponseInProgress {
		a.terminalOutput = ev.Response.Output
		i := 0
		gjson.GetBytes(data, "response.output").ForEach(func(_, v gjson.Result) bool {
			if a.terminalOutput[i].Raw == nil {
				a.terminalOutput[i].Raw = json.RawMessage(v.Raw)
			}
			i++
			return i < len(a.terminalOutput)
		})
	}
	if ev.Item != nil && (nativeCall(ev.Item.Type) || opaqueOutput(ev.Item.Type)) && ev.Item.Raw == nil {
		ev.Item.Raw = json.RawMessage(gjson.GetBytes(data, "item").Raw)
	}
}

// 精简终态可能只包含后几个条目。按已有 ID 定位，缺少 ID 时沿用原始顺序。
func alignSparseOutput[T any](items []T, count int, positions map[string]int, id func(T) string) ([]T, bool) {
	aligned := make([]T, count)
	next := 0
	for _, item := range items {
		if pos, known := positions[id(item)]; known {
			if pos < next {
				return nil, false
			}
			next = pos
		}
		if next >= count {
			return nil, false
		}
		aligned[next] = item
		next++
	}
	return aligned, true
}

func completedSearch(raw json.RawMessage) (json.RawMessage, error) {
	if gjson.GetBytes(raw, "status").String() == "in_progress" {
		return sjson.SetBytes(raw, "status", "completed")
	}
	return raw, nil
}

func (a *StreamAggregation) resolveOutput(output []Item) ([]Item, error) {
	if len(a.terminalOutput) == 0 && !a.nativeItems && !a.conflict {
		return output, nil
	}
	if len(a.outputItems) == 0 && !a.conflict {
		return a.terminalOutput, nil
	}
	count := len(a.terminalOutput)
	for index := range a.outputItems {
		count = max(count, index+1)
	}
	if a.conflict && a.status == "completed" {
		if len(a.terminalOutput) < count || len(a.terminalOutput) == 0 {
			return nil, fmt.Errorf("%w: ambiguous Responses output order", httpclient.ErrRequestMayHaveExecuted)
		}
		return a.terminalOutput, nil
	}
	// Some relays omit an earlier item (usually reasoning). Align the
	// remaining prefix by ID before applying positional fallbacks.
	final := a.terminalOutput
	if len(final) > 0 && len(final) < count {
		positions := make(map[string]int)
		for i := range a.outputItems {
			if item := a.lastItemByOutputIndex(i); item != nil && item.ID != "" {
				positions[item.ID] = i
			}
		}
		aligned, ok := alignSparseOutput(final, count, positions, func(item Item) string { return item.ID })
		if !ok {
			return nil, fmt.Errorf("%w: inconsistent Responses item order", httpclient.ErrRequestMayHaveExecuted)
		}
		final = aligned
	}
	result := make([]Item, 0, count)
	position := 0
	for i := 0; i < count; i++ {
		var current Item
		if i < len(final) {
			current = final[i]
		}
		observed := a.lastItemByOutputIndex(i)
		if observed == nil {
			if len(current.Raw) == 0 {
				if a.status == "completed" {
					return nil, fmt.Errorf("%w: missing Responses output[%d]", httpclient.ErrRequestMayHaveExecuted, i)
				}
				continue
			}
			result = append(result, current)
			continue
		}
		position += len(a.outputItems[i])
		rebuilt := output[position-1]
		if nativeCall(observed.Type) || opaqueOutput(observed.Type) {
			raw := observed.snapshot
			if !observed.done && observed.Type == "tool_search_call" && a.status == "completed" {
				var err error
				raw, err = completedSearch(raw)
				if err != nil {
					return nil, err
				}
			}
			if !observed.done && (observed.Type == "function_call" || observed.Type == "custom_tool_call") {
				if a.status == "completed" && observed.Type == "custom_tool_call" && rebuilt.Input == nil && !gjson.GetBytes(current.Raw, "input").Exists() {
					return nil, fmt.Errorf("%w: missing Responses output[%d].input", httpclient.ErrRequestMayHaveExecuted, i)
				}
				if a.status == "completed" && rebuilt.Type == observed.Type {
					rebuilt.Status = lo.ToPtr("completed")
				}
				fields, err := MarshalWireJSON(rebuilt)
				if err != nil {
					return nil, err
				}
				raw, _ = mergeOutputItem(raw, fields, true)
			}
			var consistent bool
			current.Raw, consistent = mergeOutputItem(raw, current.Raw, !observed.done)
			if current.Type == "" {
				current.Type = observed.Type
			}
			if !consistent {
				a.conflict = true
				if a.status == "completed" && len(a.terminalOutput) < count {
					return nil, fmt.Errorf("%w: conflicting Responses output[%d]", httpclient.ErrRequestMayHaveExecuted, i)
				}
			}
		} else if len(current.Raw) == 0 {
			current = rebuilt
		} else if observed.Type == "message" && (current.Content == nil || current.Role == "" || current.Phase == "" && rebuilt.Phase != "") {
			// 终态显式返回的空内容或 null 仍有效，只补齐同一条消息省略的字段。
			fields, err := MarshalWireJSON(rebuilt)
			if err != nil {
				return nil, err
			}
			current.Raw, _ = mergeOutputItem(fields, current.Raw, true)
		}
		result = append(result, current)
	}
	return result, nil
}

func (a *StreamAggregation) toolForEvent(ev *StreamEvent) *aggregatedItem {
	item := a.lastItemByOutputIndex(ev.OutputIndex)
	if ev.ItemID != nil && *ev.ItemID != "" {
		byID := a.outputItemsByID[*ev.ItemID]
		if byID != nil && (ev.MissingOutputIndex || item == byID) {
			return byID
		}
		if item == nil || item.CallID != *ev.ItemID {
			a.conflict = true
			return nil
		}
	} else if ev.MissingOutputIndex && len(a.outputItems) != 1 {
		a.conflict = true
		return nil
	}
	if item == nil {
		a.conflict = true
	}
	return item
}

func (a *StreamAggregation) appendToolInput(ev *StreamEvent) {
	a.nativeItems = true
	item := a.toolForEvent(ev)
	if item == nil {
		return
	}
	custom := ev.Type == StreamEventTypeCustomToolCallInputDelta || ev.Type == StreamEventTypeCustomToolCallInputDone
	if custom != (item.Type == "custom_tool_call") || ev.CallID != "" && item.CallID != "" && ev.CallID != item.CallID {
		a.conflict = true
		return
	}
	value := ev.Arguments
	if ev.Type == StreamEventTypeCustomToolCallInputDone {
		if ev.MissingInput {
			return
		}
		value = ev.Input
	}
	if ev.Type == StreamEventTypeCustomToolCallInputDelta || ev.Type == StreamEventTypeFunctionCallArgumentsDelta {
		item.Arguments.WriteString(ev.Delta)
	} else {
		prefix := item.Arguments.String()
		if !strings.HasPrefix(value, prefix) && (custom || !equalJSONValues(prefix, value)) {
			a.conflict = true
			return
		}
		raw, ok := completeCallIdentity(item.snapshot, ev.Name, ev.Namespace, ev.CallID)
		if !ok {
			a.conflict = true
			return
		}
		item.snapshot = raw
		if ev.Name != "" {
			item.Name = ev.Name
		}
		if ev.Namespace != "" {
			item.Namespace = ev.Namespace
		}
		if ev.CallID != "" {
			item.CallID = ev.CallID
		}
		item.Arguments.Reset()
		item.Arguments.WriteString(value)
	}
	if custom && item.Input == nil {
		item.Input = new(string)
	}
}
