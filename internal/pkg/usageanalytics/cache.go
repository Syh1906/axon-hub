// Cache normalization and scoring are adapted from claude-code-hub (MIT).
// See LICENSE.cch for the original notice and docs/zh/development/consumption-statistics.md.
package usageanalytics

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-json-experiment/json/jsontext"
)

const separator = "\x1f"

var volatileCacheKeys = []string{"id", "call_id", "tool_use_id", "tool_call_id", "cache_control"}

type CacheSample struct {
	CompatibilityKey  string
	TheoreticalTokens int64
	TTLBucket         string
}

// CacheSampleFromRequest follows CCH's normalized prefix bytes / 4 estimate.
// It does not inspect or change routing, and never stores prompt content.
func CacheSampleFromRequest(body []byte, format string, projectID, keyID int, model string) *CacheSample {
	if format == "openai/responses" || format == "openai/responses-ws" || format == "openai/responses_compact" {
		return cacheSampleFromResponsesRequest(body, format, projectID, keyID, model)
	}
	var request map[string]any
	if json.Unmarshal(body, &request) != nil {
		return nil
	}
	system, messages, ok := normalizeConversation(request, format)
	if !ok {
		return nil
	}
	fingerprint, size := digest(system), len(system)
	for _, message := range messages {
		if message == "" {
			continue
		}
		fingerprint = digest(fingerprint + message)
		size += len(message)
	}
	ttl := "5m"
	if hasHourCacheControl(request) {
		ttl = "1h"
	}
	scope := digest(fmt.Sprintf("%d|%d|%s|%s", projectID, keyID, format, model))[:16]
	return &CacheSample{CompatibilityKey: scope + ":" + fingerprint, TheoreticalTokens: int64(size / 4), TTLBucket: ttl}
}

// decodeRawObjectZeroCopy slices each member value directly out of raw using
// jsontext's InputOffset rather than retaining jsontext's ephemeral ReadValue slice.
func decodeRawObjectZeroCopy(raw []byte, requireEOF bool) (map[string]json.RawMessage, bool) {
	dec := jsontext.NewDecoder(bytes.NewBuffer(raw), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return nil, false
	}
	obj := make(map[string]json.RawMessage)
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil || keyTok.Kind() != '"' {
			return nil, false
		}
		key := keyTok.String()
		val, err := dec.ReadValue()
		if err != nil {
			return nil, false
		}
		end := dec.InputOffset()
		start := end - int64(len(val))
		if start < 0 || end > int64(len(raw)) {
			return nil, false
		}
		obj[key] = json.RawMessage(raw[start:end])
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, false
	}
	if requireEOF {
		if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
			return nil, false
		}
	}
	return obj, true
}

