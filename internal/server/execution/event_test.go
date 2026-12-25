package execution

import "testing"

func Test执行事件顺序与取消证据(t *testing.T) {
	for _, tc := range []struct {
		name, current string
		event         EventFacts
		want          Decision
	}{
		{"领取确认", "STARTING", EventFacts{Kind: "LEASE_ACKNOWLEDGED"}, Decision{State: "STARTING"}},
		{"迟到确认", "RUNNING", EventFacts{Kind: "LEASE_ACKNOWLEDGED"}, Decision{}},
		{"启动", "STARTING", EventFacts{Kind: "PROCESS_STARTED"}, Decision{State: "RUNNING"}},
		{"启动拒绝", "STARTING", EventFacts{Kind: "START_REJECTED"}, Decision{State: "FAILED"}},
		{"取消后启动", "CANCELLING", EventFacts{Kind: "PROCESS_STARTED"}, Decision{}},
		{"未知事件", "RUNNING", EventFacts{Kind: "UNKNOWN"}, Decision{}},
		{"退出不判成功", "RUNNING", EventFacts{Kind: "PROCESS_EXITED"}, Decision{State: "RUNNING"}},
		{"无进程取消", "CANCELLING", EventFacts{Kind: "PROCESS_CANCELLED", NoProcess: true, TreeObserved: true}, Decision{State: "CANCELLED"}},
		{"已启动却报无进程", "CANCELLING", EventFacts{Kind: "PROCESS_CANCELLED", NoProcess: true, TreeObserved: true, ResultFacts: ResultFacts{Started: true}}, Decision{}},
		{"已启动取消待退出", "CANCELLING", EventFacts{Kind: "PROCESS_CANCELLED", TreeObserved: true, ResultFacts: ResultFacts{Started: true}}, Decision{State: "CANCELLING"}},
		{"进程树未确认", "CANCELLING", EventFacts{Kind: "PROCESS_CANCELLED", ResultFacts: ResultFacts{Started: true}}, Decision{State: "FAILED", CancellationUnverified: true}},
		{"旁路失败待核对", "RUNNING", EventFacts{Kind: "TOOL_TERMINAL_OBSERVED", ToolFailed: true, ResultFacts: ResultFacts{Started: true, Exited: true, DirectLoad: true}}, Decision{State: "FAILED", RequiresReview: true}},
		{"已确认取消优先", "CANCELLING", EventFacts{Kind: "TOOL_TERMINAL_OBSERVED", ToolFailed: true, ResultFacts: ResultFacts{Cancelled: true, Exited: true}}, Decision{State: "CANCELLING"}},
		{"验证通过", "RUNNING", EventFacts{Kind: "RESULT_FACTS_OBSERVED", ResultFacts: ResultFacts{Result: "VERIFIED", Exited: true, ToolSucceeded: true}}, Decision{State: "SUCCEEDED"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := DecideEvent(tc.current, tc.event)
			if got != tc.want || ok != (tc.want.State != "") {
				t.Fatalf("got %+v accepted=%v want %+v", got, ok, tc.want)
			}
		})
	}
}
