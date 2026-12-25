package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ListDataSourceSummaries 仅返回可安全暴露给 API 的数据源投影。
// 授权仍由服务端负责；该查询保证数据库中的加密凭据材料不会进入结果。
func (s *Store) ListDataSourceSummaries(ctx context.Context) ([]DataSourceSummary, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("SQLite store is nil")
	}
	rows, err := s.db.QueryContext(ctx, dataSourceSummarySelect()+` ORDER BY normalized_name ASC`)
	if err != nil {
		return nil, fmt.Errorf("list data source summaries: %w", err)
	}
	defer rows.Close()
	var summaries []DataSourceSummary
	for rows.Next() {
		summary, err := scanDataSourceSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan data source summary: %w", err)
		}
		summaries = append(summaries, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate data source summaries: %w", err)
	}
	return summaries, nil
}

// GetDataSourceSummary 为一个活动数据源返回与列表 API 相同的非敏感投影。
// 已归档数据源故意表现为不存在。
func (s *Store) GetDataSourceSummary(ctx context.Context, dataSourceID string) (DataSourceSummary, error) {
	if s == nil || s.db == nil {
		return DataSourceSummary{}, errors.New("SQLite store is nil")
	}
	if strings.TrimSpace(dataSourceID) == "" {
		return DataSourceSummary{}, ErrDataSourceNotFound
	}
	summary, err := scanDataSourceSummary(s.db.QueryRowContext(ctx, dataSourceSummarySelect()+` AND ds.data_source_id = ?`, dataSourceID))
	if errors.Is(err, sql.ErrNoRows) {
		return DataSourceSummary{}, ErrDataSourceNotFound
	}
	if err != nil {
		return DataSourceSummary{}, fmt.Errorf("get data source summary: %w", err)
	}
	return summary, nil
}

// 数据源事实与操作资格在一条查询内读取，遍历结果时不再从同一连接池申请第二条连接。
func dataSourceSummarySelect() string {
	return `
        SELECT data_source_id, display_name, environment, connection_kind,
               compatibility_mode, host, port, cluster_name, tenant_name, username,
               COALESCE(default_database, ''), state, revision,
               current_credential_revision, COALESCE(last_test_status, ''),
               last_tested_at, COALESCE(last_test_safe_summary_json, ''), COALESCE(last_test_source, ''), updated_at,
		       COALESCE(sys_user, ''), COALESCE(sys_credential_id, ''), COALESCE(sys_credential_revision, 0),
		       ` + dataSourceReferenceExpression("ds.data_source_id") + `,
		       EXISTS(SELECT 1 ` + dataSourceActiveTasksFrom + ` ds.data_source_id)
		FROM data_sources ds
		WHERE ds.state != 'ARCHIVED'`
}

func scanDataSourceSummary(row interface{ Scan(...any) error }) (DataSourceSummary, error) {
	var summary DataSourceSummary
	var lastTestedAt sql.NullString
	var updatedAt string
	var references int
	var active bool
	if err := row.Scan(
		&summary.DataSourceID, &summary.DisplayName, &summary.Environment, &summary.ConnectionKind,
		&summary.CompatibilityMode, &summary.Host, &summary.Port, &summary.ClusterName, &summary.TenantName, &summary.Username,
		&summary.DefaultDatabase, &summary.State, &summary.Revision, &summary.CredentialRevision,
		&summary.LastTestStatus, &lastTestedAt, &summary.LastTestSafeSummaryJSON, &summary.LastTestSource, &updatedAt,
		&summary.SysUser, &summary.SysCredentialID, &summary.SysCredentialRevision,
		&references, &active,
	); err != nil {
		return DataSourceSummary{}, err
	}
	parsedUpdatedAt, err := time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return DataSourceSummary{}, fmt.Errorf("parse data source update time: %w", err)
	}
	summary.UpdatedAt = parsedUpdatedAt.UTC()
	if lastTestedAt.Valid {
		parsedLastTestedAt, err := time.Parse(time.RFC3339Nano, lastTestedAt.String)
		if err != nil {
			return DataSourceSummary{}, fmt.Errorf("parse data source test time: %w", err)
		}
		summary.LastTestedAt = &parsedLastTestedAt
	}
	summary.LifecycleEligibility = newDataSourceLifecycleEligibility(summary, references)
	if active {
		summary.LifecycleEligibility.Delete = DataSourceLifecycleActionEligibility{ReasonCode: "UNFINISHED_TASKS_EXIST", Reason: "存在未完成任务，请等待任务结束后删除。"}
	}
	return summary, nil
}

const dataSourceActiveTasksFrom = `FROM tasks t LEFT JOIN task_executions e ON e.task_id = t.task_id
	WHERE (e.execution_id IS NULL OR e.state NOT IN ('SUCCEEDED', 'FAILED', 'CANCELLED') OR e.reconciliation_required != 0)
	AND t.data_source_id =`

