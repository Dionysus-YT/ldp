// Package plan 冻结唯一命令生成器产物，不依赖 HTTP、SQLite 或执行端实现。
package plan

import (
	"encoding/json"
	"errors"

	"ldp/internal/commandgen"
	"ldp/internal/executionbudget"
	"ldp/internal/server/operation"
)

// Candidate 保存生成器的候选命令。写事务核实证明与权限后，由 Seal 绑定完整执行要求。
type Candidate struct {
	TaskType, ConfigFingerprint                     string
	ToolVersion, MetadataVersion, CapabilityVersion string
	ArgvJSON, RedactedCommand                       string
	HeapBytes                                       uint64
}

// Freeze 只接受服务端生成结果；节点可用资源和准入成本仍须领取时复核。
func Freeze(kind string, candidate commandgen.Result) (Candidate, error) {
	if _, err := operation.For(kind, false, false); err != nil {
		return Candidate{}, err
	}
	if candidate.ConfigFingerprint == "" || len(candidate.ArgvTemplate) == 0 || candidate.RedactedCommand == "" {
		return Candidate{}, errors.New("incomplete command plan")
	}
	heap, err := executionbudget.EffectiveHeap(candidate.ArgvTemplate)
	if err != nil {
		return Candidate{}, err
	}
	argv, err := json.Marshal(candidate.ArgvTemplate)
	if err != nil {
		return Candidate{}, err
	}
	return Candidate{
		TaskType: kind, ConfigFingerprint: candidate.ConfigFingerprint,
		ToolVersion: candidate.ToolVersion, MetadataVersion: candidate.MetadataVersion,
		CapabilityVersion: candidate.CapabilityVersion,
		ArgvJSON:          string(argv), RedactedCommand: candidate.RedactedCommand, HeapBytes: heap,
	}, nil
}
