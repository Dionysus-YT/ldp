package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"ob-data-orch/internal/agentconnectiontest"
	"ob-data-orch/internal/agentenvironment"
	"ob-data-orch/internal/agentexec"
	"ob-data-orch/internal/agentlocalpreflight"
	"ob-data-orch/internal/agenttelemetry"
	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/buildinfo"
	"ob-data-orch/internal/commandgen"
	"ob-data-orch/internal/config"
	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/featuregate"
	"ob-data-orch/internal/identifier"
	"ob-data-orch/internal/nodefacts"
	"ob-data-orch/internal/servertrust"
	"ob-data-orch/internal/servicehost"
	"ob-data-orch/internal/servicelog"
)

// agentStartedAt 记录当前进程初始化时刻，不由心跳时间或启动标识推算。
var agentStartedAt = time.Now().UTC()

func main() {
	if err := run(); err != nil {
		servicehost.ReportCommandError(buildinfo.AgentName, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) > 1 && (os.Args[1] == "-version" || os.Args[1] == "--version" || slices.ContainsFunc(os.Args[1:], func(value string) bool {
		value = strings.TrimPrefix(value, "-")
		return value == "-migrate-trust" || value == "-migrate-trust=true" || value == "migrate-trust" || value == "migrate-trust=true" || value == "migrate-identity-path" || value == "-migrate-identity-path" || value == "migrate-identity-path=true" || value == "-migrate-identity-path=true"
	})) {
		lookup, err := bundledExecutionSettings(os.LookupEnv)
		if err != nil {
			reason := agentStartupDiagnostic("package_configuration", err)
			return reason.Wrap(err)
		}
		return runWithContext(context.Background(), os.Args[1:], os.Stdin, os.Stdout, lookup)
	}
	executable, err := os.Executable()
	if err != nil {
		return servicelog.WithOperationFailure(err, "AGENT_EXECUTABLE_PATH_UNAVAILABLE", "无法确定 Agent 程序所在目录，未启动服务")
	}
	base := filepath.Dir(executable)
	return servicehost.Run(buildinfo.AgentName, func(ctx context.Context) error {
		ctx, closeLog, err := servicehost.OpenLog(ctx, base, buildinfo.AgentName)
		if err != nil {
			return err
		}
		defer closeLog()
		lookup, err := bundledExecutionSettings(os.LookupEnv)
		if err != nil {
			reason := agentStartupDiagnostic("package_configuration", err)
			servicelog.Event(ctx, slog.LevelError, "service", "service.start_failed", reason.Message,
				append(reason.Fields(), slog.String("stage", "package_configuration"))...)
			return servicehost.Reported(err)
		}
		if slices.Contains(os.Args[1:], "-dev-watch") {
			// 开发模式只增加正常停止入口，真实能力仍由包配置及现有执行门禁控制。
			var cancel context.CancelFunc
			ctx, cancel = servicehost.DevelopmentContext(ctx, base)
			defer cancel()
		}
		return runWithContext(ctx, os.Args[1:], os.Stdin, os.Stdout, lookup)
	})
}

func runWithContext(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, lookupEnv func(string) (string, bool)) (result error) {
	stage := "arguments"
	defer func() {
		if result != nil {
			event, message := "service.start_failed", "Agent 初始化失败"
			if stage == "protocol" {
				event, message = "service.runtime_failed", "Agent 协议循环退出"
			}
			reason := agentStartupDiagnostic(stage, result)
			if servicelog.Logger(ctx) == nil {
				result = reason.Wrap(result)
				return
			}
			servicelog.Event(ctx, slog.LevelError, "service", event, message+"，"+reason.Message,
				append(reason.Fields(), slog.String("stage", stage))...)
			result = servicehost.Reported(result)
		}
	}()
	flags := flag.NewFlagSet(buildinfo.AgentName, flag.ContinueOnError)
	flags.Bool("dev-watch", false, "供开发入口使用的正常停止标记监听")
	flags.SetOutput(io.Discard)
	initialize := flags.Bool("initialize", false, "仅完成首次关联")
	install := flags.Bool("install-service", false, "安装开机自启服务")
	showVersion := flags.Bool("version", false, "print version and exit")
	migrateTrust := flags.Bool("migrate-trust", false, "迁移安装包的公开 CA 名称，不读取身份")
	trustSource := flags.String("trust-source", "", "提供同一公钥 CA 的新版解压目录")
	relocateIdentity := flags.Bool("migrate-identity-path", false, "由原账户修复安装目录移动后的身份路径绑定")
	previousState := flags.String("previous-state-directory", "", "目录移动前的原包内身份目录，仅作 AAD 核对")
	checkRuntime := flags.Bool("check-runtime", false, "verify local Java and OBDUMPER runtime")
	register := flags.Bool("register", false, "register with a one-time code from standard input")
	enroll := flags.Bool("enroll", false, "store protected enrollment state from standard input")
	nodeID := flags.String("node-id", "", "execution node identifier for enrollment")
	enrollmentID := flags.String("enrollment-id", "", "one-time enrollment identifier")
	once := flags.Bool("once", false, "send at most one enrollment attempt, heartbeat, and G2 connection test")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("agent command arguments are invalid")
	}
	if *relocateIdentity {
		if *migrateTrust || *trustSource != "" || *showVersion || *initialize || *install || *checkRuntime || *register || *enroll || *once || *nodeID != "" || *enrollmentID != "" || flags.Lookup("dev-watch").Value.String() == "true" {
			return errors.New("身份路径迁移不能与其他 Agent 操作组合")
		}
		stage = "identity_migration"
		directory, err := loadAgentStateDirectory(lookupEnv)
		if err != nil {
			return err
		}
		store, err := agentwire.OpenStateStore(directory)
		if err != nil {
			return err
		}
		return store.RelocateBundledIdentity(*previousState)
	}
	if *previousState != "" {
		return errors.New("旧身份目录只能用于本机身份路径迁移")
	}
	if *migrateTrust {
		if *showVersion || *initialize || *install || *checkRuntime || *register || *enroll || *once || *nodeID != "" || *enrollmentID != "" || flags.Lookup("dev-watch").Value.String() == "true" {
			return errors.New("信任迁移不能与其他 Agent 操作组合")
		}
		stage = "trust_migration"
		path, err := os.Executable()
		if err != nil {
			return errors.New("Agent 安装目录不可用")
		}
		return prepareBundledTrustMigration(filepath.Dir(path), *trustSource)
	}
	if *trustSource != "" {
		return errors.New("信任来源只能用于本机信任迁移")
	}
	if *showVersion {
		info := buildinfo.Current()
		_, _ = fmt.Fprintf(stdout, "%s %s (%s, %s)\n", buildinfo.AgentName, info.Version, info.Commit, info.BuildTime)
		return nil
	}
	if *install {
		stage = "install"
		password, err := bufio.NewReader(io.LimitReader(stdin, 1024)).ReadBytes('\n')
		if err != nil {
			credential.Zero(password)
			return servicelog.WithCause(err, "SERVICE_ACCOUNT_PASSWORD_INPUT_INCOMPLETE", "标准输入未提供以换行结束的完整服务账户密码，Agent 服务未安装")
		}
		defer credential.Zero(password)
		return servicehost.Install(buildinfo.AgentName, password)
	}
	if *register && *enroll {
		return errors.New("agent register and enroll modes are mutually exclusive")
	}
	if !*enroll && !*register && (*nodeID != "" || *enrollmentID != "") {
		return errors.New("agent enrollment arguments require -enroll")
	}
	if *register && (*nodeID != "" || *enrollmentID != "") {
		return errors.New("agent register mode does not accept enrollment identifiers")
	}
	stage = "identity_configuration"
	var err error
	var stateDirectory string
	var registrationControlPlane config.AgentControlPlane
	if *register {
		registrationControlPlane, err = loadSimpleRegistrationControlPlane(lookupEnv)
		stateDirectory = registrationControlPlane.StateDirectory
	} else {
		stateDirectory, err = loadAgentStateDirectory(lookupEnv)
	}
	if err != nil {
		return err
	}
	stage = "identity_storage"
	stateStore, err := agentwire.OpenStateStore(stateDirectory)
	if err != nil {
		return err
	}
	if !hasAgentWireOverride(lookupEnv) {
		stage = "trust"
		path, pathErr := os.Executable()
		if pathErr != nil {
			return errors.New("Agent 安装目录不可用")
		}
		directory := filepath.Dir(path)
		if _, err := os.Lstat(filepath.Join(directory, agentBundleConfigFileName)); err == nil {
			bundle, err := loadBundledAgentControlPlane(directory, lookupEnv)
			if err != nil {
				return err
			}
			if bundle.CAFile == filepath.Join(directory, servertrust.FileName) {
				if err := stateStore.MigrateServerCA(directory); err != nil {
					return err
				}
			}
		}
	}
	stage = "identity_storage"
	if !*register && !*enroll && !*checkRuntime {
		found, stateErr := stateStore.HasIdentity()
		if stateErr != nil {
			return stateErr
		}
		if !found {
			stage = "identity_configuration"
			registrationControlPlane, err = loadSimpleRegistrationControlPlane(lookupEnv)
			if err != nil {
				return err
			}
			*register = true
		}
	}
	stage = "runtime_configuration"
	operatingSystem, architecture, err := agentPlatform()
	if err != nil {
		return err
	}
	if *checkRuntime {
		stage = "runtime_check"
		runtimeConfig, platform, runtimeErr := agentRuntimeFromState(stateStore, lookupEnv, operatingSystem, architecture)
		if runtimeErr != nil {
			return runtimeErr
		}
		if err := (agentlocalpreflight.ToolRuntimeValidator{JavaPath: runtimeConfig.JavaPath, ToolHome: runtimeConfig.ToolHome, Environment: runtimeConfig.Environment, TargetPlatform: platform}).Validate(ctx); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(stdout, "agent runtime verified: Java, JDBC connector, and OBDUMPER launcher are ready")
		return nil
	}
	realExecutionEnabled, realExecutionConfigErr := featuregate.LoadRealExecutionEnabled(lookupEnv)
	if realExecutionConfigErr != nil {
		return realExecutionConfigErr
	}
	normalImportEnabled, normalImportErr := featuregate.LoadNormalImportExecutionEnabled(lookupEnv)
	if normalImportErr != nil {
		return normalImportErr
	}
	if normalImportEnabled && !realExecutionEnabled {
		return servicelog.WithCause(errors.New("普通导入要求同时开启真实执行"), "AGENT_NORMAL_IMPORT_FLAGS_CONFLICT", "启用普通导入需要同时开启 Agent 真实执行")
	}
	directLoadProbeEnabled, directLoadProbeErr := featuregate.LoadDirectLoadProbeEnabled(lookupEnv)
	directLoadEnabled, directLoadErr := featuregate.LoadDirectLoadExecutionEnabled(lookupEnv)
	if directLoadProbeErr != nil || directLoadErr != nil {
		return servicelog.WithCause(errors.New("旁路能力开关无效"), "AGENT_DIRECT_LOAD_FLAGS_INVALID", "Agent 旁路检查与旁路执行开关须为布尔值")
	}
	if directLoadProbeEnabled && !realExecutionEnabled || directLoadEnabled && (!realExecutionEnabled || !directLoadProbeEnabled) {
		return servicelog.WithCause(errors.New("旁路检查要求真实能力总开关，旁路执行还要求独立检查开关"), "AGENT_DIRECT_LOAD_FLAGS_CONFLICT", "旁路检查要求真实执行已开启，旁路执行还要求旁路检查已开启")
	}
	if _, supported := localCommandPlatform(operatingSystem, architecture); !supported {
		return servicelog.WithCause(errors.New("agent platform is not supported"), "AGENT_PLATFORM_UNSUPPORTED", "当前操作系统与架构组合超出 Agent 支持范围")
	}
	jdbcConnectionTestEnabled, jdbcConfigErr := config.LoadAgentJDBCConnectionTestEnabled(lookupEnv)
	if jdbcConfigErr != nil {
		return servicelog.WithCause(jdbcConfigErr, "AGENT_JDBC_TEST_FLAG_INVALID", "Agent JDBC 连接测试开关须为布尔值")
	}
	exportPreflightEnabled, preflightConfigErr := config.LoadAgentExportPreflightEnabled(lookupEnv)
	if preflightConfigErr != nil {
		return servicelog.WithCause(preflightConfigErr, "AGENT_PREFLIGHT_FLAG_INVALID", "Agent 固定预检查开关须为布尔值")
	}
	if *enroll {
		stage = "enrollment"
		if err := prepareEnrollment(stateStore, *nodeID, *enrollmentID, stdin, lookupEnv); err != nil {
			return err
		}
	}
	if *register {
		stage = "enrollment"
		_, _ = fmt.Fprintln(stdout, "请粘贴一次性 Agent 注册码后按 Enter。")
		if err := prepareSimpleRegistration(stateStore, registrationControlPlane, stdin); err != nil {
			return err
		}
	}
	if *initialize {
		stage = "enrollment"
		if err := stateStore.EnsureEnrollment(ctx); err != nil {
			return err
		}
		servicelog.Event(agentIdentityLogContext(ctx, stateStore), slog.LevelInfo, "identity", "agent.identity_confirmed", "Agent 机器身份已确认")
		return nil
	}
	stage = "heartbeat_configuration"
	interval, err := config.LoadAgentHeartbeatInterval(lookupEnv)
	if err != nil {
		return errors.New("agent heartbeat configuration is invalid")
	}
	bootID, err := newBootID()
	if err != nil {
		return servicelog.WithOperationFailure(err, "AGENT_BOOT_ID_GENERATION_FAILED", "Agent 启动标识生成失败，心跳未发送")
	}
	ctx = agentIdentityLogContext(servicelog.With(ctx, slog.String("boot_id", bootID)), stateStore)
	logger := servicelog.Logger(ctx)
	stage = "worker_configuration"
	connectionTestWorker := &agentconnectiontest.Worker{
		Protocol: stateStore,
		Clock:    time.Now,
		BootID:   bootID,
	}
	if jdbcConnectionTestEnabled {
		connectionTestWorker.JDBCRunner = configuredJDBCConnectionTestRunner{
			stateStore: stateStore, lookupEnv: lookupEnv, operatingSystem: operatingSystem, architecture: architecture, bootID: bootID,
		}
	}
	environmentCheckWorker := &agentenvironment.Worker{
		Inspector: agentenvironment.InspectorFunc(func(ctx context.Context, allowed bool) (*nodefacts.RuntimeInspection, error) {
			runtimeConfig, platform, err := agentRuntimeFromState(stateStore, lookupEnv, operatingSystem, architecture)
			if err != nil {
				return nil, err
			}
			configuration, err := stateStore.RuntimeConfiguration()
			if err != nil {
				return nil, err
			}
			queueRoot, err := stateStore.LogQueueDirectory()
			if err != nil {
				return nil, err
			}
			return (agentenvironment.LocalInspector{Platform: string(platform), JavaPath: runtimeConfig.JavaPath, ToolHome: runtimeConfig.ToolHome, WorkspaceRoot: runtimeConfig.WorkspaceRoot, LogQueueRoot: queueRoot, ConfigurationDigest: configuration.Digest, Clock: time.Now,
				Versions: agentexec.FixedVersionProber{JavaPath: runtimeConfig.JavaPath, ToolHome: runtimeConfig.ToolHome, WorkspaceRoot: runtimeConfig.WorkspaceRoot, Environment: runtimeConfig.Environment},
				ResourceReady: func() bool {
					snapshot, err := agenttelemetry.NewCollector(stateStore).Sample()
					if err != nil {
						reason := agentwire.DescribeFailure(err)
						servicelog.Event(ctx, slog.LevelWarn, "environment", "environment.resource_sample_failed", reason.Message,
							append(reason.Fields(), snapshot.FailureFields()...)...)
					}
					return err == nil && snapshot.MemoryTotalBytes > 0
				}}).Inspect(ctx, allowed)
		}),
		Protocol: stateStore, Runtime: environmentRuntimeValidator(stateStore, lookupEnv, operatingSystem, architecture), Clock: time.Now, BootID: bootID,
	}
	var protocolWork connectionTestRunner = connectionTestWorker
	if exportPreflightEnabled {
		protocolWork = connectionAndPrecheckRunner{
			connectionTests: connectionTestWorker,
			prechecks: configuredExportPreflightRunner{
				stateStore: stateStore, lookupEnv: lookupEnv, operatingSystem: operatingSystem, architecture: architecture, bootID: bootID,
			},
		}
	}
	if realExecutionEnabled {
		if !exportPreflightEnabled {
			return errors.New("real execution requires the fixed export preflight worker")
		}
		executionWorker := &configuredTaskExecutionRunner{
			state: stateStore, protocol: stateStore, lookupEnv: lookupEnv, operatingSystem: operatingSystem, architecture: architecture, bootID: bootID,
			normalImportEnabled: normalImportEnabled,
			directLoadEnabled:   directLoadEnabled,
		}
		protocolWork = connectionAndPrecheckRunner{
			connectionTests: connectionTestWorker,
			prechecks: configuredExportPreflightRunner{
				stateStore: stateStore, lookupEnv: lookupEnv, operatingSystem: operatingSystem, architecture: architecture, bootID: bootID,
			},
			executions: &asynchronousTaskExecutionRunner{delegate: executionWorker, logger: logger, capacity: agenttelemetry.ExecutionWorkerLimit},
			replayLogs: executionWorker.replayLogs,
		}
	}
	info := buildinfo.Current()
	servicelog.Event(ctx, slog.LevelInfo, "service", "service.started", "Agent 初始化完成",
		slog.String("version", info.Version), slog.String("commit", info.Commit),
		slog.Bool("real_execution_enabled", realExecutionEnabled), slog.Bool("normal_import_enabled", normalImportEnabled),
		slog.Bool("direct_load_enabled", directLoadEnabled))
	stage = "protocol"
	if err := runHeartbeatLoop(ctx, stateStore, protocolWork, bootID, operatingSystem, architecture, interval, *once, logger, environmentCheckWorker); err != nil {
		return err
	}
	if !*once {
		servicelog.Event(ctx, slog.LevelInfo, "service", "service.stopped", "Agent 正常停止")
	}
	return nil
}

