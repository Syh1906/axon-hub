package responses

import (
	"fmt"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer"
)

// UseCurrentTurnEffort 让渠道只映射本轮提交的档位。历史更新仍按原位置重放。
func UseCurrentTurnEffort(req *llm.Request, historyItems int) {
	ext := openAIResponsesRequestExtensions(req)
	if ext == nil || ext.EffortUpdate == 0 || ext.RawInputItems[ext.EffortUpdate-1].InputIndex >= historyItems {
		return
	}
	ext.EffortUpdate = 0
	req.ReasoningEffort = ext.InitialEffort
}

// OriginalEffortPath 定位透传或恢复后的原始请求，避免重扫整段工具历史。
func OriginalEffortPath(req *llm.Request) string {
	if ext := openAIResponsesRequestExtensions(req); ext != nil && ext.EffortUpdate > 0 {
		return fmt.Sprintf("input.%d.reasoning.effort", ext.RawInputItems[ext.EffortUpdate-1].InputIndex)
	}
	return "reasoning.effort"
}

// ValidatePersistentReasoning 返回正文实际启用的模式，required 用于检测覆盖操作移除了持续配置。
func ValidatePersistentReasoning(body []byte, required bool) (bool, error) {
	active, fixed, preset := false, false, false
	check := func(value gjson.Result) bool {
		effort := value.Get("effort")
		fixed = fixed || effort.Exists()
		preset = preset || effort.Str == "persistent"
		mode := value.Get("experimental.persistent")
		if !mode.Exists() {
			return true
		}
		active = true
		return mode.Get("deadline").Str == "24h"
	}
	valid := check(gjson.GetBytes(body, "reasoning"))
	gjson.GetBytes(body, `input.#(type=="configuration_update")#.reasoning`).ForEach(func(_, value gjson.Result) bool {
		valid = valid && check(value)
		return valid
	})
	switch {
	case preset:
		return false, fmt.Errorf("%w: persistent is not a fixed reasoning.effort", transformer.ErrInvalidRequest)
	case !valid:
		return false, fmt.Errorf("%w: reasoning.experimental.persistent.deadline must be 24h", transformer.ErrInvalidRequest)
	case required && !active:
		return false, fmt.Errorf("%w: reasoning.experimental.persistent was removed", transformer.ErrInvalidRequest)
	case !active:
		return false, nil
	case fixed:
		return false, fmt.Errorf("%w: omit reasoning.effort when using persistent reasoning", transformer.ErrInvalidRequest)
	case gjson.GetBytes(body, "background").Bool():
		return false, fmt.Errorf("%w: background is not supported for persistent reasoning", transformer.ErrInvalidRequest)
	case !gjson.GetBytes(body, `tools.#(type=="clock")`).Exists():
		return false, fmt.Errorf("%w: persistent reasoning requires the hosted clock tool in tools", transformer.ErrInvalidRequest)
	}
	return true, nil
}

// EffectiveReasoningEffort reads a wire request without decoding or copying its full history.
func EffectiveReasoningEffort(body []byte) string {
	effort := ""
	apply := func(value gjson.Result) {
		if value.Get("experimental.persistent.deadline").Str == "24h" {
			effort = "persistent"
		} else if level := value.Get("effort"); level.Exists() {
			effort = strings.TrimSpace(level.Str)
		}
	}
	top := gjson.GetBytes(body, "reasoning")
	apply(top)
	gjson.GetBytes(body, `input.#(type=="configuration_update")#.reasoning`).ForEach(func(_, value gjson.Result) bool {
		apply(value)
		return true
	})
	if effort == "" {
		if budget := top.Get("max_tokens"); budget.Type == gjson.Number {
			return budget.String()
		}
	}
	return effort
}

// ReportedReasoningEffort accepts only the provider's own completed response.
func ReportedReasoningEffort(body []byte, kind string, stream bool) string {
	path := ""
	if stream {
		if kind == "" {
			kind = gjson.GetBytes(body, "type").String()
		}
		if kind != "response.completed" && kind != "response.done" {
			return ""
		}
		path = "response."
	}
	if status := gjson.GetBytes(body, path+"status").String(); status != "" && status != "completed" {
		return ""
	}
	effort := gjson.GetBytes(body, path+"reasoning.effort")
	if effort.Type != gjson.String || effort.Str == "" {
		return ""
	}
	return effort.Str
}
