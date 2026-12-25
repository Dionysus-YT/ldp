// Package agentexecution 编排已冻结的官方工具信封；各任务类型分别复核业务与结果边界。
// 它不接收浏览器参数、任意命令、任意 SQL 或任意文件操作。
package agentexecution

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"ldp/internal/agent/agentlogqueue"
	"ldp/internal/agent/agentwire"
	"ldp/internal/credential"
	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/nodefacts"
	"ldp/internal/outputpath"
	"ldp/internal/servicelog"
)

var (
	ErrInvalidConfiguration = errors.New("执行 Worker 配置无效")
	ErrExecutionRejected    = errors.New("执行任务信封被拒绝")
	ErrExecutionFailed      = errors.New("执行任务未完成")
)

// Protocol 收窄 Worker 可调用的机器协议能力，避免执行器获得任意 HTTP 调用入口。
type Protocol interface {
	ClaimNextExecution(context.Context, agentwire.ExecutionClaimNext) (agentwire.ExecutionGrant, bool, error)
	AcknowledgeExecutionLease(context.Context, agentwire.ExecutionLeaseAcknowledgement) error
	RenewExecutionLease(context.Context, agentwire.ExecutionLeaseRenewal) error
	PollExecutionControl(context.Context, agentwire.ExecutionControlPoll) (agentwire.ExecutionControl, error)
	ResolveExecutionDatabaseConnection(context.Context, agentwire.ExecutionSecretSlotRequest) (agentwire.DatabaseConnectionSlot, error)
	AppendExecutionEvent(context.Context, agentwire.ExecutionEvent) error
	AppendExecutionLog(context.Context, agentwire.ExecutionLogBatch) error
	AppendExecutionLogGap(context.Context, agentwire.ExecutionLogGap) error
}

// Runtime 是已在 Agent 本机关联状态中固化并复核的启动配置。
// 路径绝不从任务信封、浏览器或环境变量直接读取。
type Runtime struct {
	TargetPlatform string
	JavaPath       string
	ToolHome       string
	WorkspaceRoot  string
	LogQueueRoot   string
	// SharedLogQueue 由 Agent 装配层持有；并行 Worker 共用容量缓存与文件锁。
	SharedLogQueue   *agentlogqueue.Queue
	LogQueueObserver LogQueueObserver
	Environment      []string
	AllowedRoots     []string
}

// LogQueuePosition 是已完成第一层脱敏和密封的日志批次位置。
// 它刻意不携带记录正文、任务配置、命令、路径或任何秘密，只能用于 Agent 本地的受控观测。
type LogQueuePosition struct {
	StreamID    string
	SourceEpoch int64
	FirstSeq    int64
	LastSeq     int64
	BatchDigest string
}

// LogQueueObserver 仅观察已密封批次进入、持久化和确认后的三个固定时点。
// 实现不得通过该接口打开远程控制、读取原始日志或改变服务端确认后才删除批次的规则。
type LogQueueObserver interface {
	BeforeEnqueue(context.Context, LogQueuePosition) error
	AfterEnqueue(context.Context, LogQueuePosition) error
	AfterConfirmation(context.Context, LogQueuePosition) error
}

// Outcome 是一次领取后的无秘密执行结果投影。
type Outcome struct {
	TaskID            string
	ExecutionID       string
	Succeeded         bool
	FileCount         uint64
	TotalBytes        uint64
	CheckpointPresent bool
}

// Worker 每个实例最多执行一条显式类型的冻结任务；并行实例由装配层和服务端预算约束。
// 执行前只接受固定参数集合；任一校验失败都上报 START_REJECTED，绝不尝试替代命令或路径。
type Worker struct {
	// 领取能力必须显式指定，缺失或未知类型拒绝执行。
	TaskType string
	Protocol Protocol
	Runtime  Runtime
	Clock    func() time.Time
	BootID   string

	mu              sync.Mutex
	running         bool
	pendingEventErr error
	active          *nodefacts.ActiveExecution
	// 包内合成验证可注入离散时钟信号；正式装配始终使用固定 30 秒续租周期。
	leaseRenewalTicks <-chan time.Time
}

