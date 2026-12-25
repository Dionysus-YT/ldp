package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"ldp/internal/directload"
)

// ResolveExecutionDatabaseConnection 只在当前 execution 的有效租约内返回加密数据库材料。
// 明文解密不在 SQLite 事务内发生；调用方必须在写出 HTTP 响应前调用 FinishExecutionSecretResolution。
func (s *Store) ResolveExecutionDatabaseConnection(ctx context.Context, input ExecutionSecretResolutionRequest) (EncryptedExecutionDatabaseConnection, error) {
	if err := validateExecutionSecretResolutionRequest(input); err != nil {
		return EncryptedExecutionDatabaseConnection{}, err
	}
	var connection EncryptedExecutionDatabaseConnection
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var kind, taskID string
		if tx.QueryRowContext(ctx, `SELECT t.task_type,t.task_id FROM tasks t JOIN task_executions e ON e.task_id=t.task_id WHERE e.execution_id=? AND e.agent_id=? AND `+taskPermissionEligibility("t"), input.ExecutionID, input.AgentID).Scan(&kind, &taskID) != nil {
			return ErrEventRejected
		}
		// 旁路租约仍须复验冻结的任务绑定与执行证明。
		if kind == directload.TaskType && (validateDirectLoadExecutionTx(ctx, tx, taskID) != nil) {
			return ErrEventRejected
		}
		if err := validateExecutionCredentialReferencesTx(ctx, tx, input.ExecutionID); err != nil {
			return err
		}
		connection.TaskType = kind
		var receiptDigest string
		var receiptStatus string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, status
            FROM execution_secret_resolution_receipts
            WHERE agent_id = ? AND request_id = ?
        `, input.AgentID, input.RequestID).Scan(&receiptDigest, &receiptStatus)
		if err == nil && receiptDigest != input.RequestDigest {
			return ErrIdempotencyConflict
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read execution secret receipt: %w", err)
		}
		var username, tenantName, clusterName, argvJSON, snapshotJSON string
		var leaseExpiresAt string
		err = tx.QueryRowContext(ctx, `
            SELECT ds.host, ds.port, ds.username, ds.tenant_name, ds.cluster_name,
                   t.data_source_id, t.creator_subject_id, e.node_id, t.credential_id, t.credential_revision,
                   cr.key_id, cr.nonce, cr.ciphertext, t.planned_argv_json, l.expires_at, t.snapshot_json
            FROM task_executions AS e
            JOIN planned_tasks AS t ON t.task_id = e.task_id
            JOIN execution_leases AS l
              ON l.execution_id = e.execution_id AND l.lease_id = ? AND l.lease_epoch = ?
            JOIN agents AS a ON a.agent_id = l.agent_id AND a.node_id = e.node_id AND a.status = 'ACTIVE'
            JOIN execution_nodes AS n ON n.node_id = e.node_id
            JOIN data_sources AS ds ON ds.data_source_id = t.data_source_id
            JOIN credential_revisions AS cr ON cr.credential_id = t.credential_id AND cr.revision = t.credential_revision
            JOIN auth_subjects AS owner ON owner.subject_id = t.creator_subject_id
            WHERE e.execution_id = ? AND e.agent_id = ? AND l.agent_id = ?
              AND l.status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE') AND l.expires_at > ?
              AND n.management_state = 'ENABLED' AND ds.state = 'ENABLED' AND cr.status = 'ACTIVE'
              AND owner.account_status = 'ACTIVE'
        `, input.LeaseID, input.LeaseEpoch, input.ExecutionID, input.AgentID, input.AgentID, utcText(input.Now)).Scan(
			&connection.Host, &connection.Port, &username, &tenantName, &clusterName,
			&connection.DataSourceID, &connection.OwnerSubjectID, &connection.NodeID, &connection.CredentialID, &connection.Revision,
			&connection.KeyID, &connection.Nonce, &connection.Ciphertext, &argvJSON, &leaseExpiresAt, &snapshotJSON,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEventRejected
		}
		if err != nil {
			return fmt.Errorf("read execution database connection: %w", err)
		}
		if kind == directload.TaskType {
			var acknowledged bool
			if tx.QueryRowContext(ctx, `SELECT status IN ('ACKNOWLEDGED','ACTIVE') FROM execution_leases WHERE lease_id=? AND execution_id=?`, input.LeaseID, input.ExecutionID).Scan(&acknowledged) != nil || !acknowledged {
				return ErrEventRejected
			}
		}
		var argv []string
		if err := json.Unmarshal([]byte(argvJSON), &argv); err != nil || !validExecutionArgv(argv) {
			return ErrEventRejected
		}
		digest, err := executionTaskEnvelopeDigest(ctx, tx, input.ExecutionID, argv)
		if err != nil || subtle.ConstantTimeCompare([]byte(digest), []byte(input.EnvelopeDigest)) != 1 {
			return ErrEventRejected
		}
		sysReference, valid := snapshotSysCredential(snapshotJSON)
		if !valid {
			return ErrEventRejected
		}
		connection.SysCredential, err = readFrozenSysCredential(ctx, tx, connection.DataSourceID, sysReference)
		if err != nil {
			return ErrEventRejected
		}
		if _, err := time.Parse(time.RFC3339Nano, leaseExpiresAt); err != nil {
			return ErrEventRejected
		}
		connection.Username, _ = composePrivateODPJDBCIdentity(username, tenantName, clusterName)
		if len(connection.Username) == 0 {
			return ErrEventRejected
		}
		if errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if receiptStatus == "" {
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO execution_secret_resolution_receipts(
                    agent_id, request_id, request_digest, execution_id, lease_id, lease_epoch,
                    envelope_digest, status, created_at, completed_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, 'AUTHORIZED', ?, NULL)
            `, input.AgentID, input.RequestID, input.RequestDigest, input.ExecutionID, input.LeaseID, input.LeaseEpoch,
				input.EnvelopeDigest, utcText(input.Now)); err != nil {
				connection.Destroy()
				return fmt.Errorf("create execution secret receipt: %w", err)
			}
			if err := insertAudit(ctx, tx, "AGENT", input.AgentID, "EXECUTION_SECRET_RESOLVE_REQUESTED", "TASK_EXECUTION", input.ExecutionID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
				connection.Destroy()
				return err
			}
		}
		return nil
	})
	if err != nil {
		connection.Destroy()
		return EncryptedExecutionDatabaseConnection{}, err
	}
	return connection, nil
}

