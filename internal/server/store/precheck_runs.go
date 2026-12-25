package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ldp/internal/directload"
	"ldp/internal/precheckcontract"
)

// CreatePrecheck 冻结草稿 revision、指纹、数据源凭据 revision 和节点绑定。
// 该事务只排队固定检查，不领取租约、不启动进程，也不创建执行任务。
func (s *Store) CreatePrecheck(ctx context.Context, input PrecheckCreate) (PrecheckCreateResult, error) {
	if input.CheckKind != "" && input.CheckKind != "EXPORT_PREFLIGHT" {
		return PrecheckCreateResult{}, ErrPrecheckInvalid
	}
	return s.createPrecheck(ctx, input)
}

// createPrecheck 只复用平台绑定与事务，不共享导出和导入的业务配置。
func (s *Store) createPrecheck(ctx context.Context, input PrecheckCreate) (PrecheckCreateResult, error) {
	kind, operation, draftKind := "EXPORT_PREFLIGHT", "CREATE_EXPORT_PRECHECK", "OBDUMPER_EXPORT"
	if input.CheckKind != "" && input.CheckKind != "EXPORT_PREFLIGHT" {
		kind, operation, draftKind = input.CheckKind, "CREATE_"+input.CheckKind, "OBLOADER_NORMAL_IMPORT"
		if len(precheckcontract.DirectLoadChecks(input.CheckKind)) != 0 {
			draftKind = directload.TaskType
		}
	}
	if err := validatePrecheckCreate(input); err != nil {
		return PrecheckCreateResult{}, err
	}
	result := PrecheckCreateResult{PrecheckID: input.PrecheckID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var digest, existingID string
		err := tx.QueryRowContext(ctx, `SELECT request_digest, COALESCE(resource_id, '') FROM request_idempotency WHERE subject_id = ? AND operation = ? AND idempotency_key = ?`, input.CreatorSubjectID, operation, input.IdempotencyKey).Scan(&digest, &existingID)
		if err == nil {
			if digest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.PrecheckID, result.Replayed = existingID, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read precheck idempotency: %w", err)
		}
		var bindingAgentID string
		var nodeFactsRevision int64
		var draftCapability string
		if err := tx.QueryRowContext(ctx, `SELECT capability_version FROM task_drafts WHERE draft_id=? AND revision=? AND deleted_at IS NULL`, input.DraftID, input.DraftRevision).Scan(&draftCapability); err != nil {
			return ErrPrecheckInvalid
		}
		if draftCapability == ExportEditingCapabilityVersion {
			return ErrPrecheckInvalid
		}
		err = tx.QueryRowContext(ctx, `
            SELECT a.agent_id, a.facts_revision
            FROM execution_nodes AS n
			JOIN agents AS a ON a.node_id = n.node_id AND a.status = 'ACTIVE'
			WHERE n.node_id = ? AND n.management_state = 'ENABLED' AND a.facts_revision > 0
        `, input.NodeID).Scan(&bindingAgentID, &nodeFactsRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPrecheckInvalid
		}
		if err != nil {
			return fmt.Errorf("read precheck node facts: %w", err)
		}
		binding := PrecheckBinding{
			PrecheckID: input.PrecheckID, DraftID: input.DraftID, DraftRevision: input.DraftRevision,
			ConfigFingerprint: input.ConfigFingerprint, DataSourceID: input.DataSourceID,
			CredentialID: input.CredentialID, CredentialRevision: input.CredentialRevision,
			NodeID: input.NodeID, NodeFactsRevision: nodeFactsRevision, BindingAgentID: bindingAgentID, ValidUntil: input.ValidUntil,
			// EX-V1：对象存储草稿在预检查创建时冻结存储凭据引用，供 STORAGE_AUTH 探测短时解析；本地输出为空。
			StorageCredentialID: input.StorageCredentialID, StorageCredentialRevision: input.StorageCredentialRevision,
			SysCredentialID: input.SysCredentialID, SysCredentialRevision: input.SysCredentialRevision,
		}
		bindingDigest, err := precheckBindingDigest(binding)
		if err != nil {
			return err
		}
		if binding.SysCredentialID != "" {
			material, err := readFrozenSysCredential(ctx, tx, binding.DataSourceID, frozenSysCredential{CredentialID: binding.SysCredentialID, Revision: binding.SysCredentialRevision})
			if err != nil {
				return ErrPrecheckInvalid
			}
			material.Destroy()
		}
		if binding.StorageCredentialID != "" {
			var provider string
			err := tx.QueryRowContext(ctx, `
                SELECT provider
                FROM storage_credentials
                WHERE storage_credential_id = ? AND owner_subject_id = ? AND current_revision = ?
            `, binding.StorageCredentialID, input.CreatorSubjectID, binding.StorageCredentialRevision).Scan(&provider)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPrecheckInvalid
			}
			if err != nil {
				return fmt.Errorf("read precheck storage credential binding: %w", err)
			}
			executionContext, err := readPrecheckExecutionContext(ctx, tx, binding)
			if err != nil || !oneOf(executionContext.OutputKind, "OSS", "S3", "COS", "OBS") || executionContext.OutputKind != provider {
				return ErrPrecheckInvalid
			}
		}
		insert, err := tx.ExecContext(ctx, `
            INSERT INTO precheck_runs(
                precheck_id, draft_id, draft_revision, config_fingerprint, data_source_id,
                credential_id, credential_revision, node_id, agent_id, status, lease_id,
                lease_epoch, lease_expires_at, result_json, integrity_status, valid_until,
				created_at, completed_at, node_facts_revision, binding_digest, binding_agent_id,
				storage_credential_id, storage_credential_revision, sys_credential_id, sys_credential_revision, check_kind
            )
            SELECT ?, d.draft_id, d.revision, d.config_fingerprint, d.data_source_id,
                   ds.credential_id, ds.current_credential_revision, d.node_id, NULL, 'PENDING', NULL,
				   NULL, NULL, NULL, 'UNKNOWN', ?, ?, NULL, ?, ?, ?,
				   ?, ?, ?, ?, ?
            FROM task_drafts d JOIN data_sources ds ON ds.data_source_id = d.data_source_id
            WHERE d.draft_kind = ? AND d.draft_id = ? AND d.deleted_at IS NULL AND d.revision = ? AND d.config_fingerprint = ?
              AND d.data_source_id = ? AND d.node_id = ?
              AND ds.credential_id = ? AND ds.current_credential_revision = ?
              AND ds.state = 'ENABLED' AND ds.last_test_status = 'SUCCEEDED'
              AND ds.last_test_source = 'AGENT_JDBC'
		`, input.PrecheckID, utcText(input.ValidUntil), utcText(input.CreatedAt), nodeFactsRevision, bindingDigest, bindingAgentID,
			nullableString(input.StorageCredentialID), nullableInt64(input.StorageCredentialRevision),
			nullableString(input.SysCredentialID), nullableInt64(input.SysCredentialRevision), kind, draftKind,
			input.DraftID, input.DraftRevision, input.ConfigFingerprint, input.DataSourceID, input.NodeID,
			input.CredentialID, input.CredentialRevision)
		if err != nil {
			return fmt.Errorf("insert export precheck: %w", err)
		}
		affected, err := insert.RowsAffected()
		if err != nil {
			return fmt.Errorf("read precheck insert result: %w", err)
		}
		if affected != 1 {
			return ErrPrecheckInvalid
		}
		auditOperation := "EXPORT_PRECHECK_CREATED"
		if kind != "EXPORT_PREFLIGHT" {
			auditOperation = kind + "_CREATED"
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.CreatorSubjectID, auditOperation, "PRECHECK", input.PrecheckID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO request_idempotency(subject_id, operation, idempotency_key, request_digest, result_status, resource_kind, resource_id, response_json, created_at, expires_at) VALUES (?, ?, ?, ?, 202, 'PRECHECK', ?, '{}', ?, ?)`, input.CreatorSubjectID, operation, input.IdempotencyKey, input.RequestDigest, input.PrecheckID, utcText(input.CreatedAt), utcText(input.CreatedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write precheck idempotency: %w", err)
		}
		return nil
	})
	return result, err
}

// GetPrecheckRun 返回预检查的非敏感状态；权限与草稿所有权由服务端校验。
func (s *Store) GetPrecheckRun(ctx context.Context, precheckID string) (PrecheckRun, error) {
	if s == nil || s.db == nil {
		return PrecheckRun{}, errors.New("SQLite store is nil")
	}
	var run PrecheckRun
	var validUntil, createdAt, resultJSON string
	var storageCredentialID sql.NullString
	var storageCredentialRevision sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
        SELECT precheck_id, draft_id, draft_revision, config_fingerprint, data_source_id,
               credential_id, credential_revision, node_id, node_facts_revision,
               COALESCE(binding_agent_id, ''), COALESCE(binding_digest, ''), status, integrity_status, COALESCE(result_json, ''), valid_until, created_at,
               storage_credential_id, storage_credential_revision, COALESCE(direct_load_config_fingerprint,'')
        FROM precheck_runs
        WHERE precheck_id = ?
    `, precheckID).Scan(
		&run.PrecheckID, &run.DraftID, &run.DraftRevision, &run.ConfigFingerprint, &run.DataSourceID,
		&run.CredentialID, &run.CredentialRevision, &run.NodeID, &run.NodeFactsRevision,
		&run.BindingAgentID, &run.BindingDigest, &run.Status, &run.IntegrityStatus, &resultJSON, &validUntil, &createdAt,
		&storageCredentialID, &storageCredentialRevision, &run.DirectLoadConfigFingerprint,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PrecheckRun{}, ErrDataSourceNotFound
	}
	if err != nil {
		return PrecheckRun{}, fmt.Errorf("read precheck run: %w", err)
	}
	run.StorageCredentialID, run.StorageCredentialRevision = storageCredentialID.String, storageCredentialRevision.Int64
	if run.ValidUntil, err = time.Parse(time.RFC3339Nano, validUntil); err != nil {
		return PrecheckRun{}, fmt.Errorf("parse precheck expiry: %w", err)
	}
	if run.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
		return PrecheckRun{}, fmt.Errorf("parse precheck create time: %w", err)
	}
	run.ValidUntil, run.CreatedAt = run.ValidUntil.UTC(), run.CreatedAt.UTC()
	run.Results = decodePrecheckResults(resultJSON)
	return run, nil
}

