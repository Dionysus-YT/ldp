package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ResolvePrecheckDatabaseConnection 在有效、已确认的预检查租约内返回仍加密的数据库连接材料。
// 该方法只保存无秘密请求回执和审计意图；AES-GCM 解密必须在事务外由受控服务端服务短时完成。
func (s *Store) ResolvePrecheckDatabaseConnection(ctx context.Context, input PrecheckSecretResolutionRequest) (EncryptedPrecheckDatabaseConnection, error) {
	var connection EncryptedPrecheckDatabaseConnection
	err := s.resolvePrecheckCredential(ctx, input, func(tx *sql.Tx, binding PrecheckBinding) error {
		var err error
		connection, err = s.readEncryptedPrecheckDatabaseConnection(ctx, tx, binding)
		return err
	}, connection.Destroy)
	if err != nil {
		return EncryptedPrecheckDatabaseConnection{}, err
	}
	return connection, nil
}

// ResolvePrecheckStorageCredential 在有效、已确认预检查租约内解析对象存储凭据信封（EX-V1）。
// 它为 STORAGE_CREDENTIAL 独立写入无秘密请求回执和审计意图；本地输出或未绑定凭据的预检查
// 不允许调用该槽位，避免返回空结构被误解释为凭据检查已经通过。
func (s *Store) ResolvePrecheckStorageCredential(ctx context.Context, input PrecheckSecretResolutionRequest) (EncryptedExecutionStorageCredential, error) {
	var storageCredential EncryptedExecutionStorageCredential
	err := s.resolvePrecheckCredential(ctx, input, func(tx *sql.Tx, binding PrecheckBinding) error {
		if binding.StorageCredentialID == "" || binding.StorageCredentialRevision < 1 {
			return ErrPrecheckLeaseRejected
		}
		var provider, ownerSubjectID, dataSourceID, nodeID string
		var accessKeyCredentialID, accessKeyKeyID, secretKeyCredentialID, secretKeyKeyID string
		var accessKeyNonce, accessKeyCiphertext, secretKeyNonce, secretKeyCiphertext []byte
		err := tx.QueryRowContext(ctx, `
            SELECT sc.provider, p.storage_credential_revision, d.owner_subject_id, p.data_source_id, p.node_id,
                   ak.credential_id, ak.key_id, ak.nonce, ak.ciphertext,
                   sk.credential_id, sk.key_id, sk.nonce, sk.ciphertext
            FROM precheck_runs AS p
            JOIN task_drafts AS d
              ON d.draft_id = p.draft_id AND d.revision = p.draft_revision
             AND d.config_fingerprint = p.config_fingerprint AND d.data_source_id = p.data_source_id
             AND d.node_id = p.node_id
            JOIN storage_credentials AS sc
              ON sc.storage_credential_id = p.storage_credential_id
             AND sc.owner_subject_id = d.owner_subject_id AND sc.current_revision = p.storage_credential_revision
            JOIN storage_credential_revisions AS ak
              ON ak.storage_credential_id = sc.storage_credential_id
             AND ak.revision = p.storage_credential_revision
             AND ak.secret_type = 'STORAGE_ACCESS_KEY' AND ak.status = 'ACTIVE'
            JOIN storage_credential_revisions AS sk
              ON sk.storage_credential_id = sc.storage_credential_id
             AND sk.revision = p.storage_credential_revision
             AND sk.secret_type = 'STORAGE_SECRET_KEY' AND sk.status = 'ACTIVE'
            WHERE p.precheck_id = ?
        `, input.PrecheckID).Scan(
			&provider, &storageCredential.Revision, &ownerSubjectID, &dataSourceID, &nodeID,
			&accessKeyCredentialID, &accessKeyKeyID, &accessKeyNonce, &accessKeyCiphertext,
			&secretKeyCredentialID, &secretKeyKeyID, &secretKeyNonce, &secretKeyCiphertext,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPrecheckLeaseRejected
		}
		if err != nil {
			return fmt.Errorf("read precheck storage credential: %w", err)
		}
		storageCredential = EncryptedExecutionStorageCredential{
			StorageCredentialID: binding.StorageCredentialID, Provider: provider, Revision: storageCredential.Revision,
			OwnerSubjectID: ownerSubjectID, DataSourceID: dataSourceID, NodeID: nodeID,
			AccessKeyCredentialID: accessKeyCredentialID, AccessKeyKeyID: accessKeyKeyID, AccessKeyNonce: accessKeyNonce, AccessKeyCiphertext: accessKeyCiphertext,
			SecretKeyCredentialID: secretKeyCredentialID, SecretKeyKeyID: secretKeyKeyID, SecretKeyNonce: secretKeyNonce, SecretKeyCiphertext: secretKeyCiphertext,
		}
		executionContext, err := readPrecheckExecutionContext(ctx, tx, binding)
		if err != nil || !oneOf(executionContext.OutputKind, "OSS", "S3", "COS", "OBS") || executionContext.OutputKind != provider ||
			ownerSubjectID == "" || dataSourceID != binding.DataSourceID || nodeID != binding.NodeID {
			return ErrPrecheckLeaseRejected
		}
		return nil
	}, storageCredential.Destroy)
	if err != nil {
		return EncryptedExecutionStorageCredential{}, err
	}
	return storageCredential, nil
}

