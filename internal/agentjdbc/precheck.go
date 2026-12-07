// Package agentjdbc 将固定 JDBC 连接探针适配为 Agent 的数据库与对象预检查。
// 它只处理短时秘密槽位和受控子进程边界；探针仅生成固定元数据、零行结构和弱读常量检查，不执行外部 SQL 或 OBDUMPER。
package agentjdbc

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"ob-data-orch/internal/agentpreflight"
	"ob-data-orch/internal/agentstate"
	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/jdbcprobe"
	"ob-data-orch/internal/servicelog"
)

const (
	EvidenceDatabaseConnected   = "DATABASE_CONNECTED"
	EvidenceDatabaseFailed      = "DATABASE_CONNECTION_FAILED"
	EvidenceDatabaseUnavailable = "DATABASE_CONNECTION_UNAVAILABLE"
	EvidenceObjectAccessible    = "OBJECT_ACCESSIBLE"
	EvidenceObjectNotAccessible = "OBJECT_NOT_ACCESSIBLE"
	EvidenceObjectUnavailable   = "OBJECT_ACCESS_UNAVAILABLE"
)

var ErrUnsupportedCheck = errors.New("JDBC 预检查不支持该检查项")

// Connection 是控制面在有效预检查租约内短时解析的数据库连接输入。
// 它不能被写入日志、任务快照、工作区文件、命令行参数或环境变量。
type Connection struct {
	Host     string
	Port     int
	Username []byte
	Password []byte
	// SysUsername/SysPassword 只用于固定 sys 视图权限检查，返回前清零。
	SysUsername []byte
	SysPassword []byte
}

// SecretResolver 只解析与当前冻结预检查绑定匹配的数据库连接槽位。
// 其正式实现必须校验租约、节点、Agent、凭据 revision 与配置指纹，且不得缓存明文。
type SecretResolver interface {
	ResolveDatabaseConnection(context.Context, agentstate.PrecheckBinding) (Connection, error)
}

// BatchPreflightRunner 为全部冻结对象共用的 JDBC 进程与连接保留窄的可替换边界。
// 生产默认实现只允许复用一次安装的资产调用 jdbcprobe.TestBatchPreflight。
type BatchPreflightRunner func(context.Context, credential.Workspace, jdbcprobe.Runtime, jdbcprobe.BatchPreflightRequest) (jdbcprobe.PreflightResult, error)

// ConnectionRunner 是 ALL 范围的数据库级可达性探测边界。
// 生产默认实现只允许复用一次安装的资产调用 jdbcprobe.TestConnection，不携带对象输入。
type ConnectionRunner func(context.Context, credential.Workspace, jdbcprobe.Runtime, jdbcprobe.Request) (jdbcprobe.Result, error)

// PrecheckProbe 实现固定 DATABASE_CONNECTIVITY 与 OBJECT_ACCESS 检查。
// 同一实例只能为一个冻结请求解析一次槽位；SPECIFIED 范围在单个进程和连接中核对全部对象，
// 普通 ALL 范围仅验证连接；启用读取参数时固定探针枚举冻结数据库中的表并复核前置条件。
type PrecheckProbe struct {
	WorkspaceRoot string
	Runtime       jdbcprobe.Runtime
	Resolver      SecretResolver
	RunBatch      BatchPreflightRunner
	RunConnection ConnectionRunner
	// RunParameters 仅固定专家参数探针可替换，普通连接检查不能代替它。
	RunParameters func(context.Context, credential.Workspace, jdbcprobe.Runtime, jdbcprobe.ParameterPreflightRequest) (jdbcprobe.PreflightResult, error)

	mu    sync.Mutex
	state jdbcState
}

type jdbcState struct {
	request   jdbcRequestIdentity
	running   bool
	completed bool
	database  agentpreflight.Result
	object    agentpreflight.Result
}

type jdbcRequestIdentity struct {
	precheckID        string
	binding           agentstate.PrecheckBinding
	compatibilityMode jdbcprobe.CompatibilityMode
	database          string
	// 对象清单使用字节长度前缀，避免含逗号的名称与多对象清单碰撞。
	objects         string
	objectTypes     string
	contentKind     string
	weakRead        bool
	enableHiddenPk  bool
	addExtraMessage bool
	includeColumns  string
	excludeColumns  string
	partitions      string
}

