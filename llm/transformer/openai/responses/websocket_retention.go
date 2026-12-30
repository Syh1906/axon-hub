package responses

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"strings"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	// Small items (<= 64 KiB, covering typical model outputs, text turns, and tool calls)
	// stay raw so jsonRawEqual/equalJSONValues tolerates key-order differences introduced
	// by NormalizeHistoryItem. Larger items (typically inline images; note that single
	// outputs exceeding 64 KiB also fall into this tier) keep length + SHA-256 only.
	webSocketHybridInlineItemLimit = 64 << 10
	// Conservative per-item overhead covering x64 webSocketHistoryItem (~72 B) plus slice/allocator overhead.
	webSocketDigestItemMemoryBytes = 96
)

type webSocketHistoryItem struct {
	raw     json.RawMessage
	digest  [32]byte
	bytes   int
	isImage bool
}

type webSocketHistoryEvidence struct {
	items       []webSocketHistoryItem
	inputCount  int
	memoryBytes int
	shadow      bool
}

// hasDuplicateJSONObjectKeys returns true when raw JSON is malformed or contains
// any duplicate object member names (at any nesting level). Refusing ambiguous
// objects prevents equalJSONValues map folding or gjson/encoding-json divergence
// from authorizing implicit continuation.
func hasDuplicateJSONObjectKeys(raw []byte) bool {
	dec := jsontext.NewDecoder(bytes.NewBuffer(raw), jsontext.AllowInvalidUTF8(true))
	for {
		_, err := dec.ReadToken()
		if err == io.EOF {
			return false
		}
		if err != nil {
			return true
		}
	}
}

func containsImageMarker(raw []byte) bool {
	return bytes.Contains(raw, []byte(`"input_image"`)) ||
		bytes.Contains(raw, []byte(`"image_url"`)) ||
		bytes.Contains(raw, []byte(`data:image/`))
}

func buildHistoryItem(raw json.RawMessage) webSocketHistoryItem {
	item := webSocketHistoryItem{
		bytes:   len(raw),
		isImage: containsImageMarker(raw),
	}
	if len(raw) <= webSocketHybridInlineItemLimit {
		// Copy small items so the retained slice never pins a multi-megabyte request buffer.
		item.raw = bytes.Clone(raw)
		return item
	}
	item.digest = sha256.Sum256(raw)
	return item
}

func historyItemMemoryBytes(item webSocketHistoryItem) int {
	if item.raw != nil {
		return len(item.raw) + webSocketDigestItemMemoryBytes
	}
	return webSocketDigestItemMemoryBytes
}

func buildHistoryEvidence(items []json.RawMessage, maxRetainedBytes int, shadow bool) (*webSocketHistoryEvidence, string) {
	if len(items) == 0 {
		return nil, ""
	}
	// Pre-check minimum possible overhead before allocating the slice.
	if maxRetainedBytes > 0 && len(items)*webSocketDigestItemMemoryBytes > maxRetainedBytes {
		return nil, "history_exceeded_limit"
	}
	ev := &webSocketHistoryEvidence{
		items:      make([]webSocketHistoryItem, 0, len(items)),
		inputCount: len(items),
		shadow:     shadow,
	}
	for _, raw := range items {
		if len(raw) <= webSocketHybridInlineItemLimit && hasDuplicateJSONObjectKeys(raw) {
			return nil, "history_ambiguous"
		}
		hi := buildHistoryItem(raw)
		ev.memoryBytes += historyItemMemoryBytes(hi)
		if maxRetainedBytes > 0 && ev.memoryBytes > maxRetainedBytes {
			return nil, "history_exceeded_limit"
		}
		ev.items = append(ev.items, hi)
	}
	return ev, ""
}