func decodeRawArrayZeroCopy(raw []byte) ([]json.RawMessage, bool) {
	dec := jsontext.NewDecoder(bytes.NewBuffer(raw), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '[' {
		return nil, false
	}
	var arr []json.RawMessage
	for dec.PeekKind() != ']' {
		val, err := dec.ReadValue()
		if err != nil {
			return nil, false
		}
		end := dec.InputOffset()
		start := end - int64(len(val))
		if start < 0 || end > int64(len(raw)) {
			return nil, false
		}
		arr = append(arr, json.RawMessage(raw[start:end]))
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, false
	}
	return arr, true
}

// cacheSampleFromResponsesRequest streams Responses input items directly into
// SHA-256 without unmarshaling multi-megabyte inline image payloads into map[string]any.
// Its CompatibilityKey, TheoreticalTokens, and TTLBucket match the generic path.
func cacheSampleFromResponsesRequest(body []byte, format string, projectID, keyID int, model string) *CacheSample {
	root, ok := decodeRawObjectZeroCopy(body, true)
	if !ok || root == nil {
		return nil
	}
	system := separator + rawStringValue(root["instructions"])
	if len(root["tools"]) > 0 {
		var tools any
		if json.Unmarshal(root["tools"], &tools) != nil {
			return nil
		}
		system += normalizedTools(tools, "responses")
	}
	inputRaw := bytes.TrimSpace(root["input"])
	if len(inputRaw) == 0 {
		return nil
	}
	fingerprint, size := digest(system), len(system)

	hashMessage := func(write func(w *countingHashWriter)) {
		hw := countingHashWriter{h: sha256.New()}
		_, _ = hw.h.Write([]byte(fingerprint))
		write(&hw)
		if hw.n == 0 {
			return
		}
		var sum [sha256.Size]byte
		fingerprint = hex.EncodeToString(hw.h.Sum(sum[:0])[:16])
		size += hw.n
	}

	switch inputRaw[0] {
	case '"':
		var text string
		if json.Unmarshal(inputRaw, &text) != nil {
			return nil
		}
		hashMessage(func(w *countingHashWriter) {
			w.writeString(separator)
			w.writeString("user")
			w.writeString(separator)
			w.writeString("text:")
			w.writeString(text)
		})
	case '[':
		items, ok := decodeRawArrayZeroCopy(inputRaw)
		if !ok {
			return nil
		}
		for _, rawItem := range items {
			trimmed := bytes.TrimSpace(rawItem)
			if len(trimmed) == 0 || trimmed[0] != '{' {
				continue
			}
			fields, ok := decodeRawObjectZeroCopy(trimmed, false)
			if !ok || fields == nil {
				continue
			}
			kind := rawStringValue(fields["type"])
			if kind == "" {
				kind = "message"
			}
			hashMessage(func(w *countingHashWriter) {
				w.writeString(separator)
				switch kind {
				case "message":
					w.writeString(rawStringValue(fields["role"]))
					w.writeString(separator)
					w.writeString("content:")
					writeRawContentString(w, fields["content"])
				case "function_call":
					w.writeString(kind)
					w.writeString(separator)
					w.writeString(rawStringValue(fields["name"]))
					w.writeString(":")
					w.writeString(rawStringValue(fields["arguments"]))
				case "function_call_output":
					w.writeString(kind)
					w.writeString(separator)
					writeRawContentString(w, fields["output"])
				case "reasoning":
					content := fields["summary"]
					if len(bytes.TrimSpace(content)) == 0 || bytes.Equal(bytes.TrimSpace(content), []byte("null")) {
						content = fields["content"]
					}
					w.writeString(kind)
					w.writeString(separator)
					writeRawContentString(w, content)
				default:
					w.writeString(kind)
					w.writeString(separator)
					writeCanonicalRawObject(w, fields, true)
				}
			})
		}
	default:
		return nil
	}

	numbersValid, hourTTL := scanResponsesNumbersAndCacheControl(body)
	if !numbersValid {
		return nil
	}
	ttl := "5m"
	if hourTTL {
		ttl = "1h"
	}
	scope := digest(fmt.Sprintf("%d|%d|%s|%s", projectID, keyID, format, model))[:16]
	return &CacheSample{CompatibilityKey: scope + ":" + fingerprint, TheoreticalTokens: int64(size / 4), TTLBucket: ttl}
}

type countingHashWriter struct {
	h hash.Hash
	n int
}

func (w *countingHashWriter) Write(p []byte) (int, error) {
	n, err := w.h.Write(p)
	w.n += n
	return n, err
}

func (w *countingHashWriter) writeString(s string) {
	if s == "" {
		return
	}
	n, _ := w.h.Write([]byte(s))
	w.n += n
}

func (w *countingHashWriter) writeByte(b byte) {
	var buf [1]byte
	buf[0] = b
	n, _ := w.h.Write(buf[:])
	w.n += n
}

func rawStringValue(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '"' {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) != nil {
		return ""
	}
	return s
}

func writeRawContentString(w *countingHashWriter, raw json.RawMessage) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return
	}
	if trimmed[0] == '"' {
		w.writeString(rawStringValue(trimmed))
		return
	}
	writeCanonicalRawValue(w, trimmed)
}

