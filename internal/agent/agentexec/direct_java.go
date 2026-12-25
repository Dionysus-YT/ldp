package agentexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"ldp/internal/credential"
	"ldp/internal/executionargv"
	"ldp/internal/logstream"
	"ldp/internal/servicelog"
)

const obdumperMainClass = "com.oceanbase.tools.loaddump.cmd.Obdumper"
const obloaderMainClass = "com.oceanbase.tools.loaddump.cmd.Obloader"

var (
	ErrDirectJavaLaunchInvalid = errors.New("直接 Java 启动请求无效")
	ErrDirectJavaStartFailed   = errors.New("直接 Java 进程启动失败")
	// ErrDirectJavaProcessUncertain 表示进程已创建但进程树监管未建立，不能上报无进程启动拒绝来释放预算。
	ErrDirectJavaProcessUncertain = errors.New("直接 Java 进程状态待核对")
	ErrDirectJavaWaitFailed       = errors.New("直接 Java 进程等待失败")
	ErrDirectJavaOutputFailed     = errors.New("直接 Java 输出采集失败")
)

var jvmOptionPattern = regexp.MustCompile(`^-(X|XX:)[A-Za-z0-9._:=+\-]+$`)

var java8UpdatePattern = regexp.MustCompile(`(?m)(?:java|openjdk) version "1\.8\.0_(\d+)`)

// DirectJavaLaunch 是已由 Agent 配置和不可变任务信封共同固定的直接 Java 启动输入。
// 它不接收 Shell 文本、不继承父进程环境，也不允许密码进入业务参数或环境变量。
type DirectJavaLaunch struct {
	// Tool 只选择固定主类及其业务参数边界；旁路与普通导入共用官方主类但分别复验。
	Tool                  string
	Intent                StartIntent
	BootID                string
	JavaPath              string
	JavaSHA256            string
	ToolHome              string
	SecurityConfiguration string
	JVMOptions            []string
	BusinessArguments     []string
	Environment           []string
	Output                DirectJavaOutput
	// LeaseExpiresAt 是本次已确认租约的截止点；版本探测和进程创建前均须仍有效。
	LeaseExpiresAt time.Time
	// Clock 仅替换本机时钟以便隔离验证；缺省使用当前时间。
	Clock func() time.Time
	// CheckWriteDirectories 在固定 JVM 探测结束后、创建进程前复验任务的本机写入目录。
	CheckWriteDirectories func() error
}

// DirectJavaLogStream 是一个来源固定的工具管道流标识。
// streamId、epoch 和解析器版本必须由不可变任务信封与日志策略共同确定。
type DirectJavaLogStream struct {
	// SourceKind 显式区分两种官方工具的管道，不能伪造任意来源。
	SourceKind    logstream.SourceKind
	StreamID      string
	SourceEpoch   int64
	ParserVersion string
}

// DirectJavaOutput 定义直接 Java 进程的强制第一层脱敏出口。
// Sink 只能接收到同一管道的连续脱敏记录，须在返回前处理，不能持有采集器复用的切片。
type DirectJavaOutput struct {
	Policy logstream.Policy
	Stdout DirectJavaLogStream
	Stderr DirectJavaLogStream
	Sink   func([]logstream.Record) error
}

// ProcessIdentity 记录直接启动的进程标识，供执行回执和恢复核对使用。
type ProcessIdentity struct {
	PID              int
	StartedAt        time.Time
	ExecutableDigest string
	BootID           string
}

// DirectJavaProcess 只暴露受控进程身份和已启动的脱敏采集结果。
// 原始 stdout/stderr 永不向调用方暴露，避免上层遗漏第一层脱敏而直接持久化工具输出。
type DirectJavaProcess struct {
	command    *exec.Cmd
	identity   ProcessIdentity
	outputDone <-chan error
	controller *processTreeController
}