// dataSourceActiveTaskCount 包含尚未领取、执行中和终态仍待核对的任务；历史终态不阻止删除。
func dataSourceActiveTaskCount(ctx context.Context, queryer dataSourceReferenceCounter, dataSourceID string) (int, error) {
	var count int
	err := queryer.QueryRowContext(ctx, `SELECT COUNT(*) `+dataSourceActiveTasksFrom+` ?`, dataSourceID).Scan(&count)
	return count, err
}

type dataSourceReferenceCounter interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// dataSourceReferenceCount 只计入当前真实会保留数据源历史的四类记录。
// 本函数故意不把不存在的模板或其他推测性引用纳入资格判断。
func dataSourceReferenceCount(ctx context.Context, queryer dataSourceReferenceCounter, dataSourceID string) (int, error) {
	var referenceCount int
	if err := queryer.QueryRowContext(ctx, `SELECT `+dataSourceReferenceExpression("?1"), dataSourceID).Scan(&referenceCount); err != nil {
		return 0, fmt.Errorf("count data source references: %w", err)
	}
	return referenceCount, nil
}

// sourceID 只接受调用点的固定列名或绑定占位符，读投影与写入复验共用引用范围。
func dataSourceReferenceExpression(sourceID string) string {
	return `(SELECT COUNT(*) FROM task_drafts WHERE data_source_id = ` + sourceID + `) +
		(SELECT COUNT(*) FROM precheck_runs WHERE data_source_id = ` + sourceID + `) +
		(SELECT COUNT(*) FROM data_source_connection_test_runs WHERE data_source_id = ` + sourceID + ` AND operation_kind = 'CONNECTION_TEST') +
		(SELECT COUNT(*) FROM tasks WHERE data_source_id = ` + sourceID + `)`
}

// newDataSourceLifecycleEligibility 将当前状态、连接测试和历史引用转换为固定动作资格。
// 历史引用不阻止永久删除；兼容保留显式归档资格，未完成任务另行复验。
func newDataSourceLifecycleEligibility(summary DataSourceSummary, referenceCount int) DataSourceLifecycleEligibility {
	eligibility := DataSourceLifecycleEligibility{
		Enable:  DataSourceLifecycleActionEligibility{Allowed: summary.State != "ENABLED"},
		Disable: DataSourceLifecycleActionEligibility{Allowed: summary.State != "DISABLED"},
	}
	if summary.State == "ENABLED" {
		eligibility.Enable = DataSourceLifecycleActionEligibility{ReasonCode: "ALREADY_ENABLED", Reason: "数据源当前已启用。"}
	}
	if summary.State == "DISABLED" {
		eligibility.Disable = DataSourceLifecycleActionEligibility{ReasonCode: "ALREADY_DISABLED", Reason: "数据源当前已禁用。"}
	}
	if eligibility.Enable.Allowed && (summary.LastTestStatus != "SUCCEEDED" || summary.LastTestSource != "AGENT_JDBC") {
		eligibility.Enable = DataSourceLifecycleActionEligibility{ReasonCode: "CONNECTION_TEST_REQUIRED", Reason: "当前连接配置尚未通过基础连接测试，不能启用。"}
	}
	if referenceCount > 0 {
		eligibility.Delete = DataSourceLifecycleActionEligibility{Allowed: true}
		eligibility.Archive = DataSourceLifecycleActionEligibility{Allowed: true, ReferenceCount: referenceCount}
		return eligibility
	}
	eligibility.Delete = DataSourceLifecycleActionEligibility{Allowed: true}
	eligibility.Archive = DataSourceLifecycleActionEligibility{ReasonCode: "NO_HISTORICAL_REFERENCES", Reason: "当前没有需要保留的历史引用，请永久删除。"}
	return eligibility
}