// ExpirePrechecks 把过期的待领取或已领取预检查固定为不可提交状态。
// 它绝不将记录重新放回 PENDING，也不会创建任务或再次分配租约。
func (s *Store) ExpirePrechecks(ctx context.Context, now time.Time) (int, error) {
	if now.IsZero() {
		return 0, errors.New("precheck expiry time is required")
	}
	var count int
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var err error
		count, err = expirePrechecksTx(ctx, tx, now)
		return err
	})
	return count, err
}

// storedPrecheck 只用于同一短事务中的租约判断，避免把内部租约事实暴露给浏览器读取模型。
type storedPrecheck struct {
	Binding         PrecheckBinding
	AgentID         string
	Status          string
	LeaseID         string
	LeaseEpoch      int64
	LeaseExpiresAt  time.Time
	IntegrityStatus string
	CompletedAt     time.Time
}

// agentPrecheckReceipt 仅保存 Agent 幂等重放所需的摘要和租约投影。
// 它不保存检查结果正文、路径、SQL、命令或任何秘密材料。
type agentPrecheckReceipt struct {
	AgentID       string
	RequestID     string
	Operation     string
	RequestDigest string
	PrecheckID    string
	LeaseID       string
	LeaseEpoch    int64
	BindingDigest string
	Status        string
	ExpiresAt     time.Time
	CompletedAt   time.Time
	CreatedAt     time.Time
}

