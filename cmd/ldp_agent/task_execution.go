package main

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"ldp/internal/agent/agentexecution"
	"ldp/internal/agent/agentlogqueue"
	"ldp/internal/agent/agentwire"
	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/nodefacts"
	"ldp/internal/servicelog"
)

// taskExecutionRunner 每次只领取一条属于已启用任务类型的冻结任务。
// 它不暴露任意命令、SQL 或路径参数。
type taskExecutionRunner interface {
	RunNext(context.Context) (agentexecution.Outcome, bool, error)
}

// taskExecutionState 只暴露执行需要的本机配置和身份绑定目录。
type taskExecutionState interface {
	appliedRuntimeReader
	TryHoldRuntimeConfiguration() (func(), bool)
	LogQueueDirectory() (string, error)
}

// configuredTaskExecutionRunner 每次领取前都从已关联状态重新读取本机 Java、工具和数据目录白名单。
// 配置缺失、平台不符或目录漂移时 Worker 只上报启动拒绝，不会退化到 PATH 或环境变量路径。
type configuredTaskExecutionRunner struct {
	claimMu         sync.Mutex
	claimPosition   int
	state           taskExecutionState
	protocol        agentexecution.Protocol
	lookupEnv       func(string) (string, bool)
	operatingSystem string
	architecture    string
	bootID          string
	queueMu         sync.Mutex
	queue           *agentlogqueue.Queue
	queueRoot       string
	workersMu       sync.Mutex
	workers         map[*agentexecution.Worker]struct{}
}

func (r *configuredTaskExecutionRunner) RunNext(ctx context.Context) (agentexecution.Outcome, bool, error) {
	if r.state == nil || r.protocol == nil {
		return agentexecution.Outcome{}, false, agentexecution.ErrInvalidConfiguration
	}
	release, ready := r.state.TryHoldRuntimeConfiguration()
	if !ready {
		return agentexecution.Outcome{}, false, nil
	}
	defer release()
	runtimeConfig, _, err := agentRuntimeFromState(r.state, r.lookupEnv, r.operatingSystem, r.architecture)
	if err != nil {
		return agentexecution.Outcome{}, false, agentwire.OperationFailure(agentexecution.ErrInvalidConfiguration, "EXECUTION_RUNTIME_UNAVAILABLE", "运行配置未准备完成，未领取任务", err)
	}
	configuration, err := r.state.RuntimeConfiguration()
	if err != nil || len(configuration.AllowedRoots) == 0 {
		return agentexecution.Outcome{}, false, agentwire.OperationFailure(agentexecution.ErrInvalidConfiguration, "EXECUTION_DATA_ROOTS_UNAVAILABLE", "没有可核验的已授权数据目录，未领取任务", err)
	}
	queueRoot, err := r.state.LogQueueDirectory()
	if err != nil {
		return agentexecution.Outcome{}, false, agentwire.OperationFailure(agentexecution.ErrInvalidConfiguration, "EXECUTION_LOG_QUEUE_DIRECTORY_UNAVAILABLE", "无法确定当前身份的日志队列目录，未领取任务", err)
	}
	queue, err := r.sharedQueue(queueRoot)
	if err != nil {
		return agentexecution.Outcome{}, false, agentwire.OperationFailure(agentexecution.ErrInvalidConfiguration, "EXECUTION_LOG_QUEUE_UNAVAILABLE", "无法打开当前身份的日志队列，未领取任务", err)
	}
	worker := &agentexecution.Worker{
		Protocol: r.protocol,
		Runtime: agentexecution.Runtime{
			TargetPlatform: configuration.Platform, JavaPath: runtimeConfig.JavaPath, ToolHome: runtimeConfig.ToolHome, WorkspaceRoot: runtimeConfig.WorkspaceRoot, LogQueueRoot: queueRoot, SharedLogQueue: queue, LogQueueObserver: queueValidationObserver(queueRoot),
			Environment: runtimeConfig.Environment, AllowedRoots: configuration.AllowedRoots,
		},
		Clock: time.Now, BootID: r.bootID,
	}
	r.claimMu.Lock()
	types := []string{"OBDUMPER_EXPORT", importdomain.TaskType, directload.TaskType}
	worker.TaskType = types[r.claimPosition%len(types)]
	r.claimPosition = (r.claimPosition + 1) % len(types)
	r.claimMu.Unlock()
	r.workersMu.Lock()
	if r.workers == nil {
		r.workers = make(map[*agentexecution.Worker]struct{})
	}
	r.workers[worker] = struct{}{}
	r.workersMu.Unlock()
	defer func() { r.workersMu.Lock(); delete(r.workers, worker); r.workersMu.Unlock() }()
	return worker.RunNext(ctx)
}

