package precheckworker

import (
	"context"
	"log/slog"

	"ldp/internal/agentpreflight"
	"ldp/internal/precheckcontract"
	"ldp/internal/servicelog"
)

func recordInvalidPrecheckReport(ctx context.Context, id string, err error) {
	if ctx.Err() != nil {
		return
	}
	cause := servicelog.Diagnose(err, servicelog.Cause{Code: "PRECHECK_REPORT_INVALID", Message: "预检查报告无效，上报未通过结果"})
	servicelog.Event(ctx, slog.LevelWarn, "precheck", "precheck.report_invalid", cause.Message,
		append(cause.Fields(err), slog.String("precheck_id", id))...)
}

func recordPrecheckResult(ctx context.Context, report agentpreflight.Report) {
	for _, result := range report.Results {
		if result.Status == agentpreflight.StatusPassed {
			continue
		}
		message := precheckReasons[result.EvidenceCode]
		if message == "" {
			message = "固定预检查项未取得通过证据"
		}
		servicelog.Event(ctx, slog.LevelWarn, "precheck", "precheck.item_not_passed", message+"，回执已确认",
			slog.String("precheck_id", report.PrecheckID), slog.String("check", string(result.Check)),
			slog.String("state", string(result.Status)), slog.String("error_code", result.EvidenceCode))
	}
}

// 只解释已经通过共享契约校验的固定证据码。
var precheckReasons = map[string]string{
	"DATABASE_CONNECTION_FAILED":                          "固定数据库探针未能建立会话",
	"DATABASE_CONNECTION_UNAVAILABLE":                     "固定数据库探针未取得可核验的连接结果",
	"OBJECT_NOT_ACCESSIBLE":                               "数据库探针未确认对象可访问",
	"OBJECT_SELECTION_REJECTED":                           "所选对象、列或分区未通过数据库核验",
	"OBJECT_ACCESS_UNAVAILABLE":                           "固定探针未取得对象访问结果",
	"TOOL_RUNTIME_INVALID":                                "Java、驱动或工具布局不符合当前任务要求",
	"TOOL_RUNTIME_UNAVAILABLE":                            "无法完成 Java、驱动或工具布局核验",
	"NODE_RESOURCE_INSUFFICIENT":                          "节点资源低于执行所需额度",
	"NODE_RESOURCE_UNAVAILABLE":                           "节点资源指标未取得有效样本",
	"OUTPUT_PATH_NOT_WRITABLE":                            "固定写入核验未能写入输出目录",
	"OUTPUT_PATH_UNAVAILABLE":                             "输出目录无法安全定位或读取",
	"OUTPUT_PATH_NOT_EMPTY":                               "输出目录含现有内容，未通过空目录检查",
	"OUTPUT_SPACE_INSUFFICIENT":                           "输出目录所在磁盘可用空间不足",
	"OUTPUT_SPACE_UNAVAILABLE":                            "输出目录可用空间无法核验",
	"STORAGE_ENDPOINT_UNREACHABLE":                        "对象存储端点未能建立 TCP 连接",
	"STORAGE_CONNECTIVITY_UNAVAILABLE":                    "对象存储固定连通性检查未取得结果",
	"STORAGE_CREDENTIAL_REJECTED":                         "对象存储拒绝凭据校验",
	"STORAGE_AUTH_UNAVAILABLE":                            "对象存储凭据检查未取得可核验结果",
	"STORAGE_WRITE_REJECTED":                              "对象存储写入权限检查未通过",
	"STORAGE_WRITE_UNAVAILABLE":                           "对象存储写入检查未取得可核验结果",
	"STORAGE_WRITE_CLEANUP_UNCONFIRMED":                   "对象存储写入检查后的清理未获确认",
	precheckcontract.EvidenceBlockedByTool:                "工具环境未通过，未执行依赖工具的数据库检查",
	precheckcontract.EvidenceBlockedByDatabase:            "数据库连接未通过，未执行对象检查",
	precheckcontract.EvidenceBlockedByInputFiles:          "未取得有效文件清单，未执行普通导入数据库相关检查",
	precheckcontract.EvidenceImportInputIncomplete:        "未匹配完整输入集合，请核对导入内容、格式、文件名和对象范围",
	precheckcontract.EvidenceImportPathUnavailable:        "无法安全访问输入路径，请核对路径拼写、节点允许目录和读取权限",
	"IMPORT_REJECTED":                                     "导入检查未通过，请核对对应配置和节点文件访问条件",
	precheckcontract.EvidenceBlockedByOutputPath:          "输出目录未通过校验，未执行依赖目录的检查",
	precheckcontract.EvidenceBlockedByStorageConnectivity: "对象存储端点连通性未通过，未执行凭据检查",
	precheckcontract.EvidenceBlockedByStorageAuth:         "对象存储凭据校验未通过，未执行写权限检查",
}