// CreateDataSource 原子写入默认禁用的数据源、其首个加密凭据修订、最小审计事实与 24 小时幂等结果。
// 任一错误都会回滚全部记录，以避免存在没有凭据或未经连接测试即可使用的数据源。
func (s *Store) CreateDataSource(ctx context.Context, input DataSourceCreate) (DataSourceCreateResult, error) {
	if err := validateDataSourceCreate(input); err != nil {
		return DataSourceCreateResult{}, err
	}
	result := DataSourceCreateResult{DataSourceID: input.DataSourceID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var existingDigest, existingID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = 'CREATE_DATA_SOURCE' AND idempotency_key = ?
        `, input.CreatorSubjectID, input.IdempotencyKey).Scan(&existingDigest, &existingID)
		if err == nil {
			if existingDigest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.DataSourceID, result.Replayed = existingID, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read data source idempotency: %w", err)
		}
		var sysCredentialIDValue string
		var sysCredentialRevisionValue sql.NullInt64
		if input.SysPassword != nil {
			sysCredentialIDValue = input.SysPassword.CredentialID
			sysCredentialRevisionValue = sql.NullInt64{Int64: input.SysPassword.Revision, Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO data_sources(
                data_source_id, display_name, normalized_name, environment, connection_kind,
                compatibility_mode, host, port, cluster_name, tenant_name, username, default_database, credential_id,
                current_credential_revision, state, revision, last_test_status, last_tested_at,
                last_test_safe_summary_json, created_by, created_at, updated_at,
                sys_user, sys_credential_id, sys_credential_revision
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 'DISABLED', 1, NULL, NULL, NULL, ?, ?, ?, ?, ?, ?)
		`, input.DataSourceID, input.DisplayName, input.NormalizedName, input.Environment,
			input.ConnectionKind, input.CompatibilityMode, input.Host, input.Port, input.ClusterName, input.TenantName, input.Username,
			nullableString(input.DefaultDatabase), input.CredentialID, input.CreatorSubjectID,
			utcText(input.CreatedAt), utcText(input.CreatedAt),
			nullableString(input.SysUser), nullableString(sysCredentialIDValue), sysCredentialRevisionValue); err != nil {
			if isDataSourceNameConstraint(err) {
				return ErrDataSourceNameUnavailable
			}
			return fmt.Errorf("insert data source: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO credential_revisions(
                credential_id, revision, data_source_id, secret_type, key_id, nonce,
                ciphertext, aad_json, status, created_at, retired_at
            ) VALUES (?, 1, ?, 'DATABASE_PASSWORD', ?, ?, ?, '{}', 'ACTIVE', ?, NULL)
        `, input.CredentialID, input.DataSourceID, input.KeyID, input.Nonce, input.Ciphertext, utcText(input.CreatedAt)); err != nil {
			return fmt.Errorf("insert encrypted credential revision: %w", err)
		}
		// 可选的 sys 凭据（参考 ODC 数据源高级设置）：与数据库密码共用同一加密信封机制，存独立表避免改动历史表约束。
		if input.SysPassword != nil {
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO sys_credential_revisions(
                    credential_id, revision, data_source_id, key_id, nonce,
                    ciphertext, aad_json, status, created_at, retired_at
                ) VALUES (?, 1, ?, ?, ?, ?, '{}', 'ACTIVE', ?, NULL)
            `, input.SysPassword.CredentialID, input.DataSourceID, input.SysPassword.KeyID, input.SysPassword.Nonce, input.SysPassword.Ciphertext, utcText(input.CreatedAt)); err != nil {
				return fmt.Errorf("insert encrypted sys credential revision: %w", err)
			}
		}
		if err := grantCreatedObjectScopes(ctx, tx, input.CreatorSubjectID, "DATA_SOURCE", input.DataSourceID, input.CreatedAt); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.CreatorSubjectID, "DATA_SOURCE_CREATED", "DATA_SOURCE", input.DataSourceID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, 'CREATE_DATA_SOURCE', ?, ?, 201, 'DATA_SOURCE', ?, '{}', ?, ?)
        `, input.CreatorSubjectID, input.IdempotencyKey, input.RequestDigest, input.DataSourceID,
			utcText(input.CreatedAt), utcText(input.CreatedAt.Add(24*time.Hour)))
		if err != nil {
			return fmt.Errorf("write data source idempotency: %w", err)
		}
		return nil
	})
	return result, err
}

// EnsureAuthSubject 建立或更新已认证身份的最小投影，使外键引用的业务写入不会依赖隐式播种数据。
// 同一内部主体不得绑定到不同外部身份，遇到此类映射冲突时必须失败关闭。
func (s *Store) EnsureAuthSubject(ctx context.Context, input AuthSubject) error {
	if err := validateAuthSubject(input); err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		var externalSubject string
		err := tx.QueryRowContext(ctx, `SELECT external_subject FROM auth_subjects WHERE subject_id = ?`, input.SubjectID).Scan(&externalSubject)
		switch {
		case err == nil:
			if externalSubject != input.ExternalSubject {
				return errors.New("auth subject mapping conflicts with stored identity")
			}
			if _, err := tx.ExecContext(ctx, `
                UPDATE auth_subjects
                SET display_name = ?, account_status = ?, directory_revision = ?, updated_at = ?
                WHERE subject_id = ?
            `, input.DisplayName, input.AccountStatus, nullableString(input.DirectoryRevision), utcText(input.UpdatedAt), input.SubjectID); err != nil {
				return fmt.Errorf("update auth subject: %w", err)
			}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("read auth subject: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO auth_subjects(subject_id, external_subject, display_name, account_status, directory_revision, created_at, updated_at)
            VALUES (?, ?, ?, ?, ?, ?, ?)
        `, input.SubjectID, input.ExternalSubject, input.DisplayName, input.AccountStatus, nullableString(input.DirectoryRevision), utcText(input.CreatedAt), utcText(input.UpdatedAt)); err != nil {
			return fmt.Errorf("insert auth subject: %w", err)
		}
		return nil
	})
}

