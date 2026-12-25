package config

import (
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestLoadAgentServerAcceptsStrictHTTPConfiguration(t *testing.T) {
	stateDirectory := agentWireStatePath()
	config, err := LoadAgentServer(func(key string) (string, bool) {
		switch key {
		case AgentServerURLEnvironmentVariable:
			return "http://control.example.test/ob-data-orch", true
		case AgentStateDirectoryEnvironmentVariable:
			return stateDirectory, true
		case AgentHeartbeatIntervalEnvironmentVariable:
			return "45s", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("LoadAgentServer() error = %v", err)
	}
	if config.URL != "http://control.example.test/ob-data-orch" || config.StateDirectory != filepath.Clean(stateDirectory) || config.HeartbeatInterval != 45*time.Second {
		t.Fatalf("Agent 通信配置不符合预期: %#v", config)
	}
}

func TestLoadAgentServerRejectsUnsafeEndpoint(t *testing.T) {
	stateDirectory := agentWireStatePath()
	for _, endpoint := range []string{
		"https://control.example.test",
		"http://user@control.example.test",
		"http://control.example.test/?credential=value",
		"http://control.example.test/#fragment",
		"http:///missing-host",
	} {
		t.Run(endpoint, func(t *testing.T) {
			_, err := LoadAgentServer(func(key string) (string, bool) {
				switch key {
				case AgentServerURLEnvironmentVariable:
					return endpoint, true
				case AgentStateDirectoryEnvironmentVariable:
					return stateDirectory, true
				default:
					return "", false
				}
			})
			if err == nil {
				t.Fatal("不安全服务端端点被接受")
			}
		})
	}
}

func TestLoadAgentStateDirectoryUsesPlatformPrivateDefault(t *testing.T) {
	directory, err := LoadAgentStateDirectory(func(key string) (string, bool) {
		switch key {
		case "ProgramData":
			return `C:\ProgramData`, true
		case "HOME":
			return "/home/agent", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("LoadAgentStateDirectory() error = %v", err)
	}
	if runtime.GOOS == "windows" {
		if directory != filepath.Join(`C:\ProgramData`, "OB Data Orch", "agent-security") {
			t.Fatalf("Windows 默认状态目录 = %q", directory)
		}
		return
	}
	if directory != "/home/agent/ob-data-orch/security/agent" {
		t.Fatalf("Linux 默认状态目录 = %q", directory)
	}
}

func TestLoadAgentServerRejectsUnsafeHeartbeatInterval(t *testing.T) {
	stateDirectory := agentWireStatePath()
	for _, interval := range []string{"4s", "301s", "bad"} {
		t.Run(interval, func(t *testing.T) {
			_, err := LoadAgentServer(func(key string) (string, bool) {
				switch key {
				case AgentServerURLEnvironmentVariable:
					return "http://control.example.test", true
				case AgentStateDirectoryEnvironmentVariable:
					return stateDirectory, true
				case AgentHeartbeatIntervalEnvironmentVariable:
					return interval, true
				default:
					return "", false
				}
			})
			if err == nil {
				t.Fatal("非法心跳间隔被接受")
			}
		})
	}
}

func agentWireStatePath() string {
	if runtime.GOOS == "windows" {
		return `C:\agent\security`
	}
	return "/var/lib/ob-data-orch/agent-security"
}