// ResolveExecutionStorageCredential 在同一租约内解析对象存储任务的存储凭据信封。
// 它只读取，不写入收据（收据由同一请求的数据库连接解析统一管理）；
// 任务未绑定存储凭据（本地输出）时返回空结构且不报错，Agent 调用方据此跳过存储注入。
func (s *Store) ResolveExecutionStorageCredential(ctx context.Context, input ExecutionSecretResolutionRequest) (EncryptedExecutionStorageCredential, error) {
	if err := validateExecutionSecretResolutionRequest(input); err != nil {
		return EncryptedExecutionStorageCredential{}, err
	}
	var storageCredential EncryptedExecutionStorageCredential
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var bound sql.NullString
		if err := tx.QueryRowContext(ctx, `
            SELECT t.storage_credential_id
            FROM task_executions AS e
            JOIN tasks AS t ON t.task_id = e.task_id
            JOIN execution_leases AS l ON l.execution_id = e.execution_id AND l.lease_id = ? AND l.lease_epoch = ?
            WHERE e.execution_id = ? AND e.agent_id = ? AND l.agent_id = ?
              AND l.status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE') AND l.expires_at > ?
        `, input.LeaseID, input.LeaseEpoch, input.ExecutionID, input.AgentID, input.AgentID, utcText(input.Now)).Scan(&bound); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrEventRejected
			}
			return fmt.Errorf("read execution storage credential binding: %w", err)
		}
		if !bound.Valid || bound.String == "" {
			// 本地输出任务不绑定存储凭据：空结构表示跳过存储注入。
			return nil
		}
		var revision int64
		var accessKeyCredentialID, accessKeyKeyID, secretKeyCredentialID, secretKeyKeyID, provider string
		var accessKeyNonce, accessKeyCiphertext, secretKeyNonce, secretKeyCiphertext []byte
		err := tx.QueryRowContext(ctx, `
            SELECT sc.provider, t.storage_credential_revision,
                   ak.credential_id, ak.key_id, ak.nonce, ak.ciphertext,
                   sk.credential_id, sk.key_id, sk.nonce, sk.ciphertext
            FROM tasks AS t
            JOIN storage_credentials AS sc ON sc.storage_credential_id = t.storage_credential_id
             AND sc.current_revision = t.storage_credential_revision
            JOIN storage_credential_revisions AS ak
              ON ak.storage_credential_id = sc.storage_credential_id
             AND ak.revision = t.storage_credential_revision
             AND ak.secret_type = 'STORAGE_ACCESS_KEY' AND ak.status = 'ACTIVE'
            JOIN storage_credential_revisions AS sk
              ON sk.storage_credential_id = sc.storage_credential_id
             AND sk.revision = t.storage_credential_revision
             AND sk.secret_type = 'STORAGE_SECRET_KEY' AND sk.status = 'ACTIVE'
            WHERE t.task_id = (SELECT task_id FROM task_executions WHERE execution_id = ?)
        `, input.ExecutionID).Scan(
			&provider, &revision,
			&accessKeyCredentialID, &accessKeyKeyID, &accessKeyNonce, &accessKeyCiphertext,
			&secretKeyCredentialID, &secretKeyKeyID, &secretKeyNonce, &secretKeyCiphertext,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEventRejected
		}
		if err != nil {
			return fmt.Errorf("read execution storage credential: %w", err)
		}
		storageCredential = EncryptedExecutionStorageCredential{
			StorageCredentialID: bound.String, Provider: provider, Revision: revision,
			AccessKeyCredentialID: accessKeyCredentialID, AccessKeyKeyID: accessKeyKeyID, AccessKeyNonce: accessKeyNonce, AccessKeyCiphertext: accessKeyCiphertext,
			SecretKeyCredentialID: secretKeyCredentialID, SecretKeyKeyID: secretKeyKeyID, SecretKeyNonce: secretKeyNonce, SecretKeyCiphertext: secretKeyCiphertext,
		}
		return nil
	})
	if err != nil {
		storageCredential.Destroy()
		return EncryptedExecutionStorageCredential{}, err
	}
	return storageCredential, nil
}