// ChangeDataSourceState 在短事务中原子切换启用或禁用状态。
// 启用必须有当前成功连接测试事实；同一目标状态会返回当前 revision，且不会重复写入审计事件。
func (s *Store) ChangeDataSourceState(ctx context.Context, input DataSourceStateChange) (DataSourceStateChangeResult, error) {
	if err := validateDataSourceStateChange(input); err != nil {
		return DataSourceStateChangeResult{}, err
	}
	result := DataSourceStateChangeResult{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var currentState, lastTestStatus, lastTestSource string
		var currentRevision int64
		err := tx.QueryRowContext(ctx, `
            SELECT state, revision, COALESCE(last_test_status, ''), COALESCE(last_test_source, '')
            FROM data_sources
            WHERE data_source_id = ? AND state != 'ARCHIVED'
		`, input.DataSourceID).Scan(&currentState, &currentRevision, &lastTestStatus, &lastTestSource)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDataSourceNotFound
		}
		if err != nil {
			return fmt.Errorf("read data source state: %w", err)
		}
		if currentState == input.TargetState {
			if input.TargetState == "ENABLED" && (lastTestStatus != "SUCCEEDED" || lastTestSource != "AGENT_JDBC") {
				return ErrDataSourceConnectionTestRequired
			}
			result.State, result.Revision, result.Replayed = currentState, currentRevision, true
			return nil
		}
		if currentRevision != input.ExpectedRevision {
			return ErrRevisionConflict
		}
		if input.TargetState == "ENABLED" && (lastTestStatus != "SUCCEEDED" || lastTestSource != "AGENT_JDBC") {
			return ErrDataSourceConnectionTestRequired
		}
		update, err := tx.ExecContext(ctx, `
            UPDATE data_sources
            SET state = ?, revision = revision + 1, updated_at = ?
            WHERE data_source_id = ? AND revision = ?
        `, input.TargetState, utcText(input.ChangedAt), input.DataSourceID, currentRevision)
		if err != nil {
			return fmt.Errorf("change data source state: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read data source state result: %w", err)
		}
		if affected != 1 {
			return ErrRevisionConflict
		}
		action := "DATA_SOURCE_DISABLED"
		if input.TargetState == "ENABLED" {
			action = "DATA_SOURCE_ENABLED"
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, action, "DATA_SOURCE", input.DataSourceID, "SUCCEEDED", input.RequestID, input.ChangedAt); err != nil {
			return err
		}
		result.State, result.Revision = input.TargetState, currentRevision+1
		return nil
	})
	return result, err
}

// DeleteDataSource 在短事务内执行确定性的永久删除。
// 仅未完成任务阻止删除；历史记录独立保留，当前凭据同步清理。
func (s *Store) DeleteDataSource(ctx context.Context, input DataSourceDeletion) (DataSourceDeletionResult, error) {
	if err := validateDataSourceDeletion(input); err != nil {
		return DataSourceDeletionResult{}, err
	}
	result := DataSourceDeletionResult{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var currentRevision int64
		err := tx.QueryRowContext(ctx, `
            SELECT revision
            FROM data_sources
            WHERE data_source_id = ? AND state != 'ARCHIVED'
        `, input.DataSourceID).Scan(&currentRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDataSourceNotFound
		}
		if err != nil {
			return fmt.Errorf("read data source deletion state: %w", err)
		}
		if currentRevision != input.ExpectedRevision {
			return ErrRevisionConflict
		}

		referenceCount, err := dataSourceActiveTaskCount(ctx, tx, input.DataSourceID)
		if err != nil {
			return err
		}
		if referenceCount > 0 {
			return ErrDataSourceDeleteIneligible
		}
		// 尚未提交的检查随配置删除失效，保留历史及幂等回执，禁止继续领取或解析凭据。
		if _, err := tx.ExecContext(ctx, `UPDATE precheck_runs SET status = 'INVALIDATED', completed_at = ?
            WHERE data_source_id = ? AND status IN ('PENDING', 'LEASED', 'SUCCEEDED')`, utcText(input.DeletedAt), input.DataSourceID); err != nil {
			return fmt.Errorf("invalidate deleted source prechecks: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE data_source_connection_test_runs SET status = 'INVALIDATED', completed_at = ?
            WHERE data_source_id = ? AND status IN ('PENDING', 'LEASED')`, utcText(input.DeletedAt), input.DataSourceID); err != nil {
			return fmt.Errorf("invalidate deleted source connection tests: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM credential_revisions WHERE data_source_id = ?`, input.DataSourceID); err != nil {
			return fmt.Errorf("delete data source credentials: %w", err)
		}
		// 可选的 sys 凭据修订随数据源物理删除一并清理。
		if _, err := tx.ExecContext(ctx, `DELETE FROM sys_credential_revisions WHERE data_source_id = ?`, input.DataSourceID); err != nil {
			return fmt.Errorf("delete data source sys credentials: %w", err)
		}
		deleted, err := tx.ExecContext(ctx, `DELETE FROM data_sources WHERE data_source_id = ? AND revision = ?`, input.DataSourceID, currentRevision)
		if err != nil {
			return fmt.Errorf("delete data source: %w", err)
		}
		affected, err := deleted.RowsAffected()
		if err != nil {
			return fmt.Errorf("read data source deletion result: %w", err)
		}
		if affected != 1 {
			return ErrRevisionConflict
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "DATA_SOURCE_DELETED", "DATA_SOURCE", input.DataSourceID, "SUCCEEDED", input.RequestID, input.DeletedAt); err != nil {
			return err
		}
		result.Outcome = "DELETED"
		return nil
	})
	return result, err
}