func newJdbcRequestIdentity(request agentpreflight.Request) jdbcRequestIdentity {
	return jdbcRequestIdentity{
		precheckID:        request.PrecheckID,
		binding:           request.Binding,
		compatibilityMode: jdbcprobe.CompatibilityMode(request.CompatibilityMode),
		database:          request.Database,
		objects:           encodeRequestList(request.Objects),
		objectTypes:       encodeRequestList(request.ObjectTypes),
		contentKind:       request.ContentKind,
		weakRead:          request.WeakRead, enableHiddenPk: request.EnableHiddenPk, addExtraMessage: request.AddExtraMessage,
		includeColumns: encodeRequestList(request.IncludeColumnNames), excludeColumns: encodeRequestList(request.ExcludeColumnNames), partitions: encodeRequestList(request.Partitions),
	}
}

func encodeRequestList(values []string) string {
	var encoded strings.Builder
	for _, value := range values {
		encoded.WriteString(strconv.Itoa(len(value)))
		encoded.WriteByte(':')
		encoded.WriteString(value)
	}
	return encoded.String()
}

// Probe 执行短时 JDBC 连接、固定对象元数据和零行读取验证，并始终以安全状态码投影失败。
// 返回值不含连接地址、用户名、密码、JDBC URL、Java 异常或数据库对象信息。
func (p *PrecheckProbe) Probe(ctx context.Context, check agentpreflight.CheckID, request agentpreflight.Request) (agentpreflight.Result, error) {
	switch check {
	case agentpreflight.CheckDatabaseConnectivity:
		return p.databaseResult(ctx, request), nil
	case agentpreflight.CheckObjectAccess:
		return p.objectResult(request), nil
	default:
		return agentpreflight.Result{}, ErrUnsupportedCheck
	}
}

func (p *PrecheckProbe) databaseResult(ctx context.Context, request agentpreflight.Request) agentpreflight.Result {
	if p == nil || p.Resolver == nil || strings.TrimSpace(p.WorkspaceRoot) == "" {
		recordPrecheckDiagnostic(ctx, request.PrecheckID, "configuration", "")
		return unavailableDatabaseResult()
	}
	identity := newJdbcRequestIdentity(request)
	p.mu.Lock()
	if p.state.completed {
		if p.state.request != identity {
			p.mu.Unlock()
			return unavailableDatabaseResult()
		}
		result := p.state.database
		p.mu.Unlock()
		return result
	}
	if p.state.running {
		p.mu.Unlock()
		return unavailableDatabaseResult()
	}
	p.state.request = identity
	p.state.running = true
	p.mu.Unlock()

	database, object := p.runPreflight(ctx, request)
	p.mu.Lock()
	p.state.running = false
	p.state.completed = true
	p.state.database = database
	p.state.object = object
	p.mu.Unlock()
	return database
}

func (p *PrecheckProbe) objectResult(request agentpreflight.Request) agentpreflight.Result {
	if p == nil {
		return unavailableObjectResult()
	}
	identity := newJdbcRequestIdentity(request)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.state.completed || p.state.request != identity {
		return unavailableObjectResult()
	}
	return p.state.object
}