// environmentRuntimeValidator 从最近应用并加密保存的本机配置构造固定运行时核验器。
// 配置缺失、平台漂移或本机复核失败都返回不可用，绝不回退到环境变量中的工具或 Java 路径。
func environmentRuntimeValidator(stateStore *agentwire.StateStore, lookupEnv func(string) (string, bool), operatingSystem, architecture string) agentlocalpreflight.RuntimeValidator {
	return agentlocalpreflight.RuntimeValidatorFunc(func(ctx context.Context) error {
		if stateStore == nil {
			return agentlocalpreflight.ErrToolRuntimeUnavailable
		}
		runtimeConfig, platform, err := agentRuntimeFromState(stateStore, lookupEnv, operatingSystem, architecture)
		if err != nil {
			return agentlocalpreflight.ErrToolRuntimeUnavailable
		}
		return (agentlocalpreflight.ToolRuntimeValidator{JavaPath: runtimeConfig.JavaPath, ToolHome: runtimeConfig.ToolHome, Environment: runtimeConfig.Environment, TargetPlatform: platform}).Validate(ctx)
	})
}

// appliedRuntimeReader 只读已应用的节点配置，不包含凭据或机器请求能力。
type appliedRuntimeReader interface {
	RuntimeConfiguration() (agentwire.RuntimeConfiguration, error)
}