// resolvePrecheckCredential 在同一租约事务中读取固定槽位并记录回执与审计。
// 过期状态须先提交再返回过期错误；写入失败时在回滚前清理已读取的信封。
func (s *Store) resolvePrecheckCredential(ctx context.Context, input PrecheckSecretResolutionRequest, readEncrypted func(*sql.Tx, PrecheckBinding) error, destroy func()) error {
	if err := validatePrecheckSecretResolutionRequest(input); err != nil {
		return err
	}
	var outcomeErr error
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if _, err := expirePrechecksTx(ctx, tx, input.Now); err != nil {
			return err
		}
		receipt, found, err := readPrecheckSecretResolutionReceipt(ctx, tx, input.AgentID, input.RequestID)
		if err != nil {
			return err
		}
		if found && !samePrecheckSecretResolutionReceipt(receipt, input) {
			return ErrIdempotencyConflict
		}
		run, err := readStoredPrecheck(ctx, tx, input.PrecheckID)
		if err != nil {
			return err
		}
		if run.Status == "EXPIRED" {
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
		if err := readEncrypted(tx, run.Binding); err != nil {
			return err
		}
		if found {
			return nil
		}
		if err := insertPrecheckSecretResolutionReceipt(ctx, tx, precheckSecretResolutionReceipt{
			AgentID: input.AgentID, RequestID: input.RequestID, RequestDigest: input.RequestDigest,
			PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: input.LeaseEpoch,
			BindingDigest: input.BindingDigest, Status: "AUTHORIZED", CreatedAt: input.Now,
		}); err != nil {
			destroy()
			return err
		}
		if err := insertPrecheckSecretResolutionAudit(ctx, tx, input.AgentID, input.PrecheckID, input.RequestID, "EXPORT_PRECHECK_SECRET_RESOLVE_REQUESTED", "SUCCEEDED", input.Now); err != nil {
			destroy()
			return err
		}
		return nil
	})

	if err != nil {
		destroy()
		return err
	}
	if outcomeErr != nil {
		destroy()
	}
	return outcomeErr
}

