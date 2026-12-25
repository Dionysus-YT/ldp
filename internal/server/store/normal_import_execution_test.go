package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"ldp/internal/executionbudget"
	"ldp/internal/importdomain"
	"ldp/internal/importfiles"
	"ldp/internal/precheckcontract"
	"ldp/internal/servicelog"
)

func Test普通导入显式领取租约秘密与独立结果闭环(t *testing.T) {
	t.Run("ODP", func(t *testing.T) { testNormalImportExecutionResult(t, true, false) })
	t.Run("OBServer", func(t *testing.T) { testNormalImportExecutionResult(t, true, true) })
}

func Test普通导入日志证据不完整仍可持久化失败结果(t *testing.T) {
	testNormalImportExecutionResult(t, false, false)
}

func normalImportSubmissionFixture(t *testing.T, ctx context.Context, direct, specific bool) (*Store, TaskSubmission, []string, string) {
	t.Helper()
	s, w, c := normalImportFixture(t)
	username := "synthetic_user@synthetic-tenant#synthetic-cluster"
	if direct {
		if _, err := s.db.Exec("UPDATE data_sources SET connection_kind='OBSERVER_DIRECT', cluster_name='' WHERE data_source_id='source-1'"); err != nil {
			t.Fatal(err)
		}
		username = "synthetic_user@synthetic-tenant"
	}
	setTestSchedulingLimit(t, s, 1)
	if specific {
		c.Scope = "SPECIFIC"
		c.Objects = map[string]string{"table": "synthetic"}
		config, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		w.ConfigJSON = string(config)
	}
	node, err := s.GetExecutionNode(ctx, c.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := encodeAgentEnvironmentFacts(AgentEnvironmentFacts{OperatingSystem: "WINDOWS", Architecture: "AMD64", AgentVersion: "synthetic", ObservedAt: testTime, MemoryTotalBytes: 16 * executionbudget.GiB, MemoryAvailableBytes: 16 * executionbudget.GiB, RuntimeConfigurationDigest: ExecutionNodeRuntimeConfigurationDigest(node)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE agents SET facts_json=?,execution_worker_limit=2 WHERE agent_id='agent-1'`, facts); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE execution_nodes SET environment_check_status='PASSED',environment_check_code='TOOL_RUNTIME_READY',environment_check_facts_revision=1 WHERE node_id='node-1'`); err != nil {
		t.Fatal(err)
	}
	draft, err := s.SaveNormalImportDraft(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	create := PrecheckCreate{CheckKind: "NORMAL_IMPORT_PREFLIGHT", PrecheckRun: PrecheckRun{PrecheckID: "normal-run", DraftID: draft.ID, DraftRevision: 1, ConfigFingerprint: draft.ConfigFingerprint, DataSourceID: c.DataSourceID, CredentialID: "credential-1", CredentialRevision: 1, NodeID: c.NodeID, CreatedAt: testTime, ValidUntil: testTime.Add(10 * time.Minute)}, CreatorSubjectID: "subject-1", RequestID: "check-create", IdempotencyKey: "normal-check-key-0001", RequestDigest: strings.Repeat("b", 64)}
	if _, err = s.CreateNormalImportPrecheck(ctx, create); err != nil {
		t.Fatal(err)
	}
	pre, err := s.ClaimPrecheck(ctx, PrecheckClaim{AgentID: "agent-1", NodeID: c.NodeID, PrecheckID: create.PrecheckID, LeaseID: "check-lease", RequestID: "check-claim", RequestDigest: strings.Repeat("c", 64), LeaseTTL: time.Minute, Now: testTime})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AcknowledgePrecheck(ctx, PrecheckAcknowledgement{AgentID: "agent-1", PrecheckID: create.PrecheckID, LeaseID: pre.LeaseID, LeaseEpoch: pre.LeaseEpoch, BindingDigest: pre.Binding.BindingDigest, RequestID: "check-ack", RequestDigest: strings.Repeat("d", 64), Now: testTime}); err != nil {
		t.Fatal(err)
	}
	connection, err := s.ResolvePrecheckDatabaseConnection(ctx, PrecheckSecretResolutionRequest{AgentID: "agent-1", PrecheckID: create.PrecheckID, LeaseID: pre.LeaseID, LeaseEpoch: pre.LeaseEpoch, BindingDigest: pre.Binding.BindingDigest, RequestID: "check-secret", RequestDigest: strings.Repeat("a", 64), Now: testTime})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Destroy()
	if string(connection.Username) != username {
		t.Fatal("普通导入预检查未使用对应的连接身份")
	}
	files := []importfiles.File{{Path: "synthetic.csv", Kind: "DATA", Object: "synthetic", Size: 2, Modified: testTime.UnixNano(), SHA256: strings.Repeat("a", 64)}}
	raw, _ := json.Marshal(files)
	hash := sha256.Sum256(raw)
	manifest := importfiles.Manifest{Files: files, FileCount: 1, TotalBytes: 2, Digest: hex.EncodeToString(hash[:])}
	completion := AgentPrecheckCompletion{AgentID: "agent-1", PrecheckID: create.PrecheckID, LeaseID: pre.LeaseID, LeaseEpoch: pre.LeaseEpoch, BindingDigest: pre.Binding.BindingDigest, RequestID: "check-complete", RequestDigest: strings.Repeat("e", 64), InputManifest: &manifest, Now: testTime.Add(time.Second)}
	for _, check := range precheckcontract.NormalImportChecks(create.CheckKind) {
		completion.Results = append(completion.Results, PrecheckCheckResult{Check: check, Status: "PASSED", EvidenceCode: "SYNTHETIC_OK"})
	}
	if _, err = s.CompleteAgentPrecheck(ctx, completion); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := json.Marshal(NormalImportSnapshot{ConfigVersion: importdomain.ConfigVersion, TaskType: importdomain.TaskType, Config: c, InputManifest: manifest})
	argv := []string{"--host", "127.0.0.1", "--port", "2883", "--user", username, "--database", c.Database, "--no-sys", "--file-path", c.FilePath, "--csv", "--all"}
	if specific {
		argv = append(argv[:len(argv)-1], "--table", "synthetic")
	}
	args, _ := json.Marshal(argv)
	submission := validTaskSubmission("normal-task")
	submission.TaskType = importdomain.TaskType
	submission.PrecheckID = create.PrecheckID
	submission.MetadataVersion = importdomain.MetadataVersion
	submission.CapabilityVersion = importdomain.CapabilityVersion
	submission.SnapshotVersion = importdomain.ConfigVersion
	submission.SnapshotJSON = string(snapshot)
	submission.PlannedArgvJSON = string(args)
	return s, submission, argv, username
}

func testNormalImportExecutionResult(t *testing.T, verified, direct bool) {
	var output bytes.Buffer
	ctx := servicelog.Context(context.Background(), servicelog.New(&output, "ldp_server", slog.LevelInfo))
	s, submission, argv, username := normalImportSubmissionFixture(t, ctx, direct, false)
	if err := s.SubmitTask(ctx, submission); err != nil {
		t.Fatal(err)
	}
	claim := budgetClaim("normal")
	claim.Now = testTime.Add(3 * time.Second)
	if _, found, err := s.ClaimNextExecution(ctx, claim); err != nil || found {
		t.Fatal("默认导出领取了普通导入", err)
	}
	claim.TaskType = importdomain.TaskType
	restoreWrite := revokeImportWrite(t, s)
	if _, found, err := s.ClaimNextExecution(ctx, claim); err != nil || found {
		t.Fatal("撤销写权限后仍可领取", err)
	}
	restoreWrite()
	grant, found, err := s.ClaimNextExecution(ctx, claim)
	if err != nil || !found || grant.NormalImport == nil || grant.TaskType != importdomain.TaskType {
		t.Fatal("显式领取失败", err)
	}
	if replay, found, err := s.ClaimNextExecution(ctx, claim); err != nil || !found || replay.ExecutionID != grant.ExecutionID {
		t.Fatal("重复领取改变执行", err)
	}
	seq := int64(2)
	appendEvent := func(kind string, payload any) error {
		b, _ := json.Marshal(payload)
		_, err := s.AppendAuthenticatedExecutionEvent(ctx, "agent-1", ExecutionEvent{EventID: "normal-event-" + kind, ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: 1, EventSeq: seq, EventType: kind, PayloadJSON: string(b), ReceivedAt: claim.Now})
		if err == nil {
			seq++
		}
		return err
	}
	if err = appendEvent("LEASE_ACKNOWLEDGED", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	control, err := s.PollExecutionControl(ctx, ExecutionControlPoll{AgentID: "agent-1", ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: 1, EnvelopeDigest: grant.EnvelopeDigest, Now: claim.Now})
	if err != nil || control.CancelRequested {
		t.Fatal("导入租约摘要不匹配", err)
	}
	request := ExecutionSecretResolutionRequest{AgentID: "agent-1", ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: 1, EnvelopeDigest: grant.EnvelopeDigest, RequestID: "normal-secret", RequestDigest: strings.Repeat("f", 64), Now: claim.Now}
	restoreWrite = revokeImportWrite(t, s)
	if _, err := s.ResolveExecutionDatabaseConnection(ctx, request); err == nil {
		t.Fatal("撤销写权限后仍可获取执行材料")
	}
	restoreWrite()
	secret, err := s.ResolveExecutionDatabaseConnection(ctx, request)
	if err != nil {
		t.Fatal("普通导入不能解析业务槽位", err)
	}
	defer secret.Destroy()
	if string(secret.Username) != username {
		t.Fatal("普通导入执行未使用对应的连接身份")
	}
	digest, _ := executionArgvDigest(argv)
	terminal := map[string]any{"terminal": "SUCCEEDED"}
	result := map[string]any{"result": "VERIFIED", "normalImport": true, "checkpointPresent": false}
	expectedState := "SUCCEEDED"
	if !verified {
		terminal["terminal"], terminal["errorCode"] = "FAILED", ExecutionErrorEvidenceUnavailable
		result["result"], result["errorCode"] = "FAILED", "EVIDENCE_UNAVAILABLE"
		expectedState = "FAILED"
	}
	for _, e := range []struct {
		kind    string
		payload any
	}{{"PROCESS_STARTED", map[string]any{"pid": 1, "startedAt": utcText(claim.Now), "executableDigest": strings.Repeat("a", 64), "bootId": "boot-normal", "argvDigest": digest}}, {"PROCESS_EXITED", map[string]any{"exitCode": 0}}, {"TOOL_TERMINAL_OBSERVED", terminal}} {
		if err = appendEvent(e.kind, e.payload); err != nil {
			t.Fatal(e.kind, err)
		}
	}
	if err = appendEvent("RESULT_FACTS_OBSERVED", map[string]any{"result": "VERIFIED", "fileCount": 1, "totalBytes": 2, "files": []any{}, "checkpointPresent": false}); !errors.Is(err, ErrEventRejected) {
		t.Fatal("导入接受导出文件结果", err)
	}
	if err = appendEvent("RESULT_FACTS_OBSERVED", result); err != nil {
		t.Fatal(err)
	}
	summary, err := s.GetAuthorizedTaskSummary(ctx, submission.TaskID, submission.CreatorSubjectID)
	if err != nil || summary.State != expectedState || summary.ResultSummary != nil {
		t.Fatal("结果投影伪造导出计数", err, summary.State)
	}
	if !verified {
		if summary.ProcessEvidence == nil || summary.ProcessEvidence.ErrorCode != ExecutionErrorEvidenceUnavailable {
			t.Fatal("普通导入兼容码未投影为统一的证据不足原因")
		}
		if line := output.String(); !strings.Contains(line, "执行状态更新为失败，执行证据不完整 |") || !strings.Contains(line, "error_code=EXECUTION_EVIDENCE_UNAVAILABLE") {
			t.Fatal("服务端未记录已提交的失败原因")
		}
	}
}