// scanResponsesNumbersAndCacheControl performs a single zero-copy streaming pass
// over body to verify no JSON numbers overflow float64 (matching encoding/json)
// and detect any cache_control object with ttl=="1h" (including escaped key names).
func scanResponsesNumbersAndCacheControl(body []byte) (numbersValid bool, hourTTL bool) {
	dec := jsontext.NewDecoder(bytes.NewBuffer(body), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	valid, hour := scanValueNumbersAndCacheControl(dec)
	return valid, hour
}

func scanValueNumbersAndCacheControl(dec *jsontext.Decoder) (bool, bool) {
	switch dec.PeekKind() {
	case '{':
		if _, err := dec.ReadToken(); err != nil {
			return false, false
		}
		// Track per-key results so duplicate object keys follow encoding/json's
		// last-key-wins semantics (e.g. a later cache_control:"5m" overrides "1h").
		keyHour := make(map[string]bool)
		for dec.PeekKind() != '}' {
			keyTok, err := dec.ReadToken()
			if err != nil || keyTok.Kind() != '"' {
				return false, false
			}
			key := keyTok.String()
			if key == "cache_control" && dec.PeekKind() == '{' {
				val, err := dec.ReadValue()
				if err != nil {
					return false, false
				}
				var ctrl map[string]any
				if json.Unmarshal(val, &ctrl) != nil {
					return false, false
				}
				keyHour[key] = stringValue(ctrl, "ttl") == "1h" || hasHourCacheControl(ctrl)
				continue
			}
			ok, childHour := scanValueNumbersAndCacheControl(dec)
			if !ok {
				return false, false
			}
			keyHour[key] = childHour
		}
		if _, err := dec.ReadToken(); err != nil {
			return false, false
		}
		for _, h := range keyHour {
			if h {
				return true, true
			}
		}
		return true, false
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return false, false
		}
		hourTTL := false
		for dec.PeekKind() != ']' {
			ok, childHour := scanValueNumbersAndCacheControl(dec)
			if !ok {
				return false, false
			}
			hourTTL = hourTTL || childHour
		}
		if _, err := dec.ReadToken(); err != nil {
			return false, false
		}
		return true, hourTTL
	case '0':
		tok, err := dec.ReadToken()
		if err != nil {
			return false, false
		}
		var f float64
		if json.Unmarshal([]byte(tok.String()), &f) != nil {
			return false, false
		}
		return true, false
	default:
		if err := dec.SkipValue(); err != nil {
			return false, false
		}
		return true, false
	}
}