// FinishExecutionSecretResolution 保存无秘密槽位解析结果，成功及成功重放前复核租约与冻结凭据。
func (s *Store) FinishExecutionSecretResolution(ctx context.Context, input ExecutionSecretResolutionOutcome) error {
	if err := validateExecutionSecretResolutionOutcome(input); err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		if input.Succeeded {
			var kind, taskID string
			if tx.QueryRowContext(ctx, `SELECT t.task_type,t.task_id FROM tasks t JOIN task_executions e ON e.task_id=t.task_id WHERE e.execution_id=? AND e.agent_id=?`, input.ExecutionID, input.AgentID).Scan(&kind, &taskID) != nil || kind == directload.TaskType && (validateDirectLoadExecutionTx(ctx, tx, taskID) != nil) {
				return ErrEventRejected
			}
		}
		var status string
		if err := tx.QueryRowContext(ctx, `
            SELECT status FROM execution_secret_resolution_receipts
            WHERE agent_id = ? AND request_id = ? AND request_digest = ? AND execution_id = ?
              AND lease_id = ? AND lease_epoch = ? AND envelope_digest = ?
        `, input.AgentID, input.RequestID, input.RequestDigest, input.ExecutionID, input.LeaseID, input.LeaseEpoch, input.EnvelopeDigest).Scan(&status); errors.Is(err, sql.ErrNoRows) {
			return ErrEventRejected
		} else if err != nil {
			return fmt.Errorf("read execution secret completion: %w", err)
		}
		if input.Succeeded {
			var valid int
			err := tx.QueryRowContext(ctx, `
                SELECT 1 FROM execution_leases
                WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ? AND agent_id = ?
                  AND status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE') AND expires_at > ?
            `, input.ExecutionID, input.LeaseID, input.LeaseEpoch, input.AgentID, utcText(input.Now)).Scan(&valid)
			if err != nil {
				return ErrEventRejected
			}
			// 解密期间 sys 凭据可能轮换；响应写出前再次复核任务冻结的引用。
			var snapshot, dataSourceID string
			if err := tx.QueryRowContext(ctx, `SELECT t.snapshot_json, t.data_source_id FROM tasks AS t
				JOIN task_executions AS e ON e.task_id = t.task_id WHERE e.execution_id = ?`, input.ExecutionID).Scan(&snapshot, &dataSourceID); err != nil {
				return ErrEventRejected
			}
			reference, referenceValid := snapshotSysCredential(snapshot)
			if !referenceValid {
				return ErrEventRejected
			}
			sys, err := readFrozenSysCredential(ctx, tx, dataSourceID, reference)
			if err != nil {
				return ErrEventRejected
			}
			sys.Destroy()
			if err := validateExecutionCredentialReferencesTx(ctx, tx, input.ExecutionID); err != nil {
				return err
			}
		}
		if status == "RESOLVED" {
			if input.Succeeded {
				return nil
			}
			return ErrIdempotencyConflict
		}
		if status == "FAILED" {
			if !input.Succeeded {
				return nil
			}
			return ErrIdempotencyConflict
		}
		result := "FAILED"
		auditResult := "FAILED"
		action := "EXECUTION_SECRET_RESOLVE_FAILED"
		if input.Succeeded {
			result, auditResult, action = "RESOLVED", "SUCCEEDED", "EXECUTION_SECRET_RESOLVED"
		}
		if _, err := tx.ExecContext(ctx, `
            UPDATE execution_secret_resolution_receipts SET status = ?, completed_at = ?
            WHERE agent_id = ? AND request_id = ?
        `, result, utcText(input.Now), input.AgentID, input.RequestID); err != nil {
			return fmt.Errorf("complete execution secret receipt: %w", err)
		}
		return insertAudit(ctx, tx, "AGENT", input.AgentID, action, "TASK_EXECUTION", input.ExecutionID, auditResult, input.RequestID+"-result", input.Now)
	})
}