// StartDirectJava 在写入不可覆盖的启动意图后直接启动包内 Java 主类。
// 各平台启动参数按固定工具分别复刻 4.3.5 的官方脚本；官方脚本保持只读，
// 任务级替换包括冻结 --mem 对应的堆，以及 execution 私有安全配置、日志出口、临时文件和堆转储目录。
// 该函数复验启动截止点；任务租约续租、秘密解析和终态投影仍由上层完成。
func StartDirectJava(ctx context.Context, workspace credential.Workspace, launch DirectJavaLaunch) (*DirectJavaProcess, error) {
	if err := validateDirectJavaLaunch(workspace, launch); err != nil {
		return nil, err
	}
	if !launch.leaseValid(ctx) {
		return nil, javaLaunchLeaseFailure(ctx)
	}
	javaUpdate, err := readJava8Update(ctx, launch.JavaPath, launch.ToolHome, workspace.RuntimeDirectory(), launch.Environment)
	if err != nil {
		return nil, javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_VERSION_CHECK_FAILED", "Java 8 版本核验未完成", err)
	}
	profile, err := toolReplicaArguments(workspace, launch.ToolHome, launch.SecurityConfiguration, launch.Tool, javaUpdate, runtime.GOOS, runtime.GOARCH)
	if err == nil && (launch.Tool == "" || launch.Tool == "OBDUMPER") {
		profile, err = applyExportDefaultLogging(workspace, profile, launch.BusinessArguments)
	}
	if err != nil {
		return nil, javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_TOOL_PROFILE_INVALID", "无法组装当前平台的固定工具启动配置", err)
	}
	profile, err = applyFrozenJVMHeap(profile, launch.BusinessArguments, launch.JVMOptions)
	if err != nil {
		return nil, javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_JVM_HEAP_INVALID", "冻结任务的 JVM 堆配置不符合启动要求", err)
	}
	arguments := make([]string, 0, len(launch.JVMOptions)+len(profile)+len(launch.BusinessArguments)+3)
	arguments = append(arguments, launch.JVMOptions...)
	arguments = append(arguments, profile...)
	arguments = append(arguments, launch.BusinessArguments...)
	if !toolArgumentsRepresentable(arguments) {
		return nil, javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_ARGUMENT_ENCODING_INVALID", "工具参数无法无损传递给当前平台的进程接口", nil)
	}
	if !launch.leaseValid(ctx) {
		return nil, javaLaunchLeaseFailure(ctx)
	}
	if err := WriteStartIntent(workspace, launch.Intent); err != nil {
		code, message := "JAVA_START_INTENT_WRITE_FAILED", "启动意图未确认持久化"
		if errors.Is(err, ErrStartIntentExists) {
			code, message = "JAVA_START_INTENT_ALREADY_EXISTS", "该执行已有启动意图，必须核对后才能继续"
		}
		return nil, javaFailure(err, code, message, nil)
	}
	command := exec.CommandContext(ctx, launch.JavaPath, arguments...)
	command.Dir = launch.ToolHome
	command.Env = append([]string(nil), launch.Environment...)
	controller := newProcessTreeController()
	if controller == nil {
		return nil, javaFailure(ErrDirectJavaStartFailed, "JAVA_SUPERVISOR_UNAVAILABLE", "工具进程监管器不可用", nil)
	}
	if err := controller.prepare(command); err != nil {
		_ = controller.close()
		return nil, javaFailure(ErrDirectJavaStartFailed, "JAVA_SUPERVISOR_PREPARE_FAILED", "工具进程监管器初始化失败", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		_ = controller.close()
		return nil, javaFailure(ErrDirectJavaStartFailed, "JAVA_STDOUT_PIPE_FAILED", "无法创建工具标准输出采集管道", err)
	}
	stderr, err := command.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		_ = controller.close()
		return nil, javaFailure(ErrDirectJavaStartFailed, "JAVA_STDERR_PIPE_FAILED", "无法创建工具标准错误采集管道", err)
	}
	if launch.CheckWriteDirectories != nil {
		if err := launch.CheckWriteDirectories(); err != nil {
			_ = stdout.Close()
			_ = stderr.Close()
			_ = controller.close()
			return nil, javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_WRITE_DIRECTORY_INVALID", "启动前写入目录未通过实际路径核验", err)
		}
	}
	if !launch.leaseValid(ctx) {
		_ = stdout.Close()
		_ = stderr.Close()
		_ = controller.close()
		return nil, javaLaunchLeaseFailure(ctx)
	}
	attached := make(chan struct{})
	// 上下文取消同样回收整个进程组，避免 Linux 后代持有管道使停止永久等待。
	command.Cancel = func() error {
		<-attached
		if err := controller.cancel(); err != nil {
			return command.Process.Kill()
		}
		return nil
	}
	if err := command.Start(); err != nil {
		close(attached)
		_ = controller.close()
		return nil, javaFailure(ErrDirectJavaStartFailed, "JAVA_EXEC_START_FAILED", "操作系统拒绝创建 Java 进程", err)
	}
	attachErr := controller.attach(command.Process)
	close(attached)
	if attachErr != nil {
		if command.Process.Kill() == nil {
			_ = command.Wait()
		}
		_ = controller.close()
		return nil, javaFailure(ErrDirectJavaProcessUncertain, "JAVA_SUPERVISOR_ATTACH_FAILED", "Java 进程已创建，但进程树监管绑定失败", attachErr)
	}
	outputDone := make(chan error, 1)
	policy := launch.Output.Policy.Clone()
	go collectDirectJavaOutput(stdout, stderr, launch.Output, policy, outputDone)
	return &DirectJavaProcess{
		command: command,
		identity: ProcessIdentity{
			PID:              command.Process.Pid,
			StartedAt:        time.Now().UTC(),
			ExecutableDigest: launch.JavaSHA256,
			BootID:           launch.BootID,
		},
		outputDone: outputDone,
		controller: controller,
	}, nil
}

