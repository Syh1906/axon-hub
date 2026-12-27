package biz

import (
	"fmt"
	"math"
	"strconv"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
)

// 原生 Completions 的一维 Token ID 数组只代表一条提示。文本数组和二维数组
// 每条提示分别占用一个上下文，且分别生成 n 或 best_of 个候选。
func completionPromptCount(body []byte) (int64, error) {
	prompt := gjson.GetBytes(body, "prompt")
	if prompt.Type == gjson.String {
		return 1, nil
	}
	if !prompt.IsArray() {
		return 0, fmt.Errorf("missing completion prompts")
	}
	var count int64
	var kind gjson.Type
	valid := true
	prompt.ForEach(func(_, item gjson.Result) bool {
		if count == 0 {
			kind = item.Type
		}
		valid = item.Type == kind && (kind == gjson.String || kind == gjson.Number || item.IsArray())
		count++
		return valid
	})
	if !valid || count == 0 {
		return 0, fmt.Errorf("invalid completion prompts")
	}
	if kind == gjson.Number {
		return 1, nil
	}
	return count, nil
}

// 批量生成的上限是每个候选的上限，best_of 已包含 n。
func budgetOutputCopies(body []byte, format string, fields budgetRequestControls) (int64, error) {
	copies := int64(1)
	for _, raw := range [][]byte{fields.N, fields.BestOf} {
		if len(raw) == 0 {
			continue
		}
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("invalid generation quantity")
		}
		copies = max(copies, n)
	}
	if format == string(llm.APIFormatOpenAICompletion) {
		prompts, err := completionPromptCount(body)
		if err != nil {
			return 0, err
		}
		if copies > math.MaxInt64/prompts {
			return 0, fmt.Errorf("completion quantity exceeds token range")
		}
		copies *= prompts
	}
	return copies, nil
}
