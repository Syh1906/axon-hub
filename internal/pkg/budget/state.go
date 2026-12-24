package budget

import "time"

// 整期刷新的额度使用可重建的汇总，逐笔释放的额度直接按入账记录计算。
// 两者都独立于请求日志的清理周期。
type Counter struct {
	Start        *time.Time `json:"start,omitempty"`
	Amount       Amount     `json:"amount"`
	ResetVersion int64      `json:"resetVersion"`
}

// ResetHold 只在手动重置时保存同一批在途请求的周期份额，最后一笔释放后移除。
type ResetHold struct {
	Versions [4]int64 `json:"versions"`
	Reserved Amount   `json:"reserved"`
	Cycle    Amount   `json:"cycle"`
}

// CycleVersions 只比较周期版本，单独重置总额不改变周期和固定额度的分配。
func CycleVersions(versions map[Period]int64) [4]int64 {
	return [4]int64{versions[FiveHour], versions[Daily], versions[Weekly], versions[Monthly]}
}

type PendingRule struct {
	Rule Rule      `json:"rule"`
	At   time.Time `json:"at"`
	// 时区调整和恢复逐笔释放都可能保留 rolling 模式，只有后者结束整期刷新。
	RestoreSliding bool `json:"restoreSliding,omitempty"`
}

type State struct {
	// 只累计启用固定额度后受理的请求，旧请求仍占用原有周期额度和总额。
	FixedEligibleReserved Amount `json:"fixedEligibleReserved,omitempty"`
	// 仅密钥使用。未设置独立限额的旧密钥仍继承分组。
	Unlimited bool                   `json:"unlimited,omitempty"`
	Policy    Policy                 `json:"policy"`
	Counters  map[Period]Counter     `json:"counters"`
	Pending   map[Period]PendingRule `json:"pending"`
}

func NewState() State {
	return State{Policy: Policy{Timezone: "UTC", Clocks: map[Period]Clock{}}, Counters: map[Period]Counter{}, Pending: map[Period]PendingRule{}}
}

func (s State) HasLimits() bool {
	if s.Policy.FixedBalance != nil {
		return true
	}
	for _, r := range s.Policy.Rules {
		if r.Limit > 0 {
			return true
		}
	}
	return false
}
