package agentexecution

import (
	"context"

	"ldp/internal/agent/agentexec"
	"ldp/internal/agent/agentwire"
	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/logstream"
)

// 每类任务只安装自己的脱敏日志观察器和结果判定器。
type taskStreams struct {
	tool           string
	stdout, stderr agentexec.DirectJavaLogStream
	observe        func(logstream.Record)
	finish         func(int64, executionWaitResult) (Outcome, bool, error)
}

func (w *Worker) prepareStreams(ctx context.Context, grant agentwire.ExecutionGrant, input preparedInput, logs *logUploader) (taskStreams, string) {
	tool, parser := "", "direct-java-v1"
	stdout, stderr := agentexec.DirectJavaLogStream{StreamID: grant.ExecutionID, SourceEpoch: 1, ParserVersion: parser}, agentexec.DirectJavaLogStream{StreamID: grant.ExecutionID, SourceEpoch: 2, ParserVersion: parser}

	var streams taskStreams
	switch grant.TaskType {
	case importdomain.TaskType:
		terminal := &normalImportTerminal{}
		// 解析只接收第一层脱敏后的固定工具管道；日志缺口或未知完成标记不能解锁成功。
		tool, parser = "OBLOADER", "obloader-4.3.5-v1"
		stdout.SourceKind, stderr.SourceKind = logstream.SourceLoaderStdout, logstream.SourceLoaderStderr
		stdout.ParserVersion, stderr.ParserVersion = parser, parser
		streams.observe = terminal.observe
		if _, valid := w.normalImportPaths(ctx, grant); !valid {
			return taskStreams{}, "import_input_recheck"
		}

		streams.finish = func(nextSequence int64, wait executionWaitResult) (Outcome, bool, error) {
			return w.finishNormalImport(ctx, grant, nextSequence, wait.exitCode, wait.err, wait.cancelRequested, wait.treeTerminationConfirmed, terminal, logs)
		}
	case directload.TaskType:
		directTerminal := &directLoadTerminal{}
		tool, parser = "OBLOADER_DIRECT_LOAD", directLoadParserVersion
		stdout.SourceKind, stderr.SourceKind = logstream.SourceLoaderStdout, logstream.SourceLoaderStderr
		stdout.ParserVersion, stderr.ParserVersion = parser, parser
		directTerminal.table = grant.DirectLoad.Config.Table
		streams.observe = directTerminal.observe
		// 文件冻结在解析秘密前和启动前分别复核，不能将预检查后的改写默认为原输入。
		if _, valid := w.directLoadPaths(ctx, grant); !valid {
			return taskStreams{}, "direct_load_input_recheck"
		}

		streams.finish = func(nextSequence int64, wait executionWaitResult) (Outcome, bool, error) {
			return w.finishDirectLoad(ctx, grant, nextSequence, wait.exitCode, wait.err, wait.cancelRequested, directTerminal, logs)
		}
	case "OBDUMPER_EXPORT":
		exportResult := &exportTerminal{}
		streams.observe = exportResult.observe
		streams.finish = func(nextSequence int64, wait executionWaitResult) (Outcome, bool, error) {
			return w.finishExport(ctx, grant, nextSequence, wait.exitCode, wait.err, wait.cancelRequested, wait.treeTerminationConfirmed, input.paths, input.localOutput, exportResult, logs)
		}
	default:
		return taskStreams{}, "path_validation"
	}
	streams.tool, streams.stdout, streams.stderr = tool, stdout, stderr
	return streams, ""
}
