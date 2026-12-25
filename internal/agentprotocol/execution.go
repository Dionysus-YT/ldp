package agentprotocol

// 领取后的公共动作绑定执行租约，任务类型由已领取的计划决定。
const (
	AcknowledgeLease   = "EXECUTION_ACKNOWLEDGE_LEASE"
	RenewLease         = "EXECUTION_RENEW_LEASE"
	PollControl        = "EXECUTION_POLL_CONTROL"
	ResolveSecretSlots = "EXECUTION_RESOLVE_SECRET_SLOTS"
	AppendEvent        = "EXECUTION_APPEND_EVENT"
	AppendLog          = "EXECUTION_APPEND_LOG"
	AppendLogGap       = "EXECUTION_APPEND_LOG_GAP"
)
