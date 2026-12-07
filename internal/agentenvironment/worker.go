// Package agentenvironment 运行节点启用前唯一允许的固定本机环境核验。
// 它只执行固定布局检查和当前检查获明确授权的版本查询，不连接数据库或执行数据任务。
package agentenvironment

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"ob-data-orch/internal/agentlocalpreflight"
	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/nodefacts"
	"ob-data-orch/internal/servicelog"
)

var (
	// ErrInvalidConfiguration 表示本机身份、时钟或固定运行时核验器缺失。
	ErrInvalidConfiguration = errors.New("节点环境检查 Worker 配置无效")
	// ErrWorkerBusy 表示同一 Agent 进程正在回传一条固定环境检查。
	ErrWorkerBusy = errors.New("节点环境检查 Worker 正在运行")
	// ErrCompletionRejected 表示控制面没有确认固定检查结果。
	ErrCompletionRejected = errors.New("节点环境检查结果上报失败")
)

// Protocol 将 Worker 限制为读取受保护身份和回传一条固定稳定结果。
// 它不提供领取任务、解析秘密、启动命令或访问任意本机文件的能力。
type Protocol interface {
	AgentIdentity() (agentwire.AgentIdentity, error)
	CompleteExecutionNodeEnvironmentCheck(context.Context, string, string, int64, string, string, time.Time) error
}

// Worker 在心跳返回明确检查标识后运行固定工具运行时核验。
// Agent 只使用本机管理员配置的 Java、Connector/J 和 OBDUMPER 布局，控制面不会下发路径。
type Worker struct {
	Inspector Inspector
	Protocol  Protocol
	Runtime   agentlocalpreflight.RuntimeValidator
	Clock     func() time.Time
	BootID    string

	mu      sync.Mutex
	running bool
}

// Run 将控制面心跳返回的单个检查标识绑定到当前 Agent 身份和事实版本。
// 空标识表示当前没有待处理工作；运行时异常会转换为稳定失败码，不向控制面泄露本机细节。
func (w *Worker) Run(ctx context.Context, checkID string, factsRevision int64) (bool, error) {
	return w.RunWithInspection(ctx, checkID, factsRevision, false)
}

