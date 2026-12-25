package execution

// DecideExpiry 仅处理租约已过期的事实。失联、重启和启动超时不等于租约过期。
// 过期仅标记活跃执行待核对，保留最后可信状态、既有终态与独立预算。
func DecideExpiry(state string) (Decision, bool) {
	switch state {
	case "STARTING", "RUNNING", "CANCELLING":
		return Decision{State: state, RequiresReview: true}, true
	default:
		return Decision{State: state}, false
	}
}

func (d Decision) Terminal() bool {
	return d.State == "FAILED" || d.State == "CANCELLED" || d.State == "SUCCEEDED"
}

// BudgetFacts 来自同一领取事务。可用内存独立于预算余额，不能重复扣除已用内存。
type BudgetFacts struct {
	Active, Capacity, Unknown int
	Total, Held, Available    uint64
}

func (b BudgetFacts) Admits(cost uint64) bool {
	return cost > 0 && b.Unknown == 0 && b.Active >= 0 && b.Active < b.Capacity && b.Held <= b.Total && cost <= b.Total-b.Held && cost <= b.Available
}
