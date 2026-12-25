package execution

import "testing"

func Test结果证据矩阵(t *testing.T) {
	for _, c := range []struct {
		name  string
		facts ResultFacts
		want  Decision
	}{
		{"无退出", ResultFacts{Result: "VERIFIED", ToolSucceeded: true}, Decision{State: "RUNNING"}},
		{"无工具证据", ResultFacts{Result: "VERIFIED", Exited: true}, Decision{State: "RUNNING"}},
		{"完整", ResultFacts{Result: "VERIFIED", Exited: true, ToolSucceeded: true}, Decision{State: "SUCCEEDED"}},
		{"参数不符", ResultFacts{Result: "VERIFIED", Exited: true, ToolSucceeded: true, ArgumentMismatch: true}, Decision{State: "FAILED", ArgumentMismatch: true}},
		{"确认取消", ResultFacts{Result: "FAILED", Exited: true, Cancelled: true}, Decision{State: "CANCELLED"}},
		{"普通失败", ResultFacts{Result: "FAILED", Exited: true}, Decision{State: "FAILED"}},
		{"旁路待退出", ResultFacts{Result: "FAILED", Started: true, DirectLoad: true}, Decision{State: "RUNNING", RequiresReview: true}},
		{"旁路失败", ResultFacts{Result: "FAILED", Started: true, DirectLoad: true, Exited: true}, Decision{State: "FAILED", RequiresReview: true}},
	} {
		if got := DecideResult("RUNNING", c.facts); got != c.want {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
}
