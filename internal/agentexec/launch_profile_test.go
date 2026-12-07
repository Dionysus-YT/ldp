package agentexec

import "testing"

func Test启动配置拒绝未知平台架构和工具(t *testing.T) {
	workspace, security := directJavaWorkspace(t)
	_, home, _ := directJavaFiles(t)
	for _, platform := range [][2]string{{"windows", "arm64"}, {"linux", "386"}, {"darwin", "arm64"}, {"", ""}} {
		if _, err := toolReplicaArguments(workspace, home, security, "OBDUMPER", 491, platform[0], platform[1]); err == nil {
			t.Fatal("未知平台回退到其他启动配置", platform)
		}
	}
	if _, err := toolReplicaArguments(workspace, home, security, "UNTRUSTED_TOOL", 491, "windows", "amd64"); err == nil {
		t.Fatal("非固定工具被启动配置接受")
	}
}
