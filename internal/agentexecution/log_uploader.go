package agentexecution

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"ob-data-orch/internal/agentlogqueue"
	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/logstream"
	"ob-data-orch/internal/servicelog"
)

// logUploader 把采集与发送分离：采集只密封并 fsync，发送协程只读取可靠队列。
// 通知仅用于唤醒，不承载正文；通知合并、发送失败或进程退出均不能丢失已入队批次。
type logUploader struct {
	gapped   bool
	ctx      context.Context
	protocol Protocol
	bootID   string
	grant    agentwire.ExecutionGrant
	mu       sync.Mutex
	previous map[int64]string
	queued   map[string]bool
	queue    *agentlogqueue.Queue
	observer LogQueueObserver
	wake     chan struct{}
	done     chan struct{}
	cancel   context.CancelFunc
	failed   bool
	// 发送协程退出后才交给收尾调用，连续上传失败由同一个所有者汇总。
	uploadFailures servicelog.FailureSeries
	// 采集与发送可以并行，采集诊断与本地入队使用同一把锁。
	collectionFailures servicelog.FailureSeries
	// 归属持续到收尾结束；通用重放不能偷确认仍由本发送器负责的条目。
	ownsQueue   bool
	releaseOnce sync.Once
}

const logUploadRetryInterval = time.Second
const logUploadBestEffortTimeout = 2 * time.Second

func newLogUploader(ctx context.Context, protocol Protocol, bootID string, grant agentwire.ExecutionGrant, queue *agentlogqueue.Queue, observer LogQueueObserver) *logUploader {
	return &logUploader{ctx: ctx, protocol: protocol, bootID: bootID, grant: grant, previous: make(map[int64]string), queued: make(map[string]bool), queue: queue, observer: observer, wake: make(chan struct{}, 1)}
}

func (u *logUploader) start() {
	if u.queue == nil {
		return
	}
	ctx, cancel := context.WithCancel(u.ctx)
	u.cancel, u.done = cancel, make(chan struct{})
	queuedLogPublishMu.Lock()
	queuedLogOwners[logQueueOwner{u.queue, u.grant.ExecutionID}]++
	u.ownsQueue = true
	queuedLogPublishMu.Unlock()
	go func() {
		defer close(u.done)
		ticker := time.NewTicker(logUploadRetryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-u.wake:
			case <-ticker.C:
			}
			if ctx.Err() != nil {
				return
			}
			_ = u.flush(ctx)
		}
	}()
}

// stop 取消正在等待的 HTTP 请求和重放锁，并等待发送协程结束；队列文件保留供补传。
func (u *logUploader) stop() {
	u.stopSender()
	u.releaseOnce.Do(func() {
		if u.ownsQueue {
			queuedLogPublishMu.Lock()
			key := logQueueOwner{u.queue, u.grant.ExecutionID}
			queuedLogOwners[key]--
			if queuedLogOwners[key] == 0 {
				delete(queuedLogOwners, key)
			}
			queuedLogPublishMu.Unlock()
		}
	})
}

func (u *logUploader) stopSender() {
	if u.cancel != nil {
		u.cancel()
		<-u.done
	}
}

// finish 在管道 EOF 后确认本 execution 的有限快照，不以任意总时长截断正常积压。
// 每次网络交换仍由现有协议请求期限约束；首个失败或调用方取消即保留剩余条目返回。
func (u *logUploader) finish(ctx context.Context) bool {
	u.stopSender()
	defer u.stop()
	complete := ctx.Err() == nil
	if u.queue != nil {
		complete = u.flush(ctx) == nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return complete && ctx.Err() == nil && !u.gapped && !u.failed
}

// finishBestEffort 仅供导出使用；其独立成功证据允许已持久化尾部在终态后补传。
// 普通导入和旁路不能使用这个时间预算替代完整上传确认。
func (u *logUploader) finishBestEffort(ctx context.Context) bool {
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logUploadBestEffortTimeout)
	defer cancel()
	return u.finish(finalCtx)
}

// collected 表示采集证据完整且已经本地持久化；网络回执不改变这一事实。
func (u *logUploader) collected() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return !u.gapped && !u.failed
}

