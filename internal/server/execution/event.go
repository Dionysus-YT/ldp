package execution

// EventFacts 仅使用同一执行事务已核验的事件与历史证据。
type EventFacts struct {
	ResultFacts
	Kind                                string
	NoProcess, TreeObserved, ToolFailed bool
}

// DecideEvent 返回执行投影及是否接受事件。终态本身不能作为释放预算的证据。
func DecideEvent(current string, f EventFacts) (Decision, bool) {
	d := Decision{State: current}
	switch f.Kind {
	case "LEASE_ACKNOWLEDGED", "PROCESS_STARTED", "START_REJECTED":
		if current != "STARTING" {
			return Decision{}, false
		}
		switch f.Kind {
		case "PROCESS_STARTED":
			d.State = "RUNNING"
		case "START_REJECTED":
			d.State = "FAILED"
		}
	case "PROCESS_CANCELLED":
		// 无进程取消与已确认启动互斥。
		if f.NoProcess == f.Started {
			return Decision{}, false
		}
		if !f.TreeObserved {
			d.State = "FAILED"
			d.CancellationUnverified = true
		} else if f.NoProcess {
			d.State = "CANCELLED"
		}
	case "PROCESS_EXITED":
		// 退出只补充证据，等待工具终态和结果。
	case "TOOL_TERMINAL_OBSERVED":
		if !f.Cancelled && f.ToolFailed && f.Exited {
			d.State = "FAILED"
		}
	case "RESULT_FACTS_OBSERVED":
		return DecideResult(current, f.ResultFacts), true
	default:
		return Decision{}, false
	}
	d.RequiresReview = f.DirectLoad && f.Started && d.State == "FAILED"
	return d, true
}
