package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/server/plan"
)

type executionTaskReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// 首次受理和检查点派生都在写事务中按最终快照冻结，失败回滚整笔受理。
func insertExecutionPlan(ctx context.Context, tx *sql.Tx, t TaskSubmission, expert bool) error {
	sealed, err := plan.Seal(plan.Binding{
		TaskID: t.TaskID, NodeID: t.NodeID, SourceID: t.DataSourceID, ProofID: t.PrecheckID, Kind: t.TaskType,
		ConfigFingerprint: t.ConfigFingerprint, ToolVersion: t.ToolVersion, MetadataVersion: t.MetadataVersion, CapabilityVersion: t.CapabilityVersion,
		SnapshotJSON: t.SnapshotJSON, ArgvJSON: t.PlannedArgvJSON, Display: t.PlannedCommandRedacted, HeapBytes: t.HeapBytes, Expert: expert, Remote: t.StorageCredentialID != "",
	})
	if err != nil {
		return ErrPrecheckInvalid
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO execution_plans(task_id,planned_argv_json,planned_command_redacted,heap_bytes,requirements_json,plan_digest) VALUES(?,?,?,?,?,?)", t.TaskID, t.PlannedArgvJSON, t.PlannedCommandRedacted, sealed.HeapBytes, sealed.RequirementsJSON, sealed.Digest); err != nil {
		return fmt.Errorf("freeze execution plan: %w", err)
	}
	return nil
}

// 在已建立的唯一租约上重建信封。续租时间变化不会改变原租约身份。
func executionTaskEnvelopeDigest(ctx context.Context, reader executionTaskReader, executionID string, expectedArgv []string) (string, error) {
	var b plan.Binding
	var l plan.Lease
	var mode, requirements, digest string
	err := reader.QueryRowContext(ctx, `SELECT t.task_id,t.node_id,t.data_source_id,t.precheck_id,t.task_type,t.config_fingerprint,
 t.tool_version,t.metadata_version,t.capability_version,t.snapshot_json,t.planned_argv_json,t.planned_command_redacted,t.heap_bytes,
 json_extract(t.submitted_permission_scope_json,'$.expertConfig'),t.storage_credential_id IS NOT NULL,
 t.requirements_json,t.plan_digest,l.agent_id,e.execution_id,l.lease_id,l.lease_epoch,ds.compatibility_mode
 FROM planned_tasks t JOIN task_executions e ON e.task_id=t.task_id AND e.node_id=t.node_id
 JOIN execution_leases l ON l.execution_id=e.execution_id AND l.agent_id=e.agent_id
 JOIN data_sources ds ON ds.data_source_id=t.data_source_id WHERE e.execution_id=?`, executionID).Scan(
		&b.TaskID, &b.NodeID, &b.SourceID, &b.ProofID, &b.Kind, &b.ConfigFingerprint, &b.ToolVersion, &b.MetadataVersion, &b.CapabilityVersion,
		&b.SnapshotJSON, &b.ArgvJSON, &b.Display, &b.HeapBytes, &b.Expert, &b.Remote, &requirements, &digest, &l.AgentID, &l.ExecutionID, &l.LeaseID, &l.Epoch, &mode)
	if err != nil {
		return "", err
	}
	var argv []string
	if json.Unmarshal([]byte(b.ArgvJSON), &argv) != nil || !validExecutionArgv(argv) || expectedArgv != nil && !slices.Equal(argv, expectedArgv) {
		return "", ErrClaimIneligible
	}
	sealed, err := plan.Seal(b)
	if err != nil || sealed.Digest != digest || sealed.RequirementsJSON != requirements {
		return "", ErrClaimIneligible
	}
	if b.Kind == directload.TaskType {
		if _, ok := directLoadExecutionInput(b.Kind, b.SnapshotJSON, b.ToolVersion, b.MetadataVersion, b.CapabilityVersion, mode, argv); !ok {
			return "", ErrClaimIneligible
		}
	} else {
		mode = ""
		if b.Kind == importdomain.TaskType {
			if _, ok := normalImportExecutionInput(b.Kind, b.SnapshotJSON, b.ToolVersion, b.MetadataVersion, b.CapabilityVersion, argv); !ok {
				return "", ErrClaimIneligible
			}
		}
	}
	return sealed.Envelope(l, mode)
}