func (p *PrecheckProbe) runPreflight(ctx context.Context, request agentpreflight.Request) (databaseResult agentpreflight.Result, objectResult agentpreflight.Result) {
	workspace, err := credential.CreateWorkspace(p.WorkspaceRoot, request.PrecheckID)
	if err != nil {
		recordPrecheckDiagnostic(ctx, request.PrecheckID, "workspace_create", "")
		return unavailableDatabaseResult(), unavailableObjectResult()
	}
	defer func() {
		if cleanupErr := workspace.Cleanup(); cleanupErr != nil {
			recordPrecheckDiagnostic(ctx, request.PrecheckID, "workspace_cleanup", "")
			databaseResult = unavailableDatabaseResult()
			objectResult = unavailableObjectResult()
		}
	}()

	connection, resolveErr := p.Resolver.ResolveDatabaseConnection(ctx, request.Binding)
	defer credential.Zero(connection.Username)
	defer credential.Zero(connection.Password)
	defer credential.Zero(connection.SysUsername)
	defer credential.Zero(connection.SysPassword)
	if resolveErr != nil {
		recordPrecheckDiagnostic(ctx, request.PrecheckID, "secret_resolution", "")
		return unavailableDatabaseResult(), unavailableObjectResult()
	}
	jdbcConnection := jdbcprobe.Request{
		Host:     connection.Host,
		Port:     connection.Port,
		Username: connection.Username,
		Password: connection.Password,
	}
	// 同一预检查的多个冻结对象共用工作区和不可变探针资产；重复 Install 会触发 O_EXCL 失败关闭。
	probePath, probeDigest, installErr := jdbcprobe.Install(workspace)
	if installErr != nil {
		return unavailableDatabaseResult(), unavailableObjectResult()
	}
	runtime := p.Runtime
	runtime.ProbePath = probePath
	runtime.ProbeSHA256 = probeDigest
	if request.WeakRead || request.EnableHiddenPk || request.AddExtraMessage {
		return p.runParameterPreflight(ctx, workspace, runtime, request, connection)
	}
	// ALL 范围：只用冻结连接探针完成数据库级可达性检查；对象结论由可达性投影，
	// 逐对象枚举由工具运行时完成，预检查不代替运行时事实。
	if len(request.Objects) == 0 {
		runConnection := p.RunConnection
		if runConnection == nil {
			runConnection = func(ctx context.Context, _ credential.Workspace, runtime jdbcprobe.Runtime, request jdbcprobe.Request) (jdbcprobe.Result, error) {
				return jdbcprobe.TestConnection(ctx, runtime, request)
			}
		}
		if _, runErr := runConnection(ctx, workspace, runtime, jdbcConnection); runErr != nil {
			if errors.Is(runErr, jdbcprobe.ErrConnectionFailed) {
				return failedDatabaseResult(), unavailableObjectResult()
			}
			recordPrecheckDiagnostic(ctx, request.PrecheckID, "connection_probe", probeErrorCategory(runErr))
			return unavailableDatabaseResult(), unavailableObjectResult()
		}
		return connectedDatabaseResult(), agentpreflight.Result{Check: agentpreflight.CheckObjectAccess, Status: agentpreflight.StatusPassed, EvidenceCode: EvidenceObjectAccessible}
	}
	objects := make([]jdbcprobe.PreflightObject, 0, len(request.Objects))
	for index, object := range request.Objects {
		objectType := "TABLE"
		if len(request.ObjectTypes) != 0 {
			objectType = request.ObjectTypes[index]
		}
		objects = append(objects, jdbcprobe.PreflightObject{Type: objectType, Name: object})
	}
	run := p.RunBatch
	if run == nil {
		run = func(ctx context.Context, _ credential.Workspace, runtime jdbcprobe.Runtime, request jdbcprobe.BatchPreflightRequest) (jdbcprobe.PreflightResult, error) {
			return jdbcprobe.TestBatchPreflight(ctx, runtime, request)
		}
	}
	result, runErr := run(ctx, workspace, runtime, jdbcprobe.BatchPreflightRequest{
		Connection: jdbcConnection, CompatibilityMode: jdbcprobe.CompatibilityMode(request.CompatibilityMode),
		Database: request.Database, Objects: objects,
		IncludeColumnNames: append([]string(nil), request.IncludeColumnNames...), ExcludeColumnNames: append([]string(nil), request.ExcludeColumnNames...), Partitions: append([]string(nil), request.Partitions...),
	})
	if runErr != nil {
		if errors.Is(runErr, jdbcprobe.ErrConnectionFailed) {
			return failedDatabaseResult(), unavailableObjectResult()
		}
		recordPrecheckDiagnostic(ctx, request.PrecheckID, "batch_object_probe", probeErrorCategory(runErr))
		return unavailableDatabaseResult(), unavailableObjectResult()
	}
	switch result.ObjectAccess {
	case jdbcprobe.ObjectAccessible:
		if len(request.IncludeColumnNames) > 0 || len(request.ExcludeColumnNames) > 0 || len(request.Partitions) > 0 {
			return connectedDatabaseResult(), agentpreflight.Result{Check: agentpreflight.CheckObjectAccess, Status: agentpreflight.StatusPassed, EvidenceCode: "OBJECT_SELECTION_VERIFIED"}
		}
		return connectedDatabaseResult(), agentpreflight.Result{Check: agentpreflight.CheckObjectAccess, Status: agentpreflight.StatusPassed, EvidenceCode: EvidenceObjectAccessible}
	case jdbcprobe.ObjectNotAccessible:
		if len(request.IncludeColumnNames) > 0 || len(request.ExcludeColumnNames) > 0 || len(request.Partitions) > 0 {
			return connectedDatabaseResult(), agentpreflight.Result{Check: agentpreflight.CheckObjectAccess, Status: agentpreflight.StatusFailed, EvidenceCode: "OBJECT_SELECTION_REJECTED"}
		}
		return connectedDatabaseResult(), agentpreflight.Result{Check: agentpreflight.CheckObjectAccess, Status: agentpreflight.StatusFailed, EvidenceCode: EvidenceObjectNotAccessible}
	default:
		return connectedDatabaseResult(), unavailableObjectResult()
	}
}

