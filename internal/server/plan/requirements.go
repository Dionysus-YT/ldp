package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"ldp/internal/executionbudget"
	"ldp/internal/server/operation"
)

// Binding 仅引用已冻结的任务字段。摘要绑定原始快照及生成器输出，不另存第二份配置。
type Binding struct {
	TaskID, NodeID, SourceID, ProofID, Kind, ConfigFingerprint string
	ToolVersion, MetadataVersion, CapabilityVersion            string
	SnapshotJSON, ArgvJSON, Display                            string
	HeapBytes                                                  uint64
	Expert, Remote                                             bool
}

type ExecutionPlan struct {
	RequirementsJSON, Digest string
	HeapBytes                uint64
}

func Seal(b Binding) (ExecutionPlan, error) {
	if b.TaskID == "" || b.NodeID == "" || b.SourceID == "" || b.ProofID == "" || b.ConfigFingerprint == "" || !json.Valid([]byte(b.SnapshotJSON)) || b.Display == "" {
		return ExecutionPlan{}, errors.New("incomplete plan")
	}
	r, err := operation.For(b.Kind, b.Remote, b.Expert)
	if err != nil {
		return ExecutionPlan{}, err
	}
	var tokens []string
	if json.Unmarshal([]byte(b.ArgvJSON), &tokens) != nil || len(tokens) == 0 {
		return ExecutionPlan{}, errors.New("invalid plan arguments")
	}
	heap, err := executionbudget.EffectiveHeap(tokens)
	if err != nil || b.HeapBytes != 0 && b.HeapBytes != heap {
		return ExecutionPlan{}, errors.New("inconsistent heap")
	}
	b.HeapBytes = heap
	raw, err := json.Marshal(r)
	if err != nil {
		return ExecutionPlan{}, err
	}
	digest, err := hash(struct {
		Schema       string
		Binding      Binding
		Requirements operation.Requirements
	}{"ldp-plan-v1", b, r})
	return ExecutionPlan{string(raw), digest, heap}, err
}

type Lease struct {
	AgentID, ExecutionID, LeaseID string
	Epoch                         int64
}

func (s ExecutionPlan) Envelope(l Lease, mode string) (string, error) {
	if len(s.Digest) != 64 || l.AgentID == "" || l.ExecutionID == "" || l.LeaseID == "" || l.Epoch < 1 {
		return "", errors.New("invalid lease binding")
	}
	return hash(struct {
		Schema, Plan, Mode string
		Lease              Lease
	}{"agent-v2", s.Digest, mode, l})
}

func hash(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}