// 领取与解析共用冻结修订校验，查询中 t 为任务，ds 为数据源，cr 为任务绑定的数据库凭据。
const executionCredentialEligibility = `cr.status='ACTIVE'
          AND ds.credential_id=t.credential_id AND ds.current_credential_revision=t.credential_revision
        AND (json_type(t.snapshot_json,'$._sysCredential') IS NULL OR EXISTS (
            SELECT 1 FROM sys_credential_revisions sys
            WHERE sys.data_source_id=ds.data_source_id AND sys.credential_id=ds.sys_credential_id
              AND sys.revision=ds.sys_credential_revision AND sys.status='ACTIVE'
              AND sys.credential_id=json_extract(t.snapshot_json,'$._sysCredential.credentialId')
              AND sys.revision=json_extract(t.snapshot_json,'$._sysCredential.revision')
        ))
        AND (
          t.storage_credential_id IS NULL OR t.storage_credential_id='' OR EXISTS (
            SELECT 1 FROM storage_credentials sc
            JOIN storage_credential_revisions ak ON ak.storage_credential_id=sc.storage_credential_id
              AND ak.revision=sc.current_revision AND ak.secret_type='STORAGE_ACCESS_KEY' AND ak.status='ACTIVE'
            JOIN storage_credential_revisions sk ON sk.storage_credential_id=sc.storage_credential_id
              AND sk.revision=sc.current_revision AND sk.secret_type='STORAGE_SECRET_KEY' AND sk.status='ACTIVE'
            WHERE sc.storage_credential_id=t.storage_credential_id AND sc.current_revision=t.storage_credential_revision
          )
        )`

// validateExecutionCredentialReferencesTx 在同一事务内复核普通数据库及对象存储的冻结修订。
// 轮换不替换任务引用，也不授权重新交付已失效的旧材料。
func validateExecutionCredentialReferencesTx(ctx context.Context, tx *sql.Tx, executionID string) error {
	var valid int
	err := tx.QueryRowContext(ctx, `
        SELECT 1 FROM task_executions e
        JOIN tasks t ON t.task_id=e.task_id
        JOIN data_sources ds ON ds.data_source_id=t.data_source_id
        JOIN credential_revisions cr ON cr.credential_id=t.credential_id
          AND cr.revision=t.credential_revision
        WHERE e.execution_id=? AND `+executionCredentialEligibility, executionID).Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEventRejected
	}
	if err != nil {
		return fmt.Errorf("validate execution credential references: %w", err)
	}
	return nil
}

// 成功回执在写出秘密前提交。轮换与回执共用写事务顺序，失联、超时和重启均不能证明进程未启动。
func checkRotationStartTx(ctx context.Context, tx *sql.Tx, kind, id string, revision int64) error {
	var binding string
	switch kind {
	case "DATABASE_PASSWORD":
		binding = "t.credential_id=? AND t.credential_revision=?"
	case "STORAGE":
		binding = "t.storage_credential_id=? AND t.storage_credential_revision=?"
	case "SYS_PASSWORD":
		binding = "json_extract(t.snapshot_json,'$._sysCredential.credentialId')=? AND json_extract(t.snapshot_json,'$._sysCredential.revision')=?"
	default:
		return errors.New("unknown rotation credential type")
	}
	var pending bool
	err := tx.QueryRowContext(ctx, `
 SELECT EXISTS (
    SELECT 1 FROM tasks t
    JOIN task_executions e ON e.task_id=t.task_id
    WHERE `+binding+`
      AND EXISTS (SELECT 1 FROM execution_secret_resolution_receipts r
                  WHERE r.execution_id=e.execution_id AND r.status='RESOLVED')
      AND NOT EXISTS (SELECT 1 FROM execution_events ev
                      WHERE ev.execution_id=e.execution_id AND ev.accepted=1
                        AND (ev.event_type IN ('PROCESS_STARTED','START_REJECTED','PROCESS_EXITED')
                          OR (ev.event_type='PROCESS_CANCELLED'
                            AND json_extract(ev.payload_json,'$.noProcess')=1
                            AND json_extract(ev.payload_json,'$.treeObserved')=1)))
 )`, id, revision).Scan(&pending)
	if err != nil {
		return fmt.Errorf("check credential start evidence: %w", err)
	}
	if pending {
		return ErrCredentialStartPending
	}
	return nil
}
