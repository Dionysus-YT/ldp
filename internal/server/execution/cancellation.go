package execution

// CancellationAction 区分无需操作、排队取消和等待执行端确认，重复请求不得延长原期限。
type CancellationAction uint8

const (
	RejectCancellation CancellationAction = iota
	KeepCurrent
	CancelQueued
	RequestStop
	AwaitStop
)

func DecideCancellation(state string, requiresReview bool) CancellationAction {
	if requiresReview {
		return KeepCurrent
	}
	switch state {
	case "WAITING_SCHEDULE":
		return CancelQueued
	case "STARTING", "RUNNING":
		return RequestStop
	case "CANCELLING":
		return AwaitStop
	case "SUCCEEDED", "FAILED", "CANCELLED":
		return KeepCurrent
	default:
		return RejectCancellation
	}
}
