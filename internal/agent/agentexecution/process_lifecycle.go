package agentexecution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"time"

	"ldp/internal/agent/agentexec"
	"ldp/internal/agent/agentlogqueue"
	"ldp/internal/agent/agentwire"
	"ldp/internal/credential"
	"ldp/internal/logstream"
	"ldp/internal/servicelog"
)

// runPrepared 统一管理工作区、短时材料、进程和终态上报，回收顺序不得跨越进程退出。
func (w *Worker) runPrepared(ctx context.Context, grant agentwire.ExecutionGrant, queue *agentlogqueue.Queue, actualArgvDigest string, input preparedInput) (outcome Outcome, found bool, runErr error) {
	workspace, err := credential.CreateWorkspace(w.Runtime.WorkspaceRoot, grant.ExecutionID)
	if err != nil {
		_ = w.appendStartRejected(ctx, grant, "workspace_create", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	cleanupReady := true
	processStopped := true
	var materialCleanupErr error
	defer func() {
		cleanupErr := materialCleanupErr
		if cleanupErr != nil {
			workspace.Isolate()
		} else if processStopped {
			_, cleanupErr = agentexec.CleanupStoppedExecution(workspace, cleanupReady)
		} else {
			workspace.Isolate()
			cleanupErr = agentexec.ErrCleanupNotReady
		}
		if cleanupErr != nil {
			if processStopped && errors.Is(cleanupErr, agentexec.ErrCleanupNotReady) {
				servicelog.Event(ctx, slog.LevelWarn, "execution", "execution.cleanup_deferred", "执行证据保留，待核对",
					slog.String("error_code", "EXECUTION_EVIDENCE_PENDING"))
			} else if processStopped {
				cause := servicelog.Diagnose(cleanupErr, servicelog.Cause{Code: "EXECUTION_CLEANUP_FAILED", Message: "执行工作区清理失败，已隔离"})
				servicelog.Event(ctx, slog.LevelError, "execution", "execution.cleanup_failed", cause.Message,
					cause.Fields(cleanupErr)...)
			}
			outcome.Succeeded = false
			runErr = errors.Join(runErr, cleanupErr)
		}
	}()
	slot, err := w.Protocol.ResolveExecutionDatabaseConnection(ctx, agentwire.ExecutionSecretSlotRequest{BootID: w.BootID, ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch, EnvelopeDigest: grant.EnvelopeDigest, SentAt: w.now()})
	if err != nil {
		_ = w.appendStartRejected(ctx, grant, "secret_resolution", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	defer slot.Destroy()
	if !validExecutionSysSlot(grant.Argv, slot) || grant.TaskType != "OBDUMPER_EXPORT" && slot.StorageCredential != nil {
		_ = w.appendStartRejected(ctx, grant, "secret_slot_validation", nil)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	material, err := credential.GenerateSecurityMaterialWithSys(slot.Password, slot.SysPassword)
	if err != nil {
		_ = w.appendStartRejected(ctx, grant, "security_material_generate", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	defer material.Destroy()
	paths, err := workspace.WriteSecurityMaterial(&material)
	material.Destroy()
	if err != nil {
		_ = w.appendStartRejected(ctx, grant, "security_material_write", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	// EX-I6 存储凭据槽位（2026-08-14）：对象存储任务在 execution 私有目录生成 core-site.xml，
	// 通过 HADOOP_CONF_DIR 环境变量短时注入；密钥绝不进入 argv、日志或长期环境。
	toolEnvironment := append([]string(nil), w.Runtime.Environment...)
	if slot.StorageCredential != nil {
		storageContent, err := credential.GenerateStorageConfiguration(slot.StorageCredential.Provider, slot.StorageCredential.AccessKey, slot.StorageCredential.SecretKey)
		if err != nil {
			_ = w.appendStartRejected(ctx, grant, "storage_configuration_generate", err)
			return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
		}
		defer credential.Zero(storageContent)
		confDir, err := workspace.WriteStorageConfiguration(storageContent)
		credential.Zero(storageContent)
		if err != nil {
			_ = w.appendStartRejected(ctx, grant, "storage_configuration_write", err)
			return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
		}
		toolEnvironment = append(toolEnvironment, "HADOOP_CONF_DIR="+confDir)
	}
	javaDigest, err := digestFile(w.Runtime.JavaPath)
	if err != nil {
		_ = w.appendStartRejected(ctx, grant, "java_validation", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	sysUser := []byte(executionSysUserArgument(grant.Argv))
	defer credential.Zero(sysUser)
	policy, err := executionLogPolicy(slot.Password, slot.StorageCredential, slot.SysPassword, slot.SysUsername, sysUser)
	if err != nil {
		_ = w.appendStartRejected(ctx, grant, "log_redaction", err)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	defer policy.Destroy()
	logs := newLogUploader(ctx, w.Protocol, w.BootID, grant, queue, w.Runtime.LogQueueObserver)
	logs.start()
	defer logs.stop()

	streams, rejection := w.prepareStreams(ctx, grant, input, logs)
	if rejection != "" {
		_ = w.appendStartRejected(ctx, grant, rejection, nil)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	if !w.now().Before(grant.ExpiresAt) {
		_ = w.appendStartRejected(ctx, grant, "lease_expired", nil)
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	sink := func(records []logstream.Record) error {
		for _, record := range records {
			streams.observe(record)
		}
		return logs.append(records...)
	}
	process, err := agentexec.StartDirectJava(ctx, workspace, agentexec.DirectJavaLaunch{
		Tool: streams.tool, LeaseExpiresAt: grant.ExpiresAt, Clock: w.now,
		CheckWriteDirectories: input.checkWrites,
		Intent:                agentexec.StartIntent{ExecutionID: grant.ExecutionID, TaskID: grant.TaskID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch, EnvelopeDigest: grant.EnvelopeDigest, CreatedAt: w.now()},
		BootID:                w.BootID, JavaPath: w.Runtime.JavaPath, JavaSHA256: javaDigest, ToolHome: w.Runtime.ToolHome,
		SecurityConfiguration: paths.SecurityConfiguration, BusinessArguments: append([]string(nil), grant.Argv...), Environment: toolEnvironment,
		Output: agentexec.DirectJavaOutput{Policy: policy, Stdout: streams.stdout, Stderr: streams.stderr, Sink: sink},
	})
	// 启动器已克隆采集策略；父层不再需要秘密缓冲，避免网络事件等待延长其生命周期。
	slot.Destroy()
	policy.Destroy()
	if err != nil {
		// 已创建而监管未成立的进程不能被当作无进程；保留分配，等待租约核对。
		if errors.Is(err, agentexec.ErrDirectJavaLaunchInvalid) {
			_ = w.appendStartRejected(ctx, grant, "runtime_launch_validation", err)
		} else if !errors.Is(err, agentexec.ErrDirectJavaProcessUncertain) {
			_ = w.appendStartRejected(ctx, grant, "process_start", err)
		} else {
			cause := servicelog.Diagnose(err, servicelog.Cause{Code: "PROCESS_SUPERVISION_UNCONFIRMED", Message: "工具进程监管未成立"})
			servicelog.Event(ctx, slog.LevelError, "execution", "execution.process_unverified", cause.Message+"，执行待核对",
				append(cause.Fields(err), slog.String("stage", "process_start"))...)
			cleanupReady = false
			processStopped = false
		}
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionRejected
	}
	cleanupReady = false
	processStopped = false
	stopRenewal := w.maintainExecutionLease(ctx, grant)
	defer stopRenewal()
	processStarted := time.Now()
	toolName := streams.tool
	if toolName == "" {
		toolName = "OBDUMPER"
	}
	ctx = servicelog.With(ctx, slog.String("tool", toolName))
	servicelog.Event(ctx, slog.LevelInfo, "execution", "execution.process_started", "工具进程已启动",
		slog.Int64("event_seq", 3))
	// 进程已经启动后，必须先等待其退出再清理任务级安全文件；即使事件网络上报失败也不能提前删除仍被 Java 使用的文件。
	startedResult := make(chan error, 1)
	go func() {
		startedResult <- w.appendEvent(ctx, grant, 3, "PROCESS_STARTED", map[string]any{"pid": process.Identity().PID, "startedAt": process.Identity().StartedAt.Format(time.RFC3339Nano), "executableDigest": process.Identity().ExecutableDigest, "bootId": process.Identity().BootID, "argvDigest": actualArgvDigest})
	}()
	wait := w.waitWithExecutionControl(ctx, grant, process)
	duration := time.Since(processStarted)
	processStopped = wait.exited && (!wait.cancelRequested || wait.treeTerminationConfirmed)
	// 已排空管道并确认停止后先清秘密，再做可能阻塞的退出/结果网络上报。
	if processStopped {
		if err := workspace.CleanupMaterials(); err != nil {
			materialCleanupErr = agentexec.ErrCleanupFailed
		}
	}
	recordProcessExit(ctx, wait.exited, wait.exitCode, wait.err, wait.cancelRequested, wait.treeTerminationConfirmed, duration)
	// 进程监管和秘密清理不等待启动事件网络响应，但退出事件仍必须排在启动确认之后。
	startedErr := <-startedResult
	if startedErr != nil {
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, startedErr
	}
	if !wait.exited {
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, ErrExecutionFailed
	}
	nextSequence := int64(4)
	if wait.cancelRequested {
		terminationCode := "CANCEL_FAILED"
		if wait.treeTerminationConfirmed {
			terminationCode = "PROCESS_TREE_TERMINATED"
		}
		if err := w.appendEvent(ctx, grant, nextSequence, "PROCESS_CANCELLED", map[string]any{"noProcess": false, "terminationCode": terminationCode, "treeObserved": wait.treeTerminationConfirmed}); err != nil {
			return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, err
		}
		nextSequence++
	}
	if err := w.appendEvent(ctx, grant, nextSequence, "PROCESS_EXITED", map[string]any{"exitCode": wait.exitCode}); err != nil {
		return Outcome{TaskID: grant.TaskID, ExecutionID: grant.ExecutionID}, true, err
	}
	nextSequence++
	outcome, found, runErr = streams.finish(nextSequence, wait)
	cleanupReady = runErr == nil || errors.Is(runErr, ErrExecutionFailed)
	return outcome, found, runErr
}

// executionLogPolicy 保存当前 execution 的全部秘密值用于 Agent 第一层日志脱敏。
// 业务用户名沿用连接诊断语义；额外 sys 身份与密码都必须脱敏。
func executionLogPolicy(password []byte, storageCredential *agentwire.StorageCredentialSlot, additionalSecrets ...[]byte) (logstream.Policy, error) {
	secrets := [][]byte{password}
	for _, secret := range additionalSecrets {
		if len(secret) != 0 {
			secrets = append(secrets, secret)
		}
	}
	if storageCredential != nil {
		secrets = append(secrets, storageCredential.AccessKey, storageCredential.SecretKey)
	}
	return logstream.NewBytePolicy("execution-redaction-v1", secrets, nil)
}

func digestFile(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	defer credential.Zero(content)
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:]), nil
}