// agentRuntimeFromState 使用已应用的加密路径配置，并验证当前 Agent 平台与节点声明一致。
func agentRuntimeFromState(state appliedRuntimeReader, lookupEnv func(string) (string, bool), operatingSystem, architecture string) (config.AgentRuntime, commandgen.Platform, error) {
	if state == nil {
		return config.AgentRuntime{}, "", errors.New("agent runtime state is unavailable")
	}
	configuration, err := state.RuntimeConfiguration()
	if err != nil {
		return config.AgentRuntime{}, "", err
	}
	platform, ok := localCommandPlatform(operatingSystem, architecture)
	if !ok || configuration.Platform != string(platform) {
		return config.AgentRuntime{}, "", servicelog.WithCause(errors.New("agent runtime platform does not match"), "AGENT_RUNTIME_PLATFORM_MISMATCH", "已应用的节点配置平台与 Agent 本机平台不一致")
	}
	runtimeConfig, err := config.LoadAgentRuntimeFromLocalConfiguration(configuration.JavaPath, configuration.ToolHome, lookupEnv)
	if err != nil {
		return config.AgentRuntime{}, "", agentwire.OperationFailure(err, "AGENT_RUNTIME_LOCAL_CONFIG_INVALID", "本机 Java、工具目录或工作区配置未通过校验", err)
	}
	// 首次安装尚无任务工作区；先按运行账户创建私有根目录，环境检查和版本查询才能启动。
	// 创建失败必须阻断，不能借用工具目录、当前目录或其他账户的临时目录。
	if err := credential.PreparePrivateDirectory(runtimeConfig.WorkspaceRoot); err != nil {
		return config.AgentRuntime{}, "", agentwire.OperationFailure(err, "AGENT_WORKSPACE_PREPARE_FAILED", "私有执行工作区初始化失败", err)
	}
	return runtimeConfig, platform, nil
}