// ArchiveDataSource 在短事务内执行确定性的历史保留归档。
// 没有历史引用时拒绝归档，避免把本应删除的资源变成不透明的保留记录。
func (s *Store) ArchiveDataSource(ctx context.Context, input DataSourceArchive) (DataSourceDeletionResult, error) {
	deletion := DataSourceDeletion{
		DataSourceID: input.DataSourceID, ActorSubjectID: input.ActorSubjectID, ExpectedRevision: input.ExpectedRevision,
		RequestID: input.RequestID, DeletedAt: input.ArchivedAt,
	}
	if err := validateDataSourceDeletion(deletion); err != nil {
		return DataSourceDeletionResult{}, err
	}
	result := DataSourceDeletionResult{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var currentRevision int64
		if err := tx.QueryRowContext(ctx, `
            SELECT revision FROM data_sources WHERE data_source_id = ? AND state != 'ARCHIVED'
        `, input.DataSourceID).Scan(&currentRevision); errors.Is(err, sql.ErrNoRows) {
			return ErrDataSourceNotFound
		} else if err != nil {
			return fmt.Errorf("read data source archive state: %w", err)
		}
		if currentRevision != input.ExpectedRevision {
			return ErrRevisionConflict
		}
		referenceCount, err := dataSourceReferenceCount(ctx, tx, input.DataSourceID)
		if err != nil {
			return err
		}
		if referenceCount == 0 {
			return ErrDataSourceArchiveIneligible
		}
		updated, err := tx.ExecContext(ctx, `
            UPDATE data_sources SET state = 'ARCHIVED', revision = revision + 1, updated_at = ?
            WHERE data_source_id = ? AND revision = ?
        `, utcText(input.ArchivedAt), input.DataSourceID, currentRevision)
		if err != nil {
			return fmt.Errorf("archive referenced data source: %w", err)
		}
		affected, err := updated.RowsAffected()
		if err != nil {
			return fmt.Errorf("read data source archive result: %w", err)
		}
		if affected != 1 {
			return ErrRevisionConflict
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "DATA_SOURCE_ARCHIVED", "DATA_SOURCE", input.DataSourceID, "SUCCEEDED", input.RequestID, input.ArchivedAt); err != nil {
			return err
		}
		result.Outcome, result.Revision = "ARCHIVED", currentRevision+1
		return nil
	})
	return result, err
}

// GetDataSourceCredentialReference 只为已授权的写路径提供当前凭据引用。
// 返回值不包含密文、nonce 或任何可恢复的秘密材料。
func (s *Store) GetDataSourceCredentialReference(ctx context.Context, dataSourceID string) (DataSourceCredentialReference, error) {
	if s == nil || s.db == nil {
		return DataSourceCredentialReference{}, errors.New("SQLite store is nil")
	}
	var reference DataSourceCredentialReference
	err := s.db.QueryRowContext(ctx, `
        SELECT credential_id, current_credential_revision
        FROM data_sources
        WHERE data_source_id = ? AND state != 'ARCHIVED'
    `, dataSourceID).Scan(&reference.CredentialID, &reference.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return DataSourceCredentialReference{}, ErrDataSourceNotFound
	}
	if err != nil {
		return DataSourceCredentialReference{}, fmt.Errorf("read data source credential reference: %w", err)
	}
	return reference, nil
}