func (r *configuredTaskExecutionRunner) replayLogs(ctx context.Context) error {
	var eventErr error
	if journal, ok := r.protocol.(interface {
		ReplayExecutionEvents(context.Context, string) error
	}); ok {
		eventErr = journal.ReplayExecutionEvents(ctx, r.bootID)
	}
	return errors.Join(eventErr, r.replayLogBatches(ctx))
}

func (r *configuredTaskExecutionRunner) replayLogBatches(ctx context.Context) error {
	r.queueMu.Lock()
	existing := r.queue
	r.queueMu.Unlock()
	if existing != nil && !existing.HasPending() {
		return nil
	}
	// 有待传内容时重新核对当前身份绑定的队列目录。
	root, err := r.state.LogQueueDirectory()
	if err != nil {
		return agentwire.OperationFailure(err, "LOG_REPLAY_QUEUE_DIRECTORY_UNAVAILABLE", "后台补传无法确定当前身份绑定的队列目录", err)
	}
	queue, err := r.sharedQueue(root)
	if err != nil {
		return err
	}
	return agentexecution.ReplayPendingLogs(ctx, queue, r.protocol, r.bootID)
}

// runLogRecovery 保留未确认批次并有界重试。持续故障时放慢恢复，活动发送器与领取继续独立推进。
func runLogRecovery(ctx context.Context, replay func(context.Context) error, logger *slog.Logger) {
	const minimumDelay = 5 * time.Second
	delay := minimumDelay
	ctx = servicelog.Context(ctx, logger)
	var failures servicelog.FailureSeries
	for ctx.Err() == nil {
		if err := replay(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			reason := agentStartupDiagnostic("log_replay", err)
			failures.Fail(ctx, slog.LevelWarn, "log_upload", "log.replay_deferred", "日志补传未确认，"+reason.Message+"，待重试",
				time.Now(), append(reason.Fields(), slog.Bool("retryable", true))...)
			delay = min(2*delay, 30*time.Second)
		} else {
			failures.Recover(ctx, "log_upload", "log.replay_recovered", "任务日志补传已恢复", time.Now())
			delay = minimumDelay
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// ExecutionObservation 从真实 Worker 采集执行和本地事件位置，不复制服务端任务状态。
func (r *configuredTaskExecutionRunner) ExecutionObservation() *nodefacts.ExecutionObservation {
	if r == nil {
		return nil
	}
	observation := &nodefacts.ExecutionObservation{Active: make([]nodefacts.ActiveExecution, 0)}
	r.workersMu.Lock()
	defer r.workersMu.Unlock()
	for worker := range r.workers {
		if active, found := worker.ActiveExecution(); found {
			observation.Active = append(observation.Active, active)
		}
	}
	sort.Slice(observation.Active, func(i, j int) bool { return observation.Active[i].ExecutionID < observation.Active[j].ExecutionID })
	return observation
}

// LogQueueStats 复用执行器的唯一持久队列，不能产生另一份容量缓存或读取正文。
func (r *configuredTaskExecutionRunner) LogQueueStats() *nodefacts.LogQueue {
	if r == nil || r.state == nil {
		return nil
	}
	root, err := r.state.LogQueueDirectory()
	if err != nil {
		return nil
	}
	queue, err := r.sharedQueue(root)
	if err != nil {
		return nil
	}
	stats, err := queue.Stats()
	if err != nil {
		return nil
	}
	return stats
}

// sharedQueue 一个 Agent 只持有一个队列实例；目录漂移时失败关闭，不并存不同容量缓存。
func (r *configuredTaskExecutionRunner) sharedQueue(root string) (*agentlogqueue.Queue, error) {
	r.queueMu.Lock()
	defer r.queueMu.Unlock()
	if r.queue != nil {
		if r.queueRoot != root {
			return nil, servicelog.WithCause(agentexecution.ErrInvalidConfiguration, "LOG_QUEUE_IDENTITY_CHANGED", "当前身份的队列目录与进程已打开的目录不一致")
		}
		return r.queue, nil
	}
	queue, err := agentlogqueue.Open(root, agentlogqueue.DefaultMaxBytes)
	if err != nil {
		return nil, agentlogqueue.WithFailure(err, "LOG_QUEUE_OPEN_FAILED", "无法打开 Agent 本地日志队列")
	}
	r.queue, r.queueRoot = queue, root
	return queue, nil
}

// asynchronousTaskExecutionRunner 让主循环在真实工具运行期间继续心跳。
// 后台数受本机资源上界约束，真正的共享预算由服务端领取事务裁决；空策略保留单 Worker。
type asynchronousTaskExecutionRunner struct {
	delegate taskExecutionRunner
	logger   *slog.Logger
	mu       sync.Mutex
	running  bool
	active   int
	capacity func() int
	failures servicelog.FailureSeries
}

func (r *asynchronousTaskExecutionRunner) RunNext(ctx context.Context) (bool, error) {
	if r == nil || r.delegate == nil || ctx == nil {
		return false, errors.New("export execution runner is unavailable")
	}
	r.mu.Lock()
	limit := 1
	if r.capacity != nil {
		limit = r.capacity()
	}
	if ctx.Err() != nil || r.active >= limit {
		r.mu.Unlock()
		return false, nil
	}
	r.running = true
	r.active++
	r.mu.Unlock()
	go func() {
		workCtx := servicelog.Context(ctx, r.logger)
		_, found, err := r.delegate.RunNext(workCtx)
		r.mu.Lock()
		if workCtx.Err() == nil {
			if err != nil && !found {
				reason := agentStartupDiagnostic("execution_worker", err)
				r.failures.Fail(workCtx, slog.LevelWarn, "execution", "agent.execution_worker_failed", reason.Message,
					time.Now(), reason.Fields()...)
			} else {
				r.failures.Recover(workCtx, "execution", "agent.execution_worker_recovered", "执行 Worker 领取流程已恢复", time.Now())
			}
		}
		r.active--
		r.running = r.active > 0
		r.mu.Unlock()
	}()
	return true, nil
}

// ActiveWorkers 供心跳读取实际后台数，不从数据库状态或任务列表猜测。
func (r *asynchronousTaskExecutionRunner) ActiveWorkers() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active
}

// ExecutionObservation 保留委托执行器的事实所有权；缺采集端口时保持未知。
func (r *asynchronousTaskExecutionRunner) ExecutionObservation() *nodefacts.ExecutionObservation {
	if r == nil {
		return nil
	}
	if observer, ok := r.delegate.(interface {
		ExecutionObservation() *nodefacts.ExecutionObservation
	}); ok {
		return observer.ExecutionObservation()
	}
	return nil
}

// LogQueueStats 保留唯一共享队列的统计所有权。
func (r *asynchronousTaskExecutionRunner) LogQueueStats() *nodefacts.LogQueue {
	if r == nil {
		return nil
	}
	if observer, ok := r.delegate.(interface{ LogQueueStats() *nodefacts.LogQueue }); ok {
		return observer.LogQueueStats()
	}
	return nil
}