func localCommandPlatform(operatingSystem, architecture string) (commandgen.Platform, bool) {
	switch operatingSystem + "/" + architecture {
	case "WINDOWS/AMD64":
		return commandgen.PlatformWindowsAMD64, true
	case "LINUX/AMD64":
		return commandgen.PlatformLinuxAMD64, true
	case "LINUX/ARM64":
		return commandgen.PlatformLinuxARM64, true
	default:
		return "", false
	}
}

func prepareEnrollment(stateStore *agentwire.StateStore, nodeID, enrollmentID string, stdin io.Reader, lookupEnv func(string) (string, bool)) error {
	controlPlane, err := config.LoadAgentControlPlane(lookupEnv)
	if err != nil {
		return servicelog.WithCause(err, "AGENT_ENROLLMENT_CONFIGURATION_INVALID", "Agent 关联地址、CA 或身份目录配置未通过校验")
	}
	if nodeID == "" || enrollmentID == "" {
		return servicelog.WithCause(errors.New("agent enrollment identifiers are required"), "AGENT_ENROLLMENT_IDENTIFIERS_REQUIRED", "手工关联必须同时指定节点 ID 和关联 ID")
	}
	material, err := readEnrollmentMaterial(stdin)
	if err != nil {
		return servicelog.WithCause(err, "AGENT_ENROLLMENT_MATERIAL_INVALID", "标准输入中的关联材料为空、长度超限或无法完整读取")
	}
	defer credential.Zero(material)
	if err := stateStore.PrepareEnrollment(agentwire.EnrollmentConfig{
		ControlPlaneURL:    controlPlane.URL,
		CAFile:             controlPlane.CAFile,
		EnrollmentID:       enrollmentID,
		NodeID:             nodeID,
		EnrollmentMaterial: material,
	}); err != nil {
		return err
	}
	return nil
}