// precheckSecretResolutionReceipt 只保存秘密槽位请求的无秘密幂等投影。
// 服务端可在同一有效租约内重新从密文解密，但绝不将先前的明文响应写入该表。
type precheckSecretResolutionReceipt struct {
	AgentID       string
	RequestID     string
	RequestDigest string
	PrecheckID    string
	LeaseID       string
	LeaseEpoch    int64
	BindingDigest string
	Status        string
	CreatedAt     time.Time
	CompletedAt   time.Time
}

func readStoredPrecheck(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, precheckID string) (storedPrecheck, error) {
	var run storedPrecheck
	var bindingDigest, bindingAgentID, leaseID, agentID sql.NullString
	var leaseEpoch sql.NullInt64
	var validUntil, leaseExpiresAt, completedAt sql.NullString
	var storageCredentialID sql.NullString
	var storageCredentialRevision sql.NullInt64
	var sysCredentialID sql.NullString
	var sysCredentialRevision sql.NullInt64
	err := queryer.QueryRowContext(ctx, `
        SELECT precheck_id, draft_id, draft_revision, config_fingerprint, data_source_id,
               credential_id, credential_revision, node_id, node_facts_revision,
               binding_digest, binding_agent_id, agent_id, status, lease_id, lease_epoch, lease_expires_at,
               integrity_status, valid_until, completed_at, storage_credential_id, storage_credential_revision, sys_credential_id, sys_credential_revision
        FROM precheck_runs
        WHERE precheck_id = ?
    `, precheckID).Scan(
		&run.Binding.PrecheckID, &run.Binding.DraftID, &run.Binding.DraftRevision,
		&run.Binding.ConfigFingerprint, &run.Binding.DataSourceID, &run.Binding.CredentialID,
		&run.Binding.CredentialRevision, &run.Binding.NodeID, &run.Binding.NodeFactsRevision,
		&bindingDigest, &bindingAgentID, &agentID, &run.Status, &leaseID, &leaseEpoch, &leaseExpiresAt,
		&run.IntegrityStatus, &validUntil, &completedAt, &storageCredentialID, &storageCredentialRevision,
		&sysCredentialID, &sysCredentialRevision,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storedPrecheck{}, ErrPrecheckLeaseRejected
	}
	if err != nil {
		return storedPrecheck{}, fmt.Errorf("read stored precheck: %w", err)
	}
	run.Binding.BindingDigest, run.Binding.BindingAgentID = bindingDigest.String, bindingAgentID.String
	run.AgentID, run.LeaseID, run.LeaseEpoch = agentID.String, leaseID.String, leaseEpoch.Int64
	// EX-V1：预检查冻结的对象存储凭据引用；空值表示本地输出或未绑定凭据的草稿。
	run.Binding.StorageCredentialID, run.Binding.StorageCredentialRevision = storageCredentialID.String, storageCredentialRevision.Int64
	run.Binding.SysCredentialID, run.Binding.SysCredentialRevision = sysCredentialID.String, sysCredentialRevision.Int64
	var parseErr error
	if validUntil.Valid {
		run.Binding.ValidUntil, parseErr = time.Parse(time.RFC3339Nano, validUntil.String)
		if parseErr != nil {
			return storedPrecheck{}, fmt.Errorf("parse stored precheck validity: %w", parseErr)
		}
		run.Binding.ValidUntil = run.Binding.ValidUntil.UTC()
	}
	if leaseExpiresAt.Valid {
		run.LeaseExpiresAt, parseErr = time.Parse(time.RFC3339Nano, leaseExpiresAt.String)
		if parseErr != nil {
			return storedPrecheck{}, fmt.Errorf("parse stored precheck lease expiry: %w", parseErr)
		}
		run.LeaseExpiresAt = run.LeaseExpiresAt.UTC()
	}
	if completedAt.Valid {
		run.CompletedAt, parseErr = time.Parse(time.RFC3339Nano, completedAt.String)
		if parseErr != nil {
			return storedPrecheck{}, fmt.Errorf("parse stored precheck completion: %w", parseErr)
		}
		run.CompletedAt = run.CompletedAt.UTC()
	}
	return run, nil
}

func readAgentPrecheckReceipt(ctx context.Context, tx *sql.Tx, agentID, requestID string) (agentPrecheckReceipt, bool, error) {
	var receipt agentPrecheckReceipt
	var completedAt sql.NullString
	var expiresAt, createdAt string
	err := tx.QueryRowContext(ctx, `
        SELECT agent_id, request_id, operation, request_digest, precheck_id, lease_id,
               lease_epoch, binding_digest, status, expires_at, completed_at, created_at
        FROM agent_precheck_receipts
        WHERE agent_id = ? AND request_id = ?
    `, agentID, requestID).Scan(
		&receipt.AgentID, &receipt.RequestID, &receipt.Operation, &receipt.RequestDigest, &receipt.PrecheckID,
		&receipt.LeaseID, &receipt.LeaseEpoch, &receipt.BindingDigest, &receipt.Status, &expiresAt, &completedAt, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return agentPrecheckReceipt{}, false, nil
	}
	if err != nil {
		return agentPrecheckReceipt{}, false, fmt.Errorf("read agent precheck receipt: %w", err)
	}
	var parseErr error
	if receipt.ExpiresAt, parseErr = time.Parse(time.RFC3339Nano, expiresAt); parseErr != nil {
		return agentPrecheckReceipt{}, false, fmt.Errorf("parse agent precheck receipt expiry: %w", parseErr)
	}
	if receipt.CreatedAt, parseErr = time.Parse(time.RFC3339Nano, createdAt); parseErr != nil {
		return agentPrecheckReceipt{}, false, fmt.Errorf("parse agent precheck receipt creation: %w", parseErr)
	}
	if completedAt.Valid {
		if receipt.CompletedAt, parseErr = time.Parse(time.RFC3339Nano, completedAt.String); parseErr != nil {
			return agentPrecheckReceipt{}, false, fmt.Errorf("parse agent precheck receipt completion: %w", parseErr)
		}
		receipt.CompletedAt = receipt.CompletedAt.UTC()
	}
	receipt.ExpiresAt, receipt.CreatedAt = receipt.ExpiresAt.UTC(), receipt.CreatedAt.UTC()
	return receipt, true, nil
}

