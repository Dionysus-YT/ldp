package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"ldp/internal/credential"
)

// validateStorageCredentialCreate 校验存储凭据创建输入的固定约束（provider 白名单、两个秘密信封完整）。
func validateStorageCredentialCreate(input StorageCredentialCreate) error {
	if input.StorageCredentialID == "" || input.OwnerSubjectID == "" || input.DisplayName == "" || input.RequestID == "" || input.IdempotencyKey == "" || input.RequestDigest == "" {
		return errors.New("storage credential create input is incomplete")
	}
	if !oneOfStorageProvider(input.Provider) {
		return errors.New("storage credential provider is unsupported")
	}
	if input.AccessKey.CredentialID == "" || input.AccessKey.Revision != 1 || input.AccessKey.KeyID == "" || len(input.AccessKey.Nonce) == 0 || len(input.AccessKey.Ciphertext) == 0 {
		return errors.New("storage credential access key envelope is invalid")
	}
	if input.SecretKey.CredentialID == "" || input.SecretKey.Revision != 1 || input.SecretKey.KeyID == "" || len(input.SecretKey.Nonce) == 0 || len(input.SecretKey.Ciphertext) == 0 {
		return errors.New("storage credential secret key envelope is invalid")
	}
	return nil
}

func oneOfStorageProvider(provider string) bool {
	switch provider {
	case "OSS", "S3", "COS", "OBS":
		return true
	default:
		return false
	}
}