func writeCanonicalRawValue(w *countingHashWriter, raw json.RawMessage) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return
	}
	switch trimmed[0] {
	case '"':
		// Fast path: valid UTF-8 JSON strings with no backslash escapes (such as
		// multi-megabyte base64 data URLs) are already in canonical JSON form.
		if !bytes.ContainsAny(trimmed, `\`) && utf8.Valid(trimmed) {
			_, _ = w.Write(trimmed)
			return
		}
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			w.writeString(canonicalJSON(s))
			return
		}
		_, _ = w.Write(trimmed)
	case '{':
		if obj, ok := decodeRawObjectZeroCopy(trimmed, false); ok {
			writeCanonicalRawObject(w, obj, false)
			return
		}
		_, _ = w.Write(trimmed)
	case '[':
		if arr, ok := decodeRawArrayZeroCopy(trimmed); ok {
			w.writeByte('[')
			for i, elem := range arr {
				if i > 0 {
					w.writeByte(',')
				}
				writeCanonicalRawValue(w, elem)
			}
			w.writeByte(']')
			return
		}
		_, _ = w.Write(trimmed)
	default:
		// Numbers, booleans, and null match encoding/json's float64/scalar formatting.
		var v any
		if json.Unmarshal(trimmed, &v) == nil {
			w.writeString(canonicalJSON(v))
			return
		}
		_, _ = w.Write(trimmed)
	}
}

func writeCanonicalRawObject(w *countingHashWriter, obj map[string]json.RawMessage, strip bool) {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		if strip && slices.Contains(volatileCacheKeys, k) {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	w.writeByte('{')
	for i, k := range keys {
		if i > 0 {
			w.writeByte(',')
		}
		w.writeString(canonicalJSON(k))
		w.writeByte(':')
		writeCanonicalRawValue(w, obj[k])
	}
	w.writeByte('}')
}


// CacheCoefficient uses CCH's integer arithmetic after summing all model/TTL windows.
// Averaging window scores would incorrectly apply the sample thresholds.
func CacheCoefficient(sample, eligible, theoretical, observed int64) int {
	ratio := func(a, b int64) int64 {
		if b <= 0 {
			return 0
		}
		value := new(big.Int).Mul(big.NewInt(a), big.NewInt(10000))
		value.Quo(value, big.NewInt(b))
		if value.Sign() < 0 {
			return 0
		}
		if value.Cmp(big.NewInt(10000)) > 0 {
			return 10000
		}
		return value.Int64()
	}
	factor := int64(1000)
	switch {
	case eligible >= 100:
		factor = 10000
	case eligible >= 30:
		factor = 6000
	case eligible >= 5:
		factor = 3000
	}
	confidence := ratio(eligible, sample) * factor / 10000
	return int(ratio(observed, theoretical) * confidence / 10000)
}

func normalizeConversation(body map[string]any, format string) (string, []string, bool) {
	system := separator
	var messages []string
	switch format {
	case "anthropic/messages":
		items, ok := body["messages"].([]any)
		if !ok {
			return "", nil, false
		}
		switch value := body["system"].(type) {
		case string:
			system += value
		case []any:
			for _, block := range value {
				system += anthropicBlock(block)
			}
		}
		system += normalizedTools(body["tools"], "anthropic")
		for _, item := range items {
			message, ok := item.(map[string]any)
			if !ok {
				continue
			}
			parts := []string{separator, stringValue(message, "role")}
			switch content := message["content"].(type) {
			case string:
				parts = append(parts, separator, "text:", content)
			case []any:
				for _, block := range content {
					parts = append(parts, anthropicBlock(block))
				}
			}
			if len(parts) > 2 {
				messages = append(messages, strings.Join(parts, ""))
			}
		}
	case "openai/chat_completions":
		items, ok := body["messages"].([]any)
		if !ok {
			return "", nil, false
		}
		system += normalizedTools(body["tools"], "openai")
		leadingSystem := true
		for _, item := range items {
			message, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := stringValue(message, "role")
			if leadingSystem && (role == "system" || role == "developer") {
				system += separator + role + ":" + contentString(message["content"])
				continue
			}
			leadingSystem = false
			normalized := separator + role + separator + "content:" + contentString(message["content"])
			calls, _ := message["tool_calls"].([]any)
			for _, call := range calls {
				value, ok := call.(map[string]any)
				if !ok {
					continue
				}
				fn, _ := value["function"].(map[string]any)
				normalized += separator + "tool_call:" + stringValue(fn, "name") + ":" + stringValue(fn, "arguments")
			}
			if _, exists := message["tool_call_id"]; exists {
				normalized += separator + "tool_result"
			}
			messages = append(messages, normalized)
		}
	// Retained as the reference oracle for TestCacheSampleResponsesStreamingMatchesGenericPath;
	// production Responses traffic is handled directly by cacheSampleFromResponsesRequest.
	case "openai/responses", "openai/responses-ws", "openai/responses_compact":
		system += stringValue(body, "instructions") + normalizedTools(body["tools"], "responses")
		switch input := body["input"].(type) {
		case string:
			messages = append(messages, separator+"user"+separator+"text:"+input)
		case []any:
			for _, item := range input {
				value, ok := item.(map[string]any)
				if !ok {
					continue
				}
				kind := stringValue(value, "type")
				if kind == "" {
					kind = "message"
				}
				var normalized string
				switch kind {
				case "message":
					normalized = stringValue(value, "role") + separator + "content:" + contentString(value["content"])
				case "function_call":
					normalized = kind + separator + stringValue(value, "name") + ":" + stringValue(value, "arguments")
				case "function_call_output":
					normalized = kind + separator + contentString(value["output"])
				case "reasoning":
					content := value["summary"]
					if content == nil {
						content = value["content"]
					}
					normalized = kind + separator + contentString(content)
				default:
					normalized = kind + separator + canonicalJSON(stripVolatile(value))
				}
				messages = append(messages, separator+normalized)
			}
		default:
			return "", nil, false
		}
	case "gemini/contents":
		if nested, ok := body["request"].(map[string]any); ok {
			body = nested
		}
		items, ok := body["contents"].([]any)
		if !ok {
			return "", nil, false
		}
		instruction, _ := body["systemInstruction"].(map[string]any)
		if instruction == nil {
			instruction, _ = body["system_instruction"].(map[string]any)
		}
		parts, _ := instruction["parts"].([]any)
		for _, part := range parts {
			system += geminiPart(part)
		}
		tools, _ := body["tools"].([]any)
		var declarations []any
		for _, raw := range tools {
			tool, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if decls, ok := tool["functionDeclarations"].([]any); ok {
				declarations = append(declarations, decls...)
			} else {
				declarations = append(declarations, tool)
			}
		}
		system += normalizedTools(declarations, "gemini")
		for _, item := range items {
			value, ok := item.(map[string]any)
			if !ok {
				continue
			}
			parts, _ := value["parts"].([]any)
			if len(parts) == 0 {
				continue
			}
			normalized := separator + stringValue(value, "role")
			for _, part := range parts {
				normalized += geminiPart(part)
			}
			messages = append(messages, normalized)
		}
	default:
		return "", nil, false
	}
	return system, messages, true
}

func anthropicBlock(raw any) string {
	block, ok := raw.(map[string]any)
	if !ok {
		if value, ok := raw.(string); ok {
			return separator + "text:" + value
		}
		return ""
	}
	kind := stringValue(block, "type")
	switch kind {
	case "text", "thinking":
		return separator + kind + ":" + stringValue(block, kind)
	case "redacted_thinking":
		return separator + kind + ":" + stringValue(block, "data")
	case "tool_use":
		return separator + kind + ":" + stringValue(block, "name") + ":" + canonicalJSON(block["input"])
	case "tool_result":
		return separator + kind + ":" + contentString(block["content"])
	case "image", "document":
		source, _ := block["source"].(map[string]any)
		if source == nil {
			return separator + kind + ":"
		}
		media := firstString(source, "media_type", "mediaType")
		data := stringValue(source, "data")
		if data != "" {
			data = digest(data)
		} else {
			data = stringValue(source, "url")
		}
		return separator + kind + ":" + media + ":" + data
	default:
		if kind == "" {
			return ""
		}
		return separator + kind + ":" + canonicalJSON(stripVolatile(block))
	}
}

func geminiPart(raw any) string {
	part, ok := raw.(map[string]any)
	if !ok {
		return ""
	}
	if text, ok := part["text"].(string); ok {
		return separator + "text:" + text
	}
	if call, ok := part["functionCall"].(map[string]any); ok {
		return separator + "tool_use:" + stringValue(call, "name") + ":" + canonicalJSON(call["args"])
	}
	if result, ok := part["functionResponse"].(map[string]any); ok {
		return separator + "tool_result:" + stringValue(result, "name") + ":" + canonicalJSON(result["response"])
	}
	inline, _ := part["inlineData"].(map[string]any)
	if inline == nil {
		inline, _ = part["inline_data"].(map[string]any)
	}
	if inline != nil {
		data := stringValue(inline, "data")
		if data != "" {
			data = digest(data)
		}
		return separator + "image:" + firstString(inline, "mimeType", "mime_type") + ":" + data
	}
	file, _ := part["fileData"].(map[string]any)
	if file == nil {
		file, _ = part["file_data"].(map[string]any)
	}
	if file != nil {
		return separator + "file:" + firstString(file, "mimeType", "mime_type") + ":" + firstString(file, "fileUri", "file_uri")
	}
	return separator + "part:" + canonicalJSON(stripVolatile(part))
}

func normalizedTools(raw any, format string) string {
	tools, _ := raw.([]any)
	type spec struct{ name, description, parameters string }
	var specs []spec
	for _, item := range tools {
		tool, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if format == "openai" {
			if fn, ok := tool["function"].(map[string]any); ok {
				tool = fn
			}
		}
		name := stringValue(tool, "name")
		if name == "" {
			continue
		}
		parametersKey := "parameters"
		if format == "anthropic" {
			parametersKey = "input_schema"
		}
		parameters := ""
		if value, ok := tool[parametersKey].(map[string]any); ok {
			parameters = canonicalJSON(value)
		}
		specs = append(specs, spec{name, stringValue(tool, "description"), parameters})
	}
	slices.SortStableFunc(specs, func(a, b spec) int { return strings.Compare(a.name, b.name) })
	var result strings.Builder
	for _, spec := range specs {
		result.WriteString(separator + spec.name + ":" + spec.description + ":" + spec.parameters)
	}
	return result.String()
}

func canonicalJSON(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value) // Values come exclusively from decoded JSON.
	return strings.TrimSuffix(strings.NewReplacer("\\u2028", "\u2028", "\\u2029", "\u2029").Replace(out.String()), "\n")
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:16])
}
func stringValue(value map[string]any, key string) string {
	text, _ := value[key].(string)
	return text
}
func firstString(value map[string]any, a, b string) string {
	if text := stringValue(value, a); text != "" {
		return text
	}
	return stringValue(value, b)
}
func contentString(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return canonicalJSON(value)
}
func stripVolatile(value map[string]any) map[string]any {
	result := make(map[string]any, len(value))
	for key, child := range value {
		if !slices.Contains(volatileCacheKeys, key) {
			result[key] = child
		}
	}
	return result
}

func hasHourCacheControl(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		if control, ok := value["cache_control"].(map[string]any); ok && stringValue(control, "ttl") == "1h" {
			return true
		}
		for _, child := range value {
			if hasHourCacheControl(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if hasHourCacheControl(child) {
				return true
			}
		}
	}
	return false
}
