package budget

import "time"

// 整期刷新的额度使用可重建的汇总，逐笔释放的额度直接按入账记录计算。
// 两者都独立于请求日志的清理周期。
type Counter struct {
	Start        *time.Time `json:"start,omitempty"`
	Amount       Amount     `json:"amount"`
	ResetVersion int64      `json:"resetVersion"`
}

type PendingRule struct {
	Rule Rule      `json:"rule"`
	At   time.Time `json:"at"`
	// 时区调整和恢复逐笔释放都可能保留 rolling 模式，只有后者结束整期刷新。
	RestoreSliding bool `json:"restoreSliding,omitempty"`
}

type State struct {
	Policy   Policy                 `json:"policy"`
	Counters map[Period]Counter     `json:"counters"`
	Pending  map[Period]PendingRule `json:"pending"`
}

func NewState() State {
	return State{Policy: Policy{Timezone: "UTC", Clocks: map[Period]Clock{}}, Counters: map[Period]Counter{}, Pending: map[Period]PendingRule{}}
}

func (s State) HasLimits() bool {
	for _, r := range s.Policy.Rules {
		if r.Limit > 0 {
			return true
		}
	}
	return false
}