// appendHistoryEvidence builds a new immutable evidence snapshot from a verified
// base plus incremental suffix or output items without re-hashing the prefix.
func appendHistoryEvidence(base *webSocketHistoryEvidence, added []json.RawMessage, inputCount, maxRetainedBytes int, shadow bool) (*webSocketHistoryEvidence, string) {
	if base == nil {
		ev, lost := buildHistoryEvidence(added, maxRetainedBytes, shadow)
		if ev != nil && inputCount >= 0 && inputCount <= len(ev.items) {
			ev.inputCount = inputCount
		}
		return ev, lost
	}
	if maxRetainedBytes > 0 && base.memoryBytes+len(added)*webSocketDigestItemMemoryBytes > maxRetainedBytes {
		return nil, "history_exceeded_limit"
	}
	memBytes := base.memoryBytes
	items := make([]webSocketHistoryItem, len(base.items), len(base.items)+len(added))
	copy(items, base.items)
	for _, raw := range added {
		if len(raw) <= webSocketHybridInlineItemLimit && hasDuplicateJSONObjectKeys(raw) {
			return nil, "history_ambiguous"
		}
		hi := buildHistoryItem(raw)
		memBytes += historyItemMemoryBytes(hi)
		if maxRetainedBytes > 0 && memBytes > maxRetainedBytes {
			return nil, "history_exceeded_limit"
		}
		items = append(items, hi)
	}
	if inputCount < 0 || inputCount > len(items) {
		inputCount = len(items)
	}
	return &webSocketHistoryEvidence{
		items:       items,
		inputCount:  inputCount,
		memoryBytes: memBytes,
		shadow:      shadow,
	}, ""
}

func matchHistoryItem(expected webSocketHistoryItem, actual json.RawMessage) bool {
	if expected.raw != nil {
		if hasDuplicateJSONObjectKeys(actual) {
			return false
		}
		return jsonRawEqual(expected.raw, actual)
	}
	if len(actual) != expected.bytes {
		return false
	}
	return sha256.Sum256(actual) == expected.digest
}

func classifyItemMismatch(idx, prevInputCount int, prevIsImage bool, currentItem json.RawMessage) string {
	switch {
	case prevInputCount >= 0 && idx >= prevInputCount:
		return "prev_output"
	case prevIsImage || containsImageMarker(currentItem):
		return "image_item"
	default:
		return "earlier_turn"
	}
}

func matchHistoryEvidence(prev *webSocketHistoryEvidence, current []json.RawMessage) (suffix []json.RawMessage, matched bool, mismatchAt string, mismatchIdx int) {
	if prev == nil || len(prev.items) == 0 {
		return nil, false, "", -1
	}
	common := min(len(prev.items), len(current))
	for i := range common {
		expected := prev.items[i]
		if !matchHistoryItem(expected, current[i]) {
			return nil, false, classifyItemMismatch(i, prev.inputCount, expected.isImage, current[i]), i
		}
	}
	if len(current) < len(prev.items) {
		return nil, false, "shrunk", len(current)
	}
	if len(current) == len(prev.items) {
		return nil, false, "no_new_input", len(current)
	}
	return current[len(prev.items):], true, "", -1
}

// matchRawInputPrefix performs a single-pass prefix check and mismatch classification
// for raw (<= 16 MiB) retained history.
func matchRawInputPrefix(prev, current []json.RawMessage, prevInputCount int) (suffix []json.RawMessage, matched bool, mismatchAt string, mismatchIdx int) {
	if len(prev) == 0 {
		return nil, false, "", -1
	}
	common := min(len(prev), len(current))
	for i := range common {
		if hasDuplicateJSONObjectKeys(prev[i]) || hasDuplicateJSONObjectKeys(current[i]) || !jsonRawEqual(prev[i], current[i]) {
			return nil, false, classifyItemMismatch(i, prevInputCount, containsImageMarker(prev[i]), current[i]), i
		}
	}
	if len(current) < len(prev) {
		return nil, false, "shrunk", len(current)
	}
	if len(current) == len(prev) {
		return nil, false, "no_new_input", len(current)
	}
	return current[len(prev):], true, "", -1
}

func largeHistoryEnabled(mode httpclient.ResponsesWSLargeHistoryMode) bool {
	return mode == httpclient.ResponsesWSLargeHistoryShadow || mode == httpclient.ResponsesWSLargeHistoryEnforce
}

