// Package execution 根据服务端已接受的执行事实判定结果，不能直接操作存储。
package execution

type ResultFacts struct {
	Result                                             string
	Exited, Cancelled, ToolSucceeded, ArgumentMismatch bool
	DirectLoad, Started                                bool
}

type Decision struct {
	State                                                    string
	ArgumentMismatch, CancellationUnverified, RequiresReview bool
}

// DecideResult 不把退出码或单独的工具成功标记当作执行成功。
// 旁路启动后即使尚未收到退出事实，失败结果也必须保留核对标记。
func DecideResult(current string, f ResultFacts) Decision {
	d := Decision{State: current}
	if f.Exited {
		switch {
		case f.Result == "VERIFIED" && f.ToolSucceeded:
			if f.ArgumentMismatch {
				d.State = "FAILED"
				d.ArgumentMismatch = true
			} else {
				d.State = "SUCCEEDED"
			}
		case f.Cancelled:
			d.State = "CANCELLED"
		case f.Result == "FAILED":
			d.State = "FAILED"
		}
	}
	d.RequiresReview = f.DirectLoad && f.Started && (d.State == "FAILED" || f.Result == "FAILED")
	return d
}