// CreateStorageCredential 在同一事务内写入存储凭据主表、两个加密信封、审计与幂等记录。
func (s *Store) CreateStorageCredential(ctx context.Context, input StorageCredentialCreate) (StorageCredentialCreateResult, error) {
	if err := validateStorageCredentialCreate(input); err != nil {
		return StorageCredentialCreateResult{}, err
	}
	result := StorageCredentialCreateResult{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var existingID, digest string
		err := tx.QueryRowContext(ctx, `
            SELECT resource_id, request_digest FROM request_idempotency
            WHERE subject_id = ? AND operation = 'CREATE_STORAGE_CREDENTIAL' AND idempotency_key = ?`,
			input.OwnerSubjectID, input.IdempotencyKey).Scan(&existingID, &digest)
		switch {
		case err == nil:
			// 同幂等键必须携带完全相同的请求摘要；不同内容重放按冲突失败关闭，不能静默返回旧资源。
			if digest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.StorageCredentialID, result.Replayed = existingID, true
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("read storage credential idempotency: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO storage_credentials(
                storage_credential_id, owner_subject_id, display_name, provider,
                current_revision, revision, created_at, updated_at
            ) VALUES (?, ?, ?, ?, 1, 1, ?, ?)
        `, input.StorageCredentialID, input.OwnerSubjectID, input.DisplayName, input.Provider,
			utcText(input.CreatedAt), utcText(input.CreatedAt)); err != nil {
			return fmt.Errorf("insert storage credential: %w", err)
		}
		// access-key 与 secret-key 分别加密，AAD 绑定 storageCredentialId（信封 AAD JSON 键沿用 dataSourceId 以兼容既有格式）。
		for _, secret := range []struct {
			secretType string
			envelope   EncryptedStorageSecret
		}{
			{secretType: credential.StorageAccessKey, envelope: input.AccessKey},
			{secretType: credential.StorageSecretKey, envelope: input.SecretKey},
		} {
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO storage_credential_revisions(
                    credential_id, revision, storage_credential_id, secret_type, key_id,
                    nonce, ciphertext, aad_json, status, created_at, retired_at
                ) VALUES (?, 1, ?, ?, ?, ?, ?, '{}', 'ACTIVE', ?, NULL)
            `, secret.envelope.CredentialID, input.StorageCredentialID, secret.secretType,
				secret.envelope.KeyID, secret.envelope.Nonce, secret.envelope.Ciphertext, utcText(input.CreatedAt)); err != nil {
				return fmt.Errorf("insert encrypted storage secret: %w", err)
			}
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.OwnerSubjectID, "STORAGE_CREDENTIAL_CREATED", "STORAGE_CREDENTIAL", input.StorageCredentialID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, 'CREATE_STORAGE_CREDENTIAL', ?, ?, 201, 'STORAGE_CREDENTIAL', ?, '{}', ?, ?)
        `, input.OwnerSubjectID, input.IdempotencyKey, input.RequestDigest, input.StorageCredentialID,
			utcText(input.CreatedAt), utcText(input.CreatedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write storage credential idempotency: %w", err)
		}
		result.StorageCredentialID = input.StorageCredentialID
		return nil
	})
	return result, err
}

// ListStorageCredentials 返回指定主体拥有的存储凭据安全投影（不含秘密）。
func (s *Store) ListStorageCredentials(ctx context.Context, ownerSubjectID string) ([]StorageCredential, error) {
	if ownerSubjectID == "" {
		return nil, errors.New("storage credential owner is required")
	}
	rows, err := s.db.QueryContext(ctx, `
        SELECT storage_credential_id, owner_subject_id, display_name, provider,
               current_revision, revision, created_at, updated_at
        FROM storage_credentials WHERE owner_subject_id = ? ORDER BY created_at`,
		ownerSubjectID)
	if err != nil {
		return nil, fmt.Errorf("list storage credentials: %w", err)
	}
	defer rows.Close()
	var credentials []StorageCredential
	for rows.Next() {
		var credential StorageCredential
		var createdAt, updatedAt string
		if err := rows.Scan(&credential.StorageCredentialID, &credential.OwnerSubjectID, &credential.DisplayName, &credential.Provider,
			&credential.CurrentRevision, &credential.Revision, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan storage credential: %w", err)
		}
		credential.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse storage credential created time: %w", err)
		}
		credential.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
		if err != nil {
			return nil, fmt.Errorf("parse storage credential updated time: %w", err)
		}
		credentials = append(credentials, credential)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate storage credentials: %w", err)
	}
	return credentials, nil
}

// GetStorageCredentialReference 返回任务快照可引用的存储凭据安全投影。
func (s *Store) GetStorageCredentialReference(ctx context.Context, storageCredentialID string) (StorageCredentialReference, error) {
	if storageCredentialID == "" {
		return StorageCredentialReference{}, errors.New("storage credential id is required")
	}
	var reference StorageCredentialReference
	var updatedAt string
	err := s.db.QueryRowContext(ctx, `
        SELECT storage_credential_id, provider, current_revision, owner_subject_id, updated_at
        FROM storage_credentials WHERE storage_credential_id = ?`, storageCredentialID).
		Scan(&reference.StorageCredentialID, &reference.Provider, &reference.Revision, &reference.OwnerSubjectID, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return StorageCredentialReference{}, ErrStorageCredentialNotFound
	}
	if err != nil {
		return StorageCredentialReference{}, fmt.Errorf("read storage credential reference: %w", err)
	}
	return reference, nil
}

// RotateStorageCredential 在事务内轮换 access-key 与 secret-key 两个信封并递增版本。
func (s *Store) RotateStorageCredential(ctx context.Context, input StorageCredentialRotate) (StorageCredential, error) {
	if input.StorageCredentialID == "" || input.ActorSubjectID == "" || input.ExpectedRevision < 1 || input.RequestID == "" || input.IdempotencyKey == "" || input.RequestDigest == "" {
		return StorageCredential{}, errors.New("storage credential rotate input is incomplete")
	}
	if input.AccessKey.CredentialID == "" || input.AccessKey.Revision < 1 || input.SecretKey.CredentialID == "" || input.SecretKey.Revision < 1 {
		return StorageCredential{}, errors.New("storage credential rotate envelope is invalid")
	}
	var rotated StorageCredential
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var owner, displayName, provider string
		var currentRevision int64
		if err := tx.QueryRowContext(ctx, `
            SELECT owner_subject_id, current_revision, display_name, provider
            FROM storage_credentials WHERE storage_credential_id = ?`,
			input.StorageCredentialID).Scan(&owner, &currentRevision, &displayName, &provider); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrStorageCredentialNotFound
			}
			return fmt.Errorf("read storage credential for rotate: %w", err)
		}
		if owner != input.ActorSubjectID {
			return ErrStorageCredentialForbidden
		}
		// 回执只属于仍活动的当前所有者；对象已删除或停用账号均不能凭旧键恢复。
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auth_subjects WHERE subject_id=? AND account_status='ACTIVE')`, input.ActorSubjectID).Scan(&active); err != nil {
			return err
		}
		if !active {
			return ErrStorageCredentialForbidden
		}
		var digest, resource, receiptJSON, completedAt string
		err := tx.QueryRowContext(ctx, `SELECT request_digest,COALESCE(resource_id,''),response_json,created_at FROM request_idempotency WHERE subject_id=? AND operation='ROTATE_STORAGE_CREDENTIAL' AND idempotency_key=?`, input.ActorSubjectID, input.IdempotencyKey).Scan(&digest, &resource, &receiptJSON, &completedAt)
		if err == nil {
			if digest != input.RequestDigest || resource != input.StorageCredentialID {
				return ErrIdempotencyConflict
			}
			var receipt struct {
				ExpectedRevision int64 `json:"expectedRevision"`
				Revision         int64 `json:"revision"`
			}
			if json.Unmarshal([]byte(receiptJSON), &receipt) != nil {
				return ErrIdempotencyConflict
			}
			if receipt.Revision == 0 {
				// 历史回执只保存空对象；用同次事务的两个信封修订与时间恢复，不回写历史。
				var count int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_credential_revisions WHERE storage_credential_id=? AND revision=? AND created_at=?`, resource, input.ExpectedRevision+1, completedAt).Scan(&count); err != nil {
					return err
				}
				if count != 2 {
					return ErrIdempotencyConflict
				}
				receipt.ExpectedRevision, receipt.Revision = input.ExpectedRevision, input.ExpectedRevision+1
			}
			if receipt.ExpectedRevision != input.ExpectedRevision || receipt.Revision != input.ExpectedRevision+1 {
				return ErrIdempotencyConflict
			}
			completed, err := time.Parse(time.RFC3339Nano, completedAt)
			if err != nil {
				return err
			}
			rotated = StorageCredential{StorageCredentialID: resource, OwnerSubjectID: owner, DisplayName: displayName, Provider: provider, CurrentRevision: receipt.Revision, Revision: receipt.Revision, UpdatedAt: completed}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// 乐观锁：ExpectedRevision 是调用方看到的当前版本（与数据源更新同口径）。
		if currentRevision != input.ExpectedRevision {
			return ErrStorageCredentialRevision
		}
		if err := checkRotationStartTx(ctx, tx, "STORAGE", input.StorageCredentialID, currentRevision); err != nil {
			return err
		}
		newRevision := currentRevision + 1
		for _, secret := range []struct {
			secretType string
			envelope   EncryptedStorageSecret
		}{
			{secretType: credential.StorageAccessKey, envelope: input.AccessKey},
			{secretType: credential.StorageSecretKey, envelope: input.SecretKey},
		} {
			if secret.envelope.Revision != newRevision {
				return errors.New("storage credential rotate revision does not match current credential")
			}
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO storage_credential_revisions(
                    credential_id, revision, storage_credential_id, secret_type, key_id,
                    nonce, ciphertext, aad_json, status, created_at, retired_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, '{}', 'ACTIVE', ?, NULL)
            `, secret.envelope.CredentialID, newRevision, input.StorageCredentialID, secret.secretType,
				secret.envelope.KeyID, secret.envelope.Nonce, secret.envelope.Ciphertext, utcText(input.UpdatedAt)); err != nil {
				return fmt.Errorf("insert rotated encrypted storage secret: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
            UPDATE storage_credential_revisions
            SET status = 'SUPERSEDED', retired_at = ?
            WHERE storage_credential_id = ? AND revision = ? AND status = 'ACTIVE'
        `, utcText(input.UpdatedAt), input.StorageCredentialID, currentRevision); err != nil {
			return fmt.Errorf("retire prior storage credential revision: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            UPDATE storage_credentials
            SET current_revision = ?, revision = revision + 1, updated_at = ?
            WHERE storage_credential_id = ?
        `, newRevision, utcText(input.UpdatedAt), input.StorageCredentialID); err != nil {
			return fmt.Errorf("advance storage credential revision: %w", err)
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "STORAGE_CREDENTIAL_ROTATED", "STORAGE_CREDENTIAL", input.StorageCredentialID, "SUCCEEDED", input.RequestID, input.UpdatedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, 'ROTATE_STORAGE_CREDENTIAL', ?, ?, 200, 'STORAGE_CREDENTIAL', ?, ?, ?, ?)
        `, input.ActorSubjectID, input.IdempotencyKey, input.RequestDigest, input.StorageCredentialID, fmt.Sprintf(`{"expectedRevision":%d,"revision":%d}`, input.ExpectedRevision, newRevision),
			utcText(input.UpdatedAt), utcText(input.UpdatedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write storage credential rotate idempotency: %w", err)
		}
		rotated.StorageCredentialID = input.StorageCredentialID
		rotated.OwnerSubjectID = owner
		rotated.DisplayName = displayName
		rotated.Provider = provider
		rotated.CurrentRevision = newRevision
		rotated.Revision = newRevision
		rotated.UpdatedAt = input.UpdatedAt
		return nil
	})
	return rotated, err
}

// DeleteStorageCredential 物理删除主体拥有的存储凭据及其全部信封修订。
// 已提交任务的历史快照只保留引用标识，不受删除影响（凭据已删即不可再解析）。
func (s *Store) DeleteStorageCredential(ctx context.Context, input StorageCredentialDeletion) error {
	if input.StorageCredentialID == "" || input.ActorSubjectID == "" || input.ExpectedRevision < 1 || input.RequestID == "" {
		return errors.New("storage credential deletion input is incomplete")
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		var owner string
		var revision int64
		if err := tx.QueryRowContext(ctx, `
            SELECT owner_subject_id, revision FROM storage_credentials WHERE storage_credential_id = ?`,
			input.StorageCredentialID).Scan(&owner, &revision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrStorageCredentialNotFound
			}
			return fmt.Errorf("read storage credential for delete: %w", err)
		}
		if owner != input.ActorSubjectID {
			return ErrStorageCredentialForbidden
		}
		if revision != input.ExpectedRevision {
			return ErrStorageCredentialRevision
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM storage_credential_revisions WHERE storage_credential_id = ?`, input.StorageCredentialID); err != nil {
			return fmt.Errorf("delete storage credential revisions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM storage_credentials WHERE storage_credential_id = ?`, input.StorageCredentialID); err != nil {
			return fmt.Errorf("delete storage credential: %w", err)
		}
		return insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "STORAGE_CREDENTIAL_DELETED", "STORAGE_CREDENTIAL", input.StorageCredentialID, "SUCCEEDED", input.RequestID, input.DeletedAt)
	})
}
