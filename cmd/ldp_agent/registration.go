package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"ldp/internal/agent/config"
	"ldp/internal/credential"
	"ldp/internal/servicelog"
)

const (
	agentBundleConfigFileName = "agent-config.json"
	defaultLocalServerURL     = "http://127.0.0.1:8080"
)

// bundledExecutionSettings 校验安装配置并设置运行目录。
func bundledExecutionSettings(lookup func(string) (string, bool)) (func(string) (string, bool), error) {
	path, err := os.Executable()
	if err != nil {
		return nil, servicelog.WithOperationFailure(err, "AGENT_EXECUTABLE_PATH_UNAVAILABLE", "无法确定程序目录，未读取 agent-config.json")
	}
	content, err := os.ReadFile(filepath.Join(filepath.Dir(path), agentBundleConfigFileName))
	if errors.Is(err, os.ErrNotExist) {
		return lookup, nil
	}
	if err != nil {
		reason := servicelog.Diagnose(err, servicelog.Cause{Code: "AGENT_PACKAGE_CONFIGURATION_READ_FAILED", Message: "安装配置读取未完成"})
		reason.Message = "无法读取 agent-config.json，" + reason.Message
		return nil, reason.Wrap(err)
	}
	if len(content) > 4096 {
		return nil, servicelog.WithCause(errors.New("Agent 安装配置过大"), "AGENT_PACKAGE_CONFIGURATION_TOO_LARGE", "agent-config.json 超过安装配置允许的 4096 字节")
	}
	var bundle bundledAgentConfig
	if json.Unmarshal(content, &bundle) != nil || bundle.FormatVersion != "agent-bundle-config-v1" {
		return nil, errors.New("Agent 安装配置无效")
	}
	return bundledExecutionLookup(filepath.Dir(path), runtime.GOOS, lookup), nil
}

// bundledExecutionLookup 保持三平台能力一致；Linux 服务的私有 HOME 固定在安装数据目录。
// systemd 专用账户无需可登录账户或真实家目录，身份目录及 Windows 工作区规则不变。
func bundledExecutionLookup(directory, operatingSystem string, lookup func(string) (string, bool)) func(string) (string, bool) {
	return func(key string) (string, bool) {
		switch key {
		case "HOME":
			if operatingSystem == "linux" {
				return filepath.Join(directory, "data"), true
			}
			return lookup(key)
		default:
			return lookup(key)
		}
	}
}

type bundledAgentConfig struct {
	FormatVersion  string `json:"formatVersion"`
	ServerURL      string `json:"controlPlaneUrl"`
	StateDirectory string `json:"stateDirectory"`
}

func loadSimpleRegistrationControlPlane(lookupEnv func(string) (string, bool)) (config.AgentServer, error) {
	if hasAgentWireOverride(lookupEnv) {
		return config.LoadAgentServer(lookupEnv)
	}
	executable, err := os.Executable()
	if err != nil {
		return config.AgentServer{}, errors.New("agent bundle location is unavailable")
	}
	return loadBundledAgentServer(filepath.Dir(executable), lookupEnv)
}

func loadAgentStateDirectory(lookupEnv func(string) (string, bool)) (string, error) {
	if hasAgentWireOverride(lookupEnv) {
		return config.LoadAgentStateDirectory(lookupEnv)
	}
	executable, err := os.Executable()
	if err != nil {
		return config.LoadAgentStateDirectory(lookupEnv)
	}
	configPath := filepath.Join(filepath.Dir(executable), agentBundleConfigFileName)
	if _, err := os.Lstat(configPath); errors.Is(err, os.ErrNotExist) {
		return config.LoadAgentStateDirectory(lookupEnv)
	} else if err != nil {
		return "", errors.New("agent bundle configuration is unavailable")
	}
	controlPlane, err := loadBundledAgentServer(filepath.Dir(executable), lookupEnv)
	if err != nil {
		return "", err
	}
	return controlPlane.StateDirectory, nil
}

func loadBundledAgentServer(bundleDirectory string, lookupEnv func(string) (string, bool)) (config.AgentServer, error) {
	configPath := filepath.Join(bundleDirectory, agentBundleConfigFileName)
	info, err := os.Lstat(configPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 4096 {
		return config.AgentServer{}, errors.New("agent bundle configuration is invalid")
	}
	content, err := os.ReadFile(configPath)
	if err != nil {
		return config.AgentServer{}, errors.New("agent bundle configuration is unavailable")
	}
	defer credential.Zero(content)
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	var bundle bundledAgentConfig
	if err := decoder.Decode(&bundle); err != nil || decoder.Decode(&struct{}{}) != io.EOF || bundle.FormatVersion != "agent-bundle-config-v1" {
		return config.AgentServer{}, errors.New("agent bundle configuration is invalid")
	}
	stateDirectory, err := bundledPath(bundleDirectory, bundle.StateDirectory)
	if err != nil {
		return config.AgentServer{}, err
	}
	values := map[string]string{
		config.AgentServerURLEnvironmentVariable:      bundle.ServerURL,
		config.AgentStateDirectoryEnvironmentVariable: stateDirectory,
	}
	return config.LoadAgentServer(func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	})
}

func bundledPath(bundleDirectory, value string) (string, error) {
	if strings.TrimSpace(value) == "" || filepath.IsAbs(value) || strings.ContainsRune(value, 0) {
		return "", errors.New("agent bundle path is invalid")
	}
	root := filepath.Clean(bundleDirectory)
	resolved := filepath.Clean(filepath.Join(root, value))
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return "", errors.New("agent bundle path is invalid")
	}
	return resolved, nil
}

func hasAgentWireOverride(lookupEnv func(string) (string, bool)) bool {
	if lookupEnv == nil {
		return false
	}
	for _, key := range []string{
		config.AgentServerURLEnvironmentVariable,
		config.AgentStateDirectoryEnvironmentVariable,
		config.AgentHeartbeatIntervalEnvironmentVariable,
	} {
		if _, exists := lookupEnv(key); exists {
			return true
		}
	}
	return false
}
