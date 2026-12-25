package exportdomain

// CanDeriveTaskDraft 对超时任务只允许新建草稿，禁止直接重跑。
func CanDeriveTaskDraft(state string, reconciliationRequired bool, kind string) bool {
	if reconciliationRequired {
		return false
	}
	if kind != "REBUILD_FROM_CONFIG" && kind != "RERUN_FROM_SCRATCH" {
		return false
	}
	return state == "FAILED" || state == "CANCELLED" || (state == "SUCCEEDED" || state == "TIMED_OUT") && kind == "REBUILD_FROM_CONFIG"
}