func (u *logUploader) notify() {
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

func (u *logUploader) append(records ...logstream.Record) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.queue == nil || len(records) == 0 {
		return ErrInvalidConfiguration
	}
	for index := range records {
		records[index].Progress = logstream.ParseProgress(records[index])
	}
	first, last := records[0], records[len(records)-1]
	batch := logstream.Batch{StreamID: first.StreamID, SourceEpoch: first.SourceEpoch, FirstSeq: first.SourceSeq, LastSeq: last.SourceSeq, PreviousDigest: u.previous[first.SourceEpoch], PolicyVersion: first.PolicyVersion, Records: records}
	sealed, err := logstream.SealBatch(batch)
	if err != nil {
		cause := logstream.StorageCause(err, servicelog.Cause{Code: "LOG_BATCH_SEAL_FAILED", Message: "日志批次密封失败"})
		return u.recordCollectionFailure(first, last.SourceSeq, "batch_seal", cause.Wrap(err))
	}
	entry := agentlogqueue.Entry{ExecutionID: u.grant.ExecutionID, LeaseID: u.grant.LeaseID, LeaseEpoch: u.grant.LeaseEpoch, EnvelopeDigest: u.grant.EnvelopeDigest, Batch: sealed}
	position := queuePosition(entry)
	// 入队证据和本地观测屏障先于发送可见；该锁不跨网络调用持有。
	queuedLogPublishMu.Lock()
	defer queuedLogPublishMu.Unlock()
	if u.observer != nil {
		if err := u.observer.BeforeEnqueue(u.ctx, position); err != nil {
			return u.recordCollectionFailure(first, last.SourceSeq, "enqueue_barrier", agentlogqueue.WithFailure(err, "LOG_ENQUEUE_BARRIER_FAILED", "本地日志入队前置观测失败"))
		}
	}
	if err := u.queue.Enqueue(entry); err != nil {
		if !errors.Is(err, agentlogqueue.ErrFull) {
			return u.recordCollectionFailure(first, last.SourceSeq, "enqueue", agentlogqueue.WithFailure(err, "LOG_QUEUE_ENQUEUE_FAILED", "日志批次未确认写入本地队列"))
		}
		return u.enqueueLocalSpoolLimitGap(first, last.SourceSeq)
	}
	if err := recordQueueEvidence(u.queue, agentlogqueue.EvidenceEnqueued, entry); err != nil {
		return u.recordCollectionFailure(first, last.SourceSeq, "enqueue_evidence", agentlogqueue.WithFailure(err, "LOG_QUEUE_ENQUEUE_EVIDENCE_FAILED", "批次已入队，入队证据写入未确认"))
	}
	u.previous[first.SourceEpoch] = sealed.Digest
	u.queued[sealed.Digest] = false
	if u.observer != nil {
		if err := u.observer.AfterEnqueue(u.ctx, position); err != nil {
			return u.recordCollectionFailure(first, last.SourceSeq, "enqueue_observation", agentlogqueue.WithFailure(err, "LOG_ENQUEUE_OBSERVATION_FAILED", "日志批次已入队，入队后置观测失败"))
		}
	}
	u.notify()
	return nil
}

// enqueueLocalSpoolLimitGap 不等待网络腾出容量；独立缺口容量耗尽时失败关闭并继续排空管道。
func (u *logUploader) enqueueLocalSpoolLimitGap(first logstream.Record, lastSeq int64) error {
	u.gapped = true
	err := u.queue.EnqueueGap(agentlogqueue.GapEntry{
		ExecutionID: u.grant.ExecutionID, LeaseID: u.grant.LeaseID, LeaseEpoch: u.grant.LeaseEpoch, EnvelopeDigest: u.grant.EnvelopeDigest,
		Gap: logstream.GapNotice{StreamID: first.StreamID, SourceKind: first.SourceKind, SourceEpoch: first.SourceEpoch, FirstSeq: first.SourceSeq, LastSeq: lastSeq, ReasonCode: "LOCAL_SPOOL_LIMIT", PolicyVersion: first.PolicyVersion, ParserVersion: first.ParserVersion},
	})
	if err != nil {
		return u.recordCollectionFailure(first, lastSeq, "gap_enqueue", agentlogqueue.WithFailure(err, "LOG_GAP_ENQUEUE_FAILED", "日志队列容量不足，缺口写入未确认"))
	}
	u.collectionFailures.Fail(u.ctx, slog.LevelWarn, "log_upload", "log.spool_limit", "日志队列容量不足，缺口已登记待补传",
		time.Now(), append(logPositionFields(first.SourceEpoch, first.SourceSeq, lastSeq), slog.String("error_code", "LOCAL_SPOOL_LIMIT"))...)
	u.notify()
	return nil
}