func (launch DirectJavaLaunch) leaseValid(ctx context.Context) bool {
	now := time.Now
	if launch.Clock != nil {
		now = launch.Clock
	}
	return ctx.Err() == nil && !launch.LeaseExpiresAt.IsZero() && now().Before(launch.LeaseExpiresAt)
}

func javaLaunchLeaseFailure(ctx context.Context) error {
	if ctx.Err() != nil {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_LAUNCH_CONTEXT_ENDED", "创建工具进程前启动上下文已结束", ctx.Err())
	}
	return javaFailure(ErrDirectJavaLaunchInvalid, "EXECUTION_LEASE_EXPIRED", "创建工具进程前执行租约已到期", nil)
}

func javaFailure(original error, code, message string, err error) error {
	cause := servicelog.Diagnose(err, servicelog.Cause{})
	return cause.ForOperation(code, message).Wrap(original)
}

// readJava8Update 复用有时限、输出上限和进程树监管的固定版本探针选择 CMS/G1。
// 原始输出不进入普通日志；临时目录留在本次 execution 内并在探测后回收。
func readJava8Update(ctx context.Context, javaPath, toolHome, workspaceRoot string, environment []string) (int, error) {
	version, err := (FixedVersionProber{JavaPath: javaPath, ToolHome: toolHome, WorkspaceRoot: workspaceRoot, Environment: environment}).Probe(ctx, "JAVA_RUNTIME")
	if err != nil {
		if errors.Is(err, ErrVersionProbeTimeout) {
			return 0, javaFailure(err, "JAVA_VERSION_PROBE_TIMEOUT", "固定 Java 版本命令超时", nil)
		}
		if errors.Is(err, ErrVersionOutputInvalid) {
			return 0, javaFailure(err, "JAVA_VERSION_OUTPUT_INVALID", "固定 Java 版本命令未返回受支持的版本", nil)
		}
		return 0, javaFailure(err, "JAVA_VERSION_PROBE_UNAVAILABLE", "固定 Java 版本命令未取得可用结果", err)
	}
	return parseJava8Update([]byte(`java version "` + version + `"`))
}

// parseJava8Update 只接受官方脚本支持的 Java 8 update 版本文本。
func parseJava8Update(output []byte) (int, error) {
	matches := java8UpdatePattern.FindSubmatch(output)
	if len(matches) != 2 {
		return 0, errors.New("java version is not supported")
	}
	update, err := strconv.Atoi(string(matches[1]))
	if err != nil || update < 0 {
		return 0, errors.New("java update is invalid")
	}
	return update, nil
}

