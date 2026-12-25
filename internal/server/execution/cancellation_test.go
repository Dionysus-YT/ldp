package execution

import "testing"

func Test取消按执行阶段决定且待核对时不再发令(t *testing.T) {
	for state, want := range map[string]CancellationAction{"WAITING_SCHEDULE": CancelQueued, "STARTING": RequestStop, "RUNNING": RequestStop, "CANCELLING": AwaitStop, "FAILED": KeepCurrent, "SUCCEEDED": KeepCurrent, "CANCELLED": KeepCurrent, "UNKNOWN": RejectCancellation} {
		if got := DecideCancellation(state, false); got != want {
			t.Errorf("%s: %v", state, got)
		}
		if DecideCancellation(state, true) != KeepCurrent {
			t.Errorf("核对中再次取消 %s", state)
		}
	}
}
