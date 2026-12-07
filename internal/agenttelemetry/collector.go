// Package agenttelemetry 采集已关联 Agent 的固定资源、目录空间和安装版本元数据。
// 它不接收控制面下发的路径：采样范围只能来自首次关联后加密保存的本机运行时配置。
package agenttelemetry

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"

	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/nodefacts"
	"ob-data-orch/internal/outputpath"
	"ob-data-orch/internal/servicelog"
)

// RuntimeConfigurationReader 收窄采集器读取本机固化配置的能力。
type RuntimeConfigurationReader interface {
	RuntimeConfiguration() (agentwire.RuntimeConfiguration, error)
}

// Snapshot 是单次心跳可安全上报的资源事实。
type Snapshot struct {
	// MemoryTotalBytes 与 MemoryAvailableBytes 来自同一次物理内存采样，不能用百分比反推。
	MemoryTotalBytes           uint64
	MemoryAvailableBytes       uint64
	CPUUsagePercent            *int
	MemoryUsagePercent         *int
	RuntimeConfigurationDigest string
	DataRootUsages             []agentwire.DataRootUsage
	// FailedDataRootIndex 仅用于本机诊断，按已应用配置中的目录顺序从 1 开始编号。
	FailedDataRootIndex int
}

// FailureFields 定位本次采样所用配置及失败目录的位置，不回显路径。
func (s Snapshot) FailureFields() []slog.Attr {
	var fields []slog.Attr
	if s.RuntimeConfigurationDigest != "" {
		fields = append(fields, slog.String("configuration_digest", s.RuntimeConfigurationDigest))
	}
	if s.FailedDataRootIndex != 0 {
		fields = append(fields, slog.Int("data_root_index", s.FailedDataRootIndex))
	}
	return fields
}

// Collector 在一个 Agent 进程中保留 CPU 前后两次采样，避免把累计系统时间误报为瞬时利用率。
type Collector struct {
	configuration RuntimeConfigurationReader
	system        systemSampler
	toolVersions  toolVersionCache
}

// NewCollector 构造只会读取本机已固化配置的资源采集器。
func NewCollector(configuration RuntimeConfigurationReader) *Collector {
	return &Collector{configuration: configuration, system: newSystemSampler()}
}

// Sample 采集 CPU、内存及全部已配置导出数据目录的空间；任一目录无法读取时失败关闭。
func (c *Collector) Sample() (Snapshot, error) {
	if c == nil || c.configuration == nil || c.system == nil {
		return Snapshot{}, servicelog.WithCause(errors.New("agent telemetry configuration is unavailable"), "TELEMETRY_COLLECTOR_NOT_CONFIGURED", "资源采集器缺少本机配置读取或系统采样能力")
	}
	configuration, err := c.configuration.RuntimeConfiguration()
	if err != nil {
		return Snapshot{}, agentwire.OperationFailure(err, "TELEMETRY_RUNTIME_CONFIGURATION_UNAVAILABLE", "资源采样无法读取当前已应用配置", err)
	}
	return c.sample(configuration)
}

// HeartbeatSample 以同一份已应用配置采集安装版本和资源。磁盘采样失败时仍返回配置身份与安装元数据。
func (c *Collector) HeartbeatSample() (Snapshot, *nodefacts.RuntimeVersions, error) {
	if c == nil || c.configuration == nil || c.system == nil {
		return Snapshot{}, nil, servicelog.WithCause(errors.New("agent telemetry configuration is unavailable"), "TELEMETRY_COLLECTOR_NOT_CONFIGURED", "资源采集器缺少本机配置读取或系统采样能力")
	}
	configuration, err := c.configuration.RuntimeConfiguration()
	if err != nil {
		return Snapshot{}, nil, agentwire.OperationFailure(err, "TELEMETRY_RUNTIME_CONFIGURATION_UNAVAILABLE", "资源采样无法读取当前已应用配置", err)
	}
	versions := c.installedVersions(configuration)
	snapshot, err := c.sample(configuration)
	return snapshot, versions, err
}

func (c *Collector) sample(configuration agentwire.RuntimeConfiguration) (Snapshot, error) {
	failure := Snapshot{RuntimeConfigurationDigest: configuration.Digest}
	if configuration.Digest == "" || len(configuration.AllowedRoots) == 0 {
		return failure, servicelog.WithCause(errors.New("agent telemetry runtime configuration is unavailable"), "TELEMETRY_DATA_ROOTS_UNAVAILABLE", "已应用配置缺少有效版本或可采样的数据目录")
	}
	cpu, _ := c.system.Sample()
	totalMemory, availableMemory := physicalMemory()
	var memory *int
	if totalMemory > 0 {
		percent := int((totalMemory - availableMemory) * 100 / totalMemory)
		memory = &percent
	}
	usages := make([]agentwire.DataRootUsage, 0, len(configuration.AllowedRoots))
	for index, root := range configuration.AllowedRoots {
		failure.FailedDataRootIndex = index + 1
		localRoot, pathOK := outputpath.LocalFilesystemPath(configuration.Platform, root)
		if !pathOK {
			return failure, servicelog.WithCause(errors.New("agent telemetry data root is unavailable"), "TELEMETRY_DATA_ROOT_PLATFORM_INVALID", "已配置的数据目录无法在当前 Agent 平台定位")
		}
		total, available, usageErr := dataRootUsage(localRoot)
		if usageErr != nil {
			return failure, agentwire.OperationFailure(usageErr, "TELEMETRY_DISK_SAMPLE_FAILED", "无法读取配置数据目录的磁盘空间指标", usageErr)
		}
		if available > total {
			return failure, servicelog.WithCause(errors.New("agent telemetry data root is unavailable"), "TELEMETRY_DISK_COUNTERS_INVALID", "文件系统返回的可用空间超过总容量")
		}
		usages = append(usages, agentwire.DataRootUsage{RootDigest: DataRootDigest(root), TotalBytes: total, AvailableBytes: available})
	}
	return Snapshot{CPUUsagePercent: cpu, MemoryUsagePercent: memory, MemoryTotalBytes: totalMemory, MemoryAvailableBytes: availableMemory, RuntimeConfigurationDigest: configuration.Digest, DataRootUsages: usages}, nil
}

// DataRootDigest 把已登记的数据目录映射为稳定摘要，供控制面在不接收 Agent 路径的前提下关联空间数据。
func DataRootDigest(root string) string {
	digest := sha256.Sum256([]byte(root))
	return hex.EncodeToString(digest[:])
}

type systemSampler interface {
	Sample() (*int, *int)
}