func (s *webSocketStream) rememberCompletedTurn(responseID string, msg []byte) {
	lease := s.lease
	trimmedID := strings.TrimSpace(responseID)
	if trimmedID == "" {
		lease.nextFullInput = nil
		lease.nextEvidence = nil
		if lease.pooled != nil {
			lease.pooled.clearHistory(lease.generation, "invalid_response_id")
		}
		return
	}
	hasPending := len(lease.nextFullInput) > 0 || lease.nextEvidence != nil
	if !hasPending || (lease.owner != nil && len(msg) > lease.owner.maxRetainedInput) {
		// Explicit continuation can still use the completed ID without cached history.
		if hasPending && lease.historyLostReason == "" {
			lease.historyLostReason = "history_exceeded_limit"
		}
		lease.nextFullInput = nil
		lease.nextEvidence = nil
		lease.rememberTurn(trimmedID, nil)
		return
	}
	outputRaw := gjson.GetBytes(msg, "response.output")
	if hasDuplicateJSONObjectKeys(msg) {
		lease.historyLostReason = "history_ambiguous"
		lease.nextFullInput = nil
		lease.nextEvidence = nil
		lease.rememberTurn(trimmedID, nil)
		return
	}
	if !s.historyOutput.Covers(outputRaw) {
		lease.nextFullInput = nil
		lease.nextEvidence = nil
		lease.rememberTurn(trimmedID, nil)
		return
	}
	var output []json.RawMessage
	if outputRaw.IsArray() {
		_ = json.Unmarshal([]byte(outputRaw.Raw), &output)
	}
	if shared.IsResponsesAPI(s.ctx) {
		// Compare with the same representation HTTP ingress produces when
		// a client sends this output back as history.
		for i, item := range output {
			output[i], _ = NormalizeHistoryItem(item)
		}
	}
	lease.rememberTurn(trimmedID, output)
}

func (pc *pooledWebSocketConn) clearHistory(expectedGen uint64, reason string) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if expectedGen != 0 && pc.generation != expectedGen {
		return
	}
	pc.releaseRetainedBudgetsLocked()
	pc.lastInput, pc.lastInputCount, pc.lastEvidence, pc.lastResponseID = nil, 0, nil, ""
	pc.historyLostReason = reason
}

func (pc *pooledWebSocketConn) releaseRetainedBudgetsLocked() {
	if pc.budget != nil && pc.retainedBytes > 0 {
		pc.budget.Replace(pc.retainedBytes, 0)
	}
	pc.retainedBytes = 0
	if pc.shadowBudget != nil && pc.retainedShadowBytes > 0 {
		pc.shadowBudget.Replace(pc.retainedShadowBytes, 0)
	}
	pc.retainedShadowBytes = 0
}

func (pc *pooledWebSocketConn) rememberTurn(input []json.RawMessage, responseID string, maxInputBytes int) bool {
	return pc.rememberTurnWithGen(input, len(input), responseID, 0, maxInputBytes)
}