// windowsOBDumperReplicaArguments 按官方 Windows obdumper.bat 的默认分支形成结构化 argv。
// Agent 不执行或改写批处理文件；安全配置、默认原生日志、Java 临时文件和 OOM 堆转储改落 execution 私有目录，
// 防止共享工具包目录承载密码相关材料或被并发任务互相覆盖。
func windowsOBDumperReplicaArguments(workspace credential.Workspace, toolHome, securityConfiguration string, javaUpdate int) ([]string, error) {
	if !filepath.IsAbs(toolHome) || strings.ContainsRune(toolHome, 0) || securityConfiguration == "" || javaUpdate < 0 {
		return nil, errors.New("windows obdumper launch profile is invalid")
	}
	runtimeDirectory, err := controlledRuntimeDirectory(workspace)
	if err != nil {
		return nil, err
	}
	toolHome = filepath.Clean(toolHome)
	configuration := func(name string) string { return filepath.Join(toolHome, "conf", name) }
	toolPath := func(path string) string { return filepath.ToSlash(path) }
	gcOption := "-XX:+UseConcMarkSweepGC"
	if javaUpdate >= 300 {
		gcOption = "-XX:+UseG1GC"
	}
	log4jConfiguration := "file:///" + strings.TrimPrefix(toolPath(configuration("log4j2.xml")), "/")
	classpath := ".;" + filepath.Join(toolHome, "lib", "*")
	return []string{
		"-server",
		"-Xms4G",
		"-Xmx4G",
		"-Xss512K",
		"-XX:MetaspaceSize=128M",
		"-XX:MaxMetaspaceSize=128M",
		gcOption,
		"-XX:CICompilerCount=4",
		"-XX:ParallelGCThreads=4",
		"-Xnoclassgc",
		"-XX:MaxGCPauseMillis=50",
		"-XX:+HeapDumpOnOutOfMemoryError",
		"-XX:HeapDumpPath=" + workspace.RawLogDirectory(),
		// Log4j 采用 JVM 缺省字符集；只设置管道编码不足以避免 Windows GBK 的微秒符号导致采集失败。
		"-Dfile.encoding=UTF-8",
		"-Dsun.stdout.encoding=UTF-8",
		"-Dsun.stderr.encoding=UTF-8",
		"-Dsecurity.configurationFile=" + securityConfiguration,
		// JNI 库解包和 JVM 临时文件归当前任务所有，不依赖被裁剪环境中的 TEMP/TMP。
		"-Djava.io.tmpdir=" + runtimeDirectory,
		"-Dpicocli.usage.width=180",
		"-Denable.parallel.write=false",
		"-Dskip.tableName.check=false",
		"-Dupload.buffer.type=disk",
		"-Dupload.buffer.size=67108864",
		"-Dupload.active.blocks=2",
		"-Dupload.disable.chunked.encoding=false",
		"-DsqlMonitor.enabled=true",
		"-DsqlMonitor.slowSql.threshold=3000",
		"-Denable.table.index=true",
		"-Denable.table.comment=true",
		"-Denable.table.column.comment=true",
		"-Dtool.base.dir=" + toolPath(toolHome),
		"-Dobproxy.configurationFile=" + toolPath(configuration("secure.crt")),
		"-Dsession.configurationFile=" + toolPath(configuration("session.config.json")),
		"-Ddecrypt.configurationFile=" + toolPath(configuration("decrypt.properties")),
		"-Dlog4j.output=" + workspace.RawLogDirectory(),
		"-Dlog4j2.formatMsgNoLookups=true",
		"-Dlog4j.configurationFile=" + log4jConfiguration,
		"-Dhadoop.home.dir=" + toolPath(filepath.Join(toolHome, "ext", "windows", "hadoop")),
		"-classpath",
		classpath,
		obdumperMainClass,
	}, nil
}

// Identity 返回用于本地恢复和状态事件的最小无秘密进程身份。
func (p *DirectJavaProcess) Identity() ProcessIdentity {
	if p == nil {
		return ProcessIdentity{}
	}
	return p.identity
}

