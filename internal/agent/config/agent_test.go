package config

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadAgentRuntimeRequiresLocalAbsoluteInstallationPaths(t *testing.T) {
	javaPath, toolHome := agentRuntimePaths()
	config, err := LoadAgentRuntimeFromLocalConfiguration(javaPath, toolHome, func(key string) (string, bool) {
		switch key {
		case "ProgramData":
			return `C:\ProgramData`, true
		case "SystemRoot":
			return `C:\Windows`, true
		case "HADOOP_HOME":
			return agentHadoopHome(), runtime.GOOS == "windows"
		case "HOME":
			return "/home/agent", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("LoadAgentRuntimeFromLocalConfiguration() 错误 = %v", err)
	}
	if config.JavaPath != filepath.Clean(javaPath) || config.ToolHome != filepath.Clean(toolHome) || config.WorkspaceRoot == "" || len(config.Environment) == 0 {
		t.Fatalf("Agent 运行时配置不完整: %#v", config)
	}
	if !containsEnvironment(config.Environment, "JAVA_HOME="+filepath.Dir(filepath.Dir(config.JavaPath))) {
		t.Fatalf("子进程环境未传入与 JavaPath 一致的 JAVA_HOME: %#v", config.Environment)
	}
	if runtime.GOOS == "windows" && (!containsEnvironment(config.Environment, "HADOOP_HOME="+agentHadoopHome()) || !strings.Contains(environmentValue(config.Environment, "PATH"), filepath.Join(agentHadoopHome(), "bin"))) {
		t.Fatalf("Windows 子进程环境未传入受控 Hadoop 运行时: %#v", config.Environment)
	}
}

func TestLoadAgentRuntimeRejectsMissingOrRelativePath(t *testing.T) {
	_, toolHome := agentRuntimePaths()
	for _, value := range []string{"", "relative/java"} {
		_, err := LoadAgentRuntimeFromLocalConfiguration(value, toolHome, func(key string) (string, bool) {
			switch key {
			case "ProgramData":
				return `C:\ProgramData`, true
			case "SystemRoot":
				return `C:\Windows`, true
			case "HOME":
				return "/home/agent", true
			default:
				return "", false
			}
		})
		if err == nil {
			t.Fatalf("非法 Java 路径 %q 被接受", value)
		}
	}
}

func TestLoadAgentRuntimeWindowsRejectsMissingHadoopHome(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows 使用 Hadoop 本地库")
	}
	javaPath, toolHome := agentRuntimePaths()
	_, err := LoadAgentRuntimeFromLocalConfiguration(javaPath, toolHome, func(key string) (string, bool) {
		switch key {
		case "ProgramData":
			return `C:\ProgramData`, true
		case "SystemRoot":
			return `C:\Windows`, true
		case "HOME":
			return "/home/agent", true
		default:
			return "", false
		}
	})
	if err == nil {
		t.Fatal("Windows Agent 接受了缺失 HADOOP_HOME 的运行时配置")
	}
}

func agentRuntimePaths() (string, string) {
	if runtime.GOOS == "windows" {
		return `C:\agent\java.exe`, `C:\agent\ob-loader-dumper`
	}
	return "/opt/agent/java", "/opt/agent/ob-loader-dumper"
}

func agentHadoopHome() string {
	if runtime.GOOS == "windows" {
		return `C:\agent\hadoop`
	}
	return ""
}

func containsEnvironment(environment []string, expected string) bool {
	for _, value := range environment {
		if value == expected {
			return true
		}
	}
	return false
}

func environmentValue(environment []string, key string) string {
	prefix := key + "="
	for _, value := range environment {
		if strings.HasPrefix(value, prefix) {
			return strings.TrimPrefix(value, prefix)
		}
	}
	return ""
}
