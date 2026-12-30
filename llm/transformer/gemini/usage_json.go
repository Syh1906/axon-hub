package gemini

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/internal/pkg/xjson"
)

func (u *UsageMetadata) UnmarshalJSON(data []byte) error {
	type alias UsageMetadata
	aux := struct {
		*alias

		Cost json.RawMessage `json:"cost"`
	}{alias: (*alias)(u)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	u.Cost = xjson.ParseOptionalFloat64(aux.Cost)
	return nil
}

// CandidateTracker 按候选编号记录结束标记，重复收到同一编号只计一次。
type CandidateTracker struct {
	finished map[int64]struct{}
}

func (t *CandidateTracker) Observe(data []byte, expected int64) bool {
	if !bytes.Contains(data, []byte(`"finishReason"`)) {
		return false
	}
	var frame struct {
		Candidates []struct {
			Index        int64  `json:"index"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
	}
	if json.Unmarshal(data, &frame) != nil || len(frame.Candidates) == 0 {
		return false
	}
	if expected <= 1 {
		c := frame.Candidates[0]
		return len(frame.Candidates) == 1 && c.Index == 0 && c.FinishReason != "" && c.FinishReason != "FINISH_REASON_UNSPECIFIED"
	}
	for _, c := range frame.Candidates {
		if c.Index < 0 || c.Index >= expected {
			return false
		}
		if c.FinishReason == "" || c.FinishReason == "FINISH_REASON_UNSPECIFIED" {
			continue
		}
		if t.finished == nil {
			t.finished = make(map[int64]struct{})
		}
		t.finished[c.Index] = struct{}{}
	}
	return int64(len(t.finished)) == expected
}

// StreamUsageTracker 只保留结束标记。续读时无需缓存生成的正文。
type StreamUsageTracker struct {
	ExpectedCandidates int64
	candidates         CandidateTracker
	finished           bool
}

// Observe 接受与结束标记一起返回的用量，也接受随后单独发送的用量。
func (t *StreamUsageTracker) Observe(event *httpclient.StreamEvent) (*llm.Usage, bool) {
	if event == nil {
		return nil, false
	}
	data := event.Data
	if bytes.Equal(data, llm.DoneStreamEvent.Data) {
		return nil, true
	}
	if !t.finished {
		t.finished = t.candidates.Observe(data, t.ExpectedCandidates)
		if !t.finished && bytes.Contains(data, []byte(`"blockReason"`)) && json.Valid(data) {
			reason := gjson.GetBytes(data, "promptFeedback.blockReason")
			t.finished = reason.Type == gjson.String && reason.Str != "" && reason.Str != "BLOCK_REASON_UNSPECIFIED"
		}
	}
	if !t.finished || !json.Valid(data) {
		return nil, false
	}
	raw := gjson.GetBytes(data, "usageMetadata")
	var u UsageMetadata
	if !raw.IsObject() || json.Unmarshal([]byte(raw.Raw), &u) != nil || !u.validFinalCounts(raw.Get("totalTokenCount").Exists()) {
		return nil, false
	}
	usage := convertToLLMUsage(&u)
	usage.CachedTokensReported = detectCachedTokensReported(raw)
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return usage, true
}

// DetectCachedTokensReported reports whether the raw Gemini usageMetadata JSON at
// usagePath explicitly includes a non-negative cachedContentTokenCount value.
func DetectCachedTokensReported(raw []byte, usagePath string) bool {
	return detectCachedTokensReported(gjson.GetBytes(raw, usagePath))
}

func detectCachedTokensReported(u gjson.Result) bool {
	if !u.IsObject() {
		return false
	}
	v := u.Get("cachedContentTokenCount")
	return v.Type == gjson.Number && v.Num >= 0
}

func (u *UsageMetadata) validFinalCounts(hasTotal bool) bool {
	if u.PromptTokenCount <= 0 || u.CandidatesTokenCount < 0 || u.ThoughtsTokenCount < 0 ||
		u.CachedContentTokenCount < 0 || u.CachedContentTokenCount > u.PromptTokenCount ||
		slices.Contains(u.PromptTokensDetails, nil) || slices.Contains(u.CandidatesTokensDetails, nil) {
		return false
	}
	if u.CandidatesTokenCount == 0 && u.ThoughtsTokenCount == 0 {
		return u.TotalTokenCount == u.PromptTokenCount
	}
	// 上游总数可能包含其他分项。逐项扣除，避免累加越界或用推算值覆盖明确的零。
	total := int64(math.MaxInt64)
	if hasTotal {
		total = u.TotalTokenCount
	}
	return total >= u.PromptTokenCount && total-u.PromptTokenCount >= u.CandidatesTokenCount &&
		total-u.PromptTokenCount-u.CandidatesTokenCount >= u.ThoughtsTokenCount
}
