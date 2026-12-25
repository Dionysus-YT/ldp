package agentexecution

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"ldp/internal/servicelog"
)

// outputFileFact 是执行结果的单个文件事实：只含输出目录内的相对路径与字节数，不含内容或校验和。
type outputFileFact struct {
	Path string
	Size uint64
}

// maxOutputFileFacts 限制随结果事件上报的文件清单长度，避免异常输出目录撑大事件载荷。
const maxOutputFileFacts = 100

// maxOutputFilePath 限制单个结果文件相对路径长度；含控制字符或越界时整个结果事实失败关闭。
const maxOutputFilePath = 512

// outputFacts 只读枚举输出目录内的事实：常规文件数量、总字节数与受限相对路径清单。
// 符号链接、读取失败或超限都返回 ok=false，不把未验证事实当作可靠结果。
func outputFacts(path string) (uint64, uint64, []outputFileFact, bool) {
	count, bytes, files, err := scanOutputFacts(path, nil)
	return count, bytes, files, err == nil
}

// scanOutputFacts 在有界清单之外继续检查每一个文件，结果资格不受前 100 项截断影响。
func scanOutputFacts(path string, observe func(outputFileFact)) (uint64, uint64, []outputFileFact, error) {
	var count, bytes uint64
	var files []outputFileFact
	err := filepath.WalkDir(path, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return servicelog.WithCause(errors.New("output contains symbolic link"), "EXPORT_RESULT_SYMLINK_REJECTED", "导出结果包含符号链接，拒绝将其作为结果证据")
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if count == ^uint64(0) {
			return errors.New("output file count overflow")
		}
		count++
		if info.Size() < 0 {
			return servicelog.WithCause(errors.New("invalid output size"), "EXPORT_RESULT_FILE_SIZE_INVALID", "系统返回了无效的导出文件大小")
		}
		size := uint64(info.Size())
		if ^uint64(0)-bytes < size {
			return errors.New("output byte count overflow")
		}
		bytes += size
		relative, err := filepath.Rel(path, current)
		if err != nil || relative == "" || len(relative) > maxOutputFilePath || strings.ContainsAny(relative, "\x00\r\n") {
			return servicelog.WithCause(errors.New("output file path is invalid"), "EXPORT_RESULT_PATH_INVALID", "导出文件相对路径未通过长度或字符校验")
		}
		fact := outputFileFact{Path: filepath.ToSlash(relative), Size: size}
		if observe != nil {
			observe(fact)
		}
		if len(files) < maxOutputFileFacts {
			files = append(files, fact)
		}
		return nil
	})
	return count, bytes, files, err
}

// executionOutputFacts 按输出形态生成结果事实。
// 本地输出继续要求可枚举的非空文件事实；对象存储在 EX-V1 远端清单取证完成前没有本地结果目录，
// 由受控进程正常退出与固定工具成功终态确认结果，文件清单保持空值且不伪造远端对象。
func executionOutputFacts(paths executionPaths, localOutputPath string) (uint64, uint64, []outputFileFact, bool) {
	if paths.StorageOutput {
		return 0, 0, []outputFileFact{}, true
	}
	return outputFacts(localOutputPath)
}

// executionCheckpointPresent 只允许本地输出目录提供检查点事实；对象存储不把临时目录伪装为正式输出目录。
func executionCheckpointPresent(paths executionPaths, localOutputPath string) bool {
	return !paths.StorageOutput && checkpointPresent(localOutputPath)
}

// checkpointPresent 只做存在性/可读性检查：dump.ckpt 必须是输出目录下的常规可读文件。
// 不读取或解析检查点内容；继续资格的最终判定由服务端依据冻结快照完成。
func checkpointPresent(outputPath string) bool {
	if outputPath == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(outputPath, "dump.ckpt"))
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := os.Open(filepath.Join(outputPath, "dump.ckpt"))
	if err != nil {
		return false
	}
	_ = file.Close()
	return true
}