// UpdateDataSource 同时更新连接字段、可选凭据 revision 与审计事实。
// 密码轮换与普通字段更新共用 revision 条件，不能形成部分成功的连接配置；
// 任一参与连接测试的字段变化都会在同一事务中使测试事实失效并强制禁用数据源。
func (s *Store) UpdateDataSource(ctx context.Context, input DataSourceUpdate) (DataSourceUpdateResult, error) {
	if err := validateDataSourceUpdate(input); err != nil {
		return DataSourceUpdateResult{}, err
	}
	result := DataSourceUpdateResult{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var credentialID, currentConnectionKind, currentCompatibilityMode, currentHost, currentClusterName, currentTenantName, currentUsername, currentDefaultDatabase string
		var credentialRevision, currentSysCredentialRevision int64
		var currentSysUser, currentSysCredentialID string
		var currentPort int
		err := tx.QueryRowContext(ctx, `
            SELECT credential_id, current_credential_revision, connection_kind, compatibility_mode,
                   host, port, cluster_name, tenant_name, username, COALESCE(default_database, ''),
                   COALESCE(sys_user, ''), COALESCE(sys_credential_id, ''), COALESCE(sys_credential_revision, 0)
            FROM data_sources
            WHERE data_source_id = ? AND state != 'ARCHIVED' AND revision = ?
		`, input.DataSourceID, input.ExpectedRevision).Scan(
			&credentialID, &credentialRevision, &currentConnectionKind, &currentCompatibilityMode,
			&currentHost, &currentPort, &currentClusterName, &currentTenantName, &currentUsername, &currentDefaultDatabase,
			&currentSysUser, &currentSysCredentialID, &currentSysCredentialRevision,
		)
		if errors.Is(err, sql.ErrNoRows) {
			var exists int
			if checkErr := tx.QueryRowContext(ctx, `SELECT 1 FROM data_sources WHERE data_source_id = ? AND state != 'ARCHIVED'`, input.DataSourceID).Scan(&exists); errors.Is(checkErr, sql.ErrNoRows) {
				return ErrDataSourceNotFound
			} else if checkErr != nil {
				return fmt.Errorf("check data source update target: %w", checkErr)
			}
			return ErrRevisionConflict
		}
		if err != nil {
			return fmt.Errorf("read data source update target: %w", err)
		}
		if input.SysPassword == nil && !input.ClearSysCredential && input.SysUser != currentSysUser {
			return errors.New("data source sys user cannot change without credential rotation")
		}
		connectionTestInvalidated := input.Password != nil || input.SysPassword != nil || input.ClearSysCredential || input.SysUser != currentSysUser || input.ConnectionKind != currentConnectionKind || input.CompatibilityMode != currentCompatibilityMode || input.Host != currentHost || input.Port != currentPort || input.ClusterName != currentClusterName || input.TenantName != currentTenantName || input.Username != currentUsername
		if input.Password != nil {
			if err := checkRotationStartTx(ctx, tx, "DATABASE_PASSWORD", credentialID, credentialRevision); err != nil {
				return err
			}
		}
		if input.SysPassword != nil && currentSysCredentialRevision > 0 {
			if err := checkRotationStartTx(ctx, tx, "SYS_PASSWORD", currentSysCredentialID, currentSysCredentialRevision); err != nil {
				return err
			}
		}
		newCredentialRevision := credentialRevision
		if input.Password != nil {
			if input.Password.CredentialID != credentialID || input.Password.Revision != credentialRevision+1 {
				return errors.New("data source password revision does not match current credential")
			}
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO credential_revisions(
                    credential_id, revision, data_source_id, secret_type, key_id, nonce,
                    ciphertext, aad_json, status, created_at, retired_at
                ) VALUES (?, ?, ?, 'DATABASE_PASSWORD', ?, ?, ?, '{}', 'ACTIVE', ?, NULL)
            `, input.Password.CredentialID, input.Password.Revision, input.DataSourceID,
				input.Password.KeyID, input.Password.Nonce, input.Password.Ciphertext, utcText(input.UpdatedAt)); err != nil {
				return fmt.Errorf("insert rotated encrypted credential: %w", err)
			}
			retired, err := tx.ExecContext(ctx, `
                UPDATE credential_revisions
                SET status = 'SUPERSEDED', retired_at = ?
                WHERE credential_id = ? AND revision = ? AND status = 'ACTIVE'
			`, utcText(input.UpdatedAt), credentialID, credentialRevision)
			if err != nil {
				return fmt.Errorf("retire prior credential revision: %w", err)
			}
			retiredCount, err := retired.RowsAffected()
			if err != nil {
				return fmt.Errorf("read prior credential retirement result: %w", err)
			}
			if retiredCount != 1 {
				return errors.New("current credential revision is not active")
			}
			newCredentialRevision = input.Password.Revision
		}
		// 可选的 sys 凭据（参考 ODC 数据源高级设置）：轮换/设置时写入 SYS_PASSWORD 修订，清除时标记 REVOKED。
		newSysCredentialID, newSysCredentialRevision := currentSysCredentialID, currentSysCredentialRevision
		if input.SysPassword != nil {
			expectedSysRevision := currentSysCredentialRevision + 1
			if input.SysPassword.CredentialID == "" || input.SysPassword.Revision != expectedSysRevision {
				return errors.New("data source sys credential revision does not match current credential")
			}
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO sys_credential_revisions(
                    credential_id, revision, data_source_id, key_id, nonce,
                    ciphertext, aad_json, status, created_at, retired_at
                ) VALUES (?, ?, ?, ?, ?, ?, '{}', 'ACTIVE', ?, NULL)
            `, input.SysPassword.CredentialID, input.SysPassword.Revision, input.DataSourceID,
				input.SysPassword.KeyID, input.SysPassword.Nonce, input.SysPassword.Ciphertext, utcText(input.UpdatedAt)); err != nil {
				return fmt.Errorf("insert rotated encrypted sys credential: %w", err)
			}
			if currentSysCredentialRevision > 0 {
				if _, err := tx.ExecContext(ctx, `
                UPDATE sys_credential_revisions
                SET status = 'SUPERSEDED', retired_at = ?
                WHERE credential_id = ? AND data_source_id = ? AND revision = ? AND status = 'ACTIVE'
                `, utcText(input.UpdatedAt), currentSysCredentialID, input.DataSourceID, currentSysCredentialRevision); err != nil {
					return fmt.Errorf("retire prior sys credential revision: %w", err)
				}
			}
			newSysCredentialID, newSysCredentialRevision = input.SysPassword.CredentialID, input.SysPassword.Revision
		}
		if input.ClearSysCredential {
			if _, err := tx.ExecContext(ctx, `
                UPDATE sys_credential_revisions
                SET status = 'REVOKED', retired_at = ?
                WHERE data_source_id = ? AND status = 'ACTIVE'
            `, utcText(input.UpdatedAt), input.DataSourceID); err != nil {
				return fmt.Errorf("revoke sys credential revision: %w", err)
			}
			newSysCredentialID, newSysCredentialRevision = "", 0
		}
		if _, err := tx.ExecContext(ctx, `
            UPDATE data_sources
            SET display_name = ?, normalized_name = ?, environment = ?, connection_kind = ?,
                compatibility_mode = ?, host = ?, port = ?, cluster_name = ?, tenant_name = ?, username = ?, default_database = ?,
                current_credential_revision = ?,
                sys_user = ?, sys_credential_id = ?, sys_credential_revision = ?,
                state = CASE WHEN ? THEN 'DISABLED' ELSE state END,
                revision = revision + 1,
				last_test_status = CASE WHEN ? THEN NULL ELSE last_test_status END,
				last_tested_at = CASE WHEN ? THEN NULL ELSE last_tested_at END,
				last_test_safe_summary_json = CASE WHEN ? THEN NULL ELSE last_test_safe_summary_json END,
				last_test_source = CASE WHEN ? THEN NULL ELSE last_test_source END,
				updated_at = ?
            WHERE data_source_id = ? AND revision = ?
		`, input.DisplayName, input.NormalizedName, input.Environment, input.ConnectionKind,
			input.CompatibilityMode, input.Host, input.Port, input.ClusterName, input.TenantName, input.Username, nullableString(input.DefaultDatabase),
			newCredentialRevision,
			nullableString(input.SysUser), nullableString(newSysCredentialID), sysCredentialRevisionValue(newSysCredentialRevision),
			connectionTestInvalidated, connectionTestInvalidated, connectionTestInvalidated, connectionTestInvalidated, connectionTestInvalidated,
			utcText(input.UpdatedAt), input.DataSourceID, input.ExpectedRevision); err != nil {
			if isDataSourceNameConstraint(err) {
				return ErrDataSourceNameUnavailable
			}
			return fmt.Errorf("update data source: %w", err)
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "DATA_SOURCE_UPDATED", "DATA_SOURCE", input.DataSourceID, "SUCCEEDED", input.RequestID, input.UpdatedAt); err != nil {
			return err
		}
		result.Revision, result.CredentialRevision, result.ConnectionTestInvalidated = input.ExpectedRevision+1, newCredentialRevision, connectionTestInvalidated
		return nil
	})
	return result, err
}

