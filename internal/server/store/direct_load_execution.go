package store

import (
	"context"
	"database/sql"

	"ldp/internal/directload"
	"ldp/internal/directloadfiles"
	"ldp/internal/executionargv"
)

func directLoadExecutionInput(kind, raw, tool, metadata, capability, mode string, argv []string) (*directloadfiles.ExecutionInput, bool) {
	if kind != directload.TaskType || tool != directload.ToolVersion || metadata != directload.MetadataVersion || capability != directload.CapabilityVersion || !oneOf(mode, "MYSQL", "ORACLE") {
		return nil, false
	}
	snapshot, ok := directLoadSnapshot(raw)
	if !ok || !executionargv.MatchesDirectLoad(argv, snapshot.Config) {
		return nil, false
	}
	return &directloadfiles.ExecutionInput{Config: snapshot.Config, Manifest: snapshot.InputManifest, CompatibilityMode: mode, DirectLoadConfigFingerprint: snapshot.DirectLoadConfigFingerprint}, true
}

// validateDirectLoadExecutionTx 在领取与槽位解析时重核独立冻结证明，不能由其他导入检查或旧目录替代。
func validateDirectLoadExecutionTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	var input TaskSubmission
	// 原任务复验必须保留自身标识，才能与同一预检的第二次冻结请求区分。
	input.TaskID = taskID
	if tx.QueryRowContext(ctx, `SELECT task_type,creator_subject_id,data_source_id,node_id,precheck_id,credential_id,credential_revision,config_fingerprint,tool_version,metadata_version,capability_version,snapshot_version,snapshot_json,planned_argv_json,COALESCE(storage_credential_id,''),COALESCE(storage_credential_revision,0),COALESCE(parent_task_id,''),COALESCE(derivation_kind,'') FROM planned_tasks WHERE task_id=?`, taskID).Scan(&input.TaskType, &input.CreatorSubjectID, &input.DataSourceID, &input.NodeID, &input.PrecheckID, &input.CredentialID, &input.CredentialRevision, &input.ConfigFingerprint, &input.ToolVersion, &input.MetadataVersion, &input.CapabilityVersion, &input.SnapshotVersion, &input.SnapshotJSON, &input.PlannedArgvJSON, &input.StorageCredentialID, &input.StorageCredentialRevision, &input.ParentTaskID, &input.DerivationKind) != nil || !validateDirectLoadSubmission(input) {
		return ErrClaimIneligible
	}
	precheck, err := readStoredPrecheck(ctx, tx, input.PrecheckID)
	if err != nil || precheck.Status != "SUCCEEDED" || precheck.IntegrityStatus != "COMPLETE" || validateCurrentPrecheckBinding(ctx, tx, precheck.Binding.BindingAgentID, precheck.Binding) != nil || validateSubmissionPrecheckProof(ctx, tx, precheck.Binding) != nil || validateTaskPrecheckKind(ctx, tx, input, precheck.Binding) != nil {
		return ErrClaimIneligible
	}
	return nil
}
