package agenttelemetry

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"ob-data-orch/internal/agentwire"
)

type runtimeConfigurationStub struct {
	configuration agentwire.RuntimeConfiguration
	err           error
}

func (s runtimeConfigurationStub) RuntimeConfiguration() (agentwire.RuntimeConfiguration, error) {
	return s.configuration, s.err
}

type runtimeConfigurationFunc func() (agentwire.RuntimeConfiguration, error)

func (read runtimeConfigurationFunc) RuntimeConfiguration() (agentwire.RuntimeConfiguration, error) {
	return read()
}

func Test采集器上报固定目录空间且不暴露路径(t *testing.T) {
	root := filepath.Join(t.TempDir(), "export-data")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	platform, javaName := "LINUX_"+strings.ToUpper(runtime.GOARCH), "java"
	if runtime.GOOS == "windows" {
		platform, javaName = "WINDOWS_AMD64", "java.exe"
	}
	configuration := agentwire.RuntimeConfiguration{
		Platform:     platform,
		ToolHome:     root,
		JavaPath:     filepath.Join(root, "bin", javaName),
		AllowedRoots: []string{root},
		Revision:     1,
		Digest:       strings.Repeat("a", 64),
	}
	reads := 0
	collector := NewCollector(runtimeConfigurationFunc(func() (agentwire.RuntimeConfiguration, error) {
		reads++
		return configuration, nil
	}))
	snapshot, versions, err := collector.HeartbeatSample()
	if err != nil || reads != 1 || versions == nil {
		t.Fatalf("心跳配置读取=%d versions=%v err=%v", reads, versions, err)
	}
	if snapshot.RuntimeConfigurationDigest != configuration.Digest || len(snapshot.DataRootUsages) != 1 {
		t.Fatalf("采集结果不完整: %#v", snapshot)
	}
	if snapshot.MemoryTotalBytes == 0 || snapshot.MemoryAvailableBytes > snapshot.MemoryTotalBytes || snapshot.MemoryUsagePercent == nil || *snapshot.MemoryUsagePercent != int((snapshot.MemoryTotalBytes-snapshot.MemoryAvailableBytes)*100/snapshot.MemoryTotalBytes) {
		t.Fatal("物理内存与使用率不是同一可信快照")
	}
	usage := snapshot.DataRootUsages[0]
	if usage.RootDigest != DataRootDigest(root) || usage.RootDigest == root || usage.TotalBytes == 0 || usage.AvailableBytes > usage.TotalBytes {
		t.Fatalf("目录空间上报不安全或无效: %#v", usage)
	}
}

func Test采集器在固化配置不可用时失败关闭(t *testing.T) {
	if _, err := NewCollector(runtimeConfigurationStub{err: errors.New("configuration unavailable")}).Sample(); err == nil {
		t.Fatal("Sample() 在运行时配置不可用时成功")
	}
}

func Test缺失数据目录保留系统错误码与安全位置(t *testing.T) {
	root := t.TempDir()
	platform := "LINUX_" + strings.ToUpper(runtime.GOARCH)
	if runtime.GOOS == "windows" {
		platform = "WINDOWS_AMD64"
	}
	configuration := agentwire.RuntimeConfiguration{Platform: platform, Digest: strings.Repeat("a", 64),
		AllowedRoots: []string{root, filepath.Join(root, "synthetic-missing", "data")}}
	snapshot, err := NewCollector(runtimeConfigurationStub{configuration: configuration}).Sample()
	reason := agentwire.DescribeFailure(err)
	if reason.Code != "TELEMETRY_DISK_SAMPLE_FAILED" || reason.CauseCode != "FILE_NOT_FOUND" || len(snapshot.DataRootUsages) != 0 {
		t.Fatalf("缺失目录没有保留正确的磁盘采样诊断: %v", reason)
	}
	var systemError int64
	for _, field := range reason.Fields() {
		if field.Key == "system_error_code" {
			systemError = field.Value.Int64()
		}
	}
	fields := snapshot.FailureFields()
	if systemError == 0 || len(fields) != 2 || fields[0].Key != "configuration_digest" || fields[0].Value.String() != configuration.Digest ||
		fields[1].Key != "data_root_index" || fields[1].Value.Int64() != 2 {
		t.Fatal("缺失目录没有保留系统错误码、已应用摘要和目录编号")
	}
}
