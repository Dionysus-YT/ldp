package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"ldp/internal/agentpreflight"
	"ldp/internal/precheckcontract"
)

// CompleteAgentPrecheck 只接受当前、未过期租约对应的完整受控检查结果。
// 超时会持久化为 EXPIRED 和 INCOMPLETE，不能被迟到结果覆盖。
func (s *Store) CompleteAgentPrecheck(ctx context.Context, input AgentPrecheckCompletion) (PrecheckCompletionResult, error) {
	if err := validateAgentPrecheckCompletion(input); err != nil {
		return PrecheckCompletionResult{}, err
	}
	resultJSON, succeeded, err := encodeAgentPrecheckResults(input.Results)
	if err != nil {
		return PrecheckCompletionResult{}, err
	}
	var result PrecheckCompletionResult
	var outcomeErr error
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		if _, err := expirePrechecksTx(ctx, tx, input.Now); err != nil {
			return err
		}
		receipt, found, err := readAgentPrecheckReceipt(ctx, tx, input.AgentID, input.RequestID)
		if err != nil {
			return err
		}
		status := "FAILED"
		if succeeded {
			status = "SUCCEEDED"
		}
		if found {
			if receipt.Operation != "COMPLETE" || receipt.RequestDigest != input.RequestDigest || receipt.PrecheckID != input.PrecheckID ||
				receipt.LeaseID != input.LeaseID || receipt.LeaseEpoch != input.LeaseEpoch ||
				receipt.BindingDigest != input.BindingDigest || (receipt.Status != status && receipt.Status != "EXPIRED") {
				return ErrIdempotencyConflict
			}
			run, err := readStoredPrecheck(ctx, tx, receipt.PrecheckID)
			if err != nil {
				return err
			}
			if run.Binding.BindingDigest != receipt.BindingDigest {
				return ErrPrecheckLeaseRejected
			}
			integrityStatus := "COMPLETE"
			if receipt.Status == "EXPIRED" {
				integrityStatus, outcomeErr = "INCOMPLETE", ErrPrecheckLeaseExpired
			}
			result = PrecheckCompletionResult{
				PrecheckID: run.Binding.PrecheckID, LeaseID: receipt.LeaseID, LeaseEpoch: receipt.LeaseEpoch,
				BindingDigest: receipt.BindingDigest, Status: receipt.Status, IntegrityStatus: integrityStatus,
				CompletedAt: receipt.CompletedAt, Replayed: true,
			}
			return nil
		}

		run, err := readStoredPrecheck(ctx, tx, input.PrecheckID)
		if err != nil {
			return err
		}
		if run.Status == "EXPIRED" {
			var recordErr error
			result, recordErr = recordExpiredPrecheckCompletion(ctx, tx, input, run)
			if recordErr != nil {
				if errors.Is(recordErr, ErrPrecheckLeaseRejected) {
					outcomeErr = recordErr
					return nil
				}
				return recordErr
			}
			outcomeErr = ErrPrecheckLeaseExpired
			return nil
		}
		if run.Status != "LEASED" || run.AgentID != input.AgentID || run.LeaseID != input.LeaseID ||
			run.LeaseEpoch != input.LeaseEpoch || run.Binding.BindingDigest != input.BindingDigest {
			return ErrPrecheckLeaseRejected
		}
		if !run.Binding.ValidUntil.After(input.Now) || !run.LeaseExpiresAt.After(input.Now) {
			if err := markPrecheckExpiredTx(ctx, tx, run.Binding.PrecheckID, input.Now); err != nil {
				return err
			}
			result, err = recordExpiredPrecheckCompletion(ctx, tx, input, run)
			if err != nil {
				if errors.Is(err, ErrPrecheckLeaseRejected) {
					outcomeErr = err
					return nil
				}
				return err
			}
			outcomeErr = ErrPrecheckLeaseExpired
			return nil
		}
		if err := validateCurrentPrecheckBinding(ctx, tx, input.AgentID, run.Binding); err != nil {
			return err
		}
		acknowledged, err := hasPrecheckAcknowledgementReceipt(ctx, tx, input.AgentID, run)
		if err != nil {
			return err
		}
		if !acknowledged {
			return ErrPrecheckLeaseRejected
		}
		// EX-I6：按冻结草稿的输出类型复核检查清单顺序与形态。
		// 新完成回执必须使用本地七项或存储九项；伪造顺序和形态失败关闭。
		executionContext, err := readPrecheckExecutionContext(ctx, tx, run.Binding)
		if err != nil {
			return ErrPrecheckLeaseRejected
		}
		reportResults := make([]agentpreflight.Result, 0, len(input.Results))
		for _, result := range input.Results {
			reportResults = append(reportResults, agentpreflight.Result{
				Check: agentpreflight.CheckID(result.Check), Status: agentpreflight.Status(result.Status), EvidenceCode: result.EvidenceCode,
			})
		}
		kind := agentpreflight.OutputKind(executionContext.OutputKind)
		if kind == "" {
			kind = agentpreflight.OutputKindLocal
		}
		if executionContext.DirectLoad != nil {
			if !matchesDirectLoadShape(input.Results, executionContext.CheckKind) || !validDirectLoadManifest(*executionContext.DirectLoad, input.Results, input.InputManifest) || !validDirectLoadConfigFingerprint(executionContext.CheckKind, input.Results, input.DirectLoadConfigFingerprint) {
				return ErrPrecheckLeaseRejected
			}
		} else if input.DirectLoadConfigFingerprint != "" {
			return ErrPrecheckLeaseRejected
		} else if executionContext.NormalImport != nil {
			if !matchesPrecheckShape(input.Results, precheckcontract.NormalImportChecks(executionContext.CheckKind)) || !validNormalImportManifest(*executionContext.NormalImport, input.Results, input.InputManifest) {
				return ErrPrecheckLeaseRejected
			}
		} else if input.InputManifest != nil {
			return ErrPrecheckLeaseRejected
		} else if err := agentpreflight.ValidateReportFor(kind, agentpreflight.Report{PrecheckID: input.PrecheckID, Succeeded: succeeded, Results: reportResults}); err != nil {
			return ErrPrecheckLeaseRejected
		}
		// 资源政策由服务端拥有；Agent 不能以伪造通过覆盖缺失或不足的节点额度。
		if executionContext.CheckKind != "NORMAL_IMPORT_FILES" && executionContext.CheckKind != "DIRECT_LOAD_FILES" && !matchesPrecheckResource(executionContext.ResourceRequirement, input.Results, executionContext.NormalImport) {
			return ErrPrecheckLeaseRejected
		}
		if len(executionContext.Objects) > 0 && (len(executionContext.IncludeColumnNames) > 0 || len(executionContext.ExcludeColumnNames) > 0 || len(executionContext.Partitions) > 0) {
			expectedEvidence := "OBJECT_SELECTION_VERIFIED"
			if executionContext.WeakRead || executionContext.EnableHiddenPk || executionContext.AddExtraMessage {
				expectedEvidence = "PARAMETER_REQUIREMENTS_VERIFIED"
			}
			for _, result := range input.Results {
				if result.Check == "OBJECT_ACCESS" && result.Status == "PASSED" && result.EvidenceCode != expectedEvidence {
					return ErrPrecheckLeaseRejected
				}
			}
		}
		if executionContext.WeakRead || executionContext.EnableHiddenPk || executionContext.AddExtraMessage {
			for _, result := range input.Results {
				// 普通对象可读或合成连接成功不能替代专家参数要求的固定检查证据。
				if result.Check == "OBJECT_ACCESS" && result.Status == "PASSED" && result.EvidenceCode != "PARAMETER_REQUIREMENTS_VERIFIED" {
					return ErrPrecheckLeaseRejected
				}
			}
		}
		var manifestJSON any
		if input.InputManifest != nil {
			raw, _ := json.Marshal(input.InputManifest)
			manifestJSON = string(raw)
		}
		updated, err := tx.ExecContext(ctx, `
            UPDATE precheck_runs
            SET status = ?, result_json = ?, integrity_status = 'COMPLETE', completed_at = ?, input_manifest_json = ?, direct_load_config_fingerprint = NULLIF(?,'')
            WHERE precheck_id = ? AND status = 'LEASED' AND agent_id = ?
              AND lease_id = ? AND lease_epoch = ? AND binding_digest = ?
		`, status, resultJSON, utcText(input.Now), manifestJSON, input.DirectLoadConfigFingerprint, input.PrecheckID, input.AgentID,
			input.LeaseID, input.LeaseEpoch, input.BindingDigest)
		if err != nil {
			return fmt.Errorf("complete agent precheck: %w", err)
		}
		affected, err := updated.RowsAffected()
		if err != nil {
			return fmt.Errorf("read agent precheck completion result: %w", err)
		}
		if affected != 1 {
			return ErrPrecheckLeaseRejected
		}
		receipt = agentPrecheckReceipt{
			AgentID: input.AgentID, RequestID: input.RequestID, Operation: "COMPLETE", RequestDigest: input.RequestDigest,
			PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: input.LeaseEpoch,
			BindingDigest: input.BindingDigest, Status: status, ExpiresAt: run.LeaseExpiresAt,
			CompletedAt: input.Now, CreatedAt: input.Now,
		}
		if err := insertAgentPrecheckReceipt(ctx, tx, receipt); err != nil {
			return err
		}
		auditOperation := "EXPORT_PRECHECK_COMPLETED"
		if executionContext.NormalImport != nil || executionContext.DirectLoad != nil {
			auditOperation = executionContext.CheckKind + "_COMPLETED"
		}
		if err := insertAudit(ctx, tx, "AGENT", input.AgentID, auditOperation, "PRECHECK", input.PrecheckID, status, input.RequestID, input.Now); err != nil {
			return err
		}
		result = PrecheckCompletionResult{
			PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: input.LeaseEpoch,
			BindingDigest: input.BindingDigest, Status: status, IntegrityStatus: "COMPLETE", CompletedAt: input.Now,
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	return result, outcomeErr
}
