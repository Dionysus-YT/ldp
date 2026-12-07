package agentwire

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/servicelog"
)

// TryHoldRuntimeConfiguration 尝试为新领取冻结配置，已确认有更新时等待下一轮领取。
// 取得读锁后复查更新标记，覆盖标记和加锁之间的竞争。
func (s *StateStore) TryHoldRuntimeConfiguration() (func(), bool) {
	if s.runtimeUpdatePending.Load() || !s.runtimeMu.TryRLock() {
		return nil, false
	}
	if s.runtimeUpdatePending.Load() {
		s.runtimeMu.RUnlock()
		return nil, false
	}
	return s.runtimeMu.RUnlock, true
}

// HasIdentity 区分首次启动和身份故障；已有损坏状态不能被自动注册覆盖。
func (s *StateStore) HasIdentity() (bool, error) {
	state, found, err := s.loadState()
	defer state.destroy()
	return found, err
}

// SyncRuntimeConfiguration 拉取配置时不占用执行锁。已核验的内容变更暂缓后续领取，
// 等已有读锁释放后复查身份和原配置，再原子更新加密状态。
func (s *StateStore) SyncRuntimeConfiguration(ctx context.Context) error {
	s.runtimeSyncMu.Lock()
	defer s.runtimeSyncMu.Unlock()
	state, found, err := s.loadState()
	if err != nil {
		return err
	}
	defer state.destroy()
	if !found || state.pendingEnrollment() {
		return ErrIdentityUnavailable
	}
	client, err := s.protocolClient(&state)
	if err != nil {
		return err
	}
	content, status, err := client.postWithRetry(ctx, "/agent/v1/runtime-configuration:sync", []byte(`{"protocolVersion":"`+Version+`"}`), state.MachineCredential)
	if err != nil {
		return err
	}
	defer credential.Zero(content)
	// 升级期间旧控制面尚无此端点时，保留本机配置，仍由既有心跳验证机器身份。
	if status == http.StatusNotFound {
		s.runtimeSyncDelays.Fail(ctx, slog.LevelWarn, "configuration", "agent.runtime_configuration_deferred", "控制面未提供运行配置同步端点，继续使用已应用配置", time.Now(),
			slog.String("error_code", "RUNTIME_CONFIGURATION_SYNC_UNSUPPORTED"), slog.Int("status_code", status),
			slog.Int64("configuration_revision", state.RuntimeConfiguration.Revision), slog.String("configuration_digest", state.RuntimeConfiguration.Digest))
		return nil
	}
	if status != http.StatusOK {
		return httpResponseFailure(ErrProtocolRejected, status, content)
	}
	envelope, err := decodeResponseEnvelope(content, "CONFIGURED")
	if err != nil {
		return err
	}
	var configuration RuntimeConfiguration
	if decodeStrictJSON(envelope.Payload, &configuration) != nil || !validRuntimeConfiguration(configuration) {
		return OperationFailure(ErrProtocolRejected, "RUNTIME_CONFIGURATION_PAYLOAD_INVALID", "控制面返回的运行时配置字段未通过校验，本机继续使用原配置", nil)
	}
	if configuration.Platform != state.RuntimeConfiguration.Platform {
		return OperationFailure(ErrProtocolRejected, "RUNTIME_CONFIGURATION_PLATFORM_MISMATCH", "控制面返回的运行平台与本机配置不一致，已拒绝应用", nil)
	}
	if configuration.Revision < state.RuntimeConfiguration.Revision {
		return OperationFailure(ErrProtocolRejected, "RUNTIME_CONFIGURATION_REVISION_REGRESSED", "控制面返回了较旧的运行时配置版本，已拒绝应用", nil)
	}
	if configuration.Digest != runtimeConfigurationDigest(configuration) {
		return OperationFailure(ErrProtocolRejected, "RUNTIME_CONFIGURATION_DIGEST_INVALID", "运行时配置内容与控制面摘要不一致，已拒绝应用", nil)
	}
	if configuration.Digest == state.RuntimeConfiguration.Digest && configuration.Revision == state.RuntimeConfiguration.Revision {
		s.runtimeUpdatePending.Store(false)
		s.runtimeSyncDelays.Recover(ctx, "configuration", "agent.runtime_configuration_current", "本机运行配置与控制面一致", time.Now(),
			slog.Int64("configuration_revision", configuration.Revision), slog.String("configuration_digest", configuration.Digest))
		return nil
	}
	if configuration.Revision == state.RuntimeConfiguration.Revision {
		return OperationFailure(ErrProtocolRejected, "RUNTIME_CONFIGURATION_REVISION_CONFLICT", "同一运行时配置版本返回了不同内容，已拒绝应用", nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fields := []slog.Attr{
		slog.Int64("previous_configuration_revision", state.RuntimeConfiguration.Revision), slog.String("previous_configuration_digest", state.RuntimeConfiguration.Digest),
		slog.Int64("configuration_revision", configuration.Revision), slog.String("configuration_digest", configuration.Digest),
	}
	// 仅内容变更阻止新领取。纯版本变化不影响任务使用的配置。
	s.runtimeUpdatePending.Store(configuration.Digest != state.RuntimeConfiguration.Digest)
	if !s.runtimeMu.TryLock() {
		s.runtimeSyncDelays.Fail(ctx, slog.LevelWarn, "configuration", "agent.runtime_configuration_deferred", "运行配置已取得，等待当前占用释放后应用", time.Now(),
			append(fields, slog.String("error_code", "RUNTIME_CONFIGURATION_IN_USE"))...)
		return nil
	}
	defer s.runtimeMu.Unlock()
	current, found, err := s.loadState()
	if err != nil {
		return err
	}
	defer current.destroy()
	if !found || current.pendingEnrollment() || current.AgentID != state.AgentID || current.NodeID != state.NodeID ||
		current.ControlPlaneURL != state.ControlPlaneURL || current.CAFile != state.CAFile ||
		subtle.ConstantTimeCompare(current.MachineCredential, state.MachineCredential) != 1 ||
		current.RuntimeConfiguration.Revision != state.RuntimeConfiguration.Revision || current.RuntimeConfiguration.Digest != state.RuntimeConfiguration.Digest {
		s.runtimeSyncDelays.Fail(ctx, slog.LevelWarn, "configuration", "agent.runtime_configuration_deferred", "本机身份或运行配置已变化，下轮重新同步", time.Now(),
			append(fields, slog.String("error_code", "RUNTIME_CONFIGURATION_SNAPSHOT_CHANGED"))...)
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	current.RuntimeConfiguration = configuration
	if err := s.saveState(&current); err != nil {
		return OperationFailure(err, "RUNTIME_CONFIGURATION_SAVE_FAILED", "新运行配置未能持久化", err)
	}
	s.runtimeUpdatePending.Store(false)
	s.runtimeSyncDelays = servicelog.FailureSeries{}
	servicelog.Event(ctx, slog.LevelInfo, "configuration", "agent.runtime_configuration_applied", "新运行配置已应用", fields...)
	return nil
}

func runtimeConfigurationDigest(configuration RuntimeConfiguration) string {
	content, _ := json.Marshal(struct {
		Platform     string   `json:"platform"`
		ToolHome     string   `json:"toolHome"`
		JavaPath     string   `json:"javaPath"`
		AllowedRoots []string `json:"allowedRoots"`
	}{configuration.Platform, configuration.ToolHome, configuration.JavaPath, configuration.AllowedRoots})
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}