// FinishPrecheckSecretResolution 记录短时解密的安全结果，并在成功写出前重验当前绑定。
// 它不接收或保存任何明文；同一 requestId 的重试只会重新从密文取得材料，不会缓存先前响应。
func (s *Store) FinishPrecheckSecretResolution(ctx context.Context, input PrecheckSecretResolutionOutcome) error {
	if err := validatePrecheckSecretResolutionOutcome(input); err != nil {
		return err
	}
	var outcomeErr error
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if input.Succeeded {
			var kind string
			if tx.QueryRowContext(ctx, `SELECT check_kind FROM precheck_runs WHERE precheck_id=?`, input.PrecheckID).Scan(&kind) != nil || kind == "DIRECT_LOAD_FILES" {
				return ErrPrecheckLeaseRejected
			}
		}
		receipt, found, err := readPrecheckSecretResolutionReceipt(ctx, tx, input.AgentID, input.RequestID)
		if err != nil {
			return err
		}
		if !found || !samePrecheckSecretResolutionReceipt(receipt, PrecheckSecretResolutionRequest{
			AgentID: input.AgentID, PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: input.LeaseEpoch,
			BindingDigest: input.BindingDigest, RequestID: input.RequestID, RequestDigest: input.RequestDigest,
		}) {
			return ErrPrecheckLeaseRejected
		}
		if receipt.Status == "RESOLVED" && !input.Succeeded || receipt.Status == "FAILED" && input.Succeeded {
			return ErrIdempotencyConflict
		}
		if !input.Succeeded {
			if receipt.Status == "FAILED" {
				return nil
			}
			if err := updatePrecheckSecretResolutionReceipt(ctx, tx, input.AgentID, input.RequestID, "FAILED", input.Now); err != nil {
				return err
			}
			return insertPrecheckSecretResolutionAudit(ctx, tx, input.AgentID, input.PrecheckID, input.RequestID, "EXPORT_PRECHECK_SECRET_RESOLVE_FAILED", "FAILED", input.Now)
		}
		if _, err := expirePrechecksTx(ctx, tx, input.Now); err != nil {
			return err
		}
		run, err := readStoredPrecheck(ctx, tx, input.PrecheckID)
		if err != nil {
			return err
		}
		if run.Status == "EXPIRED" || run.Status != "LEASED" || run.AgentID != input.AgentID || run.LeaseID != input.LeaseID ||
			run.LeaseEpoch != input.LeaseEpoch || run.Binding.BindingDigest != input.BindingDigest ||
			!run.Binding.ValidUntil.After(input.Now) || !run.LeaseExpiresAt.After(input.Now) {
			if receipt.Status == "AUTHORIZED" {
				if err := updatePrecheckSecretResolutionReceipt(ctx, tx, input.AgentID, input.RequestID, "FAILED", input.Now); err != nil {
					return err
				}
				if err := insertPrecheckSecretResolutionAudit(ctx, tx, input.AgentID, input.PrecheckID, input.RequestID, "EXPORT_PRECHECK_SECRET_RESOLVE_DENIED", "DENIED", input.Now); err != nil {
					return err
				}
			}
			if run.Status == "EXPIRED" || !run.Binding.ValidUntil.After(input.Now) || !run.LeaseExpiresAt.After(input.Now) {
				outcomeErr = ErrPrecheckLeaseExpired
			} else {
				outcomeErr = ErrPrecheckLeaseRejected
			}
			return nil
		}
		if err := validateCurrentPrecheckBinding(ctx, tx, input.AgentID, run.Binding); err != nil {
			if receipt.Status == "AUTHORIZED" {
				if updateErr := updatePrecheckSecretResolutionReceipt(ctx, tx, input.AgentID, input.RequestID, "FAILED", input.Now); updateErr != nil {
					return updateErr
				}
				if auditErr := insertPrecheckSecretResolutionAudit(ctx, tx, input.AgentID, input.PrecheckID, input.RequestID, "EXPORT_PRECHECK_SECRET_RESOLVE_DENIED", "DENIED", input.Now); auditErr != nil {
					return auditErr
				}
			}
			outcomeErr = ErrPrecheckLeaseRejected
			return nil
		}
		acknowledged, err := hasPrecheckAcknowledgementReceipt(ctx, tx, input.AgentID, run)
		if err != nil {
			return err
		}
		if !acknowledged {
			return ErrPrecheckLeaseRejected
		}
		if receipt.Status == "RESOLVED" {
			return nil
		}
		if err := updatePrecheckSecretResolutionReceipt(ctx, tx, input.AgentID, input.RequestID, "RESOLVED", input.Now); err != nil {
			return err
		}
		return insertPrecheckSecretResolutionAudit(ctx, tx, input.AgentID, input.PrecheckID, input.RequestID, "EXPORT_PRECHECK_SECRET_RESOLVED", "SUCCEEDED", input.Now)
	})
	if err != nil {
		return err
	}
	return outcomeErr
}