// Wait 只报告进程是否退出与操作系统退出码，不将退出码解释为工具成功。
// 它先等待两个管道排空，再回收进程，避免 Wait 过早关闭管道导致末尾日志丢失。
// 工具成功还必须由各自业务所有者核对终态与结果证据。
func (p *DirectJavaProcess) Wait() (exited bool, exitCode int, err error) {
	if p == nil || p.command == nil || p.outputDone == nil {
		return false, 0, javaFailure(ErrDirectJavaWaitFailed, "JAVA_WAIT_HANDLE_INVALID", "工具进程句柄或输出采集状态不可用，无法等待退出", nil)
	}
	outputErr := <-p.outputDone
	err = p.command.Wait()
	defer p.controller.close()
	if err == nil {
		if outputErr != nil {
			return true, 0, outputErr
		}
		return true, 0, nil
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		if outputErr != nil {
			return true, exitError.ExitCode(), outputErr
		}
		return true, exitError.ExitCode(), nil
	}
	return false, 0, javaFailure(ErrDirectJavaWaitFailed, "JAVA_PROCESS_WAIT_FAILED", "操作系统未确认 Java 进程退出", err)
}

// Cancel 终止受控 Java 进程及其子进程树；调用方必须先取得服务端取消事实。
func (p *DirectJavaProcess) Cancel() error {
	if p == nil || p.command == nil || p.controller == nil || p.command.Process == nil {
		return ErrDirectJavaStartFailed
	}
	return p.controller.cancel()
}

func validateDirectJavaLaunch(workspace credential.Workspace, launch DirectJavaLaunch) error {
	if launch.Tool != "" && launch.Tool != "OBDUMPER" && launch.Tool != "OBLOADER" && launch.Tool != "OBLOADER_DIRECT_LOAD" {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_TOOL_UNSUPPORTED", "启动信封指定了当前 Agent 不支持的工具类型", nil)
	}
	if launch.Tool == "OBLOADER" && !executionargv.ValidNormalImport(launch.BusinessArguments) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "IMPORT_ARGUMENTS_INVALID", "普通导入参数未通过固定工具边界校验", nil)
	}
	if launch.Tool == "OBLOADER_DIRECT_LOAD" && !executionargv.ValidDirectLoad(launch.BusinessArguments) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "DIRECT_LOAD_ARGUMENTS_INVALID", "旁路导入参数未通过固定工具边界校验", nil)
	}
	if launch.Tool == "OBLOADER_DIRECT_LOAD" {
		// 专用提交解析器只适用于已核验 JAR；预检查后的包替换不能继承旧版本证据。
		if _, err := DirectLoadToolVersion(context.Background(), launch.ToolHome); err != nil {
			return javaFailure(ErrDirectJavaLaunchInvalid, "DIRECT_LOAD_TOOL_VERSION_UNVERIFIED", "本机旁路工具版本未通过已验证 JAR 校验", err)
		}
	}
	if (launch.Tool == "OBLOADER" || launch.Tool == "OBLOADER_DIRECT_LOAD") && (launch.Output.Stdout.SourceKind != logstream.SourceLoaderStdout || launch.Output.Stderr.SourceKind != logstream.SourceLoaderStderr) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_LOG_SOURCE_MISMATCH", "导入工具的标准输出和标准错误来源绑定不匹配", nil)
	}
	for _, stream := range []DirectJavaLogStream{launch.Output.Stdout, launch.Output.Stderr} {
		if launch.Tool == "OBLOADER" || launch.Tool == "OBLOADER_DIRECT_LOAD" {
			if stream.SourceKind != logstream.SourceLoaderStdout && stream.SourceKind != logstream.SourceLoaderStderr {
				return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_LOG_SOURCE_MISMATCH", "导入工具日志来源不符合采集协议", nil)
			}
		} else if stream.SourceKind != "" {
			return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_LOG_SOURCE_MISMATCH", "导出工具日志来源不符合采集协议", nil)
		}
	}
	if !opaqueIDPattern.MatchString(launch.BootID) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_BOOT_ID_INVALID", "工具启动缺少有效的 Agent 启动标识", nil)
	}
	if !workspace.OwnsSecurityConfiguration(launch.SecurityConfiguration) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_SECURITY_CONFIGURATION_UNBOUND", "工具安全配置未绑定执行工作区", nil)
	}
	if !isAbsoluteExistingFile(launch.JavaPath) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_EXECUTABLE_UNAVAILABLE", "Java 程序未通过绝对路径和普通文件检查", nil)
	}
	if !isAbsoluteDirectory(launch.ToolHome) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_TOOL_HOME_UNAVAILABLE", "工具根目录未通过本机绝对目录检查", nil)
	}
	if !isDigestOfFile(launch.JavaPath, launch.JavaSHA256) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_EXECUTABLE_DIGEST_UNVERIFIED", "无法确认 Java 程序摘要与启动前冻结值一致", nil)
	}
	if info, err := os.Stat(filepath.Join(launch.ToolHome, "lib")); err != nil || !info.IsDir() {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_TOOL_LIBRARY_UNAVAILABLE", "工具 lib 目录缺失或不可用", err)
	}
	for _, option := range launch.JVMOptions {
		if !jvmOptionPattern.MatchString(option) {
			return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_JVM_OPTION_INVALID", "JVM 选项未通过固定参数边界校验", nil)
		}
	}
	if !executionargv.Valid(launch.BusinessArguments) || !toolArgumentsRepresentable(launch.BusinessArguments) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_BUSINESS_ARGUMENTS_INVALID", "工具业务参数未通过固定范围或平台编码校验", nil)
	}
	if len(launch.Environment) == 0 || hasForbiddenEnvironment(launch.Environment) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_ENVIRONMENT_INVALID", "工具运行环境缺失或含禁用变量，拒绝启动", nil)
	}
	if !validDirectJavaOutput(launch.Output) {
		return javaFailure(ErrDirectJavaLaunchInvalid, "JAVA_LOG_COLLECTION_CONFIG_INVALID", "工具输出采集或脱敏配置未通过校验", nil)
	}
	if err := validateStartIntent(launch.Intent); err != nil {
		return javaFailure(err, "JAVA_START_INTENT_INVALID", "启动意图的任务或租约绑定无效", nil)
	}
	return nil
}