func readPrecheckSecretResolutionReceipt(ctx context.Context, tx *sql.Tx, agentID, requestID string) (precheckSecretResolutionReceipt, bool, error) {
	var receipt precheckSecretResolutionReceipt
	var completedAt sql.NullString
	var createdAt string
	err := tx.QueryRowContext(ctx, `
        SELECT agent_id, request_id, request_digest, precheck_id, lease_id, lease_epoch,
               binding_digest, status, created_at, completed_at
        FROM agent_precheck_secret_resolution_receipts
        WHERE agent_id = ? AND request_id = ?
    `, agentID, requestID).Scan(
		&receipt.AgentID, &receipt.RequestID, &receipt.RequestDigest, &receipt.PrecheckID, &receipt.LeaseID,
		&receipt.LeaseEpoch, &receipt.BindingDigest, &receipt.Status, &createdAt, &completedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return precheckSecretResolutionReceipt{}, false, nil
	}
	if err != nil {
		return precheckSecretResolutionReceipt{}, false, fmt.Errorf("read precheck secret resolution receipt: %w", err)
	}
	parsedCreatedAt, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return precheckSecretResolutionReceipt{}, false, fmt.Errorf("parse precheck secret resolution creation: %w", err)
	}
	receipt.CreatedAt = parsedCreatedAt.UTC()
	if completedAt.Valid {
		parsedCompletedAt, err := time.Parse(time.RFC3339Nano, completedAt.String)
		if err != nil {
			return precheckSecretResolutionReceipt{}, false, fmt.Errorf("parse precheck secret resolution completion: %w", err)
		}
		receipt.CompletedAt = parsedCompletedAt.UTC()
	}
	return receipt, true, nil
}

func samePrecheckSecretResolutionReceipt(receipt precheckSecretResolutionReceipt, input PrecheckSecretResolutionRequest) bool {
	return receipt.RequestDigest == input.RequestDigest && receipt.PrecheckID == input.PrecheckID &&
		receipt.LeaseID == input.LeaseID && receipt.LeaseEpoch == input.LeaseEpoch &&
		receipt.BindingDigest == input.BindingDigest
}

func insertPrecheckSecretResolutionReceipt(ctx context.Context, tx *sql.Tx, receipt precheckSecretResolutionReceipt) error {
	_, err := tx.ExecContext(ctx, `
        INSERT INTO agent_precheck_secret_resolution_receipts(
            agent_id, request_id, request_digest, precheck_id, lease_id, lease_epoch,
            binding_digest, status, created_at, completed_at
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
    `, receipt.AgentID, receipt.RequestID, receipt.RequestDigest, receipt.PrecheckID, receipt.LeaseID,
		receipt.LeaseEpoch, receipt.BindingDigest, receipt.Status, utcText(receipt.CreatedAt))
	if err != nil {
		return fmt.Errorf("write precheck secret resolution receipt: %w", err)
	}
	return nil
}

func updatePrecheckSecretResolutionReceipt(ctx context.Context, tx *sql.Tx, agentID, requestID, status string, completedAt time.Time) error {
	updated, err := tx.ExecContext(ctx, `
        UPDATE agent_precheck_secret_resolution_receipts
        SET status = ?, completed_at = ?
        WHERE agent_id = ? AND request_id = ?
    `, status, utcText(completedAt), agentID, requestID)
	if err != nil {
		return fmt.Errorf("complete precheck secret resolution receipt: %w", err)
	}
	affected, err := updated.RowsAffected()
	if err != nil {
		return fmt.Errorf("read precheck secret resolution update: %w", err)
	}
	if affected != 1 {
		return ErrPrecheckLeaseRejected
	}
	return nil
}

