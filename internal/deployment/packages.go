package deployment

import (
	"archive/zip"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"ob-data-orch/internal/buildinfo"
	"ob-data-orch/internal/servertrust"
	"ob-data-orch/internal/servicelog"
)

const agentPackagePrefix = "/" + buildinfo.AgentName + "-"

func (b *Browser) agentPackage(w http.ResponseWriter, r *http.Request, packages, data string) {
	name := strings.TrimPrefix(r.URL.Path, agentPackagePrefix)
	// 下载名称和分发目录采用操作系统与 lscpu 架构名，Go 的 GOARCH 值仅用于构建。
	targets := map[string]string{"windows-x86_64.zip": "windows-x86_64", "linux-x86_64.zip": "linux-x86_64", "linux-aarch64.zip": "linux-aarch64"}
	target, ok := targets[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	executable := buildinfo.AgentName
	if target == "windows-x86_64" {
		executable += ".exe"
	}
	path := filepath.Join(packages, target, executable)
	binary, err := os.Open(path)
	if err != nil {
		recordPackageFailure(r, target, "binary_open", "无法读取目标平台的 Agent 二进制", err)
		http.Error(w, "此平台安装包尚未构建", http.StatusServiceUnavailable)
		return
	}
	defer binary.Close()
	ca, err := os.ReadFile(filepath.Join(data, servertrust.FileName))
	if err != nil {
		recordPackageFailure(r, target, "ca_read", "无法读取待随包分发的控制面 CA", err)
		http.Error(w, "服务信任配置不可用", 503)
		return
	}
	// 三个平台继承同一部署能力配置；节点权限、运行时与任务预检查仍分别复核。
	config, _ := json.Marshal(map[string]any{
		"formatVersion": "agent-bundle-config-v1", "controlPlaneUrl": b.settings.PublicURL,
		"controlPlaneCaFile": servertrust.FileName, "stateDirectory": "data/agent-security",
		"realExecutionEnabled":         b.settings.RealExecutionEnabled,
		"normalImportExecutionEnabled": b.settings.RealExecutionEnabled && b.settings.NormalImportExecutionEnabled,
		"directLoadProbeEnabled":       b.settings.RealExecutionEnabled && b.settings.DirectLoadProbeEnabled,
		"directLoadExecutionEnabled":   b.settings.RealExecutionEnabled && b.settings.DirectLoadProbeEnabled && b.settings.DirectLoadExecutionEnabled,
	})
	launcher := "启动.cmd"
	if target != "windows-x86_64" {
		launcher = "start.sh"
	}
	files := map[string][]byte{servertrust.FileName: ca, "agent-config.json": config}
	for _, file := range []string{launcher, "manage.ps1"} {
		if target != "windows-x86_64" && file == "manage.ps1" {
			continue
		}
		content, err := os.ReadFile(filepath.Join(packages, target, file))
		if err != nil {
			recordPackageFailure(r, target, "launcher_read", "无法读取待打包的 Agent 启动入口", err)
			http.Error(w, "安装入口缺失，请重新构建安装包", 503)
			return
		}
		files[file] = content
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="ldp_agent-`+name+`"`)
	if r.Method == http.MethodHead {
		return
	}
	archive := zip.NewWriter(w)
	header := &zip.FileHeader{Name: executable, Method: zip.Deflate}
	header.SetMode(0755)
	entry, err := archive.CreateHeader(header)
	if err != nil {
		recordPackageFailure(r, target, "archive_header", "Agent 包未完整生成，无法创建压缩条目", err)
		return
	}
	if _, err = io.Copy(entry, binary); err != nil {
		recordPackageFailure(r, target, "binary_copy", "Agent 包未完整生成，二进制复制中断", err)
		return
	}
	for name, content := range files {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		if name == "start.sh" {
			header.SetMode(0755)
		} else {
			header.SetMode(0600)
		}
		entry, err := archive.CreateHeader(header)
		if err != nil {
			recordPackageFailure(r, target, "archive_header", "Agent 包未完整生成，无法创建压缩条目", err)
			return
		}
		if _, err = entry.Write(content); err != nil {
			recordPackageFailure(r, target, "archive_write", "Agent 包未完整生成，压缩条目写入中断", err)
			return
		}
	}
	if err := archive.Close(); err != nil {
		recordPackageFailure(r, target, "archive_close", "Agent 包未完整发送，压缩目录写入未获确认", err)
	}
}

func recordPackageFailure(r *http.Request, target, stage, operation string, err error) {
	if r.Context().Err() != nil {
		return
	}
	cause := servicelog.Diagnose(err, servicelog.Cause{})
	if cause.Code == "" {
		cause.Code = "AGENT_PACKAGE_" + strings.ToUpper(stage) + "_FAILED"
	} else {
		operation += "，" + cause.Message
	}
	servicelog.Event(r.Context(), slog.LevelError, "package_distribution", "agent.package_failed", operation,
		append(cause.Fields(err), slog.String("target_platform", target), slog.String("stage", stage))...)
}