func readEnrollmentMaterial(reader io.Reader) ([]byte, error) {
	if reader == nil {
		return nil, errors.New("enrollment input is unavailable")
	}
	content, err := io.ReadAll(io.LimitReader(reader, 4097))
	if err != nil || len(content) > 4096 {
		credential.Zero(content)
		return nil, errors.New("enrollment input is invalid")
	}
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) < 32 || len(trimmed) > 4096 {
		credential.Zero(content)
		return nil, errors.New("enrollment input is invalid")
	}
	result := append([]byte(nil), trimmed...)
	credential.Zero(content)
	return result, nil
}

// heartbeatProtocol 收窄主循环可调用的机器身份能力，便于验证心跳与 Worker 的严格先后顺序。
type heartbeatProtocol interface {
	EnsureEnrollment(context.Context) error
	SendHeartbeat(context.Context, agentwire.Heartbeat) (agentwire.HeartbeatResult, error)
}

func agentIdentityLogContext(ctx context.Context, source any) context.Context {
	if reader, ok := source.(interface {
		AgentIdentity() (agentwire.AgentIdentity, error)
	}); ok {
		if identity, err := reader.AgentIdentity(); err == nil {
			return servicelog.With(ctx, slog.String("agent_id", identity.AgentID), slog.String("node_id", identity.NodeID))
		}
	}
	return ctx
}

// connectionTestRunner 只允许主循环触发一条固定连接测试，不暴露任意任务或任意命令能力。
type connectionTestRunner interface {
	RunNext(context.Context) (agentconnectiontest.Outcome, bool, error)
}

// environmentCheckRunner 只允许主循环在心跳明确返回检查标识后运行固定本机核验。
type environmentCheckRunner interface {
	Run(context.Context, string, int64) (bool, error)
}

const connectionTestPollInterval = 2 * time.Second

// runHeartbeatLoop 先在已确认心跳后立即领取一次固定连接测试，随后交给独立短周期领取。
// Worker 失败不会让长期心跳退出，但单次模式必须返回错误，便于安装和受控诊断发现协议问题。
func runHeartbeatLoop(ctx context.Context, heartbeat heartbeatProtocol, connectionTests connectionTestRunner, bootID, operatingSystem, architecture string, interval time.Duration, once bool, logger *slog.Logger, environmentChecks ...environmentCheckRunner) error {
	return runAgentProtocolLoop(ctx, heartbeat, connectionTests, bootID, operatingSystem, architecture, interval, connectionTestPollInterval, once, logger, environmentChecks...)
}