func (s *Store) readEncryptedPrecheckDatabaseConnection(ctx context.Context, tx *sql.Tx, binding PrecheckBinding) (EncryptedPrecheckDatabaseConnection, error) {
	// 文件发现仅有文件系统用途，禁止获得数据库槽位，即使租约与身份有效。
	var checkKind string
	// 文件发现永久没有数据库槽位；完整旁路检查还须满足组合根的独立探针准入。
	if err := tx.QueryRowContext(ctx, `SELECT check_kind FROM precheck_runs WHERE precheck_id=?`, binding.PrecheckID).Scan(&checkKind); err != nil || oneOf(checkKind, "NORMAL_IMPORT_FILES", "DIRECT_LOAD_FILES") {
		return EncryptedPrecheckDatabaseConnection{}, ErrPrecheckLeaseRejected
	}
	var connection EncryptedPrecheckDatabaseConnection
	var connectionKind, username, tenantName, clusterName string
	connection.CheckKind = checkKind
	err := tx.QueryRowContext(ctx, `
        SELECT ds.host, ds.port, ds.connection_kind, ds.username, ds.tenant_name, ds.cluster_name,
               cr.key_id, cr.nonce, cr.ciphertext,
               d.owner_subject_id, d.node_id
        FROM task_drafts AS d
        JOIN data_sources AS ds ON ds.data_source_id = d.data_source_id
        JOIN credential_revisions AS cr
          ON cr.credential_id = ds.credential_id
         AND cr.revision = ds.current_credential_revision
        WHERE d.draft_id = ? AND d.revision = ? AND d.config_fingerprint = ?
          AND d.data_source_id = ? AND d.node_id = ?
          AND ds.credential_id = ?
          AND ds.current_credential_revision = ? AND ds.state = 'ENABLED'
		  AND ds.last_test_status = 'SUCCEEDED' AND ds.last_test_source = 'AGENT_JDBC'
          AND cr.status = 'ACTIVE'
	`, binding.DraftID, binding.DraftRevision, binding.ConfigFingerprint, binding.DataSourceID, binding.NodeID,
		binding.CredentialID, binding.CredentialRevision).Scan(
		&connection.Host, &connection.Port, &connectionKind, &username, &tenantName, &clusterName,
		&connection.KeyID, &connection.Nonce, &connection.Ciphertext, &connection.OwnerSubjectID, &connection.NodeID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return EncryptedPrecheckDatabaseConnection{}, ErrPrecheckLeaseRejected
	}
	if err != nil {
		connection.Destroy()
		return EncryptedPrecheckDatabaseConnection{}, fmt.Errorf("read encrypted precheck database connection: %w", err)
	}
	if !ValidLocalConnectionKind(connectionKind, clusterName) {
		connection.Destroy()
		return EncryptedPrecheckDatabaseConnection{}, ErrPrecheckLeaseRejected
	}
	var identityOK bool
	connection.Username, identityOK = composeLocalJDBCIdentity(connectionKind, username, tenantName, clusterName)
	if !identityOK {
		connection.Destroy()
		return EncryptedPrecheckDatabaseConnection{}, ErrPrecheckLeaseRejected
	}
	connection.DataSourceID, connection.CredentialID, connection.Revision = binding.DataSourceID, binding.CredentialID, binding.CredentialRevision
	if checkKind == "DIRECT_LOAD_PREFLIGHT" && (binding.SysCredentialID != "" || binding.SysCredentialRevision != 0 || binding.StorageCredentialID != "" || binding.StorageCredentialRevision != 0) {
		connection.Destroy()
		return EncryptedPrecheckDatabaseConnection{}, ErrPrecheckLeaseRejected
	}
	connection.SysCredential, err = readFrozenSysCredential(ctx, tx, binding.DataSourceID, frozenSysCredential{CredentialID: binding.SysCredentialID, Revision: binding.SysCredentialRevision})
	if err != nil {
		connection.Destroy()
		return EncryptedPrecheckDatabaseConnection{}, ErrPrecheckLeaseRejected
	}
	if connection.Host == "" || connection.Port < 1 || connection.Port > 65535 || len(connection.Username) == 0 ||
		strings.TrimSpace(connection.OwnerSubjectID) == "" || connection.NodeID != binding.NodeID ||
		connection.KeyID == "" || len(connection.Nonce) == 0 || len(connection.Ciphertext) == 0 {
		connection.Destroy()
		return EncryptedPrecheckDatabaseConnection{}, ErrPrecheckLeaseRejected
	}
	return connection, nil
}

func hasPrecheckAcknowledgementReceipt(ctx context.Context, tx *sql.Tx, agentID string, run storedPrecheck) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx, `
        SELECT COUNT(*)
        FROM agent_precheck_receipts
        WHERE agent_id = ? AND operation = 'ACKNOWLEDGE' AND precheck_id = ?
          AND lease_id = ? AND lease_epoch = ? AND binding_digest = ? AND status = 'ACKNOWLEDGED'
    `, agentID, run.Binding.PrecheckID, run.LeaseID, run.LeaseEpoch, run.Binding.BindingDigest).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("read precheck acknowledgement receipt: %w", err)
	}
	return count == 1, nil
}

// recordExpiredPrecheckCompletion 为已确认但迟到的完成请求同事务保存回执和审计。
// 只有原 Agent、原租约和原绑定可以获得该结果，避免过期回执成为越权探测通道。
func recordExpiredPrecheckCompletion(ctx context.Context, tx *sql.Tx, input AgentPrecheckCompletion, run storedPrecheck) (PrecheckCompletionResult, error) {
	if run.AgentID != input.AgentID || run.LeaseID != input.LeaseID || run.LeaseEpoch != input.LeaseEpoch ||
		run.Binding.BindingDigest != input.BindingDigest || run.LeaseExpiresAt.IsZero() {
		return PrecheckCompletionResult{}, ErrPrecheckLeaseRejected
	}
	acknowledged, err := hasPrecheckAcknowledgementReceipt(ctx, tx, input.AgentID, run)
	if err != nil {
		return PrecheckCompletionResult{}, err
	}
	if !acknowledged {
		return PrecheckCompletionResult{}, ErrPrecheckLeaseRejected
	}
	receipt := agentPrecheckReceipt{
		AgentID: input.AgentID, RequestID: input.RequestID, Operation: "COMPLETE", RequestDigest: input.RequestDigest,
		PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: input.LeaseEpoch,
		BindingDigest: input.BindingDigest, Status: "EXPIRED", ExpiresAt: run.LeaseExpiresAt,
		CompletedAt: input.Now, CreatedAt: input.Now,
	}
	if err := insertAgentPrecheckReceipt(ctx, tx, receipt); err != nil {
		return PrecheckCompletionResult{}, err
	}
	if err := insertAudit(ctx, tx, "AGENT", input.AgentID, "EXPORT_PRECHECK_COMPLETION_EXPIRED", "PRECHECK", input.PrecheckID, "FAILED", input.RequestID, input.Now); err != nil {
		return PrecheckCompletionResult{}, err
	}
	return PrecheckCompletionResult{
		PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: input.LeaseEpoch,
		BindingDigest: input.BindingDigest, Status: "EXPIRED", IntegrityStatus: "INCOMPLETE", CompletedAt: input.Now,
	}, nil
}

func insertAgentPrecheckReceipt(ctx context.Context, tx *sql.Tx, receipt agentPrecheckReceipt) error {
	_, err := tx.ExecContext(ctx, `
        INSERT INTO agent_precheck_receipts(
            agent_id, request_id, operation, request_digest, precheck_id, lease_id,
            lease_epoch, binding_digest, status, expires_at, completed_at, created_at
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
    `, receipt.AgentID, receipt.RequestID, receipt.Operation, receipt.RequestDigest, receipt.PrecheckID,
		receipt.LeaseID, receipt.LeaseEpoch, receipt.BindingDigest, receipt.Status,
		utcText(receipt.ExpiresAt), nullableTimeText(receipt.CompletedAt), utcText(receipt.CreatedAt))
	if err != nil {
		return fmt.Errorf("write agent precheck receipt: %w", err)
	}
	return nil
}