func (pc *pooledWebSocketConn) rememberTurnWithGen(input []json.RawMessage, inputCount int, responseID string, expectedGen uint64, maxInputBytes int) bool {
	trimmedID := strings.TrimSpace(responseID)
	if trimmedID == "" {
		pc.clearHistory(expectedGen, "invalid_response_id")
		return false
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.unusable || pc.closed || (expectedGen != 0 && pc.generation != expectedGen) {
		return false
	}
	pc.lastResponseID = trimmedID
	pc.lastEvidence = nil
	if pc.shadowBudget != nil && pc.retainedShadowBytes > 0 {
		pc.shadowBudget.Replace(pc.retainedShadowBytes, 0)
		pc.retainedShadowBytes = 0
	}
	size := rawMessagesSize(input)
	if maxInputBytes > 0 && size > maxInputBytes {
		pc.releaseRetainedBudgetsLocked()
		pc.lastInput, pc.lastInputCount = nil, 0
		pc.historyLostReason = "history_exceeded_limit"
		return false
	}
	if pc.budget != nil && !pc.budget.Replace(pc.retainedBytes, size) {
		pc.releaseRetainedBudgetsLocked()
		pc.lastInput, pc.lastInputCount = nil, 0
		pc.historyLostReason = "history_budget_exhausted"
		return false
	}
	// Input and output items are already owned RawMessages from JSON decoding.
	pc.lastInput = input
	pc.lastInputCount = inputCount
	pc.retainedBytes = size
	pc.historyLostReason = ""
	return true
}

func (pc *pooledWebSocketConn) rememberEvidence(evidence *webSocketHistoryEvidence, responseID string, expectedGen uint64, maxRetainedBytes int, lostReason string) bool {
	trimmedID := strings.TrimSpace(responseID)
	if trimmedID == "" {
		pc.clearHistory(expectedGen, "invalid_response_id")
		return false
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.unusable || pc.closed || (expectedGen != 0 && pc.generation != expectedGen) {
		return false
	}
	pc.lastResponseID = trimmedID
	pc.lastInput, pc.lastInputCount = nil, 0
	if evidence == nil || len(evidence.items) == 0 {
		pc.releaseRetainedBudgetsLocked()
		pc.lastEvidence = nil
		if lostReason == "" {
			lostReason = "history_exceeded_limit"
		}
		pc.historyLostReason = lostReason
		return false
	}
	size := evidence.memoryBytes
	if maxRetainedBytes > 0 && size > maxRetainedBytes {
		pc.releaseRetainedBudgetsLocked()
		pc.lastEvidence = nil
		pc.historyLostReason = "history_exceeded_limit"
		return false
	}
	if evidence.shadow {
		// Shadow observation uses an isolated budget so read-only comparison
		// never evicts or starves production retained histories.
		if pc.budget != nil && pc.retainedBytes > 0 {
			pc.budget.Replace(pc.retainedBytes, 0)
			pc.retainedBytes = 0
		}
		if pc.shadowBudget != nil && !pc.shadowBudget.Replace(pc.retainedShadowBytes, size) {
			pc.shadowBudget.Replace(pc.retainedShadowBytes, 0)
			pc.retainedShadowBytes = 0
			pc.lastEvidence = nil
			pc.historyLostReason = "history_budget_exhausted"
			return false
		}
		pc.retainedShadowBytes = size
	} else {
		if pc.shadowBudget != nil && pc.retainedShadowBytes > 0 {
			pc.shadowBudget.Replace(pc.retainedShadowBytes, 0)
			pc.retainedShadowBytes = 0
		}
		if pc.budget != nil && !pc.budget.Replace(pc.retainedBytes, size) {
			pc.budget.Replace(pc.retainedBytes, 0)
			pc.retainedBytes = 0
			pc.lastEvidence = nil
			pc.historyLostReason = "history_budget_exhausted"
			return false
		}
		pc.retainedBytes = size
	}
	pc.lastEvidence = evidence
	pc.historyLostReason = ""
	return true
}

func (l *webSocketLease) rememberTurn(responseID string, output []json.RawMessage) bool {
	if l == nil || l.pooled == nil {
		return false
	}
	maxInputBytes := 0
	if l.owner != nil {
		maxInputBytes = l.owner.maxRetainedInput
	}
	if l.native || (len(l.nextFullInput) == 0 && l.nextEvidence == nil) {
		lostReason := l.historyLostReason
		l.historyLostReason = ""
		ok := l.pooled.rememberTurnWithGen(nil, 0, responseID, l.generation, maxInputBytes)
		if lostReason != "" {
			l.pooled.mu.Lock()
			if l.pooled.generation == l.generation {
				l.pooled.historyLostReason = lostReason
			}
			l.pooled.mu.Unlock()
		}
		return ok
	}
	shadow := l.largeHistoryMode == httpclient.ResponsesWSLargeHistoryShadow
	if l.nextEvidence != nil {
		// Build the completed evidence outside the pool/connection locks.
		evidence, lost := appendHistoryEvidence(l.nextEvidence, output, len(l.nextEvidence.items), maxInputBytes, shadow)
		l.nextEvidence = nil
		l.nextFullInput = nil
		l.historyLostReason = ""
		return l.pooled.rememberEvidence(evidence, responseID, l.generation, maxInputBytes, lost)
	}
	totalSize := rawMessagesSize(l.nextFullInput) + rawMessagesSize(output)
	if maxInputBytes > 0 && totalSize > maxInputBytes {
		if largeHistoryEnabled(l.largeHistoryMode) {
			base, lost := buildHistoryEvidence(l.nextFullInput, maxInputBytes, shadow)
			var evidence *webSocketHistoryEvidence
			if base != nil {
				evidence, lost = appendHistoryEvidence(base, output, len(l.nextFullInput), maxInputBytes, shadow)
			}
			l.nextFullInput = nil
			l.historyLostReason = ""
			return l.pooled.rememberEvidence(evidence, responseID, l.generation, maxInputBytes, lost)
		}
		l.nextFullInput = nil
		l.historyLostReason = ""
		l.pooled.rememberTurnWithGen(nil, 0, responseID, l.generation, maxInputBytes)
		l.pooled.mu.Lock()
		if l.pooled.generation == l.generation {
			l.pooled.historyLostReason = "history_exceeded_limit"
		}
		l.pooled.mu.Unlock()
		return false
	}
	inputCount := len(l.nextFullInput)
	input := append(l.nextFullInput[:len(l.nextFullInput):len(l.nextFullInput)], output...)
	l.nextFullInput = nil
	return l.pooled.rememberTurnWithGen(input, inputCount, responseID, l.generation, maxInputBytes)
}