func (u *logUploader) recordCollectionFailure(first logstream.Record, lastSeq int64, stage string, err error) error {
	u.failed = true
	cause := servicelog.ClassifiedCause(err)
	fields := append(logPositionFields(first.SourceEpoch, first.SourceSeq, lastSeq), slog.String("stage", stage))
	u.collectionFailures.Fail(u.ctx, slog.LevelError, "log_upload", "log.collection_failed", cause.Message,
		time.Now(), append(fields, cause.Fields(err)...)...)
	return err
}

func logPositionFields(epoch, first, last int64) []slog.Attr {
	return []slog.Attr{slog.Int64("source_epoch", epoch), slog.Int64("first_seq", first), slog.Int64("last_seq", last)}
}

func (u *logUploader) flush(ctx context.Context) error {
	u.mu.Lock()
	failed := u.failed
	u.mu.Unlock()
	if failed {
		return servicelog.WithCause(ErrExecutionFailed, "LOG_COLLECTION_STOPPED", "本地日志采集失败，待传条目未全部确认")
	}
	err := replayExecutionLogs(ctx, u.queue, u.protocol, u.bootID, u.grant.ExecutionID, false, func(entry agentlogqueue.Entry) agentlogqueue.EvidenceType {
		u.mu.Lock()
		defer u.mu.Unlock()
		attempted, exists := u.queued[entry.Batch.Digest]
		if !exists {
			return agentlogqueue.EvidenceRecoveryReplayAttempt
		}
		u.queued[entry.Batch.Digest] = true
		if attempted {
			return agentlogqueue.EvidenceRetryAttempt
		}
		return agentlogqueue.EvidenceUploadAttempt
	}, func(entry agentlogqueue.Entry) error {
		u.mu.Lock()
		_, exists := u.queued[entry.Batch.Digest]
		delete(u.queued, entry.Batch.Digest)
		u.mu.Unlock()
		if exists && u.observer != nil {
			if err := u.observer.AfterConfirmation(ctx, queuePosition(entry)); err != nil {
				u.mu.Lock()
				u.failed = true
				u.mu.Unlock()
				return agentlogqueue.WithFailure(err, "LOG_CONFIRMATION_OBSERVATION_FAILED", "批次确认并出队，后置检查失败")
			}
		}
		return nil
	})
	if err == nil {
		u.uploadFailures.Recover(ctx, "log_upload", "log.upload_recovered", "任务日志上传已恢复", time.Now())
		return nil
	}
	var deferred uploadDeferred
	uploadFailed := errors.As(err, &deferred)
	if errors.Is(ctx.Err(), context.Canceled) || ctx.Err() != nil && !uploadFailed {
		return err
	}
	if uploadFailed {
		reason := agentwire.DescribeFailure(err)
		subject := "日志批次"
		if deferred.gap {
			subject = "日志缺口"
		}
		event, message := "log.upload_unconfirmed", subject+"上传未确认，"+reason.Message+"，本地条目保留"
		fields := logPositionFields(deferred.epoch, deferred.firstSeq, deferred.lastSeq)
		if errors.Is(err, agentwire.ErrControlPlaneUnavailable) || errors.Is(err, context.DeadlineExceeded) {
			event, message = "log.upload_retry_scheduled", subject+"上传未确认，"+reason.Message+"，本地条目待重试"
			fields = append(fields, slog.Bool("retryable", true))
			if reason.Code == "OPERATION_TIMEOUT" {
				reason.Code, message = "LOG_UPLOAD_TIMEOUT", subject+"上传超时，本地条目待重试"
			}
		}
		u.uploadFailures.Fail(ctx, slog.LevelWarn, "log_upload", event, message, time.Now(), append(fields, reason.Fields()...)...)
	} else {
		cause := servicelog.Diagnose(err, servicelog.Cause{Code: "LOG_QUEUE_REPLAY_INCOMPLETE", Message: "本地队列待传条目核验失败"})
		u.uploadFailures.Fail(ctx, slog.LevelError, "log_upload", "log.queue_operation_failed", cause.Message,
			time.Now(), cause.Fields(err)...)
	}
	return err
}

