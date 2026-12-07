package servicehost

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/servicelog"
)

var (
	errLogDirectoryInvalid = errors.New("运行日志目录路径无效")
	errLogFileInvalid      = errors.New("运行日志路径不是普通文件")
)

// OpenLog 将指定组件的运行日志写入安装根目录下的独立 logs 目录。
// 文件为主输出，交互控制台只接收已经写入文件的副本。
func OpenLog(ctx context.Context, base, service string) (context.Context, func(), error) {
	output, closeLog, err := openLogOutput(base, service, os.Stdout)
	if err != nil {
		fallback := servicelog.Context(ctx, servicelog.New(os.Stderr, service, slog.LevelInfo))
		recordLogFileFailure(fallback, "open", err)
		return ctx, nil, Reported(err)
	}
	level, err := servicelog.Level(os.Getenv(servicelog.LevelEnv))
	logCtx := servicelog.Context(ctx, servicelog.New(output, service, level))
	if err != nil {
		servicelog.Event(logCtx, slog.LevelError, "logging", "log.level_invalid", "OB_DATA_ORCH_LOG_LEVEL 仅接受 DEBUG、INFO、WARN 或 ERROR，服务未启动",
			slog.String("error_code", "INVALID_LOG_LEVEL"))
		closeLog()
		return ctx, nil, Reported(err)
	}
	return logCtx, closeLog, nil
}

// openLogOutput 把控制台作为可替换输出端口，持久日志的权限、追加及错误边界保持一致。
func openLogOutput(base, service string, console io.Writer) (io.Writer, func(), error) {
	directory := filepath.Join(base, "logs")
	if info, err := os.Lstat(directory); err == nil && !info.IsDir() {
		return nil, nil, errLogDirectoryInvalid
	}
	if err := credential.PreparePrivateDirectory(directory); err != nil {
		return nil, nil, err
	}
	path := filepath.Join(directory, service+".log")
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, nil, errLogFileInvalid
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, nil, err
	}
	fallback := servicelog.Context(context.Background(), servicelog.New(os.Stderr, service, slog.LevelInfo))
	output := &serviceLogOutput{file: file, console: console, onFailure: func(err error) {
		recordLogFileFailure(fallback, "write", err)
	}}
	return output, func() {
		if err := file.Close(); err != nil {
			recordLogFileFailure(fallback, "close", err)
		}
	}, nil
}

func recordLogFileFailure(ctx context.Context, operation string, err error) {
	event, message, code := "log.open_failed", "无法打开运行日志文件，服务未启动", "LOG_OPEN_FAILED"
	switch operation {
	case "write":
		event, message, code = "log.write_failed", "本条运行日志未完整写入文件", "LOG_WRITE_FAILED"
	case "close":
		event, message, code = "log.close_failed", "关闭运行日志文件句柄时失败", "LOG_CLOSE_FAILED"
	}
	var cause servicelog.Cause
	switch {
	case errors.Is(err, errLogDirectoryInvalid):
		cause = servicelog.Cause{Code: "LOG_DIRECTORY_INVALID", Message: "logs 路径必须指向实际目录"}
	case errors.Is(err, errLogFileInvalid):
		cause = servicelog.Cause{Code: "LOG_FILE_INVALID", Message: "运行日志路径必须指向普通文件"}
	default:
		cause = servicelog.Diagnose(err, servicelog.Cause{Code: code, Message: message})
		if cause.Code != code {
			cause.Message = message + "，" + cause.Message
		}
	}
	servicelog.Event(ctx, slog.LevelError, "logging", event, cause.Message,
		append(cause.Fields(err), slog.String("stage", operation))...)
}

type reportedError struct{ error }

func (err reportedError) Unwrap() error { return err.error }

// Reported 标记已记录诊断的错误，入口可继续传递退出状态而不重复打印。
func Reported(err error) error { return reportedError{err} }

// ReportCommandError 在服务文件尚不可用或命令独立运行时输出安全的诊断。
func ReportCommandError(service string, err error) {
	var reported reportedError
	if errors.As(err, &reported) {
		return
	}
	ctx := servicelog.Context(context.Background(), servicelog.New(os.Stderr, service, slog.LevelInfo))
	cause := servicelog.Diagnose(err, servicelog.Cause{Code: "SERVICE_ENTRY_FAILED", Message: "组件入口退出，未完成请求的启动或维护操作"})
	servicelog.Event(ctx, slog.LevelError, "service", "service.command_failed", cause.Message,
		cause.Fields(err)...)
}

// serviceLogOutput 以持久文件为主输出，控制台仅作为交互启动时的可选副本。
type serviceLogOutput struct {
	file        io.Writer
	console     io.Writer
	onFailure   func(error)
	writeFailed bool
}

// Write 先保留文件写入结果；后台服务的控制台句柄不可用时仍须完整记录日志。
func (output *serviceLogOutput) Write(content []byte) (int, error) {
	n, err := output.file.Write(content)
	if err == nil && n != len(content) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if !output.writeFailed && output.onFailure != nil {
			output.onFailure(err)
		}
		output.writeFailed = true
		return n, err
	}
	output.writeFailed = false
	if output.console != nil {
		// 可选控制台失败不覆盖持久日志成功，文件错误则仍向调用方传播。
		_, _ = output.console.Write(content)
	}
	return n, nil
}
