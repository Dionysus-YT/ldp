package main

import (
	"context"
	"errors"
	"time"

	"ob-data-orch/internal/agentconnectiontest"
	"ob-data-orch/internal/agentenvironment"
	"ob-data-orch/internal/agentexec"
	"ob-data-orch/internal/agentjdbc"
	"ob-data-orch/internal/agentlocalpreflight"
	"ob-data-orch/internal/agentpreflight"
	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/commandgen"
	"ob-data-orch/internal/featuregate"
	"ob-data-orch/internal/jdbcprobe"
	"ob-data-orch/internal/nodefacts"
	"ob-data-orch/internal/precheckworker"
)

const exportPreflightMinimumAvailableBytes = 1 << 30

// exportPreflightRunner 只允许主循环领取一条固定预检查，不暴露任务或工具执行能力。
type exportPreflightRunner interface {
	RunNext(context.Context) (precheckworker.Outcome, bool, error)
}

// configuredExportPreflightRunner 在每次领取前读取首次关联时固化的本机运行时配置。
// 本机运行时无法复核时仍由固定 Probe 上报安全 UNKNOWN，不能跳过租约或改用进程环境中的工具路径。
type configuredExportPreflightRunner struct {
	stateStore      *agentwire.StateStore
	lookupEnv       func(string) (string, bool)
	operatingSystem string
	architecture    string
	bootID          string
}

// RunNext 只在已关联身份与当前平台一致时构造受控 Worker，并始终保持真实导出关闭。
func (r configuredExportPreflightRunner) RunNext(ctx context.Context) (precheckworker.Outcome, bool, error) {
	platform, ok := localCommandPlatform(r.operatingSystem, r.architecture)
	if !ok {
		return precheckworker.Outcome{}, false, precheckworker.ErrInvalidConfiguration
	}
	worker := &precheckworker.Worker{
		Protocol: r.stateStore,
		// Worker 仅在确认租约后调用，空队列无需准备工作目录或读取 Java 和 JDBC 驱动。
		ProbeFactory: func(resolver precheckworker.SecretResolver) agentpreflight.Probe {
			return r.preflightProbe(platform, resolver)
		},
		Clock:         time.Now,
		BootID:        r.bootID,
		LocalPlatform: platform,
	}
	directProbeEnabled, directErr := featuregate.LoadDirectLoadProbeEnabled(r.lookupEnv)
	realEnabled, realErr := featuregate.LoadRealExecutionEnabled(r.lookupEnv)
	worker.DirectLoadProbeEnabled = directErr == nil && realErr == nil && directProbeEnabled && realEnabled
	return worker.RunNext(ctx)
}