type uploadDeferred struct {
	error
	epoch, firstSeq, lastSeq int64
	gap                      bool
}

func (failure uploadDeferred) Unwrap() error { return failure.error }

func queuePosition(entry agentlogqueue.Entry) LogQueuePosition {
	return LogQueuePosition{
		StreamID:    entry.Batch.StreamID,
		SourceEpoch: entry.Batch.SourceEpoch,
		FirstSeq:    entry.Batch.FirstSeq,
		LastSeq:     entry.Batch.LastSeq,
		BatchDigest: entry.Batch.Digest,
	}
}

// 本地入队与证据发布共享短锁。网络发送只占对应 execution 的位置，其他执行可独立确认。
var queuedLogPublishMu sync.Mutex

type logQueueOwner struct {
	queue       *agentlogqueue.Queue
	executionID string
}

var queuedLogOwners = make(map[logQueueOwner]int)
var queuedLogReplays = make(map[logQueueOwner]chan struct{})

// ReplayPendingLogs 有界并行补传脱离活动发送器的执行。单个执行失败时保留其尾部并继续其他执行。
func ReplayPendingLogs(ctx context.Context, queue *agentlogqueue.Queue, protocol Protocol, bootID string) error {
	executions, err := queue.PendingExecutions()
	if err != nil {
		return agentlogqueue.WithFailure(err, "LOG_QUEUE_SCAN_FAILED", "后台补传无法核验本地待传执行")
	}
	evidenceType := func(agentlogqueue.Entry) agentlogqueue.EvidenceType {
		return agentlogqueue.EvidenceRecoveryReplayAttempt
	}
	const replayConcurrency = 4
	workers := min(replayConcurrency, len(executions))
	var work sync.WaitGroup
	var failed sync.Once
	var replayErr error
	var next atomic.Int32
	for range workers {
		work.Go(func() {
			for index := int(next.Add(1) - 1); index < len(executions) && ctx.Err() == nil; index = int(next.Add(1) - 1) {
				if err := replayExecutionLogs(ctx, queue, protocol, bootID, executions[index], true, evidenceType, nil); err != nil {
					failed.Do(func() { replayErr = err })
				}
			}
		})
	}
	work.Wait()
	return errors.Join(replayErr, ctx.Err())
}