// runAgentProtocolLoop 将低频机器心跳与高响应的固定连接测试领取分开。
// 连接测试只会在至少一次心跳被控制面确认后领取，不能因此放宽 Agent 身份、固定能力或单条串行执行约束。
func runAgentProtocolLoop(ctx context.Context, heartbeat heartbeatProtocol, connectionTests connectionTestRunner, bootID, operatingSystem, architecture string, heartbeatInterval, connectionPollInterval time.Duration, once bool, logger *slog.Logger, environmentChecks ...environmentCheckRunner) error {
	if heartbeatInterval <= 0 || connectionPollInterval <= 0 {
		return servicelog.WithCause(errors.New("agent loop interval is invalid"), "AGENT_PROTOCOL_INTERVAL_INVALID", "心跳与领取周期须为正数，协议循环未启动")
	}
	ctx = servicelog.Context(ctx, logger)
	var heartbeatFailures, telemetryFailures, memoryFailures, inspectionFailures, probeFailures, precheckFailures, executionFailures servicelog.FailureSeries
	reportHeartbeatFailure := func(err error) {
		reason := agentwire.DescribeFailure(err)
		heartbeatFailures.Fail(ctx, slog.LevelWarn, "heartbeat", "agent.connection_unavailable", reason.Message+"，待重试",
			time.Now(), append(reason.Fields(), slog.Bool("retryable", true))...)
	}
	reportHeartbeatSuccess := func(first bool) {
		heartbeatFailures.Recover(ctx, "heartbeat", "agent.connection_recovered", "Agent 与控制面的通信已恢复", time.Now())
		if first {
			servicelog.Event(agentIdentityLogContext(ctx, heartbeat), slog.LevelInfo, "heartbeat", "agent.heartbeat_confirmed", "控制面已确认 Agent 首次心跳")
		} else {
			servicelog.Event(ctx, slog.LevelDebug, "heartbeat", "agent.heartbeat_received", "控制面确认心跳")
		}
	}
	var telemetry *agenttelemetry.Collector
	if configuration, ok := heartbeat.(agenttelemetry.RuntimeConfigurationReader); ok {
		telemetry = agenttelemetry.NewCollector(configuration)
	}
	heartbeatAttempt := func(heartbeatCtx context.Context) (agentwire.HeartbeatResult, error) {
		if heartbeat == nil || connectionTests == nil {
			return agentwire.HeartbeatResult{}, servicelog.WithCause(errors.New("agent loop configuration is invalid"), "AGENT_PROTOCOL_WORKER_MISSING", "心跳或连接测试 Worker 缺失，协议循环未启动")
		}
		if err := heartbeat.EnsureEnrollment(heartbeatCtx); err != nil {
			return agentwire.HeartbeatResult{}, agentwire.OperationFailure(err, "AGENT_ENROLLMENT_UNCONFIRMED", "机器关联未确认，心跳未发送", err)
		}
		if synchronizer, ok := heartbeat.(interface{ SyncRuntimeConfiguration(context.Context) error }); ok {
			if err := synchronizer.SyncRuntimeConfiguration(heartbeatCtx); err != nil {
				return agentwire.HeartbeatResult{}, agentwire.OperationFailure(err, "AGENT_RUNTIME_SYNC_UNCONFIRMED", "运行配置同步失败，心跳未发送", err)
			}
		}
		now := time.Now().UTC()
		facts := agentwire.EnvironmentFacts{
			Host:            agenttelemetry.HostSnapshot(),
			StartedAt:       &agentStartedAt,
			OperatingSystem: operatingSystem,
			Architecture:    architecture,
			AgentVersion:    buildinfo.Current().Version,
			ObservedAt:      now,
			CapacityTotal:   1,
			CapacityUsed:    0,
		}
		if telemetry != nil {
			snapshot, versions, telemetryErr := telemetry.HeartbeatSample()
			facts.RuntimeConfigurationDigest = snapshot.RuntimeConfigurationDigest
			facts.RuntimeVersions = versions
			if telemetryErr == nil {
				facts.CPUUsagePercent = snapshot.CPUUsagePercent
				facts.MemoryTotalBytes = snapshot.MemoryTotalBytes
				facts.MemoryAvailableBytes = snapshot.MemoryAvailableBytes
				facts.MemoryUsagePercent = snapshot.MemoryUsagePercent
				facts.DataRootUsages = snapshot.DataRootUsages
				telemetryFailures.Recover(heartbeatCtx, "telemetry", "agent.telemetry_recovered", "Agent 资源采样已恢复", time.Now())
				if snapshot.MemoryTotalBytes == 0 {
					memoryFailures.Fail(heartbeatCtx, slog.LevelWarn, "telemetry", "agent.memory_sample_unavailable", "物理内存采样失败，心跳省略内存指标",
						time.Now(), slog.String("error_code", "TELEMETRY_MEMORY_UNAVAILABLE"))
				} else {
					memoryFailures.Recover(heartbeatCtx, "telemetry", "agent.memory_sample_recovered", "本机物理内存采样已恢复", time.Now())
				}
			} else {
				reason := agentwire.DescribeFailure(telemetryErr)
				telemetryFailures.Fail(heartbeatCtx, slog.LevelWarn, "telemetry", "agent.telemetry_unavailable", reason.Message+"，心跳省略资源指标",
					time.Now(), append(reason.Fields(), snapshot.FailureFields()...)...)
			}
		}
		if running, ok := connectionTests.(interface{ ActiveWorkers() int }); ok {
			facts.CapacityTotal = agenttelemetry.ExecutionWorkerLimit()
			facts.CapacityUsed = running.ActiveWorkers()
			// 资源缩小时仍报告已有 Worker，停止新启动而不伪造运行占用下降。
			facts.CapacityTotal = max(facts.CapacityTotal, facts.CapacityUsed)
		}
		if observer, ok := connectionTests.(interface {
			ExecutionObservation() *nodefacts.ExecutionObservation
		}); ok {
			facts.ExecutionObservation = observer.ExecutionObservation()
		}
		if observer, ok := connectionTests.(interface{ LogQueueStats() *nodefacts.LogQueue }); ok {
			facts.LogQueue = observer.LogQueueStats()
		}
		// 队列确认可能与资源采样并行；完成采集后取时间，避免有效上传时间晚于观测时间。
		now = time.Now().UTC()
		facts.ObservedAt = now
		result, err := heartbeat.SendHeartbeat(heartbeatCtx, agentwire.Heartbeat{
			BootID: bootID,
			SentAt: now,
			Facts:  facts,
		})
		if err != nil {
			err = agentwire.OperationFailure(err, "AGENT_HEARTBEAT_UNCONFIRMED", "Agent 心跳未获控制面确认", err)
		}
		return result, err
	}
	environmentAttempt := func(checkCtx context.Context, result agentwire.HeartbeatResult) error {
		if len(environmentChecks) == 1 && environmentChecks[0] != nil {
			var checkErr error
			if detailed, ok := environmentChecks[0].(interface {
				RunWithInspection(context.Context, string, int64, bool) (bool, error)
			}); ok {
				_, checkErr = detailed.RunWithInspection(checkCtx, result.EnvironmentCheckID, result.FactsRevision, result.EnvironmentVersionProbeAllowed)
			} else if result.EnvironmentVersionProbeAllowed {
				checkErr = agentenvironment.ErrInvalidConfiguration
			} else {
				_, checkErr = environmentChecks[0].Run(checkCtx, result.EnvironmentCheckID, result.FactsRevision)
			}
			if err := checkErr; err != nil {
				if once || errors.Is(err, agentenvironment.ErrInvalidConfiguration) {
					return err
				}
				if checkCtx.Err() == nil {
					reason := agentStartupDiagnostic("environment_worker", err)
					inspectionFailures.Fail(checkCtx, slog.LevelWarn, "environment", "agent.environment_check_failed", reason.Message,
						time.Now(), reason.Fields()...)
				}
			} else {
				inspectionFailures.Recover(checkCtx, "environment", "agent.environment_check_recovered", "固定环境检查已恢复", time.Now())
			}
		}
		return nil
	}
	connectionTestAttempt := func(probeCtx context.Context) error {
		_, _, err := connectionTests.RunNext(probeCtx)
		if probeCtx.Err() == nil {
			connectionFailed, precheckFailed := reportProbeFailures(probeCtx, &probeFailures, &precheckFailures, err)
			if !connectionFailed {
				probeFailures.Recover(probeCtx, "connection_test", "agent.connection_test_worker_recovered", "连接测试 Worker 已恢复", time.Now())
			}
			if !precheckFailed {
				precheckFailures.Recover(probeCtx, "precheck", "agent.precheck_worker_recovered", "预检查 Worker 已恢复", time.Now())
			}
		}
		if once || errors.Is(err, agentconnectiontest.ErrInvalidConfiguration) {
			return err
		}
		return nil
	}
	executionAttempt := func(executionCtx context.Context) error {
		executions, ok := connectionTests.(interface {
			RunExecutionNext(context.Context) (bool, error)
		})
		if !ok {
			return nil
		}
		if _, err := executions.RunExecutionNext(executionCtx); err != nil {
			if once {
				return err
			}
			if executionCtx.Err() == nil {
				reason := agentStartupDiagnostic("execution_worker", err)
				executionFailures.Fail(executionCtx, slog.LevelWarn, "execution", "agent.execution_worker_failed", reason.Message,
					time.Now(), reason.Fields()...)
			}
		} else {
			executionFailures.Recover(executionCtx, "execution", "agent.execution_worker_recovered", "执行 Worker 已恢复", time.Now())
		}
		return nil
	}
	var replayLogs func(context.Context) error
	if runner, ok := connectionTests.(interface {
		LogRecovery() func(context.Context) error
	}); ok {
		replayLogs = runner.LogRecovery()
	}
	firstHeartbeat, heartbeatErr := heartbeatAttempt(ctx)
	if ctx.Err() != nil && !once {
		return nil
	}
	heartbeatConfirmed := heartbeatErr == nil
	if heartbeatErr != nil {
		if once || !errors.Is(heartbeatErr, agentwire.ErrControlPlaneUnavailable) {
			return heartbeatErr
		}
		reportHeartbeatFailure(heartbeatErr)
	} else {
		reportHeartbeatSuccess(true)
	}
	if once {
		if err := environmentAttempt(ctx, firstHeartbeat); err != nil {
			return err
		}
		if replayLogs != nil {
			replayCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := replayLogs(replayCtx)
			cancel()
			if err != nil && ctx.Err() == nil {
				reason := agentStartupDiagnostic("log_replay", err)
				servicelog.Event(ctx, slog.LevelWarn, "log_upload", "log.replay_failed", "日志补传未确认，"+reason.Message, reason.Fields()...)
			}
		}
		return errors.Join(connectionTestAttempt(ctx), executionAttempt(ctx))
	}

	// 同一节点同时只运行一轮探针。慢 JDBC 查询期间，心跳与正式任务领取仍可推进。
	workCtx, cancelWork := context.WithCancel(ctx)
	type heartbeatOutcome struct {
		result agentwire.HeartbeatResult
		err    error
	}
	heartbeatResult := make(chan heartbeatOutcome, 1)
	probeResult := make(chan error, 1)
	inspectionResult := make(chan error, 1)
	heartbeatRunning := false
	probeRunning := false
	inspectionRunning := false
	var replayDone chan struct{}
	defer func() {
		cancelWork()
		if heartbeatRunning {
			<-heartbeatResult
		}
		if probeRunning {
			<-probeResult
		}
		if inspectionRunning {
			<-inspectionResult
		}
		if replayDone != nil {
			<-replayDone
		}
	}()
	startInspection := func(result agentwire.HeartbeatResult) {
		// 控制面保留未完成检查并随心跳重发。一次只核验一项，回执使用本次心跳原始事实版本。
		if ctx.Err() != nil || inspectionRunning || result.EnvironmentCheckID == "" || len(environmentChecks) != 1 || environmentChecks[0] == nil {
			return
		}
		inspectionRunning = true
		go func() { inspectionResult <- environmentAttempt(workCtx, result) }()
	}
	attemptWork := func() {
		if ctx.Err() != nil {
			return
		}
		if !probeRunning {
			probeRunning = true
			go func() { probeResult <- connectionTestAttempt(workCtx) }()
		}
		_ = executionAttempt(workCtx)
	}
	acceptHeartbeat := func(result agentwire.HeartbeatResult) {
		if replayLogs != nil && replayDone == nil {
			replayDone = make(chan struct{})
			go func() {
				defer close(replayDone)
				runLogRecovery(workCtx, replayLogs, logger)
			}()
		}
		startInspection(result)
	}
	if heartbeatConfirmed {
		acceptHeartbeat(firstHeartbeat)
		attemptWork()
	}
	heartbeatTicker := time.NewTicker(heartbeatInterval)
	defer heartbeatTicker.Stop()
	connectionTestTicker := time.NewTicker(connectionPollInterval)
	defer connectionTestTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-probeResult:
			probeRunning = false
			if err != nil {
				return err
			}
		case err := <-inspectionResult:
			inspectionRunning = false
			if err != nil {
				return err
			}
		case <-heartbeatTicker.C:
			if !heartbeatRunning {
				heartbeatRunning = true
				go func() {
					result, err := heartbeatAttempt(workCtx)
					heartbeatResult <- heartbeatOutcome{result, err}
				}()
			}
		case outcome := <-heartbeatResult:
			heartbeatRunning = false
			if ctx.Err() != nil {
				return nil
			}
			if outcome.err != nil {
				if !errors.Is(outcome.err, agentwire.ErrControlPlaneUnavailable) {
					return outcome.err
				}
				reportHeartbeatFailure(outcome.err)
			} else {
				reportHeartbeatSuccess(!heartbeatConfirmed)
				heartbeatConfirmed = true
				acceptHeartbeat(outcome.result)
			}
		case <-connectionTestTicker.C:
			if heartbeatConfirmed {
				attemptWork()
			}
		}
	}
}