// RunNext 领取、确认、解析唯一槽位、写入任务级安全材料、直接启动 Java，并上报事件与日志。
// 无工作时 found=false；任务已经领取后任何错误都不会自动重新领取或再次启动。
func (w *Worker) RunNext(ctx context.Context) (outcome Outcome, found bool, runErr error) {
	if !w.enter() {
		return Outcome{}, false, agentwire.OperationFailure(ErrInvalidConfiguration, "EXECUTION_WORKER_BUSY", "执行 Worker 已占用，跳过领取", nil)
	}
	defer w.leave()
	defer func() {
		if w.pendingEventErr != nil {
			outcome.Succeeded = false
			if runErr == nil {
				runErr = w.pendingEventErr
			}
		}
	}()
	if !w.validConfiguration() {
		return Outcome{}, false, agentwire.OperationFailure(ErrInvalidConfiguration, "EXECUTION_WORKER_CONFIGURATION_INVALID", "执行 Worker 的协议、工具或工作区配置无效，未领取任务", nil)
	}
	queue := w.Runtime.SharedLogQueue
	if queue == nil {
		var err error
		root := w.Runtime.LogQueueRoot
		if root == "" {
			root = filepath.Join(w.Runtime.WorkspaceRoot, "log-queue")
		}
		queue, err = agentlogqueue.Open(root, agentlogqueue.DefaultMaxBytes)
		if err != nil {
			return Outcome{}, false, executionQueueError(err, "LOG_QUEUE_OPEN_FAILED", "执行 Worker 无法打开本地日志队列，未领取任务")
		}
	}
	// 领取前核验本地队列可恢复。网络补传由独立后台调度。
	if err := queue.PrepareReplay(); err != nil {
		return Outcome{}, false, executionQueueError(err, "LOG_QUEUE_RECOVERY_FAILED", "本地日志队列未通过恢复校验，未领取任务")
	}
	if err := credential.CheckWorkspaceRoot(w.Runtime.WorkspaceRoot); err != nil {
		return Outcome{}, false, err
	}
	grant, found, err := w.Protocol.ClaimNextExecution(ctx, agentwire.ExecutionClaimNext{TaskType: w.TaskType, BootID: w.BootID, SentAt: w.now()})
	if err != nil {
		return Outcome{}, false, agentwire.OperationFailure(err, "EXECUTION_CLAIM_UNCONFIRMED", "执行租约未获服务端确认", err)
	}
	if !found {
		servicelog.Event(ctx, slog.LevelDebug, "execution", "execution.claim_empty", "无可领取任务")
		return Outcome{}, false, nil
	}
	ctx = servicelog.With(ctx, slog.String("task_id", grant.TaskID), slog.String("execution_id", grant.ExecutionID),
		slog.Int64("lease_epoch", grant.LeaseEpoch), slog.String("task_type", grant.TaskType))
	leaseCause := executionLeaseRejection(grant, w.TaskType, w.now())
	if leaseCause.Code != "" {
		servicelog.Event(ctx, slog.LevelWarn, "execution", "execution.lease_rejected", leaseCause.Message,
			slog.String("stage", "lease_validation"), slog.String("error_code", leaseCause.Code))
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	w.mu.Lock()
	w.active = &nodefacts.ActiveExecution{ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch}
	w.mu.Unlock()
	actualArgvDigest, err := agentwire.ArgvDigest(grant.Argv)
	if err != nil {
		_ = w.appendStartRejected(ctx, grant, "argument_validation", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	if err := w.Protocol.AcknowledgeExecutionLease(ctx, agentwire.ExecutionLeaseAcknowledgement{BootID: w.BootID, ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch, EnvelopeDigest: grant.EnvelopeDigest, SentAt: w.now()}); err != nil {
		recordExecutionProtocolFailure(ctx, "lease_ack", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, err
	}
	servicelog.Event(ctx, slog.LevelInfo, "execution", "execution.lease_acknowledged", "执行租约校验通过并确认")
	control, err := w.Protocol.PollExecutionControl(ctx, agentwire.ExecutionControlPoll{BootID: w.BootID, ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch, EnvelopeDigest: grant.EnvelopeDigest, SentAt: w.now()})
	if err != nil {
		recordExecutionProtocolFailure(ctx, "control_poll", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, err
	}
	if control.CancelRequested {
		servicelog.Event(ctx, slog.LevelInfo, "execution", "execution.cancelled_before_start", "启动已取消，工具未启动")
		if err := w.appendEvent(ctx, grant, 3, "PROCESS_CANCELLED", map[string]any{"noProcess": true, "terminationCode": "NOT_STARTED", "treeObserved": true}); err != nil {
			return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, err
		}
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, nil
	}
	input, err := w.prepareInput(ctx, grant)
	if err != nil {
		_ = w.appendStartRejected(ctx, grant, "path_validation", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	return w.runPrepared(ctx, grant, queue, actualArgvDigest, input)
}

func (w *Worker) validConfiguration() bool {
	if w.TaskType != "OBDUMPER_EXPORT" && w.TaskType != importdomain.TaskType && w.TaskType != directload.TaskType {
		return false
	}
	if w.Protocol == nil || w.Clock == nil || w.BootID == "" || filepath.IsAbs(w.Runtime.JavaPath) == false || filepath.IsAbs(w.Runtime.ToolHome) == false || filepath.IsAbs(w.Runtime.WorkspaceRoot) == false || len(w.Runtime.Environment) == 0 || len(w.Runtime.AllowedRoots) == 0 {
		return false
	}
	for _, root := range w.Runtime.AllowedRoots {
		if !outputpath.IsAllowedRootPath(w.Runtime.TargetPlatform, root) {
			return false
		}
	}
	return true
}
func (w *Worker) now() time.Time { return w.Clock().UTC() }
func (w *Worker) enter() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running {
		return false
	}
	w.pendingEventErr = nil
	w.running = true
	return true
}
func (w *Worker) leave() { w.mu.Lock(); defer w.mu.Unlock(); w.running = false; w.active = nil }

// ActiveExecution 返回当前 Worker 的无秘密副本；完成、拒绝和异常返回都会清除观测。
// 它不改变租约或状态机，也不能证明服务端已接受本地事件。
func (w *Worker) ActiveExecution() (nodefacts.ActiveExecution, bool) {
	if w == nil {
		return nodefacts.ActiveExecution{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active == nil {
		return nodefacts.ActiveExecution{}, false
	}
	return *w.active, true
}