func validDirectJavaOutput(output DirectJavaOutput) bool {
	if output.Sink == nil || len(output.Policy.Secrets) != 0 || len(output.Policy.Identifiers) != 0 || len(output.Policy.BytesSecrets) == 0 {
		return false
	}
	for _, stream := range []DirectJavaLogStream{output.Stdout, output.Stderr} {
		if !opaqueIDPattern.MatchString(stream.StreamID) || stream.SourceEpoch < 1 || strings.TrimSpace(stream.ParserVersion) == "" {
			return false
		}
	}
	redacted, err := output.Policy.RedactBytes(nil)
	zeroBytes(redacted)
	return err == nil
}

func collectDirectJavaOutput(stdout, stderr io.ReadCloser, output DirectJavaOutput, policy logstream.Policy, done chan<- error) {
	defer policy.Destroy()
	defer close(done)
	var group sync.WaitGroup
	errors := make(chan error, 2)
	var sinkMu sync.Mutex
	serializedSink := func(records []logstream.Record) error {
		sinkMu.Lock()
		defer sinkMu.Unlock()
		return output.Sink(records)
	}
	group.Add(2)
	go func() {
		defer group.Done()
		errors <- collectDirectJavaStream(stdout, logstream.SourceStdout, output.Stdout, policy, serializedSink)
	}()
	go func() {
		defer group.Done()
		errors <- collectDirectJavaStream(stderr, logstream.SourceStderr, output.Stderr, policy, serializedSink)
	}()
	group.Wait()
	close(errors)
	for result := range errors {
		if result != nil {
			done <- result
			return
		}
	}
	done <- nil
}

// 合批条数和正文分别留出 JSON 转义与记录元数据所需空间，以遵守服务端 1 MiB 请求上限。
// 大于此阈值的合法单条记录仍可按既有边界单独入队。
const (
	maxPipeBatchRecords = min(logstream.MaxBatchRecords, 256)
	maxPipeBatchBytes   = 64 * 1024
)

