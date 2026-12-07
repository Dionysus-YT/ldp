package agentexec

import "ob-data-orch/internal/credential"

// toolReplicaArguments 在平台适配层选择固定启动配置；未知系统或架构不回退到其他配置。
func toolReplicaArguments(workspace credential.Workspace, toolHome, security, tool string, update int, operatingSystem, architecture string) ([]string, error) {
	switch operatingSystem + "/" + architecture {
	case "windows/amd64":
		switch tool {
		case "", "OBDUMPER":
			return windowsOBDumperReplicaArguments(workspace, toolHome, security, update)
		case "OBLOADER":
			return windowsOBLoaderReplicaArguments(workspace, toolHome, security, update)
		case "OBLOADER_DIRECT_LOAD":
			return windowsDirectLoadReplicaArguments(workspace, toolHome, security, update)
		}
	case "linux/amd64", "linux/arm64":
		return linuxToolReplicaArguments(workspace, toolHome, security, tool, update)
	}
	return nil, ErrDirectJavaLaunchInvalid
}