func recordPrecheckDiagnostic(ctx context.Context, id, stage, category string) {
	if ctx.Err() == nil {
		message := jdbcPrecheckStages[stage]
		if reason := jdbcPrecheckReasons[category]; reason != "" {
			message += "，" + reason
		}
		servicelog.Event(ctx, slog.LevelWarn, "precheck", "precheck.database_probe_unavailable", message,
			slog.String("precheck_id", id), slog.String("stage", stage), slog.String("category", category),
			slog.String("error_code", "PRECHECK_JDBC_"+strings.ToUpper(stage)+"_FAILED"))
	}
}

var jdbcPrecheckStages = map[string]string{
	"configuration":      "固定数据库预检查的运行配置未准备完成",
	"workspace_create":   "固定数据库预检查无法创建私有探针目录",
	"workspace_cleanup":  "固定数据库预检查无法清理私有探针目录",
	"secret_resolution":  "固定数据库预检查未确认解析凭据槽位",
	"connection_probe":   "固定 JDBC 连接探针未提供有效结果",
	"batch_object_probe": "固定 JDBC 对象批量核验未提供有效结果",
}

var jdbcPrecheckReasons = map[string]string{
	"invalid_runtime":    "探针运行时未通过校验",
	"invalid_request":    "探针输入不符合固定请求约束",
	"driver_unavailable": "固定 JDBC 驱动未能加载",
	"probe_failed":       "探针执行未返回可核验的响应",
}

// probeErrorCategory 只输出固定错误类别，避免将 JDBC 异常、连接输入或对象名称写入服务日志。
func probeErrorCategory(err error) string {
	switch {
	case errors.Is(err, jdbcprobe.ErrInvalidRuntime):
		return "invalid_runtime"
	case errors.Is(err, jdbcprobe.ErrInvalidRequest):
		return "invalid_request"
	case errors.Is(err, jdbcprobe.ErrDriverUnavailable):
		return "driver_unavailable"
	default:
		return "probe_failed"
	}
}

func connectedDatabaseResult() agentpreflight.Result {
	return agentpreflight.Result{Check: agentpreflight.CheckDatabaseConnectivity, Status: agentpreflight.StatusPassed, EvidenceCode: EvidenceDatabaseConnected}
}

func failedDatabaseResult() agentpreflight.Result {
	return agentpreflight.Result{Check: agentpreflight.CheckDatabaseConnectivity, Status: agentpreflight.StatusFailed, EvidenceCode: EvidenceDatabaseFailed}
}

func unavailableDatabaseResult() agentpreflight.Result {
	return agentpreflight.Result{Check: agentpreflight.CheckDatabaseConnectivity, Status: agentpreflight.StatusUnknown, EvidenceCode: EvidenceDatabaseUnavailable}
}

func unavailableObjectResult() agentpreflight.Result {
	return agentpreflight.Result{Check: agentpreflight.CheckObjectAccess, Status: agentpreflight.StatusUnknown, EvidenceCode: EvidenceObjectUnavailable}
}