func replayExecutionLogs(ctx context.Context, queue *agentlogqueue.Queue, protocol Protocol, bootID, executionID string, recovering bool, evidenceType func(agentlogqueue.Entry) agentlogqueue.EvidenceType, confirmed func(agentlogqueue.Entry) error) error {
	ctx = servicelog.With(ctx, slog.String("execution_id", executionID))
	confirmedCount := 0
	if recovering {
		defer func() {
			if confirmedCount > 0 {
				servicelog.Event(ctx, slog.LevelInfo, "log_upload", "log.replay_confirmed", "日志补传确认，条目已出队",
					slog.Int("batch_count", confirmedCount))
			}
		}()
	}
	key := logQueueOwner{queue, executionID}
	var files []agentlogqueue.PendingFile
	var err error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		queuedLogPublishMu.Lock()
		busy := queuedLogReplays[key]
		if recovering && (busy != nil || queuedLogOwners[key] > 0) {
			queuedLogPublishMu.Unlock()
			return nil
		}
		if busy == nil {
			done := make(chan struct{})
			queuedLogReplays[key] = done
			defer func() {
				queuedLogPublishMu.Lock()
				delete(queuedLogReplays, key)
				close(done)
				queuedLogPublishMu.Unlock()
			}()
			files, err = queue.PendingExecutionFiles(executionID)
			queuedLogPublishMu.Unlock()
			break
		}
		queuedLogPublishMu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return agentlogqueue.WithFailure(err, "LOG_QUEUE_EXECUTION_SCAN_FAILED", "无法列出该执行的待确认日志文件")
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		item, err := queue.ReadPendingFile(file)
		if err != nil {
			return agentlogqueue.WithFailure(err, "LOG_QUEUE_ENTRY_READ_FAILED", "无法读取或核验待上传的日志条目")
		}
		if item.Gap != nil {
			gap := item.Gap
			if err := protocol.AppendExecutionLogGap(ctx, agentwire.ExecutionLogGap{BootID: bootID, ExecutionID: gap.ExecutionID, LeaseID: gap.LeaseID, LeaseEpoch: gap.LeaseEpoch, EnvelopeDigest: gap.EnvelopeDigest, Gap: gap.Gap, SentAt: time.Now().UTC()}); err != nil {
				return uploadDeferred{error: err, epoch: gap.Gap.SourceEpoch, firstSeq: gap.Gap.FirstSeq, lastSeq: gap.Gap.LastSeq, gap: true}
			}
			if err := acknowledgeQueuedLog(ctx, queue, item.Token); err != nil {
				return agentlogqueue.WithFailure(err, "LOG_GAP_ACK_REMOVE_FAILED", "控制面已确认日志缺口，本地条目未能移除")
			}
			confirmedCount++
			continue
		}
		entry := item.Entry
		if err := recordQueueEvidence(queue, evidenceType(*entry), *entry); err != nil {
			return agentlogqueue.WithFailure(err, "LOG_UPLOAD_ATTEMPT_EVIDENCE_FAILED", "日志上传尝试未能登记本地证据，批次尚未发送")
		}
		if err := protocol.AppendExecutionLog(ctx, agentwire.ExecutionLogBatch{BootID: bootID, ExecutionID: entry.ExecutionID, LeaseID: entry.LeaseID, LeaseEpoch: entry.LeaseEpoch, EnvelopeDigest: entry.EnvelopeDigest, Batch: entry.Batch, SentAt: time.Now().UTC()}); err != nil {
			if evidenceErr := recordQueueEvidence(queue, agentlogqueue.EvidenceUploadFailed, *entry); evidenceErr != nil {
				return agentlogqueue.WithFailure(evidenceErr, "LOG_UPLOAD_FAILURE_EVIDENCE_FAILED", "控制面未确认该日志批次，上传失败事实也未确认登记")
			}
			return uploadDeferred{error: err, epoch: entry.Batch.SourceEpoch, firstSeq: entry.Batch.FirstSeq, lastSeq: entry.Batch.LastSeq}
		}
		if err := recordQueueEvidence(queue, agentlogqueue.EvidenceControlPlaneConfirmed, *entry); err != nil {
			return agentlogqueue.WithFailure(err, "LOG_UPLOAD_ACK_EVIDENCE_FAILED", "控制面已确认日志批次，本地回执证据未确认登记")
		}
		if err := acknowledgeQueuedLog(ctx, queue, item.Token); err != nil {
			return agentlogqueue.WithFailure(err, "LOG_BATCH_ACK_REMOVE_FAILED", "控制面已确认日志批次，本地条目未能移除")
		}
		confirmedCount++
		servicelog.Event(ctx, slog.LevelDebug, "log_upload", "log.batch_confirmed", "日志批次确认并出队",
			slog.Int64("lease_epoch", entry.LeaseEpoch), slog.Int64("source_epoch", entry.Batch.SourceEpoch),
			slog.Int64("first_seq", entry.Batch.FirstSeq), slog.Int64("last_seq", entry.Batch.LastSeq))
		if confirmed != nil {
			if err := confirmed(*entry); err != nil {
				return err
			}
		}

	}
	return nil
}

// 已取得有效回执时，短暂的本地删除争用只重试删除，保留同一回执与队列顺序。
func acknowledgeQueuedLog(ctx context.Context, queue *agentlogqueue.Queue, token string) error {
	err := queue.Acknowledge(token)
	for _, delay := range []time.Duration{25 * time.Millisecond, 100 * time.Millisecond} {
		var pathErr *fs.PathError
		if !errors.As(err, &pathErr) || pathErr.Op != "remove" {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		err = queue.Acknowledge(token)
	}
	return err
}

func recordQueueEvidence(queue *agentlogqueue.Queue, evidenceType agentlogqueue.EvidenceType, entry agentlogqueue.Entry) error {
	return queue.RecordEvidence(agentlogqueue.Evidence{
		Type: evidenceType, StreamID: entry.Batch.StreamID, SourceEpoch: entry.Batch.SourceEpoch, FirstSeq: entry.Batch.FirstSeq,
		LastSeq: entry.Batch.LastSeq, BatchDigest: entry.Batch.Digest, OccurredAt: time.Now().UTC(),
	})
}
