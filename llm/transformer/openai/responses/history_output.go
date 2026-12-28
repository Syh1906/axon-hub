package responses

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ValidHistoryTools 也用于从持久化记录恢复历史，避免旧记录绕过流式校验。
func ValidHistoryTools(output []json.RawMessage) bool {
	for _, item := range output {
		if !validHistoryItem(gjson.ParseBytes(item)) {
			return false
		}
	}
	return true
}

func validHistoryItem(item gjson.Result) bool {
	if !nativeCall(item.Get("type").String()) {
		return true
	}
	status := item.Get("status")
	return (!status.Exists() || status.String() == "completed") && validNativeCall(json.RawMessage(item.Raw))
}

// NormalizeHistoryItem converts an item to the representation accepted in HTTP
// Responses history. Search items retain their protocol-defined status.
// Unchanged items share the caller's bytes.
func NormalizeHistoryItem(item json.RawMessage) (json.RawMessage, bool) {
	if !bytes.Contains(item, []byte(`"status"`)) && !bytes.Contains(item, []byte(`\`)) {
		return item, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(item, &fields) != nil || fields["status"] == nil {
		return item, false
	}
	var kind string
	_ = json.Unmarshal(fields["type"], &kind)
	if kind == "web_search_call" || kind == "tool_search_call" || kind == "tool_search_output" || isVideoItem(kind) {
		return item, false
	}
	delete(fields, "status")
	normalized, err := MarshalWireJSON(fields)
	if err != nil {
		return item, false
	}
	return normalized, true
}

// HistoryOutput tracks output indexes actually emitted before the terminal.
// The transport needs only digests. A history owner may also retain completed
// items, within its existing budget, to repair a sparse relay terminal.
type HistoryOutput struct {
	items      map[int]historyItem
	invalid    bool
	deltaPaths int
}

type historyDelta struct {
	hash.Hash
	bytes int
}

type historyItem struct {
	digest    [32]byte
	done      bool
	raw       json.RawMessage
	itemType  string
	itemID    string
	added     json.RawMessage
	identity  map[string][32]byte
	input     *strings.Builder
	deltas    map[string]*historyDelta
	completed map[string][32]byte
}

func (h *HistoryOutput) Observe(kind string, data []byte, retain func(int) bool) {
	if h.invalid {
		return
	}
	isItem := kind == "response.output_item.added" || kind == "response.output_item.done"
	isDelta := strings.HasSuffix(kind, ".delta")
	path, value := historyCompletedField(kind, data)
	if !isItem && !isDelta && path == "" {
		return
	}
	idx := gjson.GetBytes(data, "output_index")
	n := int(idx.Int())
	if !idx.Exists() && len(h.items) > 0 {
		id := gjson.GetBytes(data, "item_id").String()
		if isItem {
			id = gjson.GetBytes(data, "item.id").String()
		}
		n = -1
		for i, known := range h.items {
			if id != "" && id == known.itemID || len(h.items) == 1 && (id == "" || known.itemID == "") {
				n = i
				break
			}
		}
	}
	if n < 0 || n >= 1024 {
		h.invalid = true
		return
	}
	if h.items == nil {
		h.items = make(map[int]historyItem)
	}
	item := h.items[n]
	if id := gjson.GetBytes(data, "item_id").String(); id != "" {
		if item.itemID != "" && item.itemID != id {
			h.invalid = true
			return
		}
		item.itemID = id
	}
	if kind == "response.output_item.added" || kind == "response.output_item.done" {
		i := gjson.GetBytes(data, "item")
		if id := i.Get("id").String(); id != "" {
			if item.itemID != "" && item.itemID != id {
				h.invalid = true
				return
			}
			item.itemID = id
		}
		if typ := i.Get("type").String(); typ != "" {
			if item.itemType != "" && item.itemType != typ {
				h.invalid = true
				return
			}
			item.itemType = typ
		}
		if kind == "response.output_item.added" && nativeCall(item.itemType) && retain == nil {
			// The WebSocket connection stores digests only. A terminal that
			// loses a declaration or encrypted marker cannot prove continuity.
			item.identity = make(map[string][32]byte)
			for _, field := range []string{"call_id", "name", "namespace", "execution", "encrypted_content", "encrypted_function_args"} {
				if value := i.Get(field); value.Exists() {
					item.identity[field] = sha256.Sum256([]byte(value.Raw))
				}
			}
		}
		if kind == "response.output_item.added" && (nativeCall(item.itemType) || item.itemType == "message") && retain != nil {
			if !retain(len(i.Raw)) {
				h.invalid = true
				return
			}
			item.added = json.RawMessage(i.Raw)
		}
		if kind == "response.output_item.added" && (item.itemType == "function_call" || item.itemType == "custom_tool_call") {
			field := "arguments"
			if item.itemType == "custom_tool_call" {
				field = "input"
			}
			if prefix := i.Get(field).String(); prefix != "" {
				if item.deltas != nil || h.deltaPaths >= 1024 {
					h.invalid = true
					return
				}
				d := &historyDelta{Hash: sha256.New(), bytes: len(prefix)}
				d.Write([]byte(prefix))
				item.deltas = map[string]*historyDelta{field: d}
				h.deltaPaths++
				if retain != nil {
					if !retain(len(prefix)) {
						h.invalid = true
						return
					}
					item.input = &strings.Builder{}
					item.input.WriteString(prefix)
				}
			}
		}
	}
	if path != "" {
		if item.completed == nil {
			item.completed = make(map[string][32]byte)
		}
		digest := sha256.Sum256([]byte(value))
		if prev, exists := item.completed[path]; exists && prev != digest {
			h.invalid = true
			return
		} else if !exists {
			if h.deltaPaths >= 1024 {
				h.invalid = true
				return
			}
			h.deltaPaths++
		}
		if (path == "arguments" || path == "input") && item.added != nil && retain != nil {
			if path == "arguments" {
				event := gjson.ParseBytes(data)
				updated, ok := completeCallIdentity(item.added, event.Get("name").Str, event.Get("namespace").Str, event.Get("call_id").Str)
				if !ok || len(updated) > len(item.added) && !retain(len(updated)-len(item.added)) {
					h.invalid = true
					return
				}
				item.added = updated
			}
			if item.input == nil {
				item.input = &strings.Builder{}
			}
			prefix := item.input.String()
			suffix, ok := strings.CutPrefix(value, prefix)
			if !ok && path == "arguments" && equalJSONValues(prefix, value) {
				// 已核对完整参数，后续按完成事件的摘要校验，增量的字节顺序不再适用。
				delete(item.deltas, path)
				item.input.Reset()
				suffix, ok = value, true
			}
			if !ok || !retain(max(0, len(value)-len(prefix))) {
				h.invalid = true
				return
			}
			item.input.WriteString(suffix)
		}
		item.completed[path] = digest
	}
	if kind == "response.output_item.done" {
		raw := gjson.GetBytes(data, "item")
		if !raw.IsObject() {
			h.invalid = true
			return
		}
		digest := sha256.Sum256([]byte(raw.Raw))
		if item.done && item.digest != digest {
			h.invalid = true
			return
		}
		if item.done {
			return
		}
		if retain != nil {
			if !retain(len(raw.Raw)) {
				h.invalid = true
				return
			}
			item.raw = json.RawMessage(raw.Raw)
			if item.added != nil {
				var ok bool
				if item.itemType == "message" {
					item.raw, ok = item.completeMessage(item.raw)
				} else {
					item.raw, ok = completeOutputItem(item.itemType, item.added, item.raw, item.input)
				}
				if !ok {
					h.invalid = true
					return
				}
			}
			item.added = nil
			item.input = nil
		}
		item.done, item.digest = true, digest
	} else if strings.HasSuffix(kind, ".delta") {
		// Verify a terminal that declares a different value from emitted
		// deltas, including partial multi-part answers, before reusing it.
		var path string
		index := gjson.GetBytes(data, "content_index").Int()
		switch kind {
		case "response.output_text.delta":
			path = fmt.Sprintf("content.%d.text", index)
		case "response.refusal.delta":
			path = fmt.Sprintf("content.%d.refusal", index)
		case "response.reasoning_text.delta":
			path = fmt.Sprintf("content.%d.text", index)
		case "response.reasoning_summary_text.delta":
			path = fmt.Sprintf("summary.%d.text", gjson.GetBytes(data, "summary_index").Int())
		case "response.function_call_arguments.delta":
			path = "arguments"
		case "response.custom_tool_call_input.delta":
			path = "input"
		default:
			h.invalid = true
			return
		}
		if item.deltas == nil {
			item.deltas = make(map[string]*historyDelta)
		}
		if item.deltas[path] == nil {
			if h.deltaPaths >= 1024 {
				h.invalid = true
				return
			}
			h.deltaPaths++
			item.deltas[path] = &historyDelta{Hash: sha256.New()}
		}
		delta := []byte(gjson.GetBytes(data, "delta").String())
		if (path == "input" || path == "arguments" || path == "content.0.text" && item.itemType == "message") && item.added != nil && retain != nil {
			if !retain(len(delta)) {
				h.invalid = true
				return
			}
			if item.input == nil {
				item.input = &strings.Builder{}
			}
			item.input.Write(delta)
		}
		item.deltas[path].Write(delta)
		item.deltas[path].bytes += len(delta)
	}
	h.items[n] = item
}

// Some relays only emit a completed part or field, with no delta or item.done.
func historyCompletedField(kind string, data []byte) (string, string) {
	var field, source, section string
	indexField := "content_index"
	switch kind {
	case "response.content_part.added", "response.content_part.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		field = "text"
		if gjson.GetBytes(data, "part.type").String() == "refusal" {
			field = "refusal"
		}
		source = "part." + field
		section = "content"
		if strings.HasPrefix(kind, "response.reasoning_summary_part.") {
			section = "summary"
			indexField = "summary_index"
		}
	case "response.output_text.done", "response.reasoning_text.done":
		section, field = "content", "text"
	case "response.reasoning_summary_text.done":
		section, field, indexField = "summary", "text", "summary_index"
	case "response.refusal.done":
		section, field = "content", "refusal"
	case "response.function_call_arguments.done":
		field = "arguments"
	case "response.custom_tool_call_input.done":
		field = "input"
	default:
		return "", ""
	}
	if source == "" {
		source = field
	}
	v := gjson.GetBytes(data, source)
	if v.Type != gjson.String || v.String() == "" && field != "input" {
		return "", ""
	}
	if section != "" {
		field = fmt.Sprintf("%s.%d.%s", section, gjson.GetBytes(data, indexField).Int(), field)
	}
	return field, v.String()
}

// Covers reports whether the supplied array includes everything observed on the stream.
func (h *HistoryOutput) Covers(output gjson.Result) bool {
	if h.invalid || !output.IsArray() {
		return false
	}
	items := output.Array()
	for _, v := range items {
		if !validHistoryItem(v) {
			return false
		}
	}
	for n, item := range h.items {
		if n >= len(items) || len(item.added) > 0 || !item.matches(items[n]) {
			return false
		}
	}
	return true
}

func (item historyItem) matches(value gjson.Result) bool {
	if !value.IsObject() || item.itemType != "" && value.Get("type").String() != item.itemType ||
		item.itemID != "" && value.Get("id").String() != item.itemID {
		return false
	}
	if item.done && (len(item.raw) > 0 && !bytes.Equal(item.raw, []byte(value.Raw)) || len(item.raw) == 0 && sha256.Sum256([]byte(value.Raw)) != item.digest) {
		return false
	}
	for field, digest := range item.identity {
		if sha256.Sum256([]byte(value.Get(field).Raw)) != digest {
			return false
		}
	}
	for path, digest := range item.completed {
		v := value.Get(path)
		if v.Type != gjson.String || sha256.Sum256([]byte(v.String())) != digest {
			return false
		}
	}
	for path, digest := range item.deltas {
		v := value.Get(path)
		value := v.String()
		_, complete := item.completed[path]
		toolInput := path == "input" || path == "arguments"
		if v.Type != gjson.String || len(value) < digest.bytes || len(value) != digest.bytes && !complete && !item.done && !toolInput {
			return false
		}
		sum := sha256.Sum256([]byte(value[:digest.bytes]))
		if !bytes.Equal(digest.Sum(nil), sum[:]) {
			return false
		}
	}
	return true
}

// 消息身份可来自 added。只有缺少正文且完整保留了单段文本增量时，才用增量重建正文。
func (item historyItem) completeMessage(final json.RawMessage) (json.RawMessage, bool) {
	if gjson.GetBytes(final, "content").Exists() {
		return mergeOutputItem(item.added, final, true)
	}
	if item.input == nil || len(item.deltas) != 1 || item.deltas["content.0.text"] == nil {
		if len(final) == 0 {
			return nil, false
		}
		// added 的空数组只是占位。正文可能到 response.completed 才出现。
		fields, err := sjson.DeleteBytes(item.added, "content")
		if err != nil {
			return nil, false
		}
		return mergeOutputItem(fields, final, true)
	}
	content := gjson.GetBytes(item.added, "content")
	if content.Exists() && (!content.IsArray() || len(content.Array()) > 0) {
		return nil, false
	}
	text := item.input.String()
	raw, err := setOutputField(item.added, "content", []Item{{Type: "output_text", Text: &text}})
	if err != nil {
		return nil, false
	}
	if gjson.GetBytes(raw, "status").String() == "in_progress" {
		raw, err = sjson.SetBytes(raw, "status", "completed")
		if err != nil {
			return nil, false
		}
	}
	return mergeOutputItem(raw, final, true)
}

func (h *HistoryOutput) Complete(body []byte) ([]byte, bool) {
	out := gjson.GetBytes(body, "output")
	if h.Covers(out) {
		return body, true
	}
	if h.invalid || out.Exists() && !out.IsArray() {
		return nil, false
	}
	items := out.Array()
	count := len(items)
	for n := range h.items {
		count = max(count, n+1)
	}
	if count == 0 {
		return nil, false
	}
	if len(items) > 0 && len(items) < count {
		positions := make(map[string]int)
		for i, item := range h.items {
			if item.itemID != "" {
				positions[item.itemID] = i
			}
		}
		var ok bool
		items, ok = alignSparseOutput(items, count, positions, func(item gjson.Result) string { return item.Get("id").String() })
		if !ok {
			return nil, false
		}
	}
	repaired := make([]json.RawMessage, count)
	for n := range repaired {
		observed, ok := h.items[n]
		if n < len(items) {
			repaired[n] = json.RawMessage(items[n].Raw)
		}
		if !ok {
			if n >= len(items) || !items[n].Exists() || !validHistoryItem(items[n]) {
				return nil, false
			}
			continue
		}
		if nativeCall(observed.itemType) || opaqueOutput(observed.itemType) {
			raw := observed.raw
			if len(observed.added) > 0 {
				raw = observed.added
				if observed.input != nil {
					path := "arguments"
					if observed.itemType == "custom_tool_call" {
						path = "input"
					}
					var err error
					raw, err = setOutputField(raw, path, observed.input.String())
					if err != nil {
						return nil, false
					}
				}
				if gjson.GetBytes(raw, "status").String() == "in_progress" {
					var err error
					raw, err = sjson.SetBytes(raw, "status", "completed")
					if err != nil {
						return nil, false
					}
				}
			}
			if len(raw) > 0 {
				merged, consistent := mergeOutputItem(raw, repaired[n], !observed.done)
				if !consistent {
					return nil, false
				}
				repaired[n] = merged
				observed.raw = merged
			}
			if !validHistoryItem(gjson.ParseBytes(repaired[n])) {
				return nil, false
			}
		} else if observed.itemType == "message" && observed.added != nil {
			merged, consistent := observed.completeMessage(repaired[n])
			if !consistent {
				return nil, false
			}
			repaired[n] = merged
		} else if observed.itemType == "message" && len(observed.raw) > 0 {
			merged, consistent := mergeOutputItem(observed.raw, repaired[n], false)
			if !consistent {
				return nil, false
			}
			repaired[n], observed.raw = merged, merged
		} else if n >= len(items) || !items[n].Exists() {
			repaired[n] = observed.raw
		}
		if !observed.matches(gjson.ParseBytes(repaired[n])) {
			return nil, false
		}
	}
	raw, err := MarshalWireJSON(repaired)
	if err != nil {
		return nil, false
	}
	result, err := sjson.SetRawBytes(body, "output", raw)
	return result, err == nil
}