// preflightProbe 把 JDBC 槽位解析限制在数据库检查内，并保持目录和空间检查只读本机固定配置。
// EX-I6：存储连通性探测只在显式运行开关开启时装配；本机启动器固定开启并按进程生命周期持续授权；
// 凭据有效性探测固定失败关闭，不解析真实凭据。
func (r configuredExportPreflightRunner) preflightProbe(platform commandgen.Platform, resolver precheckworker.SecretResolver) agentpreflight.Probe {
	runtimeConfig, _, runtimeErr := agentRuntimeFromState(r.stateStore, r.lookupEnv, r.operatingSystem, r.architecture)
	if runtimeErr != nil {
		return agentlocalpreflight.Probe{
			Runtime:               agentlocalpreflight.RuntimeValidatorFunc(func(context.Context) error { return agentlocalpreflight.ErrToolRuntimeUnavailable }),
			MinimumAvailableBytes: exportPreflightMinimumAvailableBytes,
			AvailableBytes:        agentlocalpreflight.AvailableBytes,
			StorageAuth:           agentlocalpreflight.UnavailableStorageAuthProber{},
		}
	}
	jdbcRuntime, jdbcErr := jdbcprobe.DiscoverRuntime(runtimeConfig.JavaPath, runtimeConfig.ToolHome, runtimeConfig.Environment)
	normalImportEnabled, normalImportGateErr := featuregate.LoadRealExecutionEnabled(r.lookupEnv)
	directProbeEnabled, directGateErr := featuregate.LoadDirectLoadProbeEnabled(r.lookupEnv)
	storageConnectivityEnabled, _ := r.lookupEnv("OB_DATA_ORCH_ENABLE_AGENT_STORAGE_CONNECTIVITY_PROBE")
	probe := agentlocalpreflight.Probe{
		Runtime:               agentlocalpreflight.ToolRuntimeValidator{JavaPath: runtimeConfig.JavaPath, ToolHome: runtimeConfig.ToolHome, Environment: runtimeConfig.Environment, TargetPlatform: platform},
		ImportRuntime:         agentlocalpreflight.ImportRuntimeValidator{ToolRuntimeValidator: agentlocalpreflight.ToolRuntimeValidator{JavaPath: runtimeConfig.JavaPath, ToolHome: runtimeConfig.ToolHome, Environment: runtimeConfig.Environment, TargetPlatform: platform}},
		MinimumAvailableBytes: exportPreflightMinimumAvailableBytes,
		AvailableBytes:        agentlocalpreflight.AvailableBytes,
		// 默认探测器不会请求该解析器；只有后续明确启用的 STORAGE_AUTH 实现才能在对应检查阶段使用它。
		StorageCredentials: resolver,
		// 凭据有效性探测固定失败关闭：真实探测归 EX-V1，本切片绝不解析或发送真实凭据。
		StorageAuth: agentlocalpreflight.UnavailableStorageAuthProber{},
	}
	if storageConnectivityEnabled == "true" {
		// 显式开关开启才执行真实 TCP 探测；直接启动默认 UNKNOWN，本机启动器按运行期持续授权。
		probe.StorageConnectivity = agentlocalpreflight.TCPStorageConnectivityProber{}
	}
	if jdbcErr == nil {
		probe.JDBC = &agentjdbc.PrecheckProbe{WorkspaceRoot: runtimeConfig.WorkspaceRoot, Runtime: jdbcRuntime, Resolver: resolver}
		// 普通导入使用本轮明确接入的独立只读探针；仍须显式本机开关和完整导入租约，不启动 OBLOADER。
		if normalImportGateErr == nil && normalImportEnabled {
			importProbe := &agentjdbc.NormalImportProbe{WorkspaceRoot: runtimeConfig.WorkspaceRoot, Runtime: jdbcRuntime, Resolver: resolver}
			probe.ImportDatabase = importProbe
			probe.ImportChecks = importProbe
		}
		if directGateErr == nil && directProbeEnabled && normalImportGateErr == nil && normalImportEnabled {
			probe.DirectLoadChecks = &agentjdbc.DirectLoadProbe{WorkspaceRoot: runtimeConfig.WorkspaceRoot, Runtime: jdbcRuntime, Resolver: resolver,
				ObserveRuntime: func(ctx context.Context, _ agentpreflight.Request) (jdbcprobe.DirectLoadResult, error) {
					version, _ := agentexec.DirectLoadToolVersion(ctx, runtimeConfig.ToolHome)
					if ctx == nil || ctx.Err() != nil {
						return jdbcprobe.DirectLoadResult{}, agentpreflight.ErrInvalidRequest
					}
					return jdbcprobe.DirectLoadResult{ToolVersion: version, DirectLoadConfig: agentenvironment.ReadDirectLoadConfiguration(runtimeConfig.ToolHome), ObservedAt: time.Now().UTC()}, nil
				},
			}
		}
	}
	return probe
}

// connectionAndPrecheckRunner 按同一已确认心跳后的固定顺序领取连接测试和预检查。
// 两类探针继续串行执行，控制同一节点对数据源的探测负载。
type connectionAndPrecheckRunner struct {
	connectionTests connectionTestRunner
	prechecks       exportPreflightRunner
	replayLogs      func(context.Context) error
	executions      interface {
		RunNext(context.Context) (bool, error)
	}
}

func (r connectionAndPrecheckRunner) LogRecovery() func(context.Context) error {
	return r.replayLogs
}

// ActiveWorkers 仅返回真实执行器的运行数；连接测试和预检查不伪装为正式任务。
func (r connectionAndPrecheckRunner) ActiveWorkers() int {
	if running, ok := r.executions.(interface{ ActiveWorkers() int }); ok {
		return running.ActiveWorkers()
	}
	return 0
}

// ExecutionObservation 只转发正式执行器的观测，不把预检查或连接测试伪装为任务。
func (r connectionAndPrecheckRunner) ExecutionObservation() *nodefacts.ExecutionObservation {
	if observer, ok := r.executions.(interface {
		ExecutionObservation() *nodefacts.ExecutionObservation
	}); ok {
		return observer.ExecutionObservation()
	}
	return nil
}

// LogQueueStats 只转发正式执行器持有的可靠日志队列摘要。
func (r connectionAndPrecheckRunner) LogQueueStats() *nodefacts.LogQueue {
	if observer, ok := r.executions.(interface{ LogQueueStats() *nodefacts.LogQueue }); ok {
		return observer.LogQueueStats()
	}
	return nil
}

// RunNext 先处理一条基础连接测试，再尝试一条导出预检查。
// 即使连接测试租约已经失效，也必须尝试预检查并将两个可恢复错误一并交给外层记录，避免旧工作阻断新草稿的固定检查。
func (r connectionAndPrecheckRunner) RunNext(ctx context.Context) (agentconnectiontest.Outcome, bool, error) {
	outcome, connectionFound, connectionErr := r.connectionTests.RunNext(ctx)
	if r.prechecks == nil {
		return outcome, connectionFound, connectionErr
	}
	_, precheckFound, precheckErr := r.prechecks.RunNext(ctx)
	return outcome, connectionFound || precheckFound, errors.Join(connectionErr, precheckErr)
}

// RunExecutionNext 按执行器自身的容量规则领取正式任务。
func (r connectionAndPrecheckRunner) RunExecutionNext(ctx context.Context) (bool, error) {
	if r.executions == nil {
		return false, nil
	}
	return r.executions.RunNext(ctx)
}