func collectDirectJavaStream(reader io.ReadCloser, sourceKind logstream.SourceKind, stream DirectJavaLogStream, policy logstream.Policy, sink func([]logstream.Record) error) error {
	if stream.SourceKind != "" {
		sourceKind = stream.SourceKind
	}
	defer reader.Close()
	var reassembler logstream.Reassembler
	sequence := int64(0)
	var sinkFailed bool
	var batch []logstream.Record
	batchBytes := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := sink(batch)
		clear(batch)
		batch = batch[:0]
		batchBytes = 0
		if err != nil {
			sinkFailed = true
			return javaFailure(ErrDirectJavaOutputFailed, "TOOL_LOG_SINK_FAILED", "脱敏工具日志入队不完整", err)
		}
		return nil
	}
	emit := func(kind logstream.RecordKind, message, integrityCode string) error {
		sequence++
		if sinkFailed {
			return nil
		}
		if len(batch) == maxPipeBatchRecords || batchBytes+len(message) > maxPipeBatchBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		batch = append(batch, logstream.Record{StreamID: stream.StreamID, SourceKind: sourceKind, SourceEpoch: stream.SourceEpoch, SourceSeq: sequence, Kind: kind, Message: message, IntegrityCode: integrityCode, PolicyVersion: policy.Version, ParserVersion: stream.ParserVersion, ReceivedAt: time.Now().UTC()})
		batchBytes += len(message)
		if kind != logstream.RecordLog || batchBytes >= maxPipeBatchBytes {
			return flush()
		}
		return nil
	}
	consume := func(records [][]byte, truncated bool) error {
		var result error
		if truncated {
			if err := emit(logstream.RecordTruncated, "原始日志记录超过安全长度，已丢弃", "RECORD_TOO_LARGE"); err != nil {
				result = err
			}
		}
		for _, raw := range records {
			redacted, err := policy.RedactBytes(raw)
			zeroBytes(raw)
			if err != nil {
				result = javaFailure(ErrDirectJavaOutputFailed, "TOOL_LOG_REDACTION_REJECTED", "工具日志记录未通过脱敏策略，已丢弃该记录", nil)
				continue
			}
			message := string(redacted)
			zeroBytes(redacted)
			if err := emit(logstream.RecordLog, message, ""); err != nil {
				result = err
			}
		}
		// 一次管道读取的完整记录在再次阻塞读取前持久化，不额外等待拼批。
		if err := flush(); err != nil {
			result = err
		}
		return result
	}
	buffer := make([]byte, 32*1024)
	defer zeroBytes(buffer)
	var collectErr error
	for {
		count, err := reader.Read(buffer)
		if count > 0 {
			records, truncated := reassembler.PushBytes(buffer[:count])
			zeroBytes(buffer[:count])
			if err := consume(records, truncated); err != nil && collectErr == nil {
				collectErr = err
			}
		}
		if errors.Is(err, io.EOF) {
			records, truncated := reassembler.FinishBytes()
			if err := consume(records, truncated); err != nil && collectErr == nil {
				collectErr = err
			}
			return collectErr
		}
		if err != nil {
			return javaFailure(ErrDirectJavaOutputFailed, "TOOL_LOG_PIPE_READ_FAILED", "工具输出管道读取中断，输出证据不完整", err)
		}
	}
}

func zeroBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func isAbsoluteExistingFile(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func isAbsoluteDirectory(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isDigestOfFile(path, expected string) bool {
	if !digestPattern.MatchString(expected) {
		return false
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	digest := sha256.Sum256(content)
	return strings.EqualFold(hex.EncodeToString(digest[:]), expected)
}

func hasForbiddenEnvironment(environment []string) bool {
	seen := make(map[string]struct{}, len(environment))
	for _, item := range environment {
		key, _, found := strings.Cut(item, "=")
		if !found || key == "" || strings.ContainsRune(item, 0) {
			return true
		}
		key = strings.ToUpper(key)
		if _, duplicate := seen[key]; duplicate || key == "JAVA_OPTS" || key == "JAVA_TOOL_OPTIONS" || key == "JDK_JAVA_OPTIONS" || key == "_JAVA_OPTIONS" || key == "CLASSPATH" || key == "LD_PRELOAD" {
			return true
		}
		seen[key] = struct{}{}
	}
	return false
}