// RunWithInspection 仅消费控制面对本次检查确认的固定版本许可；持续授权的自动复验也必须取得该许可。
func (w *Worker) RunWithInspection(ctx context.Context, checkID string, factsRevision int64, probeAllowed bool) (bool, error) {
	if strings.TrimSpace(checkID) == "" {
		return false, nil
	}
	if w == nil || !w.enter() {
		return false, agentwire.OperationFailure(ErrWorkerBusy, "ENVIRONMENT_CHECK_WORKER_BUSY", "环境检查 Worker 已占用，跳过检查", nil)
	}
	defer w.leave()
	if probeAllowed && w.Inspector == nil {
		return false, agentwire.OperationFailure(ErrInvalidConfiguration, "ENVIRONMENT_INSPECTOR_REQUIRED", "控制面授权了版本检查，但本机未配置固定检查器", nil)
	}
	if w.Protocol == nil || w.Runtime == nil || w.Clock == nil || !validOpaque(w.BootID, 256) || !validOpaque(checkID, 256) || strings.ContainsAny(checkID, "/\\?#:") || factsRevision < 1 {
		return false, agentwire.OperationFailure(ErrInvalidConfiguration, "ENVIRONMENT_CHECK_CONFIGURATION_INVALID", "环境检查的本机依赖或检查标识未通过校验", nil)
	}
	identity, err := w.Protocol.AgentIdentity()
	if err != nil || !validOpaque(identity.AgentID, 256) || !validOpaque(identity.NodeID, 256) {
		return false, agentwire.OperationFailure(ErrInvalidConfiguration, "ENVIRONMENT_CHECK_IDENTITY_INVALID", "本机机器身份未通过校验，未运行环境检查", err)
	}
	ctx = servicelog.With(ctx, slog.String("environment_check_id", checkID))
	status, code := runtimeResult(ctx, w.Runtime)
	if w.Inspector != nil {
		report, err := w.Inspector.Inspect(ctx, probeAllowed)
		if err == nil && report != nil {
			report.CheckID = checkID
			// 逐项采集不能覆盖原有平台布局失败，尤其是 Windows Hadoop 本地库校验。
			for index := range report.Items {
				if report.Items[index].Kind == "RUNTIME_LAYOUT" && status != "PASSED" {
					report.Items[index].Status, report.Items[index].Code = "FAILED", "CONFIG_INVALID"
					if code == "TOOL_RUNTIME_UNAVAILABLE" {
						report.Items[index].Status, report.Items[index].Code = "UNKNOWN", "SAMPLING_UNAVAILABLE"
					}
				}
			}
			if nodefacts.ValidateInspection(report) != nil {
				return true, agentwire.OperationFailure(ErrInvalidConfiguration, "ENVIRONMENT_INSPECTION_REPORT_INVALID", "环境检查清单未通过固定字段校验，未上报", nil)
			}
			status, code = nodefacts.InspectionResult(report)
			if detailed, ok := w.Protocol.(interface {
				CompleteExecutionNodeEnvironmentInspection(context.Context, string, string, int64, string, string, time.Time, *nodefacts.RuntimeInspection) error
			}); ok {
				if err := detailed.CompleteExecutionNodeEnvironmentInspection(ctx, w.BootID, checkID, factsRevision, status, code, w.Clock().UTC(), report); err != nil {
					return true, agentwire.OperationFailure(ErrCompletionRejected, "ENVIRONMENT_INSPECTION_UNCONFIRMED", "控制面未确认逐项环境检查结果", err)
				}
				for _, item := range report.Items {
					if item.Status != "PASSED" {
						servicelog.Event(ctx, slog.LevelWarn, "environment", "environment.item_not_ready", "环境检查项未就绪，回执已确认",
							slog.String("check", item.Kind), slog.String("state", item.Status), slog.String("error_code", item.Code))
					}
				}
				return true, nil
			}
			return true, agentwire.OperationFailure(ErrInvalidConfiguration, "ENVIRONMENT_INSPECTION_PROTOCOL_UNSUPPORTED", "当前机器协议无法提交逐项环境检查结果", nil)
		}
		reason := agentwire.OperationDiagnostic("ENVIRONMENT_INSPECTION_REPORT_UNAVAILABLE", "环境检查清单不可用，待上报失败状态", err)
		servicelog.Event(ctx, slog.LevelWarn, "environment", "environment.inspection_failed", reason.Message, reason.Fields()...)
		status, code = "FAILED", "TOOL_RUNTIME_UNAVAILABLE"
	}
	if err := w.Protocol.CompleteExecutionNodeEnvironmentCheck(ctx, w.BootID, checkID, factsRevision, status, code, w.Clock().UTC()); err != nil {
		return true, agentwire.OperationFailure(ErrCompletionRejected, "ENVIRONMENT_CHECK_RESULT_UNCONFIRMED", "控制面未确认固定环境检查结果", err)
	}
	if status != "PASSED" {
		servicelog.Event(ctx, slog.LevelWarn, "environment", "environment.runtime_not_ready", "工具运行时核验未通过，回执已确认",
			slog.String("error_code", code), slog.String("state", status))
	}
	return true, nil
}

func (w *Worker) enter() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running {
		return false
	}
	w.running = true
	return true
}

func (w *Worker) leave() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running = false
}

func runtimeResult(ctx context.Context, runtime agentlocalpreflight.RuntimeValidator) (string, string) {
	if ctx == nil || ctx.Err() != nil || runtime == nil {
		return "FAILED", "TOOL_RUNTIME_UNAVAILABLE"
	}
	err := runtime.Validate(ctx)
	if err == nil {
		return "PASSED", "TOOL_RUNTIME_READY"
	}
	if errors.Is(err, agentlocalpreflight.ErrToolRuntimeInvalid) {
		return "FAILED", "TOOL_RUNTIME_INVALID"
	}
	return "FAILED", "TOOL_RUNTIME_UNAVAILABLE"
}

func validOpaque(value string, maximum int) bool {
	return value != "" && len(value) <= maximum && value == strings.TrimSpace(value) && !strings.ContainsRune(value, 0) && !strings.ContainsAny(value, "\r\n")
}
