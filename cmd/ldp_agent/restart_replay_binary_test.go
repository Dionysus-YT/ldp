package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"ldp/internal/agent/agentlogqueue"
	"ldp/internal/agent/agentwire"
	"ldp/internal/agent/config"
	"ldp/internal/logstream"
	"ldp/internal/logstream/logstreamtest"
)

func Test常规Agent二进制重启后补传普通批次与本地队列缺口(t *testing.T) {
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		t.Skip("该受控常规二进制验证仅覆盖 Windows x86_64")
	}

	工作目录 := t.TempDir()
	Agent二进制 := 构建受控常规Agent二进制(t, 工作目录)
	运行时 := agentwire.RuntimeConfiguration{
		Platform:     "WINDOWS_AMD64",
		ToolHome:     filepath.Join(工作目录, "tool-home"),
		JavaPath:     Agent二进制,
		AllowedRoots: []string{filepath.Join(工作目录, "allowed-output")},
		Revision:     1,
	}
	for _, 目录 := range []string{运行时.ToolHome, 运行时.AllowedRoots[0], filepath.Join(工作目录, "hadoop-home"), filepath.Join(工作目录, "program-data")} {
		if err := os.MkdirAll(目录, 0o700); err != nil {
			t.Fatalf("创建受控本地目录失败: %v", err)
		}
	}

	服务端 := 新受控重启补传服务端(t, 运行时)
	服务 := httptest.NewServer(http.HandlerFunc(服务端.处理请求))
	t.Cleanup(服务.Close)
	身份目录 := filepath.Join(工作目录, "agent-security")
	状态, err := agentwire.OpenStateStore(身份目录)
	if err != nil {
		t.Fatalf("打开受控 Agent 身份状态失败: %v", err)
	}
	if err := 状态.PrepareEnrollment(agentwire.EnrollmentConfig{ServerURL: 服务.URL}); err != nil {
		t.Fatalf("准备受控 Agent 关联状态失败: %v", err)
	}
	队列目录, err := 状态.LogQueueDirectory()
	if err != nil {
		t.Fatalf("取得受控日志队列目录失败: %v", err)
	}
	队列, err := agentlogqueue.Open(队列目录, agentlogqueue.DefaultMaxBytes)
	if err != nil {
		t.Fatalf("打开受控日志队列失败: %v", err)
	}
	普通批次 := 受控重启补传普通批次(t)
	缺口 := 受控重启补传缺口()
	if err := 队列.Enqueue(普通批次); err != nil {
		t.Fatalf("持久化受控普通批次失败: %v", err)
	}
	if err := 队列.EnqueueGap(缺口); err != nil {
		t.Fatalf("持久化受控本地队列缺口失败: %v", err)
	}
	// 模拟升级前已写满的单文件账本，常规 Agent 必须先释放证据空间再恢复原批次。
	if err := 队列.RecordEvidence(agentlogqueue.Evidence{
		Type: agentlogqueue.EvidenceEnqueued, StreamID: 普通批次.Batch.StreamID,
		SourceEpoch: 普通批次.Batch.SourceEpoch, FirstSeq: 普通批次.Batch.FirstSeq, LastSeq: 普通批次.Batch.LastSeq,
		BatchDigest: 普通批次.Batch.Digest, OccurredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	旧账本 := filepath.Join(队列目录, "queue-evidence.jsonl")
	证据行, err := os.ReadFile(旧账本)
	if err != nil || len(证据行) == 0 {
		t.Fatal("无法读取受控旧账本", err)
	}
	if err := os.WriteFile(旧账本, bytes.Repeat(证据行, int(agentlogqueue.DefaultEvidenceMaxBytes)/len(证据行)), 0o600); err != nil {
		t.Fatal(err)
	}
	断言受控队列条目(t, 队列, 2, "初始受控队列条目未准备完成")

	环境 := 受控Agent运行环境(身份目录, 工作目录)
	服务端.设置阶段(重启补传暂时不可达)
	首次进程 := 启动受控常规Agent二进制(t, Agent二进制, 环境)
	等待受控信号(t, 服务端.不可达已观测, "日志不可达期间未同时观察到重试、心跳和新执行领取", 首次进程)
	停止受控Agent二进制(首次进程)
	断言受控队列条目(t, 队列, 2, "停止首次 Agent 后待确认条目未保留")

	服务端.设置阶段(重启补传确认)
	二次进程 := 启动受控常规Agent二进制(t, Agent二进制, 环境)
	等待受控信号(t, 服务端.确认已完成, "重启后的常规 Agent 未完成队列补传", 二次进程)
	等待受控队列文件删除(t, 队列目录, 二次进程)
	日志路径 := filepath.Join(工作目录, "logs", "ldp_agent.log")
	日志期限 := time.Now().Add(5 * time.Second)
	for {
		内容, err := os.ReadFile(日志路径)
		if err == nil && bytes.Contains(内容, []byte("event=log.replay_confirmed")) {
			if !bytes.Contains(内容, []byte("event=agent.heartbeat_confirmed")) ||
				bytes.Contains(内容, []byte("synthetic-enrollment-material-for-agent-binary-replay")) {
				t.Fatal("Agent 运行日志缺少心跳确认或包含合成关联材料")
			}
			break
		}
		if time.Now().After(日志期限) {
			t.Fatal("Agent 独立运行日志未记录补传确认", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	停止受控Agent二进制(二次进程)
	if 上一段, err := os.Stat(filepath.Join(队列目录, "queue-evidence.previous.jsonl")); err != nil || 上一段.Size() < agentlogqueue.DefaultEvidenceMaxBytes-int64(len(证据行)) {
		t.Fatal("常规 Agent 未保留旧账本段", err)
	}

	if 顺序 := 服务端.确认顺序(); strings.Join(顺序, ",") != "LOG:1,GAP:2" {
		t.Fatalf("重启补传没有保持同源顺序: %v", 顺序)
	}
	if 路径 := 服务端.意外路径(); len(路径) != 0 {
		t.Fatalf("受控常规 Agent 访问了范围外协议路径: %v", 路径)
	}
}

type 重启补传阶段 string

const (
	重启补传暂时不可达 重启补传阶段 = "UNAVAILABLE"
	重启补传确认    重启补传阶段 = "ACCEPT"
)

type 受控重启补传服务端 struct {
	t       *testing.T
	运行时     agentwire.RuntimeConfiguration
	mu      sync.Mutex
	阶段      重启补传阶段
	账本      *logstreamtest.BatchLedger
	顺序      []string
	意外请求路径  []string
	不可达请求数  int
	不可达期间领取 bool
	心跳数     int
	不可达已观测  chan struct{}
	确认已完成   chan struct{}
	不可达通知一次 sync.Once
	确认通知一次  sync.Once
}

func 新受控重启补传服务端(t *testing.T, 运行时 agentwire.RuntimeConfiguration) *受控重启补传服务端 {
	运行时.Digest = 运行时.ContentDigest()
	t.Helper()
	return &受控重启补传服务端{
		t: t, 运行时: 运行时, 阶段: 重启补传暂时不可达, 账本: logstreamtest.NewBatchLedger(),
		不可达已观测: make(chan struct{}), 确认已完成: make(chan struct{}),
	}
}

func (服务端 *受控重启补传服务端) 处理请求(writer http.ResponseWriter, request *http.Request) {
	switch request.URL.Path {
	case "/agent/v2/admissions:apply":
		服务端.处理关联(writer, request)
	case "/agent/v2/runtime-configuration:sync":
		http.NotFound(writer, request)
	case "/agent/v2/heartbeats":
		服务端.处理心跳(writer, request)
	case "/agent/v2/data-source-connection-tests:claim-next", "/agent/v2/prechecks:claim-next", "/agent/v2/executions:claim-next":
		if !受控认证请求(request) {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		if request.URL.Path == "/agent/v2/executions:claim-next" {
			服务端.mu.Lock()
			if 服务端.阶段 == 重启补传暂时不可达 && 服务端.不可达请求数 > 0 {
				服务端.不可达期间领取 = true
				服务端.观察不可达阶段Locked()
			}
			服务端.mu.Unlock()
		}
		writer.WriteHeader(http.StatusNoContent)
	case "/agent/v2/executions/binary-replay-execution:logs:append":
		服务端.处理普通日志(writer, request)
	case "/agent/v2/executions/binary-replay-execution:logs:gap":
		服务端.处理日志缺口(writer, request)
	default:
		服务端.mu.Lock()
		服务端.意外请求路径 = append(服务端.意外请求路径, request.URL.Path)
		服务端.mu.Unlock()
		writer.WriteHeader(http.StatusNotFound)
	}
}

func (服务端 *受控重启补传服务端) 处理关联(writer http.ResponseWriter, request *http.Request) {
	var 关联 struct {
		AgentID         string `json:"agentId"`
		NodeID          string `json:"nodeId"`
		ProtocolVersion string `json:"protocolVersion"`
	}
	if request.Method != http.MethodPost || json.NewDecoder(request.Body).Decode(&关联) != nil || 关联.AgentID == "" || 关联.NodeID != "" || 关联.ProtocolVersion != agentwire.Version {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	写入重启补传协议响应(服务端.t, writer, "ENROLLED", map[string]any{
		"agentId": 关联.AgentID, "nodeId": "restart-replay-node", "protocolVersion": agentwire.Version,
		"replayed": false, "runtimeConfiguration": 服务端.运行时,
	})
}

func (服务端 *受控重启补传服务端) 处理心跳(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost || !受控认证请求(request) {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	服务端.mu.Lock()
	服务端.心跳数++
	服务端.观察不可达阶段Locked()
	服务端.mu.Unlock()
	写入重启补传协议响应(服务端.t, writer, "ACCEPTED", map[string]any{
		"factsRevision": 1, "environmentStatus": "NOT_CHECKED",
	})
}

func (服务端 *受控重启补传服务端) 观察不可达阶段Locked() {
	if 服务端.阶段 == 重启补传暂时不可达 && 服务端.不可达请求数 >= 2 && 服务端.心跳数 >= 2 && 服务端.不可达期间领取 {
		服务端.不可达通知一次.Do(func() { close(服务端.不可达已观测) })
	}
}

func (服务端 *受控重启补传服务端) 处理普通日志(writer http.ResponseWriter, request *http.Request) {
	var 上传 struct {
		PayloadType string `json:"payloadType"`
		Payload     struct {
			LeaseID        string          `json:"leaseId"`
			LeaseEpoch     int64           `json:"leaseEpoch"`
			EnvelopeDigest string          `json:"envelopeDigest"`
			Batch          logstream.Batch `json:"batch"`
		} `json:"payload"`
	}
	if request.Method != http.MethodPost || !受控认证请求(request) || json.NewDecoder(request.Body).Decode(&上传) != nil || 上传.PayloadType != "EXECUTION_APPEND_LOG" || 上传.Payload.LeaseID != "binary-replay-lease" || 上传.Payload.LeaseEpoch != 1 || 上传.Payload.EnvelopeDigest != strings.Repeat("b", 64) {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	服务端.mu.Lock()
	阶段 := 服务端.阶段
	if 阶段 == 重启补传暂时不可达 {
		服务端.不可达请求数++
		服务端.观察不可达阶段Locked()
		服务端.mu.Unlock()
		writer.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	结果, err := 服务端.账本.Accept(上传.Payload.Batch)
	if err == nil && 结果.Decision == logstream.BatchAccepted {
		服务端.顺序 = append(服务端.顺序, "LOG:"+"1")
	}
	服务端.mu.Unlock()
	if err != nil || (结果.Decision != logstream.BatchAccepted && 结果.Decision != logstream.BatchDuplicate) {
		writer.WriteHeader(http.StatusConflict)
		return
	}
	写入重启补传协议响应(服务端.t, writer, "EXECUTION_LOG_ACCEPTED", map[string]any{
		"decision": 结果.Decision, "expectedSequence": 结果.ExpectedSeq, "streamId": 上传.Payload.Batch.StreamID,
		"sourceEpoch": 上传.Payload.Batch.SourceEpoch, "firstSequence": 上传.Payload.Batch.FirstSeq, "lastSequence": 上传.Payload.Batch.LastSeq,
		"batchDigest": 上传.Payload.Batch.Digest,
	})
}

func (服务端 *受控重启补传服务端) 处理日志缺口(writer http.ResponseWriter, request *http.Request) {
	var 上传 struct {
		PayloadType string `json:"payloadType"`
		Payload     struct {
			LeaseID        string              `json:"leaseId"`
			LeaseEpoch     int64               `json:"leaseEpoch"`
			EnvelopeDigest string              `json:"envelopeDigest"`
			Gap            logstream.GapNotice `json:"gap"`
		} `json:"payload"`
	}
	if request.Method != http.MethodPost || !受控认证请求(request) || json.NewDecoder(request.Body).Decode(&上传) != nil || 上传.PayloadType != "EXECUTION_APPEND_LOG_GAP" || 上传.Payload.LeaseID != "binary-replay-lease" || 上传.Payload.LeaseEpoch != 1 || 上传.Payload.EnvelopeDigest != strings.Repeat("b", 64) || 上传.Payload.Gap.ReasonCode != "LOCAL_SPOOL_LIMIT" {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	缺口摘要, err := logstream.GapDigest(上传.Payload.Gap)
	if err != nil {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	服务端.mu.Lock()
	阶段 := 服务端.阶段
	if 阶段 == 重启补传暂时不可达 {
		服务端.mu.Unlock()
		writer.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	结果, err := 服务端.账本.AcceptGap(上传.Payload.Gap)
	if err == nil && 结果.Decision == logstream.BatchAccepted {
		服务端.顺序 = append(服务端.顺序, "GAP:"+"2")
	}
	顺序已完整 := strings.Join(服务端.顺序, ",") == "LOG:1,GAP:2"
	服务端.mu.Unlock()
	if err != nil || (结果.Decision != logstream.BatchAccepted && 结果.Decision != logstream.BatchDuplicate) {
		writer.WriteHeader(http.StatusConflict)
		return
	}
	写入重启补传协议响应(服务端.t, writer, "EXECUTION_LOG_GAP_ACCEPTED", map[string]any{
		"decision": 结果.Decision, "expectedSequence": 结果.ExpectedSeq, "streamId": 上传.Payload.Gap.StreamID,
		"sourceEpoch": 上传.Payload.Gap.SourceEpoch, "firstSequence": 上传.Payload.Gap.FirstSeq, "lastSequence": 上传.Payload.Gap.LastSeq,
		"gapDigest": 缺口摘要,
	})
	if 顺序已完整 {
		服务端.确认通知一次.Do(func() { close(服务端.确认已完成) })
	}
}

func (服务端 *受控重启补传服务端) 设置阶段(阶段 重启补传阶段) {
	服务端.mu.Lock()
	defer 服务端.mu.Unlock()
	服务端.阶段 = 阶段
}

func (服务端 *受控重启补传服务端) 确认顺序() []string {
	服务端.mu.Lock()
	defer 服务端.mu.Unlock()
	return append([]string(nil), 服务端.顺序...)
}

func (服务端 *受控重启补传服务端) 意外路径() []string {
	服务端.mu.Lock()
	defer 服务端.mu.Unlock()
	return append([]string(nil), 服务端.意外请求路径...)
}

func 构建受控常规Agent二进制(t *testing.T, 工作目录 string) string {
	t.Helper()
	仓库根目录, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("解析仓库目录失败: %v", err)
	}
	二进制 := filepath.Join(工作目录, "ldp_agent.exe")
	Go命令 := filepath.Join(runtime.GOROOT(), "bin", "go.exe")
	命令 := exec.Command(Go命令, "build", "-o", 二进制, "./cmd/ldp_agent")
	命令.Dir = 仓库根目录
	if 输出, err := 命令.CombinedOutput(); err != nil {
		t.Fatalf("构建常规 Agent 二进制失败: %v: %s", err, strings.TrimSpace(string(输出)))
	}
	return 二进制
}

func 受控Agent运行环境(身份目录, 工作目录 string) []string {
	覆盖 := map[string]string{
		config.AgentStateDirectoryEnvironmentVariable:    身份目录,
		config.AgentHeartbeatIntervalEnvironmentVariable: "5s",
		"HADOOP_HOME": filepath.Join(工作目录, "hadoop-home"),
		"ProgramData": filepath.Join(工作目录, "program-data"),
	}
	环境 := make([]string, 0, len(os.Environ())+len(覆盖))
	for _, 项 := range os.Environ() {
		名称, _, 找到 := strings.Cut(项, "=")
		if 找到 {
			if _, 已覆盖 := 覆盖[名称]; 已覆盖 {
				continue
			}
		}
		环境 = append(环境, 项)
	}
	for 名称, 值 := range 覆盖 {
		环境 = append(环境, 名称+"="+值)
	}
	return 环境
}

type 受控Agent二进制进程 struct {
	取消   context.CancelFunc
	命令   *exec.Cmd
	标准输出 bytes.Buffer
	标准错误 bytes.Buffer
	停止一次 sync.Once
}

func 启动受控常规Agent二进制(t *testing.T, 二进制 string, 环境 []string) *受控Agent二进制进程 {
	t.Helper()
	上下文, 取消 := context.WithCancel(context.Background())
	进程 := exec.CommandContext(上下文, 二进制)
	进程.Env = 环境
	受控进程 := &受控Agent二进制进程{取消: 取消, 命令: 进程}
	进程.Stdout = &受控进程.标准输出
	进程.Stderr = &受控进程.标准错误
	if err := 进程.Start(); err != nil {
		取消()
		t.Fatalf("启动受控常规 Agent 二进制失败: %v", err)
	}
	t.Cleanup(func() { 停止受控Agent二进制(受控进程) })
	return 受控进程
}

func 停止受控Agent二进制(进程 *受控Agent二进制进程) {
	if 进程 == nil {
		return
	}
	进程.停止一次.Do(func() {
		进程.取消()
		_ = 进程.命令.Wait()
	})
}

func 等待受控信号(t *testing.T, 信号 <-chan struct{}, 未达错误 string, 进程 *受控Agent二进制进程) {
	t.Helper()
	select {
	case <-信号:
	case <-time.After(12 * time.Second):
		t.Fatalf("%s；Agent 安全诊断：%s", 未达错误, 受控Agent安全诊断(进程))
	}
}

func 受控Agent安全诊断(进程 *受控Agent二进制进程) string {
	if 进程 == nil {
		return "进程不可用"
	}
	输出 := strings.TrimSpace(进程.标准输出.String() + " " + 进程.标准错误.String())
	if 输出 == "" {
		return "没有标准输出或标准错误"
	}
	if len(输出) > 2048 {
		return 输出[:2048]
	}
	return 输出
}

func 断言受控队列条目(t *testing.T, 队列 *agentlogqueue.Queue, 期望数量 int, 失败说明 string) {
	t.Helper()
	条目, err := 队列.PendingItems()
	if err != nil || len(条目) != 期望数量 {
		t.Fatalf("%s: 实际=%d 期望=%d err=%v", 失败说明, len(条目), 期望数量, err)
	}
}

// 成品正在删除时只观察文件名，避免 Windows 测试观察端打开正文阻止 Agent 删除。
func 等待受控队列文件删除(t *testing.T, 队列目录 string, 进程 *受控Agent二进制进程) {
	t.Helper()
	截止 := time.NewTimer(5 * time.Second)
	defer 截止.Stop()
	计时器 := time.NewTicker(25 * time.Millisecond)
	defer 计时器.Stop()
	最后数量 := -1
	var 最后错误 error
	for {
		文件, err := os.ReadDir(队列目录)
		最后数量, 最后错误 = 0, err
		for _, 项 := range 文件 {
			if strings.HasSuffix(项.Name(), ".json") || strings.HasSuffix(项.Name(), ".gap") {
				最后数量++
			}
		}
		if err == nil && 最后数量 == 0 {
			return
		}
		select {
		case <-截止.C:
			t.Fatalf("服务端确认后本地仍有待传文件: 数量=%d err=%v 安全诊断=%s", 最后数量, 最后错误, 受控Agent安全诊断(进程))
		case <-计时器.C:
		}
	}
}

func 受控重启补传普通批次(t *testing.T) agentlogqueue.Entry {
	t.Helper()
	记录 := logstream.Record{
		StreamID: "binary-replay-execution", SourceKind: logstream.SourceStdout, SourceEpoch: 1, SourceSeq: 1,
		Kind: logstream.RecordLog, Message: "已脱敏合成重启补传日志", PolicyVersion: "binary-replay-v1", ParserVersion: "binary-replay-v1", ReceivedAt: time.Now().UTC(),
	}
	批次, err := logstream.SealBatch(logstream.Batch{
		StreamID: 记录.StreamID, SourceEpoch: 记录.SourceEpoch, FirstSeq: 1, LastSeq: 1, PolicyVersion: 记录.PolicyVersion, Records: []logstream.Record{记录},
	})
	if err != nil {
		t.Fatalf("密封受控普通批次失败: %v", err)
	}
	return agentlogqueue.Entry{
		ExecutionID: "binary-replay-execution", LeaseID: "binary-replay-lease", LeaseEpoch: 1, EnvelopeDigest: strings.Repeat("b", 64), Batch: 批次,
	}
}

func 受控重启补传缺口() agentlogqueue.GapEntry {
	return agentlogqueue.GapEntry{
		ExecutionID: "binary-replay-execution", LeaseID: "binary-replay-lease", LeaseEpoch: 1, EnvelopeDigest: strings.Repeat("b", 64),
		Gap: logstream.GapNotice{
			StreamID: "binary-replay-execution", SourceKind: logstream.SourceStdout, SourceEpoch: 1, FirstSeq: 2, LastSeq: 2,
			ReasonCode: "LOCAL_SPOOL_LIMIT", PolicyVersion: "binary-replay-v1", ParserVersion: "binary-replay-v1",
		},
	}
}

func 受控认证请求(request *http.Request) bool {
	return strings.HasPrefix(request.Header.Get("Authorization"), "Bearer ")
}

func 写入重启补传协议响应(t *testing.T, writer http.ResponseWriter, 状态 string, 载荷 map[string]any) {
	t.Helper()
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(writer).Encode(map[string]any{
		"requestId": "controlled-restart-replay", "serverTime": time.Now().UTC().Format(time.RFC3339Nano), "status": 状态, "payload": 载荷,
	}); err != nil {
		t.Errorf("写入受控协议响应失败: %v", err)
	}
}
