package agentexecution

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ldp/internal/agent/agentlogqueue"
	"ldp/internal/agent/agentwire"
	"ldp/internal/logstream"
)

func Test旧账本写满后可后台补传(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	queue, err := agentlogqueue.Open(root, agentlogqueue.DefaultMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	protocol := &queueTestProtocol{}
	uploader := newLogUploader(ctx, protocol, "boot-test", queueTestGrant(), queue, nil)
	if err := uploader.append(queueTestRecord()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "queue-evidence.jsonl")
	row, err := os.ReadFile(path)
	if err != nil || len(row) == 0 {
		t.Fatal("无法读取旧账本行", err)
	}
	full := bytes.Repeat(row, int(agentlogqueue.DefaultEvidenceMaxBytes)/len(row))
	if err := os.WriteFile(path, full, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := agentlogqueue.Open(root, agentlogqueue.DefaultMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := ReplayPendingLogs(ctx, reopened, protocol, "boot-restarted"); err != nil {
		t.Fatal(err)
	}
	worker := Worker{TaskType: "OBDUMPER_EXPORT",
		Protocol: protocol, Clock: time.Now, BootID: "boot-restarted",
		Runtime: Runtime{
			TargetPlatform: testNativePlatform(root), JavaPath: filepath.Join(root, "java.exe"),
			ToolHome: root, WorkspaceRoot: root, SharedLogQueue: reopened,
			Environment: []string{"SYNTHETIC=1"}, AllowedRoots: []string{root},
		},
	}
	if _, found, err := worker.RunNext(ctx); err != nil || found || !protocol.claimedAfterReplay {
		t.Fatalf("旧队列恢复后未领取: found=%t err=%v", found, err)
	}
	if pending, err := reopened.PendingFiles(); err != nil || len(pending) != 0 {
		t.Fatalf("确认后仍有待传条目: %d, err=%v", len(pending), err)
	}
}

func Test本地队列无法恢复时仍拒绝领取(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "corrupt.json"), []byte("synthetic-invalid-queue-entry"), 0o600); err != nil {
		t.Fatal(err)
	}
	queue, err := agentlogqueue.Open(root, agentlogqueue.DefaultMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	protocol := &queueTestProtocol{}
	worker := Worker{TaskType: "OBDUMPER_EXPORT",
		Protocol: protocol, Clock: time.Now, BootID: "boot-test",
		Runtime: Runtime{TargetPlatform: testNativePlatform(root), JavaPath: filepath.Join(root, "java.exe"),
			ToolHome: root, WorkspaceRoot: root, SharedLogQueue: queue, Environment: []string{"SYNTHETIC=1"}, AllowedRoots: []string{root}},
	}
	if _, found, err := worker.RunNext(context.Background()); found || !errors.Is(err, ErrExecutionRejected) || protocol.claims != 0 {
		t.Fatalf("损坏本地队列仍允许领取: found=%t claims=%d err=%v", found, protocol.claims, err)
	}
}

func Test合批一次上传并记录三条证据(t *testing.T) {
	queue, err := agentlogqueue.Open(t.TempDir(), agentlogqueue.DefaultMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	protocol := &queueTestProtocol{}
	uploader := newLogUploader(ctx, protocol, "boot-test", queueTestGrant(), queue, nil)
	records := make([]logstream.Record, 128)
	for index := range records {
		records[index] = queueTestRecord()
		records[index].SourceSeq = int64(index + 1)
	}
	if err := uploader.append(records...); err != nil {
		t.Fatal(err)
	}
	if err := uploader.flush(ctx); err != nil {
		t.Fatal(err)
	}
	if len(protocol.batches) != 1 || len(protocol.batches[0].Batch.Records) != len(records) {
		t.Fatal("合批上传未保留全部记录")
	}
	evidence, err := queue.EvidenceSnapshot()
	if err != nil || len(evidence) != 3 {
		t.Fatalf("合批账本记录数=%d, err=%v", len(evidence), err)
	}
	for _, item := range evidence {
		if item.FirstSeq != 1 || item.LastSeq != int64(len(records)) || item.BatchDigest != protocol.batches[0].Batch.Digest {
			t.Fatal("合批账本未覆盖完整来源范围")
		}
	}
}

// TestWorker启动前取消不解析秘密也不启动工具验证领取后的最小取消闭环。
func TestWorker启动前取消不解析秘密也不启动工具(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := time.Date(2026, time.August, 20, 10, 0, 0, 0, time.UTC)
	protocol := &executionWorkerTestProtocol{
		grant: agentwire.ExecutionGrant{
			TaskType: "OBDUMPER_EXPORT", TaskID: "task-cancel-before-start",
			ExecutionID:    "execution-cancel-before-start",
			LeaseID:        "lease-cancel-before-start",
			LeaseEpoch:     1,
			ExpiresAt:      now.Add(time.Minute),
			EnvelopeDigest: strings.Repeat("a", 64),
			Argv:           []string{"--file-path", "/E:/exports/cancel-before-start"},
		},
		control: agentwire.ExecutionControl{
			CancelRequested:       true,
			CancellationRequestID: "cancel-request-before-start",
			CancellationDeadline:  now.Add(30 * time.Second),
		},
	}
	worker := &Worker{TaskType: "OBDUMPER_EXPORT",
		Protocol: protocol,
		Runtime: Runtime{
			TargetPlatform: testNativePlatform(root),
			JavaPath:       filepath.Join(root, "java.exe"),
			ToolHome:       root,
			WorkspaceRoot:  filepath.Join(root, "workspace"),
			Environment:    []string{"PATH=C:\\Windows\\System32"},
			AllowedRoots:   []string{root},
		},
		Clock:  func() time.Time { return now },
		BootID: "boot-cancel-before-start",
	}

	outcome, found, err := worker.RunNext(context.Background())
	if err != nil || !found {
		t.Fatalf("启动前取消结果 = outcome=%#v found=%v err=%v", outcome, found, err)
	}
	if outcome.TaskID != protocol.grant.TaskID || outcome.ExecutionID != protocol.grant.ExecutionID {
		t.Fatalf("启动前取消结果身份不一致: %#v", outcome)
	}
	if protocol.acknowledgements != 1 || protocol.polls != 1 {
		t.Fatalf("取消前协议顺序错误: acknowledgements=%d polls=%d", protocol.acknowledgements, protocol.polls)
	}
	if protocol.secretResolutions != 0 {
		t.Fatalf("启动前取消不应解析数据库秘密: %d", protocol.secretResolutions)
	}
	if len(protocol.events) != 1 || protocol.events[0].EventType != "PROCESS_CANCELLED" || protocol.events[0].EventSeq != 3 {
		t.Fatalf("启动前取消事件错误: %#v", protocol.events)
	}
	evidence := protocol.events[0].Evidence
	if evidence["noProcess"] != true || evidence["treeObserved"] != true || evidence["terminationCode"] != "NOT_STARTED" {
		t.Fatalf("启动前取消证据不完整: %#v", evidence)
	}
}

func Test日志上传器在入队前后只暴露安全位置(t *testing.T) {
	t.Parallel()
	queue, err := agentlogqueue.Open(t.TempDir(), agentlogqueue.DefaultMaxBytes)
	if err != nil {
		t.Fatalf("打开队列失败: %v", err)
	}
	protocol := &queueTestProtocol{}
	var observed []LogQueuePosition
	observer := queueTestObserver{
		before: func(_ context.Context, position LogQueuePosition) error {
			if entries, _, err := queue.Pending(); err != nil || len(entries) != 0 {
				t.Fatalf("入队前不应存在待确认批次: entries=%d err=%v", len(entries), err)
			}
			observed = append(observed, position)
			return nil
		},
		after: func(_ context.Context, position LogQueuePosition) error {
			entries, _, err := queue.Pending()
			if err != nil || len(entries) != 1 {
				t.Fatalf("入队后必须先持久化待确认批次: entries=%d err=%v", len(entries), err)
			}
			observed = append(observed, position)
			return nil
		},
		confirmed: func(_ context.Context, position LogQueuePosition) error {
			if entries, _, err := queue.Pending(); err != nil || len(entries) != 0 {
				t.Fatalf("确认后不应保留待确认批次: entries=%d err=%v", len(entries), err)
			}
			observed = append(observed, position)
			return nil
		},
	}
	uploader := newLogUploader(context.Background(), protocol, "boot-test", queueTestGrant(), queue, observer)
	if err := uploader.append(queueTestRecord()); err != nil {
		t.Fatalf("追加日志失败: %v", err)
	}
	// 采集与网络发送已解耦，显式驱动一次发送以验证既有回执与重放负例。
	_ = uploader.flush(context.Background())
	if len(observed) != 3 {
		t.Fatalf("观测次数错误: got %d want 3", len(observed))
	}
	for _, position := range observed {
		if position.StreamID != "stream-test" || position.SourceEpoch != 1 || position.FirstSeq != 1 || position.LastSeq != 1 || len(position.BatchDigest) != 64 {
			t.Fatalf("观测位置不完整或不安全: %+v", position)
		}
	}
	if len(protocol.batches) != 1 {
		t.Fatalf("服务端确认批次数错误: got %d want 1", len(protocol.batches))
	}
	if entries, _, err := queue.Pending(); err != nil || len(entries) != 0 {
		t.Fatalf("确认后队列必须清空: entries=%d err=%v", len(entries), err)
	}
}

func Test日志上传器在入队后屏障失败时保留待确认批次(t *testing.T) {
	t.Parallel()
	queue, err := agentlogqueue.Open(t.TempDir(), agentlogqueue.DefaultMaxBytes)
	if err != nil {
		t.Fatalf("打开队列失败: %v", err)
	}
	protocol := &queueTestProtocol{}
	observer := queueTestObserver{after: func(context.Context, LogQueuePosition) error {
		return errors.New("演练屏障停止回传")
	}}
	uploader := newLogUploader(context.Background(), protocol, "boot-test", queueTestGrant(), queue, observer)
	if err := uploader.append(queueTestRecord()); err == nil {
		t.Fatal("入队后屏障失败必须返回错误")
	}
	entries, _, err := queue.Pending()
	if err != nil || len(entries) != 1 {
		t.Fatalf("入队后的失败不能删除待确认批次: entries=%d err=%v", len(entries), err)
	}
	if len(protocol.batches) != 0 {
		t.Fatalf("屏障未释放前不能发起服务端回传: got %d", len(protocol.batches))
	}
}

func Test日志上传器记录失败重试和确认且不删除待确认批次(t *testing.T) {
	t.Parallel()
	queue, err := agentlogqueue.Open(t.TempDir(), agentlogqueue.DefaultMaxBytes)
	if err != nil {
		t.Fatalf("打开队列失败: %v", err)
	}
	protocol := &queueTestProtocol{appendErrors: []error{errors.New("合成服务端暂不可达")}}
	uploader := newLogUploader(context.Background(), protocol, "boot-test", queueTestGrant(), queue, nil)
	if err := uploader.append(queueTestRecord()); err != nil {
		t.Fatalf("网络暂不可达不能阻断日志接收: %v", err)
	}
	// 采集与网络发送已解耦，显式驱动一次发送以验证既有回执与重放负例。
	_ = uploader.flush(context.Background())
	entries, _, err := queue.Pending()
	if err != nil || len(entries) != 1 {
		t.Fatalf("上传失败后必须保留待确认批次: entries=%d err=%v", len(entries), err)
	}
	if err := ReplayPendingLogs(context.Background(), queue, protocol, "boot-restarted"); err != nil {
		t.Fatalf("重启补传失败: %v", err)
	}
	entries, _, err = queue.Pending()
	if err != nil || len(entries) != 0 {
		t.Fatalf("服务端确认后队列必须清空: entries=%d err=%v", len(entries), err)
	}
	evidence, err := queue.EvidenceSnapshot()
	if err != nil {
		t.Fatalf("读取队列证据失败: %v", err)
	}
	want := []agentlogqueue.EvidenceType{
		agentlogqueue.EvidenceEnqueued,
		agentlogqueue.EvidenceUploadAttempt,
		agentlogqueue.EvidenceUploadFailed,
		agentlogqueue.EvidenceRecoveryReplayAttempt,
		agentlogqueue.EvidenceControlPlaneConfirmed,
	}
	if len(evidence) != len(want) {
		t.Fatalf("队列证据数量错误: got %d want %d", len(evidence), len(want))
	}
	for index, expected := range want {
		if evidence[index].Type != expected || evidence[index].BatchDigest == "" || evidence[index].StreamID != "stream-test" {
			t.Fatalf("队列证据[%d]错误: %#v", index, evidence[index])
		}
	}
}

func Test日志上传器在连续不可达后保留批次并重放(t *testing.T) {
	t.Parallel()
	queue, err := agentlogqueue.Open(t.TempDir(), agentlogqueue.DefaultMaxBytes)
	if err != nil {
		t.Fatalf("打开队列失败: %v", err)
	}
	protocol := &queueTestProtocol{appendErrors: []error{
		errors.New("第一次合成不可达"), errors.New("第二次合成不可达"), errors.New("第三次合成不可达"),
	}}
	uploader := newLogUploader(context.Background(), protocol, "boot-test", queueTestGrant(), queue, nil)
	if err := uploader.append(queueTestRecord()); err != nil {
		t.Fatalf("首次不可达不能阻断日志接收: %v", err)
	}
	// 采集与网络发送已解耦，显式驱动一次发送以验证既有回执与重放负例。
	_ = uploader.flush(context.Background())
	for attempt := 0; attempt < 2; attempt++ {
		if err := ReplayPendingLogs(context.Background(), queue, protocol, "boot-test"); err == nil {
			t.Fatalf("第 %d 次持续不可达意外确认批次", attempt+2)
		}
		entries, _, pendingErr := queue.Pending()
		if pendingErr != nil || len(entries) != 1 {
			t.Fatalf("第 %d 次不可达后队列不应清空: entries=%d err=%v", attempt+2, len(entries), pendingErr)
		}
	}
	if err := ReplayPendingLogs(context.Background(), queue, protocol, "boot-restarted"); err != nil {
		t.Fatalf("恢复后的重放失败: %v", err)
	}
	entries, _, err := queue.Pending()
	if err != nil || len(entries) != 0 {
		t.Fatalf("恢复确认后队列必须清空: entries=%d err=%v", len(entries), err)
	}
	evidence, err := queue.EvidenceSnapshot()
	if err != nil {
		t.Fatalf("读取连续不可达队列证据失败: %v", err)
	}
	want := []agentlogqueue.EvidenceType{
		agentlogqueue.EvidenceEnqueued,
		agentlogqueue.EvidenceUploadAttempt,
		agentlogqueue.EvidenceUploadFailed,
		agentlogqueue.EvidenceRecoveryReplayAttempt,
		agentlogqueue.EvidenceUploadFailed,
		agentlogqueue.EvidenceRecoveryReplayAttempt,
		agentlogqueue.EvidenceUploadFailed,
		agentlogqueue.EvidenceRecoveryReplayAttempt,
		agentlogqueue.EvidenceControlPlaneConfirmed,
	}
	if len(evidence) != len(want) {
		t.Fatalf("连续不可达队列证据数量错误: got %d want %d", len(evidence), len(want))
	}
	for index, expected := range want {
		if evidence[index].Type != expected || evidence[index].BatchDigest == "" {
			t.Fatalf("连续不可达队列证据[%d]错误: %#v", index, evidence[index])
		}
	}
}

type queueTestObserver struct {
	before    func(context.Context, LogQueuePosition) error
	after     func(context.Context, LogQueuePosition) error
	confirmed func(context.Context, LogQueuePosition) error
}

func (o queueTestObserver) BeforeEnqueue(ctx context.Context, position LogQueuePosition) error {
	if o.before == nil {
		return nil
	}
	return o.before(ctx, position)
}

func (o queueTestObserver) AfterEnqueue(ctx context.Context, position LogQueuePosition) error {
	if o.after == nil {
		return nil
	}
	return o.after(ctx, position)
}

func (o queueTestObserver) AfterConfirmation(ctx context.Context, position LogQueuePosition) error {
	if o.confirmed == nil {
		return nil
	}
	return o.confirmed(ctx, position)
}

type executionWorkerTestProtocol struct {
	grant             agentwire.ExecutionGrant
	control           agentwire.ExecutionControl
	acknowledgements  int
	polls             int
	secretResolutions int
	events            []agentwire.ExecutionEvent
}

func (p *executionWorkerTestProtocol) ClaimNextExecution(context.Context, agentwire.ExecutionClaimNext) (agentwire.ExecutionGrant, bool, error) {
	return p.grant, true, nil
}

func (p *executionWorkerTestProtocol) AcknowledgeExecutionLease(context.Context, agentwire.ExecutionLeaseAcknowledgement) error {
	p.acknowledgements++
	return nil
}

func (p *executionWorkerTestProtocol) RenewExecutionLease(context.Context, agentwire.ExecutionLeaseRenewal) error {
	return nil
}

func (p *executionWorkerTestProtocol) PollExecutionControl(context.Context, agentwire.ExecutionControlPoll) (agentwire.ExecutionControl, error) {
	p.polls++
	return p.control, nil
}

func (p *executionWorkerTestProtocol) ResolveExecutionDatabaseConnection(context.Context, agentwire.ExecutionSecretSlotRequest) (agentwire.DatabaseConnectionSlot, error) {
	p.secretResolutions++
	return agentwire.DatabaseConnectionSlot{}, errors.New("启动前取消不应解析秘密")
}

func (p *executionWorkerTestProtocol) AppendExecutionEvent(_ context.Context, event agentwire.ExecutionEvent) error {
	p.events = append(p.events, event)
	return nil
}

func (p *executionWorkerTestProtocol) AppendExecutionLog(context.Context, agentwire.ExecutionLogBatch) error {
	return nil
}

func (p *executionWorkerTestProtocol) AppendExecutionLogGap(context.Context, agentwire.ExecutionLogGap) error {
	return nil
}

type queueTestProtocol struct {
	batches            []agentwire.ExecutionLogBatch
	appendErrors       []error
	claims             int
	claimedAfterReplay bool
}

func (p *queueTestProtocol) ClaimNextExecution(context.Context, agentwire.ExecutionClaimNext) (agentwire.ExecutionGrant, bool, error) {
	p.claims++
	p.claimedAfterReplay = len(p.batches) == 1
	return agentwire.ExecutionGrant{}, false, nil
}

func (p *queueTestProtocol) AcknowledgeExecutionLease(context.Context, agentwire.ExecutionLeaseAcknowledgement) error {
	return nil
}

func (p *queueTestProtocol) RenewExecutionLease(context.Context, agentwire.ExecutionLeaseRenewal) error {
	return nil
}

func (p *queueTestProtocol) PollExecutionControl(context.Context, agentwire.ExecutionControlPoll) (agentwire.ExecutionControl, error) {
	return agentwire.ExecutionControl{}, nil
}

func (p *queueTestProtocol) ResolveExecutionDatabaseConnection(context.Context, agentwire.ExecutionSecretSlotRequest) (agentwire.DatabaseConnectionSlot, error) {
	return agentwire.DatabaseConnectionSlot{}, nil
}

func (p *queueTestProtocol) AppendExecutionEvent(context.Context, agentwire.ExecutionEvent) error {
	return nil
}

func (p *queueTestProtocol) AppendExecutionLog(_ context.Context, batch agentwire.ExecutionLogBatch) error {
	p.batches = append(p.batches, batch)
	if len(p.appendErrors) != 0 {
		err := p.appendErrors[0]
		p.appendErrors = p.appendErrors[1:]
		return err
	}
	return nil
}

func (p *queueTestProtocol) AppendExecutionLogGap(context.Context, agentwire.ExecutionLogGap) error {
	return nil
}

func queueTestGrant() agentwire.ExecutionGrant {
	return agentwire.ExecutionGrant{
		ExecutionID:    "execution-test",
		LeaseID:        "lease-test",
		LeaseEpoch:     1,
		EnvelopeDigest: strings.Repeat("a", 64),
	}
}

func queueTestRecord() logstream.Record {
	return logstream.Record{
		StreamID:      "stream-test",
		SourceKind:    logstream.SourceStdout,
		SourceEpoch:   1,
		SourceSeq:     1,
		Kind:          logstream.RecordLog,
		Message:       "已脱敏测试记录",
		PolicyVersion: "test-v1",
		ParserVersion: "test-parser-v1",
	}
}