func agentStartupDiagnostic(stage string, err error) agentwire.Diagnostic {
	diagnostic := agentwire.DescribeFailure(err)
	if diagnostic.Code != "AGENT_OPERATION_FAILED" {
		return diagnostic
	}
	switch stage {
	case "arguments":
		diagnostic.Code, diagnostic.Message = "AGENT_ARGUMENTS_INVALID", "启动参数无效"
	case "identity_configuration":
		diagnostic.Code, diagnostic.Message = "AGENT_IDENTITY_CONFIGURATION_INVALID", "关联地址、信任或身份目录配置无效"
	case "identity_storage":
		diagnostic.Code, diagnostic.Message = "AGENT_IDENTITY_STORAGE_FAILED", "本机身份存储无法读取或初始化"
	case "identity_migration":
		diagnostic.Code, diagnostic.Message = "AGENT_IDENTITY_RELOCATION_REJECTED", "原目录绑定或本机身份材料未通过迁移核验"
	case "trust_migration":
		diagnostic.Code, diagnostic.Message = "AGENT_TRUST_MIGRATION_REJECTED", "安装包 CA 未通过同一信任根的迁移核验"
	case "trust":
		diagnostic.Code, diagnostic.Message = "AGENT_TRUST_SETUP_FAILED", "控制面信任配置无法加载或迁移"
	case "package_configuration":
		diagnostic.Code, diagnostic.Message = "AGENT_PACKAGE_CONFIGURATION_INVALID", "agent-config.json 的格式或版本不符合安装包要求"
	case "install":
		diagnostic.Code, diagnostic.Message = "AGENT_SERVICE_INSTALL_FAILED", "Agent 服务未确认完成安装"
	case "runtime_configuration":
		diagnostic.Code, diagnostic.Message = "AGENT_RUNTIME_CONFIGURATION_INVALID", "Agent 运行平台或能力开关未通过校验"
	case "runtime_check":
		diagnostic.Code, diagnostic.Message = "AGENT_TOOL_RUNTIME_CHECK_FAILED", "本机 Java、驱动或工具布局未通过固定核验"
	case "enrollment":
		diagnostic.Code, diagnostic.Message = "AGENT_ENROLLMENT_UNCONFIRMED", "Agent 未能确认关联，未取得可用的机器身份"
	case "heartbeat_configuration":
		diagnostic.Code, diagnostic.Message = "AGENT_HEARTBEAT_CONFIGURATION_FAILED", "心跳配置或启动标识不可用"
	case "worker_configuration":
		diagnostic.Code, diagnostic.Message = "AGENT_WORKER_CONFIGURATION_INVALID", "执行能力与固定 Worker 配置不匹配"
	case "environment_worker":
		diagnostic.Code, diagnostic.Message = "ENVIRONMENT_CHECK_WORKER_FAILED", "环境检查结果未确认"
	case "execution_worker":
		diagnostic.Code, diagnostic.Message = "EXECUTION_CLAIM_ATTEMPT_FAILED", "执行租约或终态未确认"
	case "connection_test_worker":
		diagnostic.Code, diagnostic.Message = "CONNECTION_TEST_ATTEMPT_FAILED", "连接测试租约或结果未确认"
	case "log_replay":
		diagnostic.Code, diagnostic.Message = "LOG_REPLAY_ATTEMPT_FAILED", "本地队列条目未全部确认"
	case "protocol":
		diagnostic.Code, diagnostic.Message = "AGENT_PROTOCOL_LOOP_INTERRUPTED", "协议循环中断，操作未确认"
	}
	return diagnostic
}