// RevokeLocalSyntheticDataSourceTestFacts 仅供显式本机 MVP 启动时撤销旧版未标记的合成连接测试事实。
// 它绝不清除 AGENT_JDBC 的节点实测事实；撤销范围只限于历史合成遗留结果，避免重启改变真实测试结论。
func (s *Store) RevokeLocalSyntheticDataSourceTestFacts(ctx context.Context, revokedAt time.Time) (int, error) {
	if revokedAt.IsZero() {
		return 0, errors.New("local synthetic test revocation time is required")
	}
	var revoked int
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
            SELECT data_source_id
            FROM data_sources
            WHERE state != 'ARCHIVED'
              AND last_test_source IS NULL
              AND (
                  last_test_status IS NOT NULL
                  OR last_tested_at IS NOT NULL
                  OR last_test_safe_summary_json IS NOT NULL
              )
        `)
		if err != nil {
			return fmt.Errorf("list local synthetic test facts: %w", err)
		}
		ids := make([]string, 0)
		for rows.Next() {
			var dataSourceID string
			if err := rows.Scan(&dataSourceID); err != nil {
				rows.Close()
				return fmt.Errorf("scan local synthetic test fact: %w", err)
			}
			ids = append(ids, dataSourceID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate local synthetic test facts: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close local synthetic test facts: %w", err)
		}

		requestID := fmt.Sprintf("local-mvp-revoke-synthetic-tests-%d", revokedAt.UTC().UnixNano())
		for _, dataSourceID := range ids {
			if _, err := tx.ExecContext(ctx, `
                UPDATE data_sources
                SET state = 'DISABLED', revision = revision + 1,
					last_test_status = NULL, last_tested_at = NULL,
					last_test_safe_summary_json = NULL, last_test_source = NULL, updated_at = ?
                WHERE data_source_id = ?
            `, utcText(revokedAt), dataSourceID); err != nil {
				return fmt.Errorf("revoke local synthetic test fact: %w", err)
			}
			if err := insertAudit(ctx, tx, "SYSTEM", serverAuditActor, "DATA_SOURCE_LOCAL_SYNTHETIC_TEST_REVOKED", "DATA_SOURCE", dataSourceID, "SUCCEEDED", requestID, revokedAt); err != nil {
				return err
			}
			revoked++
		}
		return nil
	})
	return revoked, err
}

func validateDataSourceCreate(input DataSourceCreate) error {
	if input.DataSourceID == "" || input.CredentialID == "" || input.CreatorSubjectID == "" || input.DisplayName == "" || input.NormalizedName == "" || input.Host == "" || input.TenantName == "" || input.Username == "" || input.KeyID == "" || input.RequestID == "" || input.IdempotencyKey == "" || input.CreatedAt.IsZero() || input.Port < 1 || input.Port > 65535 {
		return errors.New("data source create identity is invalid")
	}
	if !isSHA256(input.RequestDigest) || len(input.Nonce) == 0 || len(input.Ciphertext) == 0 {
		return errors.New("data source create security material is invalid")
	}
	if !oneOf(input.Environment, "DEVELOPMENT", "TEST", "STAGING", "PRODUCTION") || !ValidLocalConnectionKind(input.ConnectionKind, input.ClusterName) || !oneOf(input.CompatibilityMode, "MYSQL", "ORACLE") || (input.CompatibilityMode == "ORACLE" && input.DefaultDatabase != "") {
		return errors.New("data source create enum is invalid")
	}
	// 可选的 sys 凭据必须成对：账号与密码信封要么同时提供，要么同时为空（参考 ODC 数据源高级设置）。
	if (input.SysUser == "") != (input.SysPassword == nil) {
		return errors.New("data source create sys credential must be provided as a pair")
	}
	if input.SysUser != "" && !validPrivateODPIdentityPart(input.SysUser) {
		return errors.New("data source create sys user is invalid")
	}
	if input.SysPassword != nil && (input.SysPassword.CredentialID == "" || input.SysPassword.Revision < 1 || input.SysPassword.KeyID == "" || len(input.SysPassword.Nonce) == 0 || len(input.SysPassword.Ciphertext) == 0) {
		return errors.New("data source create sys credential material is invalid")
	}
	return nil
}

func validateAuthSubject(input AuthSubject) error {
	if strings.TrimSpace(input.SubjectID) == "" || strings.TrimSpace(input.ExternalSubject) == "" || strings.TrimSpace(input.DisplayName) == "" || input.CreatedAt.IsZero() || input.UpdatedAt.IsZero() {
		return errors.New("auth subject identity is invalid")
	}
	if !oneOf(input.AccountStatus, "ACTIVE", "DISABLED", "UNKNOWN") {
		return errors.New("auth subject status is invalid")
	}
	return nil
}

// validateDataSourceStateChange 将状态动作限制为已确认的启停状态。
func validateDataSourceStateChange(input DataSourceStateChange) error {
	if input.DataSourceID == "" || input.ActorSubjectID == "" || input.RequestID == "" || input.ChangedAt.IsZero() || input.ExpectedRevision < 1 {
		return errors.New("data source state change identity is invalid")
	}
	if !oneOf(input.TargetState, "ENABLED", "DISABLED") {
		return errors.New("data source state change target is invalid")
	}
	return nil
}

// validateDataSourceDeletion 保证删除和归档都经过对象版本、审计主体和明确时钟。
func validateDataSourceDeletion(input DataSourceDeletion) error {
	if input.DataSourceID == "" || input.ActorSubjectID == "" || input.RequestID == "" || input.DeletedAt.IsZero() || input.ExpectedRevision < 1 {
		return errors.New("data source deletion identity is invalid")
	}
	return nil
}

// validateDataSourceUpdate 复用创建时的连接枚举约束，并额外验证轮换材料。
func validateDataSourceUpdate(input DataSourceUpdate) error {
	if input.DataSourceID == "" || input.ActorSubjectID == "" || input.ExpectedRevision < 1 || input.DisplayName == "" || input.NormalizedName == "" || input.Host == "" || input.TenantName == "" || input.Username == "" || input.RequestID == "" || input.UpdatedAt.IsZero() || input.Port < 1 || input.Port > 65535 {
		return errors.New("data source update identity is invalid")
	}
	if !oneOf(input.Environment, "DEVELOPMENT", "TEST", "STAGING", "PRODUCTION") || !ValidLocalConnectionKind(input.ConnectionKind, input.ClusterName) || !oneOf(input.CompatibilityMode, "MYSQL", "ORACLE") || (input.CompatibilityMode == "ORACLE" && input.DefaultDatabase != "") {
		return errors.New("data source update enum is invalid")
	}
	if input.Password != nil && (input.Password.CredentialID == "" || input.Password.Revision < 2 || input.Password.KeyID == "" || len(input.Password.Nonce) == 0 || len(input.Password.Ciphertext) == 0) {
		return errors.New("data source rotated credential is invalid")
	}
	// sys 凭据更新语义：清除时不得同时携带轮换信封；轮换时信封材料必须完整。
	if input.ClearSysCredential && input.SysPassword != nil {
		return errors.New("data source sys credential cannot be cleared and rotated at once")
	}
	if input.ClearSysCredential && input.SysUser != "" {
		return errors.New("data source sys user must be empty when clearing credential")
	}
	if input.SysUser != "" && !validPrivateODPIdentityPart(input.SysUser) {
		return errors.New("data source sys user is invalid")
	}
	if input.SysPassword != nil && input.SysUser == "" {
		return errors.New("data source sys credential must include a user")
	}
	if input.SysPassword != nil && (input.SysPassword.CredentialID == "" || input.SysPassword.Revision < 1 || input.SysPassword.KeyID == "" || len(input.SysPassword.Nonce) == 0 || len(input.SysPassword.Ciphertext) == 0) {
		return errors.New("data source sys credential material is invalid")
	}
	return nil
}