func replayPrecheckLeaseGrant(ctx context.Context, tx *sql.Tx, receipt agentPrecheckReceipt) (PrecheckLeaseGrant, error) {
	run, err := readStoredPrecheck(ctx, tx, receipt.PrecheckID)
	if err != nil {
		return PrecheckLeaseGrant{}, err
	}
	if run.Binding.BindingDigest != receipt.BindingDigest {
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseRejected
	}
	executionContext, err := readPrecheckExecutionContext(ctx, tx, run.Binding)
	if err != nil {
		return PrecheckLeaseGrant{}, err
	}
	return PrecheckLeaseGrant{
		PrecheckID: receipt.PrecheckID, LeaseID: receipt.LeaseID, LeaseEpoch: receipt.LeaseEpoch,
		ExpiresAt: receipt.ExpiresAt, Binding: run.Binding, ExecutionContext: executionContext, Replayed: true,
	}, nil
}

// expirePrechecksTx 以单条写入取得 SQLite 写锁，并只为实际状态转换写入过期审计。
// 不能先读取再更新，否则两个 Store 的延迟读事务会在升级写锁时相互冲突。
func expirePrechecksTx(ctx context.Context, tx *sql.Tx, now time.Time) (int, error) {
	rows, err := tx.QueryContext(ctx, `
        UPDATE precheck_runs
        SET status = 'EXPIRED', integrity_status = 'INCOMPLETE',
            completed_at = COALESCE(completed_at, ?)
        WHERE status IN ('PENDING', 'LEASED')
          AND (
              valid_until IS NULL OR valid_until <= ?
              OR (status = 'LEASED' AND (lease_expires_at IS NULL OR lease_expires_at <= ?))
          )
        RETURNING precheck_id
    `, utcText(now), utcText(now), utcText(now))
	if err != nil {
		return 0, fmt.Errorf("expire prechecks: %w", err)
	}
	var precheckIDs []string
	for rows.Next() {
		var precheckID string
		if err := rows.Scan(&precheckID); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan expired precheck result: %w", err)
		}
		precheckIDs = append(precheckIDs, precheckID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterate expired precheck results: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("close expired prechecks: %w", err)
	}
	for _, precheckID := range precheckIDs {
		if err := insertPrecheckExpiryAudit(ctx, tx, precheckID, now); err != nil {
			return 0, err
		}
	}
	return len(precheckIDs), nil
}

func markPrecheckExpiredTx(ctx context.Context, tx *sql.Tx, precheckID string, now time.Time) error {
	result, err := tx.ExecContext(ctx, `
        UPDATE precheck_runs
        SET status = 'EXPIRED', integrity_status = 'INCOMPLETE',
            completed_at = COALESCE(completed_at, ?)
        WHERE precheck_id = ? AND status IN ('PENDING', 'LEASED')
    `, utcText(now), precheckID)
	if err != nil {
		return fmt.Errorf("mark precheck expired: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read marked precheck expiry result: %w", err)
	}
	if count == 1 {
		return insertPrecheckExpiryAudit(ctx, tx, precheckID, now)
	}
	return nil
}

// insertPrecheckExpiryAudit 将服务端时钟导致的过期作为失败关闭事实持久化。
// 预检查只能从 PENDING 或 LEASED 转入 EXPIRED 一次，因此稳定请求标识不会覆盖其他审计记录。
func insertPrecheckExpiryAudit(ctx context.Context, tx *sql.Tx, precheckID string, now time.Time) error {
	return insertAudit(ctx, tx, "SYSTEM", serverAuditActor, "EXPORT_PRECHECK_EXPIRED", "PRECHECK", precheckID, "FAILED", "precheck-expiry-"+precheckID, now)
}