func reportProbeFailures(ctx context.Context, connections, prechecks *servicelog.FailureSeries, err error) (connectionFailed, precheckFailed bool) {
	if err == nil {
		return false, false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, failure := range joined.Unwrap() {
			connection, precheck := reportProbeFailures(ctx, connections, prechecks, failure)
			connectionFailed = connectionFailed || connection
			precheckFailed = precheckFailed || precheck
		}
		return connectionFailed, precheckFailed
	}
	reason := agentStartupDiagnostic("connection_test_worker", err)
	if strings.HasPrefix(reason.Code, "PRECHECK_") {
		prechecks.Fail(ctx, slog.LevelWarn, "precheck", "agent.precheck_worker_failed", reason.Message, time.Now(), reason.Fields()...)
		return false, true
	}
	connections.Fail(ctx, slog.LevelWarn, "connection_test", "agent.connection_test_worker_failed", reason.Message, time.Now(), reason.Fields()...)
	return true, false
}

func newBootID() (string, error) {
	return identifier.NewUUIDV4()
}

// agentPlatform 将 Go 运行时平台映射为 Agent 心跳协议中的操作系统和架构值。
func agentPlatform() (string, string, error) {
	var operatingSystem string
	switch runtime.GOOS {
	case "windows":
		operatingSystem = "WINDOWS"
	case "linux":
		operatingSystem = "LINUX"
	default:
		return "", "", errors.New("agent platform is not supported")
	}
	switch runtime.GOARCH {
	case "amd64":
		return operatingSystem, "AMD64", nil
	case "arm64":
		return operatingSystem, "ARM64", nil
	default:
		return "", "", errors.New("agent platform is not supported")
	}
}
