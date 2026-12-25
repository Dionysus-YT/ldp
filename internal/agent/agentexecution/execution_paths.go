package agentexecution

import (
	"net/url"
	"strings"

	"ldp/internal/executionargv"
	"ldp/internal/outputpath"
)

// executionPaths 是从冻结参数令牌中识别出的受控文件系统路径。
// 日志目录与导出目录均要在启动前核验，避免额外路径参数扩大 Agent 的写入范围。
type executionPaths struct {
	OutputPath    string
	LogPath       string
	TmpPath       string
	StorageOutput bool
}

func executionPathsFromArgv(platform string, argv []string) (executionPaths, bool) {
	paths, ok := executionPathArguments(argv)
	if !ok {
		return executionPaths{}, false
	}
	paths.StorageOutput = isControlledStorageOutputPath(paths.OutputPath)
	if paths.StorageOutput {
		if (paths.LogPath != "" && !outputpath.IsExportOutputPath(platform, paths.LogPath)) || (paths.TmpPath != "" && !outputpath.IsExportOutputPath(platform, paths.TmpPath)) {
			return executionPaths{}, false
		}
		return paths, true
	}
	if !outputpath.IsExportOutputPath(platform, paths.OutputPath) || (paths.LogPath != "" && !outputpath.IsExportOutputPath(platform, paths.LogPath)) || (paths.TmpPath != "" && !outputpath.IsExportOutputPath(platform, paths.TmpPath)) {
		return executionPaths{}, false
	}
	return paths, true
}

func executionPathArguments(argv []string) (executionPaths, bool) {
	if !executionargv.Valid(argv) {
		return executionPaths{}, false
	}
	paths := executionPaths{}
	seen := map[string]bool{}
	for index := 0; index < len(argv); index++ {
		value := argv[index]
		if value != "--file-path" && value != "--log-path" && value != "--tmp-path" {
			continue
		}
		if index+1 >= len(argv) || strings.ContainsRune(argv[index+1], 0) || strings.ContainsAny(argv[index+1], "\r\n") || strings.TrimSpace(argv[index+1]) != argv[index+1] {
			return executionPaths{}, false
		}
		key := "file"
		if value == "--log-path" {
			key = "log"
		} else if value == "--tmp-path" {
			key = "tmp"
		}
		if seen[key] {
			return executionPaths{}, false
		}
		seen[key] = true
		if key == "file" {
			paths.OutputPath = argv[index+1]
		} else if key == "log" {
			paths.LogPath = argv[index+1]
		} else {
			paths.TmpPath = argv[index+1]
		}
		index++
	}
	return paths, paths.OutputPath != ""
}

// isControlledStorageOutputPath 只接受服务端已冻结的四种对象存储 URI 形态。
// URI 参数沿用草稿契约，不在 Agent 侧扩展新的目标或秘密传递方式。
func isControlledStorageOutputPath(value string) bool {
	if len(value) == 0 || len(value) > 4096 || value != strings.TrimSpace(value) || strings.ContainsAny(value, "\x00\r\n") {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || !strings.HasPrefix(parsed.Path, "/") {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "oss", "s3", "cos", "obs":
	default:
		return false
	}
	for key := range parsed.Query() {
		if key != "endpoint" && key != "region" && key != "storage-class" {
			return false
		}
	}
	return true
}