func precheckBindingDigest(binding PrecheckBinding) (string, error) {
	payload, err := json.Marshal(struct {
		BindingAgentID     string `json:"bindingAgentId"`
		PrecheckID         string `json:"precheckId"`
		DraftID            string `json:"draftId"`
		DraftRevision      int64  `json:"draftRevision"`
		ConfigFingerprint  string `json:"configFingerprint"`
		DataSourceID       string `json:"dataSourceId"`
		CredentialID       string `json:"credentialId"`
		CredentialRevision int64  `json:"credentialRevision"`
		NodeID             string `json:"nodeId"`
		NodeFactsRevision  int64  `json:"nodeFactsRevision"`
		ValidUntil         string `json:"validUntil"`
		// EX-V1：存储凭据引用进入绑定摘要，防止草稿绑定的存储凭据被替换后摘要不变。
		StorageCredentialID       string `json:"storageCredentialId"`
		StorageCredentialRevision int64  `json:"storageCredentialRevision"`
		SysCredentialID           string `json:"sysCredentialId,omitempty"`
		SysCredentialRevision     int64  `json:"sysCredentialRevision,omitempty"`
	}{
		BindingAgentID: binding.BindingAgentID, PrecheckID: binding.PrecheckID, DraftID: binding.DraftID,
		DraftRevision: binding.DraftRevision, ConfigFingerprint: binding.ConfigFingerprint,
		DataSourceID: binding.DataSourceID, CredentialID: binding.CredentialID,
		CredentialRevision: binding.CredentialRevision, NodeID: binding.NodeID,
		NodeFactsRevision: binding.NodeFactsRevision, ValidUntil: utcText(binding.ValidUntil),
		StorageCredentialID: binding.StorageCredentialID, StorageCredentialRevision: binding.StorageCredentialRevision,
		SysCredentialID: binding.SysCredentialID, SysCredentialRevision: binding.SysCredentialRevision,
	})
	if err != nil {
		return "", fmt.Errorf("encode precheck binding digest: %w", err)
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

// encodeAgentPrecheckResults 固化固定检查清单的顺序和证据码，避免存储层接受任意 JSON 结果。
func encodeAgentPrecheckResults(results []PrecheckCheckResult) (string, bool, error) {
	payload, err := json.Marshal(struct {
		Checks []PrecheckCheckResult `json:"checks"`
	}{Checks: results})
	if err != nil {
		return "", false, fmt.Errorf("encode agent precheck results: %w", err)
	}
	succeeded := true
	for _, result := range results {
		if result.Status != "PASSED" {
			succeeded = false
			break
		}
	}
	return string(payload), succeeded, nil
}

// decodePrecheckResults 仅从已持久化的检查 JSON 还原安全结果投影。
// 旧合成记录、损坏 JSON 或任意非固定检查都只返回空结果，不能把未校验内容暴露给浏览器。
// 只接受现行检查清单的固定顺序。
func decodePrecheckResults(value string) []PrecheckCheckResult {
	var payload struct {
		Checks []PrecheckCheckResult `json:"checks"`
	}
	if value == "" || json.Unmarshal([]byte(value), &payload) != nil {
		return nil
	}
	if matchesDirectLoadShape(payload.Checks, "DIRECT_LOAD_FILES") || matchesDirectLoadShape(payload.Checks, "DIRECT_LOAD_PREFLIGHT") || matchesPrecheckShape(payload.Checks, precheckcontract.NormalImportChecks("NORMAL_IMPORT_FILES")) || matchesPrecheckShape(payload.Checks, precheckcontract.NormalImportChecks("NORMAL_IMPORT_PREFLIGHT")) || matchesPrecheckShape(payload.Checks, fixedPrecheckChecks) || matchesPrecheckShape(payload.Checks, storagePrecheckCheckList()) {
		return append([]PrecheckCheckResult(nil), payload.Checks...)
	}
	return nil
}

// matchesPrecheckShape 校验结果与受控清单顺序完全一致且证据码在契约内。
func matchesPrecheckShape(results []PrecheckCheckResult, expected []string) bool {
	if len(results) != len(expected) {
		return false
	}
	for index, check := range expected {
		result := results[index]
		if result.Check != check || !precheckcontract.ValidResult(result.Check, result.Status, result.EvidenceCode) {
			return false
		}
	}
	return true
}

func nullableTimeText(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return utcText(value)
}

// insertPrecheckSecretResolutionAudit 为同一请求的意图和结果使用不同不可变审计标识。
// 普通审计标识按对象和请求去重；槽位解析需要同时保留两类无秘密事实，不能互相覆盖。
func insertPrecheckSecretResolutionAudit(ctx context.Context, tx *sql.Tx, agentID, precheckID, requestID, action, result string, occurredAt time.Time) error {
	safeDiff, err := json.Marshal(map[string]string{"objectId": precheckID})
	if err != nil {
		return fmt.Errorf("encode precheck secret audit diff: %w", err)
	}
	auditEventID := auditID(precheckID, requestID) + "-" + strings.ToLower(action)
	if _, err := tx.ExecContext(ctx, `
        INSERT INTO audit_events(
            audit_event_id, actor_type, actor_id, action, object_type, object_id,
            result, request_id, safe_diff_json, occurred_at
        ) VALUES (?, 'AGENT', ?, ?, 'PRECHECK', ?, ?, ?, ?, ?)
    `, auditEventID, agentID, action, precheckID, result, requestID, string(safeDiff), utcText(occurredAt)); err != nil {
		return fmt.Errorf("append precheck secret resolution audit: %w", err)
	}
	return nil
}

// validatePrecheckCreate 保证预检查只能绑定到一个已生成的草稿版本与配置指纹。
func validatePrecheckCreate(input PrecheckCreate) error {
	if input.PrecheckID == "" || input.DraftID == "" || input.DraftRevision < 1 || input.DataSourceID == "" || input.CredentialID == "" || input.CredentialRevision < 1 || input.NodeID == "" || input.CreatorSubjectID == "" || input.RequestID == "" || input.IdempotencyKey == "" || input.CreatedAt.IsZero() || input.ValidUntil.IsZero() || !input.ValidUntil.After(input.CreatedAt) {
		return errors.New("precheck create identity is invalid")
	}
	if (input.StorageCredentialID == "") != (input.StorageCredentialRevision == 0) ||
		(input.StorageCredentialID != "" && (!validAgentOpaqueValue(input.StorageCredentialID, 256) || input.StorageCredentialRevision < 1)) {
		return errors.New("precheck storage credential binding is invalid")
	}
	if (input.SysCredentialID == "") != (input.SysCredentialRevision == 0) ||
		(input.SysCredentialID != "" && (!validAgentOpaqueValue(input.SysCredentialID, 256) || input.SysCredentialRevision < 1)) {
		return errors.New("precheck sys credential binding is invalid")
	}
	if !isSHA256(input.ConfigFingerprint) || !isSHA256(input.RequestDigest) {
		return errors.New("precheck create fingerprint is invalid")
	}
	return nil
}

// validatePrecheckBinding 限制领取路径只处理创建事务冻结的非敏感版本绑定。
// nodeFactsRevision 为零或摘要缺失的历史记录不能进入持久化租约流程。
func validatePrecheckBinding(binding PrecheckBinding) error {
	if !validAgentOpaqueValue(binding.PrecheckID, 256) || !validAgentOpaqueValue(binding.DraftID, 256) ||
		binding.DraftRevision < 1 || !isSHA256(binding.ConfigFingerprint) ||
		!validAgentOpaqueValue(binding.DataSourceID, 256) || !validAgentOpaqueValue(binding.CredentialID, 256) ||
		binding.CredentialRevision < 1 || !validAgentOpaqueValue(binding.NodeID, 256) ||
		binding.NodeFactsRevision < 1 || !validAgentOpaqueValue(binding.BindingAgentID, 256) ||
		!isSHA256(binding.BindingDigest) || binding.ValidUntil.IsZero() ||
		(binding.StorageCredentialID == "") != (binding.StorageCredentialRevision == 0) ||
		(binding.StorageCredentialID != "" && (!validAgentOpaqueValue(binding.StorageCredentialID, 256) || binding.StorageCredentialRevision < 1)) {
		return errors.New("precheck binding is invalid")
	}
	if (binding.SysCredentialID == "") != (binding.SysCredentialRevision == 0) ||
		(binding.SysCredentialID != "" && (!validAgentOpaqueValue(binding.SysCredentialID, 256) || binding.SysCredentialRevision < 1)) {
		return errors.New("precheck sys binding is invalid")
	}
	return nil
}

// validatePrecheckClaimNext 只校验服务端已经生成的租约与 Agent 信封字段。
// 预检查标识必须由事务内查询得出，不能被调用方带入此入口。
func validatePrecheckClaimNext(input PrecheckClaimNext) error {
	if !validAgentOpaqueValue(input.AgentID, 256) || !validAgentOpaqueValue(input.NodeID, 256) ||
		!validAgentOpaqueValue(input.LeaseID, 256) || !validAgentOpaqueValue(input.RequestID, 256) ||
		!isSHA256(input.RequestDigest) || input.LeaseTTL <= 0 || input.Now.IsZero() {
		return errors.New("next precheck claim is invalid")
	}
	return nil
}

// validatePrecheckAcknowledgement 只允许确认当前租约和服务端签发的冻结摘要。
func validatePrecheckAcknowledgement(input PrecheckAcknowledgement) error {
	if !validAgentOpaqueValue(input.AgentID, 256) || !validAgentOpaqueValue(input.PrecheckID, 256) ||
		!validAgentOpaqueValue(input.LeaseID, 256) || input.LeaseEpoch < 1 ||
		!isSHA256(input.BindingDigest) || !validAgentOpaqueValue(input.RequestID, 256) ||
		!isSHA256(input.RequestDigest) || input.Now.IsZero() {
		return errors.New("precheck acknowledgement is invalid")
	}
	return nil
}

// validatePrecheckSecretResolutionRequest 限制秘密槽位请求只能复用当前预检查租约的非秘密标识。
// 秘密原值、凭据引用、路径、SQL 和命令都不属于该请求模型。
func validatePrecheckSecretResolutionRequest(input PrecheckSecretResolutionRequest) error {
	if !validAgentOpaqueValue(input.AgentID, 256) || !validAgentOpaqueValue(input.PrecheckID, 256) ||
		!validAgentOpaqueValue(input.LeaseID, 256) || input.LeaseEpoch < 1 ||
		!isSHA256(input.BindingDigest) || !validAgentOpaqueValue(input.RequestID, 256) ||
		!isSHA256(input.RequestDigest) || input.Now.IsZero() {
		return errors.New("precheck secret resolution request is invalid")
	}
	return nil
}

// validatePrecheckSecretResolutionOutcome 复用请求校验，并要求调用方明确记录短时解密是否成功。
// 它不接受任何明文字段，避免结果记录被误扩展为秘密传输通道。
func validatePrecheckSecretResolutionOutcome(input PrecheckSecretResolutionOutcome) error {
	return validatePrecheckSecretResolutionRequest(PrecheckSecretResolutionRequest{
		AgentID: input.AgentID, PrecheckID: input.PrecheckID, LeaseID: input.LeaseID,
		LeaseEpoch: input.LeaseEpoch, BindingDigest: input.BindingDigest, RequestID: input.RequestID,
		RequestDigest: input.RequestDigest, Now: input.Now,
	})
}

// validateAgentPrecheckCompletion 拒绝不完整、可携带自由文本或缺少租约绑定的正式完成请求。
// 结果结构先复核七项/九项、受控结果及成功结论，冻结草稿的权威校验另行执行；
// 检查清单顺序与输出类型形态的权威校验在 CompleteAgentPrecheck 事务内按冻结草稿执行。
func validateAgentPrecheckCompletion(input AgentPrecheckCompletion) error {
	if !validAgentOpaqueValue(input.AgentID, 256) || !validAgentOpaqueValue(input.PrecheckID, 256) ||
		!validAgentOpaqueValue(input.LeaseID, 256) || input.LeaseEpoch < 1 ||
		!isSHA256(input.BindingDigest) || !validAgentOpaqueValue(input.RequestID, 256) ||
		!isSHA256(input.RequestDigest) || input.Now.IsZero() || (len(input.Results) != len(fixedPrecheckChecks) && len(input.Results) != len(storagePrecheckCheckList()) && len(input.Results) != 1 && len(input.Results) != 6) {
		return errors.New("agent precheck completion is invalid")
	}
	seen := make(map[string]bool, len(input.Results))
	for _, result := range input.Results {
		if !oneOf(result.Check, "INPUT_FILES", "INPUT_MAPPING", "WRITE_ACCESS", "DATABASE_CONNECTIVITY", "OBJECT_ACCESS", "TOOL_ENVIRONMENT", "NODE_RESOURCE", "OUTPUT_PATH", "OUTPUT_EMPTY", "AVAILABLE_SPACE", "STORAGE_CONNECTIVITY", "STORAGE_AUTH", "STORAGE_WRITE", "RPC_CONNECTIVITY", "DIRECT_LOAD_VERSION", "DIRECT_LOAD_STRUCTURE", "DIRECT_LOAD_CONFIG") ||
			seen[result.Check] || !oneOf(result.Status, "PASSED", "FAILED", "UNKNOWN") || (!precheckcontract.ValidResult(result.Check, result.Status, result.EvidenceCode) && !precheckcontract.ValidDirectLoadResult(result.Check, result.Status, result.EvidenceCode)) {
			return errors.New("agent precheck completion results are invalid")
		}
		seen[result.Check] = true
	}
	return nil
}
