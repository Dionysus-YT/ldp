package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ob-data-orch/internal/agentpreflight"
	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/directload"
	"ob-data-orch/internal/executionargv"
	"ob-data-orch/internal/exportobject"
	"ob-data-orch/internal/importdomain"
	"ob-data-orch/internal/logstream"
	"ob-data-orch/internal/migrate"
	"ob-data-orch/internal/nodefacts"
	"ob-data-orch/internal/outputpath"
	"ob-data-orch/internal/precheckcontract"
	"ob-data-orch/internal/servicelog"

	_ "modernc.org/sqlite"
)

const sqlitePragmas = "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var windowsNativeAbsolutePathPattern = regexp.MustCompile(`^[A-Za-z]:\\`)
var fixedPrecheckChecks = precheckcontract.FixedChecks()

// storagePrecheckCheckList 是对象存储输出任务的预检查清单（EX-I6 存储专用预检查）：
// 辅助目录与空间在节点本地检查；最终追加三项存储事实，清单以共享契约为准。
func storagePrecheckCheckList() []string {
	return precheckcontract.StorageOutputChecks()
}

// f3LogIndexPlaceholderRetention 仅满足现有段索引的非空保留时间列。
// 实际清理依据任务结束时间和部署保留天数，此历史列不能作为删除依据。
const f3LogIndexPlaceholderRetention = 30 * 24 * time.Hour

// sqlQueryReader 是本地只读 SQL 边界，使既有投影能同时用于连接和短事务。
type sqlQueryReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Store 仅管理数据库访问与固定准入状态，不执行网络探测、明文解析、文件日志或工具进程。
type Store struct {
	db      *sql.DB
	writeMu sync.Mutex
	// 旁路准入由组合根独立配置，默认关闭，不能由浏览器或既有导入授权继承。
	directLoadProbeEnabled     atomic.Bool
	directLoadExecutionEnabled atomic.Bool
}

func Open(ctx context.Context, databasePath string) (*Store, error) {
	if strings.TrimSpace(databasePath) == "" {
		return nil, errors.New("database path is required")
	}
	absPath, err := filepath.Abs(databasePath)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	parent := filepath.Dir(absPath)
	info, err := os.Stat(parent)
	if err != nil {
		return nil, fmt.Errorf("database directory is unavailable: %w", err)
	}
	if !info.IsDir() {
		return nil, servicelog.WithCause(errors.New("database parent is not a directory"), "SQLITE_DIRECTORY_INVALID", "SQLite 数据路径的父级不是目录")
	}

	db, err := sql.Open("sqlite", sqliteDSN(absPath, ""))
	if err != nil {
		return nil, fmt.Errorf("open SQLite database: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	store := &Store{db: db}
	if err := store.initialize(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// ListDataSourceSummaries 仅返回可安全暴露给 API 的数据源投影。
// 授权仍由控制面负责；该查询保证数据库中的加密凭据材料不会进入结果。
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
	return `(SELECT COUNT(*) FROM export_drafts WHERE data_source_id = ` + sourceID + `) +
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

// ListExecutionNodeSummaries 仅返回当前启用节点的最小安全投影。
// 节点对象授权由控制面逐项执行，仓储层不拥有浏览器身份或权限范围。
func (s *Store) ListExecutionNodeSummaries(ctx context.Context) ([]ExecutionNodeSummary, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("SQLite store is nil")
	}
	rows, err := s.db.QueryContext(ctx, `
        SELECT node_id, display_name, platform
        FROM execution_nodes
        WHERE management_state = 'ENABLED'
        ORDER BY normalized_name ASC
    `)
	if err != nil {
		return nil, fmt.Errorf("list execution node summaries: %w", err)
	}
	defer rows.Close()
	var summaries []ExecutionNodeSummary
	for rows.Next() {
		var summary ExecutionNodeSummary
		if err := rows.Scan(&summary.NodeID, &summary.DisplayName, &summary.Platform); err != nil {
			return nil, fmt.Errorf("scan execution node summary: %w", err)
		}
		summaries = append(summaries, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate execution node summaries: %w", err)
	}
	return summaries, nil
}

// ListExecutionNodes 返回未归档节点的受控配置、当前 Agent 与已上报环境事实。
// 调用方仍须完成对象授权，接收任务资格由节点模块统一投影，不能仅从静态配置推定。
func (s *Store) ListExecutionNodes(ctx context.Context) ([]ExecutionNode, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("SQLite store is nil")
	}
	return listExecutionNodes(ctx, s.db)
}

// listExecutionNodes 让首页与节点管理复用相同事实读取，并可绑定首页只读事务。
func listExecutionNodes(ctx context.Context, reader sqlQueryReader) ([]ExecutionNode, error) {
	return queryExecutionNodes(ctx, reader, nil)
}

// queryExecutionNodes 的可选范围只来自控制面授权结果，不能由浏览器自行指定。
func queryExecutionNodes(ctx context.Context, reader sqlQueryReader, nodeIDs *[]string) ([]ExecutionNode, error) {
	filter := ""
	args := []any{}
	if nodeIDs != nil {
		encoded, err := json.Marshal(*nodeIDs)
		if err != nil {
			return nil, err
		}
		filter = " AND n.node_id IN (SELECT value FROM json_each(?))"
		args = append(args, string(encoded))
	}
	rows, err := reader.QueryContext(ctx, `
		SELECT n.node_id, n.display_name, n.platform, n.management_state, n.allowed_roots_json, n.tool_home, n.java_path,
		       COALESCE(n.environment_check_id, ''), n.environment_check_status, COALESCE(n.environment_check_code, ''),
		       COALESCE(n.environment_check_facts_revision, 0), n.environment_check_requested_at, n.environment_check_completed_at,
		       n.revision, n.created_at, n.updated_at,
		       a.agent_id, a.protocol_version, a.boot_id, a.last_heartbeat_at,
		       a.facts_revision, a.execution_worker_limit, MAX(a.execution_workers_active,a.capacity_used), a.facts_json, n.execution_budget_policy_json, a.environment_inspection_authorized
		FROM execution_nodes AS n
		LEFT JOIN agents AS a ON a.node_id = n.node_id AND a.status = 'ACTIVE'
		WHERE n.management_state != 'ARCHIVED'`+filter+`
		ORDER BY n.normalized_name ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list execution nodes: %w", err)
	}
	defer rows.Close()
	nodes := make([]ExecutionNode, 0)
	for rows.Next() {
		node, err := scanExecutionNode(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate execution nodes: %w", err)
	}
	return nodes, nil
}

// GetExecutionNode 返回单个未归档节点的受控配置投影。
// 调用方仍必须在读取前完成对象范围校验，仓储层不拥有浏览器身份。
func (s *Store) GetExecutionNode(ctx context.Context, nodeID string) (ExecutionNode, error) {
	if s == nil || s.db == nil {
		return ExecutionNode{}, errors.New("SQLite store is nil")
	}
	node, err := scanExecutionNode(s.db.QueryRowContext(ctx, `
		SELECT n.node_id, n.display_name, n.platform, n.management_state, n.allowed_roots_json, n.tool_home, n.java_path,
		       COALESCE(n.environment_check_id, ''), n.environment_check_status, COALESCE(n.environment_check_code, ''),
		       COALESCE(n.environment_check_facts_revision, 0), n.environment_check_requested_at, n.environment_check_completed_at,
		       n.revision, n.created_at, n.updated_at,
		       a.agent_id, a.protocol_version, a.boot_id, a.last_heartbeat_at,
		       a.facts_revision, a.execution_worker_limit, MAX(a.execution_workers_active,a.capacity_used), a.facts_json, n.execution_budget_policy_json, a.environment_inspection_authorized
		FROM execution_nodes AS n
		LEFT JOIN agents AS a ON a.node_id = n.node_id AND a.status = 'ACTIVE'
		WHERE n.node_id = ? AND n.management_state != 'ARCHIVED'
	`, nodeID))
	if errors.Is(err, sql.ErrNoRows) {
		return ExecutionNode{}, ErrExecutionNodeNotFound
	}
	if err != nil {
		return ExecutionNode{}, fmt.Errorf("get execution node: %w", err)
	}
	return node, nil
}

// CreateExecutionNode 原子写入默认禁用的节点、审计和幂等结果。
// 新节点没有 Agent 关联或环境事实时绝不能写成已启用，防止浏览器配置绕过节点准入。
func (s *Store) CreateExecutionNode(ctx context.Context, input ExecutionNodeCreate) (ExecutionNodeCreateResult, error) {
	if err := validateExecutionNodeCreate(input); err != nil {
		return ExecutionNodeCreateResult{}, err
	}
	allowedRootsJSON, err := json.Marshal(input.AllowedRoots)
	if err != nil {
		return ExecutionNodeCreateResult{}, fmt.Errorf("encode execution node roots: %w", err)
	}
	result := ExecutionNodeCreateResult{NodeID: input.NodeID}
	budgetPolicy, err := encodeBudgetPolicy(input.BudgetPolicy)
	if err != nil {
		return ExecutionNodeCreateResult{}, err
	}
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		var existingDigest, existingID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = 'CREATE_EXECUTION_NODE' AND idempotency_key = ?
        `, input.CreatorSubjectID, input.IdempotencyKey).Scan(&existingDigest, &existingID)
		if err == nil {
			if existingDigest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.NodeID, result.Replayed = existingID, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read execution node idempotency: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO execution_nodes(
                node_id, display_name, normalized_name, platform, management_state,
				allowed_roots_json, tool_home, java_path, tool_config_ref, revision, created_by, created_at, updated_at, execution_budget_policy_json
            ) VALUES (?, ?, ?, ?, 'DISABLED', ?, ?, ?, NULL, 1, ?, ?, ?, ?)
		`, input.NodeID, input.DisplayName, input.NormalizedName, input.Platform, string(allowedRootsJSON), input.ToolHome, input.JavaPath,
			input.CreatorSubjectID, utcText(input.CreatedAt), utcText(input.CreatedAt), budgetPolicy); err != nil {
			if isExecutionNodeNameConstraint(err) {
				return ErrExecutionNodeNameUnavailable
			}
			return fmt.Errorf("insert execution node: %w", err)
		}
		if err := grantCreatedObjectScopes(ctx, tx, input.CreatorSubjectID, "NODE", input.NodeID, input.CreatedAt); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.CreatorSubjectID, "EXECUTION_NODE_CREATED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, 'CREATE_EXECUTION_NODE', ?, ?, 201, 'EXECUTION_NODE', ?, '{}', ?, ?)
        `, input.CreatorSubjectID, input.IdempotencyKey, input.RequestDigest, input.NodeID,
			utcText(input.CreatedAt), utcText(input.CreatedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write execution node idempotency: %w", err)
		}
		return nil
	})
	return result, err
}

// UpdateExecutionNode 只更新管理员声明的节点配置与审计事实。
// 保存配置会使先前固定环境结论失效；保留管理意图，待 Agent 同步并重新取证后恢复接收资格。
func (s *Store) UpdateExecutionNode(ctx context.Context, input ExecutionNodeUpdate) (int64, error) {
	if err := validateExecutionNodeUpdate(input); err != nil {
		return 0, err
	}
	allowedRootsJSON, err := json.Marshal(input.AllowedRoots)
	if err != nil {
		return 0, fmt.Errorf("encode execution node roots: %w", err)
	}
	var revision int64
	var budgetPolicy any
	if input.BudgetPolicy != nil {
		encoded, err := encodeBudgetPolicy(input.BudgetPolicy)
		if err != nil {
			return 0, err
		}
		budgetPolicy = encoded
	}
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		update, err := tx.ExecContext(ctx, `
            UPDATE execution_nodes
			SET display_name = ?, normalized_name = ?, platform = ?, allowed_roots_json = ?, tool_home = ?, java_path = ?, execution_budget_policy_json = COALESCE(?, execution_budget_policy_json),
                environment_check_id = NULL, environment_check_status = 'NOT_CHECKED',
                environment_check_code = NULL, environment_check_facts_revision = NULL,
                environment_check_requested_at = NULL, environment_check_completed_at = NULL,
                revision = revision + 1, updated_at = ?
            WHERE node_id = ? AND management_state != 'ARCHIVED' AND revision = ?
		`, input.DisplayName, input.NormalizedName, input.Platform, string(allowedRootsJSON), input.ToolHome, input.JavaPath, budgetPolicy,
			utcText(input.UpdatedAt), input.NodeID, input.ExpectedRevision)
		if err != nil {
			if isExecutionNodeNameConstraint(err) {
				return ErrExecutionNodeNameUnavailable
			}
			return fmt.Errorf("update execution node: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node update result: %w", err)
		}
		if affected != 1 {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM execution_nodes WHERE node_id = ? AND management_state != 'ARCHIVED'`, input.NodeID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
				return ErrExecutionNodeNotFound
			} else if err != nil {
				return fmt.Errorf("read execution node update target: %w", err)
			}
			return ErrRevisionConflict
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXECUTION_NODE_UPDATED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.UpdatedAt); err != nil {
			return err
		}
		revision = input.ExpectedRevision + 1
		return nil
	})
	return revision, err
}

// RequestExecutionNodeEnvironmentCheck 创建一条由当前 Agent 主动领取的固定本机运行时检查。
// 它不会把路径、命令、工具配置或 Agent 身份从浏览器传入节点侧。
// 人工请求原子绑定当前机器事实，避免同版本领取心跳将其替换为无版本查询授权的自动检查。
func (s *Store) RequestExecutionNodeEnvironmentCheck(ctx context.Context, input ExecutionNodeEnvironmentCheckRequest) (ExecutionNodeEnvironmentCheckRequestResult, error) {
	if err := validateExecutionNodeEnvironmentCheckRequest(input); err != nil {
		return ExecutionNodeEnvironmentCheckRequestResult{}, err
	}
	result := ExecutionNodeEnvironmentCheckRequestResult{CheckID: input.CheckID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		update, err := tx.ExecContext(ctx, `
			UPDATE execution_nodes
			SET environment_check_id = ?, environment_check_status = 'PENDING',
				environment_check_code = NULL,
				environment_check_facts_revision = (SELECT a.facts_revision FROM agents a WHERE a.node_id = execution_nodes.node_id AND a.status = 'ACTIVE'),
				environment_check_requested_at = ?, environment_check_completed_at = NULL,
				revision = revision + 1, updated_at = ?
			WHERE node_id = ? AND management_state != 'ARCHIVED' AND revision = ?
		`, input.CheckID, utcText(input.RequestedAt), utcText(input.RequestedAt), input.NodeID, input.ExpectedRevision)
		if err != nil {
			return fmt.Errorf("request execution node environment check: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node environment check result: %w", err)
		}
		if affected != 1 {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM execution_nodes WHERE node_id = ? AND management_state != 'ARCHIVED'`, input.NodeID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
				return ErrExecutionNodeNotFound
			} else if err != nil {
				return fmt.Errorf("read execution node environment check target: %w", err)
			}
			return ErrRevisionConflict
		}
		// 授权随当前 ACTIVE 机器身份保存；主体失效、身份不存在或事务失败均不能留下半份授权。
		if input.VersionProbeAllowed {
			granted, err := tx.ExecContext(ctx, `UPDATE agents SET environment_inspection_authorized=1
				WHERE node_id=? AND status='ACTIVE' AND EXISTS(SELECT 1 FROM auth_subjects WHERE subject_id=? AND account_status='ACTIVE')`, input.NodeID, input.ActorSubjectID)
			if err != nil {
				return err
			}
			if count, err := granted.RowsAffected(); err != nil || count != 1 {
				return ErrExecutionNodeEnvironmentCheckRequired
			}
		}
		var probeAllowed bool
		var agentID string
		if err := tx.QueryRowContext(ctx, `SELECT agent_id, environment_inspection_authorized FROM agents WHERE node_id=? AND status='ACTIVE'`, input.NodeID).Scan(&agentID, &probeAllowed); err != nil {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		if err := insertNodeCheckRequestAudit(ctx, tx, input, agentID, probeAllowed); err != nil {
			return err
		}
		result.Revision = input.ExpectedRevision + 1
		return nil
	})
	return result, err
}

// EnsureCurrentExecutionNodeEnvironmentCheck 在 Agent 启动标识或固定运行时事实变化后自动续接检查。
// 此路径仅重置环境结论，故意不更改管理启用状态；首次启用仍需管理员在检查通过后显式确认。
func (s *Store) EnsureCurrentExecutionNodeEnvironmentCheck(ctx context.Context, input ExecutionNodeEnvironmentCheckRefresh) (bool, error) {
	if err := validateExecutionNodeEnvironmentCheckRefresh(input); err != nil {
		return false, err
	}
	queued := false
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		update, err := tx.ExecContext(ctx, `
			UPDATE execution_nodes
			SET environment_check_id = ?, environment_check_status = 'PENDING', environment_check_code = NULL,
				environment_check_facts_revision = ?, environment_check_requested_at = ?, environment_check_completed_at = NULL,
				revision = revision + 1, updated_at = ?
			WHERE node_id = ? AND management_state != 'ARCHIVED'
			  AND COALESCE(environment_check_facts_revision, 0) != ?
			  AND EXISTS (
				SELECT 1 FROM agents
				WHERE agents.agent_id = ? AND agents.node_id = execution_nodes.node_id
				  AND agents.status = 'ACTIVE' AND agents.facts_revision = ?
			  )
		`, input.CheckID, input.FactsRevision, utcText(input.RequestedAt), utcText(input.RequestedAt),
			input.NodeID, input.FactsRevision, input.AgentID, input.FactsRevision)
		if err != nil {
			return fmt.Errorf("refresh execution node environment check: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node environment refresh result: %w", err)
		}
		if affected == 0 {
			return nil
		}
		var probeAllowed bool
		if err := tx.QueryRowContext(ctx, `SELECT environment_inspection_authorized FROM agents WHERE agent_id=? AND node_id=? AND status='ACTIVE'`, input.AgentID, input.NodeID).Scan(&probeAllowed); err != nil {
			return err
		}
		if err := insertNodeCheckRefreshAudit(ctx, tx, input, probeAllowed); err != nil {
			return err
		}
		queued = true
		return nil
	})
	return queued, err
}

// GetPendingExecutionNodeEnvironmentCheck 只向当前已关联的受认证 Agent 返回本节点待处理检查标识。
// 返回值不能表达路径、命令、秘密或可变检查项，Agent 必须使用本机固定实现完成核验。
func (s *Store) GetPendingExecutionNodeEnvironmentCheck(ctx context.Context, agentID, nodeID string) (PendingExecutionNodeEnvironmentCheck, bool, error) {
	if !validAgentOpaqueValue(agentID, 256) || !validAgentOpaqueValue(nodeID, 256) {
		return PendingExecutionNodeEnvironmentCheck{}, false, errors.New("execution node environment check identity is invalid")
	}
	var checkID string
	var versionProbeAllowed bool
	err := s.db.QueryRowContext(ctx, `
		SELECT n.environment_check_id, a.environment_inspection_authorized=1 AND EXISTS (
			SELECT 1 FROM audit_events request
			WHERE request.object_type='EXECUTION_NODE' AND request.object_id=n.node_id AND request.result='SUCCEEDED'
			AND request.action IN ('EXECUTION_NODE_ENVIRONMENT_CHECK_REQUESTED','EXECUTION_NODE_ENVIRONMENT_CHECK_REQUEUED')
			AND json_extract(request.safe_diff_json,'$.checkId')=n.environment_check_id
			AND json_extract(request.safe_diff_json,'$.agentId')=a.agent_id
			AND json_extract(request.safe_diff_json,'$.versionProbeAllowed')=1)
		FROM execution_nodes AS n
		JOIN agents AS a ON a.node_id = n.node_id AND a.agent_id = ? AND a.status = 'ACTIVE'
		WHERE n.node_id = ? AND n.management_state != 'ARCHIVED'
		  AND n.environment_check_status = 'PENDING' AND n.environment_check_id IS NOT NULL
	`, agentID, nodeID).Scan(&checkID, &versionProbeAllowed)
	if errors.Is(err, sql.ErrNoRows) {
		return PendingExecutionNodeEnvironmentCheck{}, false, nil
	}
	if err != nil {
		return PendingExecutionNodeEnvironmentCheck{}, false, fmt.Errorf("get pending execution node environment check: %w", err)
	}
	return PendingExecutionNodeEnvironmentCheck{CheckID: checkID, VersionProbeAllowed: versionProbeAllowed}, true, nil
}

// CompleteExecutionNodeEnvironmentCheck 只接受当前 Agent 对唯一固定运行时检查的稳定安全结论。
// Agent 机器事实版本变化或节点检查被重新发起时，旧回执不会覆盖当前节点状态。
func (s *Store) CompleteExecutionNodeEnvironmentCheck(ctx context.Context, input AgentExecutionNodeEnvironmentCheckCompletion) error {
	if nodefacts.ValidateInspection(input.Inspection) != nil {
		return errors.New("node inspection payload is invalid")
	}
	if err := validateAgentExecutionNodeEnvironmentCheckCompletion(input); err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		var currentStatus, currentCode string
		var currentRevision int64
		readErr := tx.QueryRowContext(ctx, `
			SELECT n.environment_check_status, COALESCE(n.environment_check_code, ''), COALESCE(n.environment_check_facts_revision, 0)
			FROM execution_nodes AS n
			JOIN agents AS a ON a.node_id = n.node_id AND a.agent_id = ? AND a.status = 'ACTIVE'
			WHERE n.node_id = ? AND n.environment_check_id = ? AND n.management_state != 'ARCHIVED'
		`, input.AgentID, input.NodeID, input.CheckID).Scan(&currentStatus, &currentCode, &currentRevision)
		if errors.Is(readErr, sql.ErrNoRows) {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		if readErr != nil {
			return fmt.Errorf("read execution node environment check completion: %w", readErr)
		}
		// 已绑定检查不能在机器事实漂移后换用新版本回执；新检查独立核对当前机器授权和审计快照。
		if currentRevision > 0 && currentRevision != input.FactsRevision {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		var rawFacts sql.NullString
		var probeAllowed bool
		if err := tx.QueryRowContext(ctx, `SELECT facts_json, environment_inspection_authorized=1 AND EXISTS(SELECT 1 FROM audit_events request
			WHERE request.object_type='EXECUTION_NODE' AND request.object_id=? AND request.result='SUCCEEDED'
			AND request.action IN ('EXECUTION_NODE_ENVIRONMENT_CHECK_REQUESTED','EXECUTION_NODE_ENVIRONMENT_CHECK_REQUEUED')
			AND json_extract(request.safe_diff_json,'$.checkId')=? AND json_extract(request.safe_diff_json,'$.agentId')=?
			AND json_extract(request.safe_diff_json,'$.versionProbeAllowed')=1)
			FROM agents WHERE agent_id=? AND node_id=? AND status='ACTIVE' AND facts_revision=?`, input.NodeID, input.CheckID, input.AgentID, input.AgentID, input.NodeID, input.FactsRevision).Scan(&rawFacts, &probeAllowed); err != nil {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		var currentFacts AgentEnvironmentFacts
		if rawFacts.Valid {
			var err error
			currentFacts, err = decodeAgentEnvironmentFacts(rawFacts.String)
			if err != nil {
				return err
			}
		}
		if input.Inspection != nil {
			status, code := nodefacts.InspectionResult(input.Inspection)
			if input.Inspection.CheckID != input.CheckID || input.Inspection.RuntimeConfigurationDigest != currentFacts.RuntimeConfigurationDigest || input.Inspection.VersionProbeAllowed != probeAllowed || status != input.Status || code != input.Code {
				return ErrExecutionNodeEnvironmentCheckRequired
			}
		} else if input.Status == "PASSED" {
			// 旧版仅布局回执不能在未取得完整版本证据时形成通过结论。
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		if currentStatus == input.Status && currentCode == input.Code && currentRevision == input.FactsRevision {
			if input.Inspection != nil {
				left, _ := json.Marshal(currentFacts.RuntimeInspection)
				right, _ := json.Marshal(input.Inspection)
				if !bytes.Equal(left, right) {
					return ErrExecutionNodeEnvironmentCheckRequired
				}
			}
			return nil
		}
		if currentStatus != "PENDING" {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		update, err := tx.ExecContext(ctx, `
			UPDATE execution_nodes
			SET environment_check_status = ?, environment_check_code = ?, environment_check_facts_revision = ?,
				environment_check_completed_at = ?, revision = revision + 1, updated_at = ?
			WHERE node_id = ? AND environment_check_id = ? AND environment_check_status = 'PENDING'
			  AND EXISTS (
				SELECT 1 FROM agents WHERE agents.agent_id = ? AND agents.node_id = execution_nodes.node_id
				AND agents.status = 'ACTIVE' AND agents.facts_revision = ?
			  )
		`, input.Status, input.Code, input.FactsRevision, utcText(input.CompletedAt), utcText(input.CompletedAt), input.NodeID, input.CheckID, input.AgentID, input.FactsRevision)
		if err != nil {
			return fmt.Errorf("complete execution node environment check: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node environment check completion result: %w", err)
		}
		if affected != 1 {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		if input.Inspection != nil {
			currentFacts.RuntimeInspection = input.Inspection
			encoded, err := encodeAgentEnvironmentFacts(currentFacts)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE agents SET facts_json=? WHERE agent_id=? AND node_id=? AND facts_revision=?`, encoded, input.AgentID, input.NodeID, input.FactsRevision); err != nil {
				return err
			}
		}
		auditResult := "FAILED"
		if input.Status == "PASSED" {
			auditResult = "SUCCEEDED"
		}
		// 环境检查协议使用 PASSED/FAILED，审计表使用统一的 SUCCEEDED/FAILED/DENIED 枚举，不能直接混写。
		return insertAudit(ctx, tx, "AGENT", input.AgentID, "EXECUTION_NODE_ENVIRONMENT_CHECK_COMPLETED", "EXECUTION_NODE", input.NodeID, auditResult, input.RequestID, input.CompletedAt)
	})
}

// EnableExecutionNode 在当前 Agent、固定检查事实和在线窗口均成立后启用节点。
// 该方法不启动任务或工具；任务级路径和数据源预检查仍是后续独立门禁。
func (s *Store) EnableExecutionNode(ctx context.Context, input ExecutionNodeEnable) (int64, error) {
	if err := validateExecutionNodeEnable(input); err != nil {
		return 0, err
	}
	var revision int64
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		update, err := tx.ExecContext(ctx, `
			UPDATE execution_nodes
			SET management_state = 'ENABLED', revision = revision + 1, updated_at = ?
			WHERE node_id = ? AND management_state = 'DISABLED' AND revision = ?
			  AND environment_check_status = 'PASSED' AND environment_check_code = 'TOOL_RUNTIME_READY'
			  AND EXISTS (
				SELECT 1 FROM agents
				WHERE agents.node_id = execution_nodes.node_id AND agents.status = 'ACTIVE' AND agents.environment_inspection_authorized=1
				  AND agents.last_heartbeat_at IS NOT NULL AND agents.last_heartbeat_at >= ?
				  AND agents.facts_revision = execution_nodes.environment_check_facts_revision
			  )
		`, utcText(input.EnabledAt), input.NodeID, input.ExpectedRevision, utcText(input.OnlineAfter))
		if err != nil {
			return fmt.Errorf("enable execution node: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node enable result: %w", err)
		}
		if affected != 1 {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM execution_nodes WHERE node_id = ? AND management_state != 'ARCHIVED'`, input.NodeID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
				return ErrExecutionNodeNotFound
			} else if err != nil {
				return fmt.Errorf("read execution node enable target: %w", err)
			}
			var currentRevision int64
			if err := tx.QueryRowContext(ctx, `SELECT revision FROM execution_nodes WHERE node_id = ?`, input.NodeID).Scan(&currentRevision); err != nil {
				return fmt.Errorf("read execution node enable revision: %w", err)
			}
			if currentRevision != input.ExpectedRevision {
				return ErrRevisionConflict
			}
			return ErrExecutionNodeEnableRejected
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXECUTION_NODE_ENABLED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.EnabledAt); err != nil {
			return err
		}
		revision = input.ExpectedRevision + 1
		return nil
	})
	return revision, err
}

// DeleteOrArchiveExecutionNode 保留遗留底层处置语义与归档回归，浏览器永久删除不调用此方法。
// Agent 关联、草稿、预检查、任务、执行记录或连接测试任一存在时只能归档，以保留历史快照与外键；
// 有运行中任务时拒绝任何处置，避免归档导致 Agent 失去继续上报所需的机器身份。
// 无引用时才允许物理删除节点。审计事实与创建幂等记录始终保留，避免延迟重试重建已删除节点。
func (s *Store) DeleteOrArchiveExecutionNode(ctx context.Context, input ExecutionNodeDeletion) (ExecutionNodeDeletionResult, error) {
	if err := validateExecutionNodeDeletion(input); err != nil {
		return ExecutionNodeDeletionResult{}, err
	}
	result := ExecutionNodeDeletionResult{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var currentRevision int64
		err := tx.QueryRowContext(ctx, `
			SELECT revision
			FROM execution_nodes
			WHERE node_id = ? AND management_state != 'ARCHIVED'
		`, input.NodeID).Scan(&currentRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrExecutionNodeNotFound
		}
		if err != nil {
			return fmt.Errorf("read execution node deletion state: %w", err)
		}
		if currentRevision != input.ExpectedRevision {
			return ErrRevisionConflict
		}
		var runningTaskCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM task_executions
			WHERE node_id = ? AND state IN ('STARTING', 'RUNNING', 'CANCELLING')
		`, input.NodeID).Scan(&runningTaskCount); err != nil {
			return fmt.Errorf("count running execution node tasks: %w", err)
		}
		if runningTaskCount > 0 {
			return ErrExecutionNodeHasRunningTask
		}

		var referenceCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT
				(SELECT COUNT(*) FROM agent_enrollment_tokens WHERE node_id = ?) +
				(SELECT COUNT(*) FROM agents WHERE node_id = ?) +
				(SELECT COUNT(*) FROM export_drafts WHERE node_id = ?) +
				(SELECT COUNT(*) FROM precheck_runs WHERE node_id = ?) +
				(SELECT COUNT(*) FROM tasks WHERE node_id = ?) +
				(SELECT COUNT(*) FROM task_executions WHERE node_id = ?) +
				(SELECT COUNT(*) FROM data_source_connection_test_runs WHERE node_id = ? AND operation_kind = 'CONNECTION_TEST')
		`, input.NodeID, input.NodeID, input.NodeID, input.NodeID, input.NodeID, input.NodeID, input.NodeID).Scan(&referenceCount); err != nil {
			return fmt.Errorf("count execution node references: %w", err)
		}

		if referenceCount > 0 {
			update, err := tx.ExecContext(ctx, `
				UPDATE execution_nodes
				SET management_state = 'ARCHIVED', revision = revision + 1, updated_at = ?
				WHERE node_id = ? AND management_state != 'ARCHIVED' AND revision = ?
			`, utcText(input.DeletedAt), input.NodeID, currentRevision)
			if err != nil {
				return fmt.Errorf("archive referenced execution node: %w", err)
			}
			affected, err := update.RowsAffected()
			if err != nil {
				return fmt.Errorf("read execution node archive result: %w", err)
			}
			if affected != 1 {
				return ErrRevisionConflict
			}
			if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXECUTION_NODE_ARCHIVED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.DeletedAt); err != nil {
				return err
			}
			revoked, err := revokeExecutionNodeAgentAccess(ctx, tx, input)
			if err != nil {
				return err
			}
			result.Outcome, result.Revision, result.AgentAccessRevoked = "ARCHIVED", currentRevision+1, revoked
			return nil
		}

		deleted, err := tx.ExecContext(ctx, `DELETE FROM execution_nodes WHERE node_id = ? AND revision = ?`, input.NodeID, currentRevision)
		if err != nil {
			return fmt.Errorf("delete execution node: %w", err)
		}
		affected, err := deleted.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node deletion result: %w", err)
		}
		if affected != 1 {
			return ErrRevisionConflict
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXECUTION_NODE_DELETED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.DeletedAt); err != nil {
			return err
		}
		result.Outcome = "DELETED"
		return nil
	})
	return result, err
}

// revokeExecutionNodeAgentAccess 在节点安全退役事务中撤销机器身份与一次性材料。
// 调用者先阻断仍需报送的执行；历史 Agent 行保留，后续认证因状态撤销而失败关闭。
func revokeExecutionNodeAgentAccess(ctx context.Context, tx *sql.Tx, input ExecutionNodeDeletion) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT agent_id FROM agents WHERE node_id = ? AND status = 'ACTIVE'`, input.NodeID)
	if err != nil {
		return false, fmt.Errorf("list retired node active agents: %w", err)
	}
	defer rows.Close()
	var agentIDs []string
	for rows.Next() {
		var agentID string
		if err := rows.Scan(&agentID); err != nil {
			return false, fmt.Errorf("scan retired node active agent: %w", err)
		}
		agentIDs = append(agentIDs, agentID)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate retired node active agents: %w", err)
	}
	if len(agentIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agents
			SET status = 'REVOKED', revoked_at = ?
			WHERE node_id = ? AND status = 'ACTIVE'
		`, utcText(input.DeletedAt), input.NodeID); err != nil {
			return false, fmt.Errorf("revoke retired node agents: %w", err)
		}
		for _, agentID := range agentIDs {
			if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "AGENT_REVOKED", "AGENT", agentID, "SUCCEEDED", input.RequestID, input.DeletedAt); err != nil {
				return false, err
			}
		}
	}
	activeEnrollments, err := tx.ExecContext(ctx, `
		UPDATE agent_enrollment_tokens
		SET status = 'REVOKED'
		WHERE node_id = ? AND status = 'ACTIVE'
	`, input.NodeID)
	if err != nil {
		return false, fmt.Errorf("revoke retired node enrollments: %w", err)
	}
	revokedEnrollments, err := activeEnrollments.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read retired node enrollment revocation result: %w", err)
	}
	// 节点退役审计在同一事务中记录关联材料撤销；同一节点和请求不能重复写审计主键。
	return len(agentIDs) > 0 || revokedEnrollments > 0, nil
}

// IssueAgentEnrollment 为一个未归档节点签发一次性关联材料的摘要记录。
// 原始材料不写入 SQLite、审计或幂等记录；重复签发会撤销该节点尚未消费的旧材料。
func (s *Store) IssueAgentEnrollment(ctx context.Context, input AgentEnrollmentIssue) error {
	if err := validateAgentEnrollmentIssue(input); err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		if input.EnvironmentInspectionAuthorized {
			var active bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auth_subjects WHERE subject_id=? AND account_status='ACTIVE')`, input.ActorID).Scan(&active); err != nil || !active {
				return ErrEnrollmentRejected
			}
		}
		var managementState string
		err := tx.QueryRowContext(ctx, `
            SELECT management_state
            FROM execution_nodes
            WHERE node_id = ?
        `, input.NodeID).Scan(&managementState)
		if errors.Is(err, sql.ErrNoRows) || managementState == "ARCHIVED" {
			return ErrExecutionNodeNotFound
		}
		if err != nil {
			return fmt.Errorf("read enrollment node: %w", err)
		}
		replacedRows, err := tx.QueryContext(ctx, `
            SELECT agent_id
            FROM agents
            WHERE node_id = ? AND status = 'ACTIVE'
        `, input.NodeID)
		if err != nil {
			return fmt.Errorf("list agents replaced by enrollment: %w", err)
		}
		var replacedAgentIDs []string
		for replacedRows.Next() {
			var agentID string
			if err := replacedRows.Scan(&agentID); err != nil {
				replacedRows.Close()
				return fmt.Errorf("scan agent replaced by enrollment: %w", err)
			}
			replacedAgentIDs = append(replacedAgentIDs, agentID)
		}
		if err := replacedRows.Err(); err != nil {
			replacedRows.Close()
			return fmt.Errorf("iterate agents replaced by enrollment: %w", err)
		}
		if err := replacedRows.Close(); err != nil {
			return fmt.Errorf("close agents replaced by enrollment: %w", err)
		}
		if len(replacedAgentIDs) > 0 {
			if _, err := tx.ExecContext(ctx, `
                UPDATE agents
                SET status = 'REPLACED', revoked_at = ?
                WHERE node_id = ? AND status = 'ACTIVE'
            `, utcText(input.CreatedAt), input.NodeID); err != nil {
				return fmt.Errorf("replace prior active agents: %w", err)
			}
			for _, agentID := range replacedAgentIDs {
				if err := insertAudit(ctx, tx, "SUBJECT", input.ActorID, "AGENT_REPLACED", "AGENT", agentID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `
            UPDATE agent_enrollment_tokens
            SET status = 'REVOKED'
            WHERE node_id = ? AND status = 'ACTIVE'
        `, input.NodeID); err != nil {
			return fmt.Errorf("revoke prior active enrollments: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO agent_enrollment_tokens(
                enrollment_id, node_id, token_digest, status, expires_at, consumed_at,
                consumed_by_agent_id, created_by, created_at, environment_inspection_authorized
            ) VALUES (?, ?, ?, 'ACTIVE', ?, NULL, NULL, ?, ?, ?)
		`, input.EnrollmentID, input.NodeID, input.TokenDigest, utcText(input.ExpiresAt), input.ActorID, utcText(input.CreatedAt), input.EnvironmentInspectionAuthorized); err != nil {
			return fmt.Errorf("insert agent enrollment: %w", err)
		}
		return insertNodeEnrollmentInspectionAudit(ctx, tx, input)
	})
}

// ExchangeAgentEnrollment 原子消费一次性关联材料并建立不可变的 Agent 与节点绑定。
// 已消费材料只允许同一 Agent 使用同一机器凭据安全重试，不能再次关联其他机器。
func (s *Store) ExchangeAgentEnrollment(ctx context.Context, input AgentEnrollmentExchange) (AgentEnrollmentResult, error) {
	if err := validateAgentEnrollmentExchange(input); err != nil {
		return AgentEnrollmentResult{}, err
	}
	result := AgentEnrollmentResult{}
	expired := false
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var storedNodeID, status, expiresAt, consumedByAgentID string
		var tokenDigest []byte
		var inspectionAuthorized bool
		err := tx.QueryRowContext(ctx, `
            SELECT node_id, token_digest, status, expires_at, COALESCE(consumed_by_agent_id, ''), environment_inspection_authorized
            FROM agent_enrollment_tokens
            WHERE enrollment_id = ?
        `, input.EnrollmentID).Scan(&storedNodeID, &tokenDigest, &status, &expiresAt, &consumedByAgentID, &inspectionAuthorized)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEnrollmentRejected
		}
		if err != nil {
			return fmt.Errorf("read agent enrollment: %w", err)
		}
		if storedNodeID != input.NodeID || subtle.ConstantTimeCompare(tokenDigest, input.EnrollmentMaterialDigest) != 1 {
			return ErrEnrollmentRejected
		}
		if status == "CONSUMED" {
			if consumedByAgentID != input.AgentID {
				return ErrEnrollmentRejected
			}
			identity, identityErr := authenticateAgentDigest(ctx, tx, input.CredentialDigest)
			if identityErr != nil || identity.AgentID != input.AgentID || identity.NodeID != input.NodeID {
				return ErrEnrollmentRejected
			}
			runtimeConfiguration, runtimeErr := loadAgentEnrollmentRuntimeConfiguration(ctx, tx, input.NodeID)
			if runtimeErr != nil {
				return runtimeErr
			}
			result = AgentEnrollmentResult{AgentID: input.AgentID, NodeID: input.NodeID, Replayed: true, RuntimeConfiguration: runtimeConfiguration}
			return nil
		}
		if status != "ACTIVE" {
			return ErrEnrollmentRejected
		}
		expires, parseErr := time.Parse(time.RFC3339Nano, expiresAt)
		if parseErr != nil {
			return fmt.Errorf("parse enrollment expiry: %w", parseErr)
		}
		if !input.ExchangedAt.Before(expires.UTC()) {
			if _, updateErr := tx.ExecContext(ctx, `
                UPDATE agent_enrollment_tokens
                SET status = 'EXPIRED'
                WHERE enrollment_id = ? AND status = 'ACTIVE'
			`, input.EnrollmentID); updateErr != nil {
				return fmt.Errorf("expire agent enrollment: %w", updateErr)
			}
			// 过期状态必须先随短事务提交；直接返回拒绝错误会被 withWrite 回滚。
			expired = true
			return nil
		}
		runtimeConfiguration, runtimeErr := loadAgentEnrollmentRuntimeConfiguration(ctx, tx, input.NodeID)
		if runtimeErr != nil {
			return runtimeErr
		}
		var activeAgentID string
		err = tx.QueryRowContext(ctx, `
            SELECT agent_id
            FROM agents
            WHERE node_id = ? AND status = 'ACTIVE'
        `, input.NodeID).Scan(&activeAgentID)
		if err == nil {
			return ErrAgentAlreadyAssociated
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read active node agent: %w", err)
		}
		var existingAgentID string
		err = tx.QueryRowContext(ctx, `SELECT agent_id FROM agents WHERE agent_id = ?`, input.AgentID).Scan(&existingAgentID)
		if err == nil {
			return ErrEnrollmentRejected
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read existing agent: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO agents(
                agent_id, node_id, credential_digest, credential_revision, status,
                protocol_version, boot_id, last_heartbeat_at, capacity_total, capacity_used,
                facts_json, facts_revision, created_at, revoked_at, environment_inspection_authorized
            ) VALUES (?, ?, ?, 1, 'ACTIVE', ?, NULL, NULL, 1, 0, NULL, 0, ?, NULL, ?)
        `, input.AgentID, input.NodeID, input.CredentialDigest, input.ProtocolVersion, utcText(input.ExchangedAt), inspectionAuthorized); err != nil {
			return fmt.Errorf("insert enrolled agent: %w", err)
		}
		consumed, err := tx.ExecContext(ctx, `
            UPDATE agent_enrollment_tokens
            SET status = 'CONSUMED', consumed_at = ?, consumed_by_agent_id = ?
            WHERE enrollment_id = ? AND status = 'ACTIVE'
        `, utcText(input.ExchangedAt), input.AgentID, input.EnrollmentID)
		if err != nil {
			return fmt.Errorf("consume agent enrollment: %w", err)
		}
		count, err := consumed.RowsAffected()
		if err != nil {
			return fmt.Errorf("read agent enrollment consumption: %w", err)
		}
		if count != 1 {
			return ErrEnrollmentRejected
		}
		// 新身份的事实版本从零开始；清除旧检查，防止首份事实碰巧同号而沿用旧身份结论。
		reset, err := tx.ExecContext(ctx, `UPDATE execution_nodes
			SET environment_check_id=NULL, environment_check_status='NOT_CHECKED', environment_check_code=NULL,
				environment_check_facts_revision=NULL, environment_check_requested_at=NULL, environment_check_completed_at=NULL,
				revision=revision+1, updated_at=? WHERE node_id=? AND management_state!='ARCHIVED'`, utcText(input.ExchangedAt), input.NodeID)
		if err != nil {
			return fmt.Errorf("invalidate prior agent environment check: %w", err)
		}
		if count, err := reset.RowsAffected(); err != nil || count != 1 {
			return ErrEnrollmentRejected
		}
		runtimeConfiguration.Revision++
		if err := insertAudit(ctx, tx, "AGENT", input.AgentID, "AGENT_ENROLLED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.ExchangedAt); err != nil {
			return err
		}
		result = AgentEnrollmentResult{AgentID: input.AgentID, NodeID: input.NodeID, RuntimeConfiguration: runtimeConfiguration}
		return nil
	})
	if err != nil {
		return AgentEnrollmentResult{}, err
	}
	if expired {
		return AgentEnrollmentResult{}, ErrEnrollmentRejected
	}
	return result, err
}

// loadAgentEnrollmentRuntimeConfiguration 在关联材料或机器身份已验证后读取绑定节点配置。
// 配置不允许为空或跨平台，避免 Agent 退化到环境变量或 PATH；同步只允许既定结构化配置。
func loadAgentEnrollmentRuntimeConfiguration(ctx context.Context, tx *sql.Tx, nodeID string) (AgentEnrollmentRuntimeConfiguration, error) {
	var configuration AgentEnrollmentRuntimeConfiguration
	var allowedRootsJSON, managementState string
	err := tx.QueryRowContext(ctx, `
		SELECT platform, allowed_roots_json, tool_home, java_path, revision, management_state
		FROM execution_nodes
		WHERE node_id = ?
	`, nodeID).Scan(&configuration.Platform, &allowedRootsJSON, &configuration.ToolHome, &configuration.JavaPath, &configuration.Revision, &managementState)
	if errors.Is(err, sql.ErrNoRows) || managementState == "ARCHIVED" {
		return AgentEnrollmentRuntimeConfiguration{}, ErrEnrollmentRejected
	}
	if err != nil {
		return AgentEnrollmentRuntimeConfiguration{}, fmt.Errorf("read enrollment target node: %w", err)
	}
	if err := json.Unmarshal([]byte(allowedRootsJSON), &configuration.AllowedRoots); err != nil ||
		!ValidateExecutionNodeRuntimeConfiguration(configuration.Platform, configuration.AllowedRoots, configuration.ToolHome, configuration.JavaPath) {
		return AgentEnrollmentRuntimeConfiguration{}, ErrEnrollmentRejected
	}
	configuration.Digest = executionNodeRuntimeConfigurationDigest(configuration.Platform, configuration.ToolHome, configuration.JavaPath, configuration.AllowedRoots)
	if configuration.Digest == "" {
		return AgentEnrollmentRuntimeConfiguration{}, ErrEnrollmentRejected
	}
	return configuration, nil
}

// AuthenticateAgent 只校验机器凭据摘要与当前有效绑定，不接受浏览器身份或请求体声明替代。
func (s *Store) AuthenticateAgent(ctx context.Context, credentialDigest []byte) (AgentIdentity, error) {
	if s == nil || s.db == nil || len(credentialDigest) != sha256.Size {
		return AgentIdentity{}, ErrAgentAuthenticationFailed
	}
	return authenticateAgentDigest(ctx, s.db, credentialDigest)
}

func authenticateAgentDigest(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, credentialDigest []byte) (AgentIdentity, error) {
	var identity AgentIdentity
	var storedDigest []byte
	err := queryer.QueryRowContext(ctx, `
        SELECT a.agent_id, a.node_id, a.protocol_version, a.credential_digest
        FROM agents AS a
        JOIN execution_nodes AS n ON n.node_id = a.node_id
        WHERE a.status = 'ACTIVE' AND n.management_state != 'ARCHIVED'
          AND a.credential_digest = ?
    `, credentialDigest).Scan(&identity.AgentID, &identity.NodeID, &identity.ProtocolVersion, &storedDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentIdentity{}, ErrAgentAuthenticationFailed
	}
	if err != nil {
		return AgentIdentity{}, fmt.Errorf("read agent identity: %w", err)
	}
	if subtle.ConstantTimeCompare(storedDigest, credentialDigest) != 1 {
		return AgentIdentity{}, ErrAgentAuthenticationFailed
	}
	return identity, nil
}

// RecordAgentHeartbeat 只更新当前 Agent 在线与环境事实，不产生环境检查成功或任务可执行结论。
// 控制面接收时间是在线状态的唯一权威时间，Agent 观测时间仅用于展示事实采样时刻。
func (s *Store) RecordAgentHeartbeat(ctx context.Context, input AgentHeartbeat) (int64, error) {
	if err := validateAgentHeartbeat(input); err != nil {
		return 0, err
	}
	factsJSON, err := encodeAgentEnvironmentFacts(input.Facts)
	if err != nil {
		return 0, err
	}
	requestDigest, err := agentHeartbeatRequestDigest(input, factsJSON)
	if err != nil {
		return 0, err
	}
	var factsRevision int64
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		var previousRequestID, previousRequestDigest, previousBootID, previousFactsJSON sql.NullString
		var previousCapacityTotal, previousCapacityUsed int
		readErr := tx.QueryRowContext(ctx, `
            SELECT facts_revision, last_heartbeat_request_id, last_heartbeat_request_digest,
                   boot_id, capacity_total, capacity_used, facts_json
            FROM agents
            WHERE agent_id = ? AND node_id = ? AND status = 'ACTIVE' AND protocol_version = ?
              AND EXISTS (
                  SELECT 1 FROM execution_nodes
                  WHERE execution_nodes.node_id = agents.node_id
                    AND execution_nodes.management_state != 'ARCHIVED'
              )
		`, input.AgentID, input.NodeID, input.ProtocolVersion).Scan(
			&factsRevision, &previousRequestID, &previousRequestDigest, &previousBootID,
			&previousCapacityTotal, &previousCapacityUsed, &previousFactsJSON,
		)
		if errors.Is(readErr, sql.ErrNoRows) {
			return ErrAgentHeartbeatRejected
		}
		if readErr != nil {
			return fmt.Errorf("read prior agent heartbeat: %w", readErr)
		}
		if previousRequestID.Valid && previousRequestID.String == input.RequestID {
			if previousRequestDigest.Valid && subtle.ConstantTimeCompare([]byte(previousRequestDigest.String), []byte(requestDigest)) == 1 {
				return nil
			}
			return ErrAgentHeartbeatConflict
		}
		bootChanged := previousBootID.Valid && previousBootID.String != input.BootID
		factsChanged := true
		var retainedInspection *nodefacts.RuntimeInspection
		if previousFactsJSON.Valid {
			previousFacts, decodeErr := decodeAgentEnvironmentFacts(previousFactsJSON.String)
			if decodeErr != nil {
				return fmt.Errorf("decode prior agent environment facts: %w", decodeErr)
			}
			factsChanged = !sameAgentEnvironmentFacts(previousFacts, input.Facts)
			if !bootChanged && !factsChanged {
				retainedInspection = previousFacts.RuntimeInspection
			}
		}
		factsRevisionIncrement := 0
		if !previousBootID.Valid || previousBootID.String != input.BootID ||
			factsChanged {
			factsRevisionIncrement = 1
		}
		// 检查回执与心跳属于独立事务；仅保存同一稳定事实的上次回执，请求摘要仍来自原始心跳。
		persistedFacts := input.Facts
		persistedFacts.RuntimeInspection = retainedInspection
		factsJSON, err := encodeAgentEnvironmentFacts(persistedFacts)
		if err != nil {
			return err
		}
		update, updateErr := tx.ExecContext(ctx, `
            UPDATE agents
            SET boot_id = ?, last_heartbeat_at = ?, capacity_total = 1, capacity_used = ?, execution_worker_limit = ?, execution_workers_active = ?,
                facts_json = ?, facts_revision = facts_revision + ?,
                last_heartbeat_request_id = ?, last_heartbeat_request_digest = ?
            WHERE agent_id = ? AND node_id = ? AND status = 'ACTIVE' AND protocol_version = ?
              AND EXISTS (
                  SELECT 1 FROM execution_nodes
                  WHERE execution_nodes.node_id = agents.node_id
                    AND execution_nodes.management_state != 'ARCHIVED'
              )
		`, input.BootID, utcText(input.ReceivedAt), min(1, input.CapacityUsed), input.CapacityTotal, input.CapacityUsed,
			factsJSON, factsRevisionIncrement, input.RequestID, requestDigest, input.AgentID, input.NodeID, input.ProtocolVersion)
		if updateErr != nil {
			return fmt.Errorf("record agent heartbeat: %w", updateErr)
		}
		count, updateErr := update.RowsAffected()
		if updateErr != nil {
			return fmt.Errorf("read agent heartbeat result: %w", updateErr)
		}
		if count != 1 {
			return ErrAgentHeartbeatRejected
		}
		if bootChanged {
			// 同一机器身份出现新启动标识时，旧进程与旧 Worker 是否仍受监管均不可证明。
			// 保留任务持久状态和租约，先附加核对标识，禁止页面把陈旧“运行中”误作可信执行。
			if err := markAgentRestartReconciliationRequiredTx(ctx, tx, input.AgentID, input.ReceivedAt, input.RequestID); err != nil {
				return err
			}
		}
		if updateErr := tx.QueryRowContext(ctx, `
            SELECT facts_revision FROM agents WHERE agent_id = ?
        `, input.AgentID).Scan(&factsRevision); updateErr != nil {
			return fmt.Errorf("read agent facts revision: %w", updateErr)
		}
		return nil
	})
	return factsRevision, err
}

// sameAgentEnvironmentFacts 只比较会改变固定运行时与冻结绑定含义的机器事实。
// 资源、活动执行和队列用于展示，其动态变化不能使已完成的环境检查或预检查失效。
func sameAgentEnvironmentFacts(left, right AgentEnvironmentFacts) bool {
	return left.OperatingSystem == right.OperatingSystem &&
		left.Architecture == right.Architecture &&
		left.AgentVersion == right.AgentVersion &&
		sameAgentStartedAt(left.StartedAt, right.StartedAt) &&
		sameRuntimeVersions(left.RuntimeVersions, right.RuntimeVersions) &&
		left.RuntimeConfigurationDigest == right.RuntimeConfigurationDigest
}

func sameAgentStartedAt(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func sameRuntimeVersions(left, right *nodefacts.RuntimeVersions) bool {
	// 安装版本属于稳定运行时事实；上传、执行序号与采样时间不参与检查失效判断。
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return bytes.Equal(leftJSON, rightJSON)
}

// agentHeartbeatRequestDigest 只从 Agent 主动上报的稳定字段计算摘要。
// 控制面接收时间不参与摘要，确保网络响应丢失后的同一请求重发不会推进环境事实版本。
func agentHeartbeatRequestDigest(input AgentHeartbeat, factsJSON string) (string, error) {
	payload, err := json.Marshal(struct {
		AgentID         string `json:"agentId"`
		NodeID          string `json:"nodeId"`
		ProtocolVersion string `json:"protocolVersion"`
		BootID          string `json:"bootId"`
		RequestID       string `json:"requestId"`
		ObservedAt      string `json:"observedAt"`
		CapacityTotal   int    `json:"capacityTotal"`
		CapacityUsed    int    `json:"capacityUsed"`
		FactsJSON       string `json:"factsJson"`
	}{
		AgentID: input.AgentID, NodeID: input.NodeID, ProtocolVersion: input.ProtocolVersion, BootID: input.BootID,
		RequestID: input.RequestID, ObservedAt: input.ObservedAt.UTC().Format(time.RFC3339Nano),
		CapacityTotal: input.CapacityTotal, CapacityUsed: input.CapacityUsed, FactsJSON: factsJSON,
	})
	if err != nil {
		return "", fmt.Errorf("encode agent heartbeat request digest: %w", err)
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

// scanExecutionNode 统一解析 SQLite 中的声明配置与受认证 Agent 当前事实。
// Agent 事实解析失败时拒绝返回不完整投影，避免把损坏数据误显示为机器已关联或环境可用。
func scanExecutionNode(row interface{ Scan(...any) error }) (ExecutionNode, error) {
	var node ExecutionNode
	var allowedRootsJSON, createdAt, updatedAt string
	var environmentCheckRequestedAt, environmentCheckCompletedAt sql.NullString
	var agentID, protocolVersion, bootID, lastHeartbeatAt, factsJSON sql.NullString
	var factsRevision, capacityTotal, capacityUsed sql.NullInt64
	var inspectionAuthorized sql.NullBool
	var budgetPolicyJSON string
	if err := row.Scan(&node.NodeID, &node.DisplayName, &node.Platform, &node.ManagementState, &allowedRootsJSON, &node.ToolHome, &node.JavaPath,
		&node.EnvironmentCheck.CheckID, &node.EnvironmentCheck.Status, &node.EnvironmentCheck.Code,
		&node.EnvironmentCheck.FactsRevision, &environmentCheckRequestedAt, &environmentCheckCompletedAt,
		&node.Revision, &createdAt, &updatedAt,
		&agentID, &protocolVersion, &bootID, &lastHeartbeatAt,
		&factsRevision, &capacityTotal, &capacityUsed, &factsJSON, &budgetPolicyJSON, &inspectionAuthorized); err != nil {
		return ExecutionNode{}, err
	}
	if err := json.Unmarshal([]byte(budgetPolicyJSON), &node.BudgetPolicy); err != nil {
		return ExecutionNode{}, err
	}
	if err := json.Unmarshal([]byte(allowedRootsJSON), &node.AllowedRoots); err != nil {
		return ExecutionNode{}, fmt.Errorf("decode execution node roots: %w", err)
	}
	var err error
	node.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return ExecutionNode{}, fmt.Errorf("parse execution node creation time: %w", err)
	}
	node.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return ExecutionNode{}, fmt.Errorf("parse execution node update time: %w", err)
	}
	if environmentCheckRequestedAt.Valid {
		parsed, parseErr := time.Parse(time.RFC3339Nano, environmentCheckRequestedAt.String)
		if parseErr != nil {
			return ExecutionNode{}, fmt.Errorf("parse execution node environment check request time: %w", parseErr)
		}
		node.EnvironmentCheck.RequestedAt = &parsed
	}
	if environmentCheckCompletedAt.Valid {
		parsed, parseErr := time.Parse(time.RFC3339Nano, environmentCheckCompletedAt.String)
		if parseErr != nil {
			return ExecutionNode{}, fmt.Errorf("parse execution node environment check completion time: %w", parseErr)
		}
		node.EnvironmentCheck.CompletedAt = &parsed
	}
	if agentID.Valid {
		agent := &ExecutionNodeAgent{AgentID: agentID.String, ProtocolVersion: protocolVersion.String, BootID: bootID.String, EnvironmentInspectionAuthorized: inspectionAuthorized.Valid && inspectionAuthorized.Bool}
		if factsRevision.Valid {
			agent.FactsRevision = factsRevision.Int64
		}
		if capacityTotal.Valid {
			agent.CapacityTotal = int(capacityTotal.Int64)
		}
		if capacityUsed.Valid {
			agent.CapacityUsed = int(capacityUsed.Int64)
		}
		if lastHeartbeatAt.Valid {
			parsedHeartbeatAt, parseErr := time.Parse(time.RFC3339Nano, lastHeartbeatAt.String)
			if parseErr != nil {
				return ExecutionNode{}, fmt.Errorf("parse agent heartbeat time: %w", parseErr)
			}
			agent.LastHeartbeatAt = &parsedHeartbeatAt
		}
		if factsJSON.Valid {
			facts, parseErr := decodeAgentEnvironmentFacts(factsJSON.String)
			if parseErr != nil {
				return ExecutionNode{}, parseErr
			}
			agent.EnvironmentFacts = facts
		}
		node.Agent = agent
	}
	return node, nil
}

type persistedAgentEnvironmentFacts struct {
	Host                       *nodefacts.HostInventory        `json:"host,omitempty"`
	RuntimeInspection          *nodefacts.RuntimeInspection    `json:"runtimeInspection,omitempty"`
	StartedAt                  *time.Time                      `json:"startedAt,omitempty"`
	RuntimeVersions            *nodefacts.RuntimeVersions      `json:"runtimeVersions,omitempty"`
	ExecutionObservation       *nodefacts.ExecutionObservation `json:"executionObservation,omitempty"`
	LogQueue                   *nodefacts.LogQueue             `json:"logQueue,omitempty"`
	MemoryTotalBytes           uint64                          `json:"memoryTotalBytes,omitempty"`
	MemoryAvailableBytes       uint64                          `json:"memoryAvailableBytes,omitempty"`
	OperatingSystem            string                          `json:"operatingSystem"`
	Architecture               string                          `json:"architecture"`
	AgentVersion               string                          `json:"agentVersion"`
	ObservedAt                 string                          `json:"observedAt"`
	CPUUsagePercent            *int                            `json:"cpuUsagePercent,omitempty"`
	MemoryUsagePercent         *int                            `json:"memoryUsagePercent,omitempty"`
	RuntimeConfigurationDigest string                          `json:"runtimeConfigurationDigest,omitempty"`
	DataRootUsages             []AgentDataRootUsage            `json:"dataRootUsages,omitempty"`
}

func encodeAgentEnvironmentFacts(facts AgentEnvironmentFacts) (string, error) {
	payload, err := json.Marshal(persistedAgentEnvironmentFacts{
		Host: facts.Host, RuntimeInspection: facts.RuntimeInspection,
		StartedAt: facts.StartedAt, RuntimeVersions: facts.RuntimeVersions,
		ExecutionObservation: facts.ExecutionObservation, LogQueue: facts.LogQueue,
		MemoryTotalBytes: facts.MemoryTotalBytes, MemoryAvailableBytes: facts.MemoryAvailableBytes,
		OperatingSystem: facts.OperatingSystem, Architecture: facts.Architecture, AgentVersion: facts.AgentVersion,
		ObservedAt: facts.ObservedAt.UTC().Format(time.RFC3339Nano), CPUUsagePercent: facts.CPUUsagePercent,
		MemoryUsagePercent: facts.MemoryUsagePercent, RuntimeConfigurationDigest: facts.RuntimeConfigurationDigest,
		DataRootUsages: append([]AgentDataRootUsage(nil), facts.DataRootUsages...),
	})
	if err != nil {
		return "", fmt.Errorf("encode agent environment facts: %w", err)
	}
	return string(payload), nil
}

func decodeAgentEnvironmentFacts(raw string) (AgentEnvironmentFacts, error) {
	var payload persistedAgentEnvironmentFacts
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return AgentEnvironmentFacts{}, fmt.Errorf("decode agent environment facts: %w", err)
	}
	observedAt, err := time.Parse(time.RFC3339Nano, payload.ObservedAt)
	if err != nil {
		return AgentEnvironmentFacts{}, fmt.Errorf("parse agent fact observation time: %w", err)
	}
	facts := AgentEnvironmentFacts{
		Host: payload.Host, RuntimeInspection: payload.RuntimeInspection,
		StartedAt: payload.StartedAt, RuntimeVersions: payload.RuntimeVersions,
		ExecutionObservation: payload.ExecutionObservation, LogQueue: payload.LogQueue,
		MemoryTotalBytes: payload.MemoryTotalBytes, MemoryAvailableBytes: payload.MemoryAvailableBytes,
		OperatingSystem: payload.OperatingSystem, Architecture: payload.Architecture, AgentVersion: payload.AgentVersion,
		ObservedAt: observedAt.UTC(), CPUUsagePercent: payload.CPUUsagePercent, MemoryUsagePercent: payload.MemoryUsagePercent,
		RuntimeConfigurationDigest: payload.RuntimeConfigurationDigest, DataRootUsages: append([]AgentDataRootUsage(nil), payload.DataRootUsages...),
	}
	if err := validateAgentEnvironmentFacts(facts); err != nil {
		return AgentEnvironmentFacts{}, fmt.Errorf("invalid stored agent environment facts: %w", err)
	}
	return facts, nil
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
			if err := insertAudit(ctx, tx, "SYSTEM", "local-mvp", "DATA_SOURCE_LOCAL_SYNTHETIC_TEST_REVOKED", "DATA_SOURCE", dataSourceID, "SUCCEEDED", requestID, revokedAt); err != nil {
				return err
			}
			revoked++
		}
		return nil
	})
	return revoked, err
}

// CreateExportDraft 原子保存首条切片草稿、审计和创建幂等结果。
// 数据源必须启用且当前连接配置已有成功测试事实，归档、禁用或未验证数据源不能形成新的导出草稿。
func (s *Store) CreateExportDraft(ctx context.Context, input ExportDraftCreate) (ExportDraftCreateResult, error) {
	if err := validateExportDraftCreate(input); err != nil {
		return ExportDraftCreateResult{}, err
	}
	result := ExportDraftCreateResult{DraftID: input.DraftID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var digest, existingID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = 'CREATE_EXPORT_DRAFT' AND idempotency_key = ?
        `, input.OwnerSubjectID, input.IdempotencyKey).Scan(&digest, &existingID)
		if err == nil {
			if digest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.DraftID, result.Replayed = existingID, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read export draft idempotency: %w", err)
		}
		insert, err := tx.ExecContext(ctx, `
            INSERT INTO export_drafts(
                draft_id, owner_subject_id, data_source_id, node_id, revision,
                tool_version, metadata_version, capability_version, config_version, config_json,
                config_fingerprint, invalidation_json,
                object_scope_json, content_selection_json, data_format_json, output_config_json,
                performance_config_json, filter_config_json, ddl_behavior_json,
                source_task_id, source_derivation, created_at, updated_at
            )
            SELECT ?, ?, ?, NULLIF(?, ''), 1, ?, ?, ?, ?, ?, ?, ?,
                   COALESCE(NULLIF(?, ''), '{}'), COALESCE(NULLIF(?, ''), '{}'), COALESCE(NULLIF(?, ''), '{}'),
                   COALESCE(NULLIF(?, ''), '{}'), COALESCE(NULLIF(?, ''), '{}'), COALESCE(NULLIF(?, ''), '{}'),
                   COALESCE(NULLIF(?, ''), '{}'), NULLIF(?, ''), NULLIF(?, ''), ?, ?
            WHERE EXISTS (
                SELECT 1 FROM data_sources
                WHERE data_source_id = ? AND state = 'ENABLED'
                  AND last_test_status = 'SUCCEEDED' AND last_test_source = 'AGENT_JDBC'
            )
              AND ((? = '' AND ? = ?) OR EXISTS (SELECT 1 FROM execution_nodes WHERE node_id = ? AND management_state = 'ENABLED'))
        `, input.DraftID, input.OwnerSubjectID, input.DataSourceID, input.NodeID,
			input.ToolVersion, input.MetadataVersion, input.CapabilityVersion, input.ConfigVersion, input.ConfigJSON,
			input.ConfigFingerprint, input.InvalidationJSON,
			input.ObjectScopeJSON, input.ContentSelectionJSON, input.DataFormatJSON, input.OutputConfigJSON,
			input.PerformanceConfigJSON, input.FilterConfigJSON, input.DDLBehaviorJSON,
			input.SourceTaskID, input.SourceDerivation,
			utcText(input.CreatedAt), utcText(input.UpdatedAt),
			input.DataSourceID, input.NodeID, input.CapabilityVersion, ExportEditingCapabilityVersion, input.NodeID)
		if err != nil {
			return fmt.Errorf("insert export draft: %w", err)
		}
		affected, err := insert.RowsAffected()
		if err != nil {
			return fmt.Errorf("read export draft insert result: %w", err)
		}
		if affected != 1 {
			return ErrDataSourceNotFound
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.OwnerSubjectID, "EXPORT_DRAFT_CREATED", "EXPORT_DRAFT", input.DraftID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
			return err
		}
		if input.SourceTaskID != "" {
			if err := insertAudit(ctx, tx, "SUBJECT", input.OwnerSubjectID, "TASK_DRAFT_DERIVED", "TASK", input.SourceTaskID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, 'CREATE_EXPORT_DRAFT', ?, ?, 201, 'EXPORT_DRAFT', ?, '{}', ?, ?)
        `, input.OwnerSubjectID, input.IdempotencyKey, input.RequestDigest, input.DraftID,
			utcText(input.CreatedAt), utcText(input.CreatedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write export draft idempotency: %w", err)
		}
		return nil
	})
	return result, err
}

// GetExportDraft 返回草稿配置与版本事实；对象范围校验由控制面完成。
func (s *Store) GetExportDraft(ctx context.Context, draftID string) (ExportDraft, error) {
	if s == nil || s.db == nil {
		return ExportDraft{}, errors.New("SQLite store is nil")
	}
	var draft ExportDraft
	var createdAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
        SELECT draft_id, owner_subject_id, data_source_id, COALESCE(node_id, ''), revision,
               tool_version, metadata_version, capability_version, config_version, config_json,
               COALESCE(config_fingerprint, ''), invalidation_json,
               object_scope_json, content_selection_json, data_format_json, output_config_json,
               performance_config_json, filter_config_json, ddl_behavior_json,
               COALESCE(source_task_id, ''), COALESCE(source_derivation, ''),
               created_at, updated_at
        FROM export_drafts WHERE draft_id = ? AND deleted_at IS NULL AND draft_kind = 'OBDUMPER_EXPORT'
    `, draftID).Scan(&draft.DraftID, &draft.OwnerSubjectID, &draft.DataSourceID, &draft.NodeID, &draft.Revision,
		&draft.ToolVersion, &draft.MetadataVersion, &draft.CapabilityVersion, &draft.ConfigVersion, &draft.ConfigJSON,
		&draft.ConfigFingerprint, &draft.InvalidationJSON,
		&draft.ObjectScopeJSON, &draft.ContentSelectionJSON, &draft.DataFormatJSON, &draft.OutputConfigJSON,
		&draft.PerformanceConfigJSON, &draft.FilterConfigJSON, &draft.DDLBehaviorJSON,
		&draft.SourceTaskID, &draft.SourceDerivation,
		&createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ExportDraft{}, ErrDataSourceNotFound
	}
	if err != nil {
		return ExportDraft{}, fmt.Errorf("read export draft: %w", err)
	}
	var parseErr error
	if draft.CreatedAt, parseErr = time.Parse(time.RFC3339Nano, createdAt); parseErr != nil {
		return ExportDraft{}, fmt.Errorf("parse export draft create time: %w", parseErr)
	}
	if draft.UpdatedAt, parseErr = time.Parse(time.RFC3339Nano, updatedAt); parseErr != nil {
		return ExportDraft{}, fmt.Errorf("parse export draft update time: %w", parseErr)
	}
	draft.CreatedAt, draft.UpdatedAt = draft.CreatedAt.UTC(), draft.UpdatedAt.UTC()
	draft.SubmittedTaskID, err = s.submittedDraftTaskID(ctx, draft.OwnerSubjectID, draft.DraftID, draft.Revision)
	if err != nil {
		return ExportDraft{}, err
	}
	return draft, nil
}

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
		if err := tx.QueryRowContext(ctx, `SELECT capability_version FROM export_drafts WHERE draft_id=? AND revision=? AND deleted_at IS NULL`, input.DraftID, input.DraftRevision).Scan(&draftCapability); err != nil {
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
            FROM export_drafts d JOIN data_sources ds ON ds.data_source_id = d.data_source_id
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

// GetPrecheckRun 返回预检查的非敏感状态；权限与草稿所有权由控制面校验。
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

// ClaimNextPrecheck 由控制面在单个短事务内选择并领取当前 Agent 的下一条固定预检查。
// 请求不接受预检查标识；没有候选时返回 found=false，且不写入回执或租约。
func (s *Store) ClaimNextPrecheck(ctx context.Context, input PrecheckClaimNext) (PrecheckLeaseGrant, bool, error) {
	if err := validatePrecheckClaimNext(input); err != nil {
		return PrecheckLeaseGrant{}, false, err
	}
	var grant PrecheckLeaseGrant
	var claimed bool
	var outcomeErr error
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if _, err := expirePrechecksTx(ctx, tx, input.Now); err != nil {
			return err
		}
		if err := expireExecutionLeasesTx(ctx, tx, input.Now); err != nil {
			return err
		}
		receipt, replayed, err := readAgentPrecheckReceipt(ctx, tx, input.AgentID, input.RequestID)
		if err != nil {
			return err
		}
		if replayed {
			if receipt.Operation != "CLAIM" || receipt.RequestDigest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			grant, err = replayPrecheckLeaseGrant(ctx, tx, receipt)
			if err == nil {
				claimed = true
			}
			return err
		}

		var precheckID string
		err = tx.QueryRowContext(ctx, `
            SELECT precheck_id
            FROM precheck_runs
            WHERE status = 'PENDING'
              AND node_id = ?
              AND binding_agent_id = ?
              AND valid_until > ?
            ORDER BY created_at ASC, precheck_id ASC
            LIMIT 1
        `, input.NodeID, input.AgentID, utcText(input.Now)).Scan(&precheckID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("find next precheck: %w", err)
		}
		claim := PrecheckClaim{
			AgentID: input.AgentID, NodeID: input.NodeID, PrecheckID: precheckID, LeaseID: input.LeaseID,
			RequestID: input.RequestID, RequestDigest: input.RequestDigest, LeaseTTL: input.LeaseTTL, Now: input.Now,
		}
		grant, outcomeErr = claimPrecheckTx(ctx, tx, claim)
		if errors.Is(outcomeErr, ErrPrecheckLeaseExpired) {
			return nil
		}
		if outcomeErr == nil {
			claimed = true
		}
		return outcomeErr
	})
	if err != nil {
		return grant, claimed, err
	}
	return grant, claimed, outcomeErr
}

// claimPrecheckTx 在已经取得 SQLite 写事务后复验绑定并写入租约与回执。
// 任何状态或事实漂移均失败关闭，调用方只对已标记过期的结果提交事务以保存过期事实。
func claimPrecheckTx(ctx context.Context, tx *sql.Tx, input PrecheckClaim) (PrecheckLeaseGrant, error) {
	run, err := readStoredPrecheck(ctx, tx, input.PrecheckID)
	if err != nil {
		return PrecheckLeaseGrant{}, err
	}
	if run.Status == "EXPIRED" {
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseExpired
	}
	if !run.Binding.ValidUntil.After(input.Now) {
		if err := markPrecheckExpiredTx(ctx, tx, run.Binding.PrecheckID, input.Now); err != nil {
			return PrecheckLeaseGrant{}, err
		}
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseExpired
	}
	if run.Status != "PENDING" || run.Binding.NodeID != input.NodeID {
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseRejected
	}
	if err := validateCurrentPrecheckBinding(ctx, tx, input.AgentID, run.Binding); err != nil {
		return PrecheckLeaseGrant{}, err
	}
	executionContext, err := readPrecheckExecutionContext(ctx, tx, run.Binding)
	if err != nil {
		return PrecheckLeaseGrant{}, err
	}
	if err := ensurePrecheckAgentIdle(ctx, tx, input.AgentID); err != nil {
		return PrecheckLeaseGrant{}, err
	}
	expiresAt := input.Now.Add(input.LeaseTTL)
	if expiresAt.After(run.Binding.ValidUntil) {
		expiresAt = run.Binding.ValidUntil
	}
	if !expiresAt.After(input.Now) {
		if err := markPrecheckExpiredTx(ctx, tx, run.Binding.PrecheckID, input.Now); err != nil {
			return PrecheckLeaseGrant{}, err
		}
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseExpired
	}
	leaseEpoch := int64(1)
	updated, err := tx.ExecContext(ctx, `
        UPDATE precheck_runs
        SET agent_id = ?, status = 'LEASED', lease_id = ?, lease_epoch = ?, lease_expires_at = ?
        WHERE precheck_id = ? AND status = 'PENDING'
    `, input.AgentID, input.LeaseID, leaseEpoch, utcText(expiresAt), input.PrecheckID)
	if err != nil {
		return PrecheckLeaseGrant{}, fmt.Errorf("claim export precheck: %w", err)
	}
	affected, err := updated.RowsAffected()
	if err != nil {
		return PrecheckLeaseGrant{}, fmt.Errorf("read precheck claim result: %w", err)
	}
	if affected != 1 {
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseRejected
	}
	receipt := agentPrecheckReceipt{
		AgentID: input.AgentID, RequestID: input.RequestID, Operation: "CLAIM", RequestDigest: input.RequestDigest,
		PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: leaseEpoch,
		BindingDigest: run.Binding.BindingDigest, Status: "LEASED", ExpiresAt: expiresAt, CreatedAt: input.Now,
	}
	if err := insertAgentPrecheckReceipt(ctx, tx, receipt); err != nil {
		return PrecheckLeaseGrant{}, err
	}
	return PrecheckLeaseGrant{
		PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: leaseEpoch,
		ExpiresAt: expiresAt, Binding: run.Binding, ExecutionContext: executionContext,
	}, nil
}

// AcknowledgePrecheck 持久化 Agent 对固定检查清单和当前租约的确认。
// 确认只记录受控回执；它不接受结果、秘密或任何额外运行参数。
func (s *Store) AcknowledgePrecheck(ctx context.Context, input PrecheckAcknowledgement) (PrecheckLeaseGrant, error) {
	if err := validatePrecheckAcknowledgement(input); err != nil {
		return PrecheckLeaseGrant{}, err
	}
	var grant PrecheckLeaseGrant
	var outcomeErr error
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if _, err := expirePrechecksTx(ctx, tx, input.Now); err != nil {
			return err
		}
		receipt, found, err := readAgentPrecheckReceipt(ctx, tx, input.AgentID, input.RequestID)
		if err != nil {
			return err
		}
		if found {
			if receipt.Operation != "ACKNOWLEDGE" || receipt.RequestDigest != input.RequestDigest || receipt.PrecheckID != input.PrecheckID ||
				receipt.LeaseID != input.LeaseID || receipt.LeaseEpoch != input.LeaseEpoch ||
				receipt.BindingDigest != input.BindingDigest {
				return ErrIdempotencyConflict
			}
			grant, err = replayPrecheckLeaseGrant(ctx, tx, receipt)
			return err
		}

		run, err := readStoredPrecheck(ctx, tx, input.PrecheckID)
		if err != nil {
			return err
		}
		if run.Status == "EXPIRED" {
			outcomeErr = ErrPrecheckLeaseExpired
			return nil
		}
		if !run.Binding.ValidUntil.After(input.Now) || !run.LeaseExpiresAt.After(input.Now) {
			if err := markPrecheckExpiredTx(ctx, tx, run.Binding.PrecheckID, input.Now); err != nil {
				return err
			}
			outcomeErr = ErrPrecheckLeaseExpired
			return nil
		}
		if run.Status != "LEASED" || run.AgentID != input.AgentID || run.LeaseID != input.LeaseID ||
			run.LeaseEpoch != input.LeaseEpoch || run.Binding.BindingDigest != input.BindingDigest {
			return ErrPrecheckLeaseRejected
		}
		if err := validateCurrentPrecheckBinding(ctx, tx, input.AgentID, run.Binding); err != nil {
			return err
		}
		executionContext, err := readPrecheckExecutionContext(ctx, tx, run.Binding)
		if err != nil {
			return err
		}
		receipt = agentPrecheckReceipt{
			AgentID: input.AgentID, RequestID: input.RequestID, Operation: "ACKNOWLEDGE", RequestDigest: input.RequestDigest,
			PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: input.LeaseEpoch,
			BindingDigest: input.BindingDigest, Status: "ACKNOWLEDGED", ExpiresAt: run.LeaseExpiresAt, CreatedAt: input.Now,
		}
		if err := insertAgentPrecheckReceipt(ctx, tx, receipt); err != nil {
			return err
		}
		grant = PrecheckLeaseGrant{
			PrecheckID: run.Binding.PrecheckID, LeaseID: run.LeaseID, LeaseEpoch: run.LeaseEpoch,
			ExpiresAt: run.LeaseExpiresAt, Binding: run.Binding, ExecutionContext: executionContext,
		}
		return nil
	})
	if err != nil {
		return grant, err
	}
	return grant, outcomeErr
}

// ResolvePrecheckDatabaseConnection 在有效、已确认的预检查租约内返回仍加密的数据库连接材料。
// 该方法只保存无秘密请求回执和审计意图；AES-GCM 解密必须在事务外由受控控制面服务短时完成。
func (s *Store) ResolvePrecheckDatabaseConnection(ctx context.Context, input PrecheckSecretResolutionRequest) (EncryptedPrecheckDatabaseConnection, error) {
	if err := validatePrecheckSecretResolutionRequest(input); err != nil {
		return EncryptedPrecheckDatabaseConnection{}, err
	}
	var connection EncryptedPrecheckDatabaseConnection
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
		connection, err = s.readEncryptedPrecheckDatabaseConnection(ctx, tx, run.Binding)
		if err != nil {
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
			connection.Destroy()
			return err
		}
		if err := insertPrecheckSecretResolutionAudit(ctx, tx, input.AgentID, input.PrecheckID, input.RequestID, "EXPORT_PRECHECK_SECRET_RESOLVE_REQUESTED", "SUCCEEDED", input.Now); err != nil {
			connection.Destroy()
			return err
		}
		return nil
	})
	if err != nil {
		connection.Destroy()
		return EncryptedPrecheckDatabaseConnection{}, err
	}
	if outcomeErr != nil {
		connection.Destroy()
		return EncryptedPrecheckDatabaseConnection{}, outcomeErr
	}
	return connection, nil
}

// ResolvePrecheckStorageCredential 在有效、已确认预检查租约内解析对象存储凭据信封（EX-V1）。
// 它为 STORAGE_CREDENTIAL 独立写入无秘密请求回执和审计意图；本地输出或未绑定凭据的预检查
// 不允许调用该槽位，避免返回空结构被误解释为凭据检查已经通过。
func (s *Store) ResolvePrecheckStorageCredential(ctx context.Context, input PrecheckSecretResolutionRequest) (EncryptedExecutionStorageCredential, error) {
	if err := validatePrecheckSecretResolutionRequest(input); err != nil {
		return EncryptedExecutionStorageCredential{}, err
	}
	var storageCredential EncryptedExecutionStorageCredential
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
		if run.Binding.StorageCredentialID == "" || run.Binding.StorageCredentialRevision < 1 {
			return ErrPrecheckLeaseRejected
		}
		var provider, ownerSubjectID, dataSourceID, nodeID string
		var accessKeyCredentialID, accessKeyKeyID, secretKeyCredentialID, secretKeyKeyID string
		var accessKeyNonce, accessKeyCiphertext, secretKeyNonce, secretKeyCiphertext []byte
		err = tx.QueryRowContext(ctx, `
            SELECT sc.provider, p.storage_credential_revision, d.owner_subject_id, p.data_source_id, p.node_id,
                   ak.credential_id, ak.key_id, ak.nonce, ak.ciphertext,
                   sk.credential_id, sk.key_id, sk.nonce, sk.ciphertext
            FROM precheck_runs AS p
            JOIN export_drafts AS d
              ON d.draft_id = p.draft_id AND d.revision = p.draft_revision
             AND d.config_fingerprint = p.config_fingerprint AND d.data_source_id = p.data_source_id
             AND d.node_id = p.node_id
            JOIN storage_credentials AS sc
              ON sc.storage_credential_id = p.storage_credential_id
             AND sc.owner_subject_id = d.owner_subject_id
            JOIN storage_credential_revisions AS ak
              ON ak.storage_credential_id = sc.storage_credential_id
             AND ak.revision = p.storage_credential_revision
             AND ak.secret_type = 'STORAGE_ACCESS_KEY' AND ak.status IN ('ACTIVE', 'SUPERSEDED')
            JOIN storage_credential_revisions AS sk
              ON sk.storage_credential_id = sc.storage_credential_id
             AND sk.revision = p.storage_credential_revision
             AND sk.secret_type = 'STORAGE_SECRET_KEY' AND sk.status IN ('ACTIVE', 'SUPERSEDED')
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
			StorageCredentialID: run.Binding.StorageCredentialID, Provider: provider, Revision: storageCredential.Revision,
			OwnerSubjectID: ownerSubjectID, DataSourceID: dataSourceID, NodeID: nodeID,
			AccessKeyCredentialID: accessKeyCredentialID, AccessKeyKeyID: accessKeyKeyID, AccessKeyNonce: accessKeyNonce, AccessKeyCiphertext: accessKeyCiphertext,
			SecretKeyCredentialID: secretKeyCredentialID, SecretKeyKeyID: secretKeyKeyID, SecretKeyNonce: secretKeyNonce, SecretKeyCiphertext: secretKeyCiphertext,
		}
		executionContext, err := readPrecheckExecutionContext(ctx, tx, run.Binding)
		if err != nil || !oneOf(executionContext.OutputKind, "OSS", "S3", "COS", "OBS") || executionContext.OutputKind != provider ||
			ownerSubjectID == "" || dataSourceID != run.Binding.DataSourceID || nodeID != run.Binding.NodeID {
			return ErrPrecheckLeaseRejected
		}
		if found {
			return nil
		}
		if err := insertPrecheckSecretResolutionReceipt(ctx, tx, precheckSecretResolutionReceipt{
			AgentID: input.AgentID, RequestID: input.RequestID, RequestDigest: input.RequestDigest,
			PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: input.LeaseEpoch,
			BindingDigest: input.BindingDigest, Status: "AUTHORIZED", CreatedAt: input.Now,
		}); err != nil {
			storageCredential.Destroy()
			return err
		}
		if err := insertPrecheckSecretResolutionAudit(ctx, tx, input.AgentID, input.PrecheckID, input.RequestID, "EXPORT_PRECHECK_SECRET_RESOLVE_REQUESTED", "SUCCEEDED", input.Now); err != nil {
			storageCredential.Destroy()
			return err
		}
		return nil
	})
	if err != nil {
		storageCredential.Destroy()
		return EncryptedExecutionStorageCredential{}, err
	}
	if outcomeErr != nil {
		storageCredential.Destroy()
		return EncryptedExecutionStorageCredential{}, outcomeErr
	}
	return storageCredential, nil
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
			if tx.QueryRowContext(ctx, `SELECT check_kind FROM precheck_runs WHERE precheck_id=?`, input.PrecheckID).Scan(&kind) != nil || kind == "DIRECT_LOAD_FILES" || kind == "DIRECT_LOAD_PREFLIGHT" && !s.directLoadProbeEnabled.Load() {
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
		if receipt.Status == "RESOLVED" {
			if input.Succeeded {
				return nil
			}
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
			if receipt.Status != "FAILED" {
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
			if receipt.Status != "FAILED" {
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
		// 资源政策由控制面拥有；Agent 不能以伪造通过覆盖缺失或不足的节点额度。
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
// 控制面可在同一有效租约内重新从密文解密，但绝不将先前的明文响应写入该表。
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
	if err := tx.QueryRowContext(ctx, `SELECT check_kind FROM precheck_runs WHERE precheck_id=?`, binding.PrecheckID).Scan(&checkKind); err != nil || oneOf(checkKind, "NORMAL_IMPORT_FILES", "DIRECT_LOAD_FILES") || checkKind == "DIRECT_LOAD_PREFLIGHT" && !s.directLoadProbeEnabled.Load() {
		return EncryptedPrecheckDatabaseConnection{}, ErrPrecheckLeaseRejected
	}
	var connection EncryptedPrecheckDatabaseConnection
	var connectionKind, username, tenantName, clusterName string
	connection.CheckKind = checkKind
	err := tx.QueryRowContext(ctx, `
        SELECT ds.host, ds.port, ds.connection_kind, ds.username, ds.tenant_name, ds.cluster_name,
               cr.key_id, cr.nonce, cr.ciphertext,
               d.owner_subject_id, d.node_id
        FROM export_drafts AS d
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

func validateCurrentPrecheckBinding(ctx context.Context, tx *sql.Tx, agentID string, binding PrecheckBinding) error {
	if binding.SysCredentialID != "" {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM data_sources AS ds JOIN sys_credential_revisions AS cr ON cr.credential_id = ds.sys_credential_id AND cr.revision = ds.sys_credential_revision WHERE ds.data_source_id = ? AND ds.sys_credential_id = ? AND ds.sys_credential_revision = ? AND cr.status = 'ACTIVE'`, binding.DataSourceID, binding.SysCredentialID, binding.SysCredentialRevision).Scan(&count); err != nil || count != 1 {
			return ErrPrecheckLeaseRejected
		}
	}
	if err := validatePrecheckBinding(binding); err != nil {
		return ErrPrecheckLeaseRejected
	}
	var factsRevision int64
	err := tx.QueryRowContext(ctx, `
        SELECT a.facts_revision
        FROM agents AS a
        JOIN execution_nodes AS n ON n.node_id = a.node_id
        WHERE a.agent_id = ? AND a.node_id = ? AND a.status = 'ACTIVE'
          AND n.management_state = 'ENABLED'
    `, agentID, binding.NodeID).Scan(&factsRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPrecheckLeaseRejected
	}
	if err != nil {
		return fmt.Errorf("read current precheck agent facts: %w", err)
	}
	if agentID != binding.BindingAgentID || factsRevision != binding.NodeFactsRevision {
		return ErrPrecheckLeaseRejected
	}
	var draftRevision, credentialRevision int64
	var configFingerprint, dataSourceID, draftNodeID, credentialID, dataSourceState, lastTestStatus, lastTestSource, credentialStatus, nodeState string
	err = tx.QueryRowContext(ctx, `
        SELECT d.revision, d.config_fingerprint, d.data_source_id, d.node_id,
               ds.credential_id, ds.current_credential_revision, ds.state,
               COALESCE(ds.last_test_status, ''), COALESCE(ds.last_test_source, ''),
               cr.status, n.management_state
        FROM export_drafts AS d
        JOIN data_sources AS ds ON ds.data_source_id = d.data_source_id
        JOIN credential_revisions AS cr
          ON cr.credential_id = ds.credential_id
         AND cr.revision = ds.current_credential_revision
        JOIN execution_nodes AS n ON n.node_id = d.node_id
        WHERE d.draft_id = ? AND d.deleted_at IS NULL
    `, binding.DraftID).Scan(
		&draftRevision, &configFingerprint, &dataSourceID, &draftNodeID,
		&credentialID, &credentialRevision, &dataSourceState,
		&lastTestStatus, &lastTestSource, &credentialStatus, &nodeState,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPrecheckLeaseRejected
	}
	if err != nil {
		return fmt.Errorf("read current precheck data source binding: %w", err)
	}
	if draftRevision != binding.DraftRevision || configFingerprint != binding.ConfigFingerprint ||
		dataSourceID != binding.DataSourceID || draftNodeID != binding.NodeID ||
		credentialID != binding.CredentialID || credentialRevision != binding.CredentialRevision ||
		dataSourceState != "ENABLED" || lastTestStatus != "SUCCEEDED" || lastTestSource != "AGENT_JDBC" ||
		credentialStatus != "ACTIVE" || nodeState != "ENABLED" {
		return ErrPrecheckLeaseRejected
	}
	expectedDigest, err := precheckBindingDigest(binding)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(expectedDigest), []byte(binding.BindingDigest)) != 1 {
		return ErrPrecheckLeaseRejected
	}
	return nil
}

// readPrecheckExecutionContext 只从仍与冻结绑定一致的草稿和节点读取固定本地检查输入。
// Agent 不会从浏览器、命令行或秘密槽位请求中获得这些字段，因此无法借此扩展检查范围。
// v5 草稿解析为单表 DATA_ONLY 上下文；v6 标准文档按范围与内容泛化为对象清单。
func readPrecheckExecutionContext(ctx context.Context, tx *sql.Tx, binding PrecheckBinding) (PrecheckExecutionContext, error) {
	var configVersion, configJSON, compatibilityMode, platform, allowedRootsJSON string
	err := tx.QueryRowContext(ctx, `
        SELECT d.config_version, d.config_json, s.compatibility_mode, n.platform, n.allowed_roots_json
        FROM export_drafts AS d
        JOIN data_sources AS s ON s.data_source_id = d.data_source_id
        JOIN execution_nodes AS n ON n.node_id = d.node_id
        WHERE d.draft_id = ? AND d.revision = ? AND d.config_fingerprint = ?
          AND d.data_source_id = ? AND d.node_id = ? AND n.management_state = 'ENABLED'
    `, binding.DraftID, binding.DraftRevision, binding.ConfigFingerprint, binding.DataSourceID, binding.NodeID).Scan(
		&configVersion, &configJSON, &compatibilityMode, &platform, &allowedRootsJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
	}
	if err != nil {
		return PrecheckExecutionContext{}, fmt.Errorf("read precheck execution context: %w", err)
	}
	if configVersion == directload.ConfigVersion {
		return directLoadContext(ctx, tx, binding, configJSON, compatibilityMode, platform, allowedRootsJSON)
	}
	if configVersion == importdomain.ConfigVersion {
		return normalImportContext(ctx, tx, binding, configJSON, compatibilityMode, platform, allowedRootsJSON)
	}
	executionContext, ok := parsePrecheckExecutionContext(configVersion, configJSON)
	if ok && executionContext.AddExtraMessage != (binding.SysCredentialID != "" && binding.SysCredentialRevision > 0) {
		return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
	}
	if !ok || !precheckcontract.ValidSelectionIdentifiers(executionContext.IncludeColumnNames) || !precheckcontract.ValidSelectionIdentifiers(executionContext.ExcludeColumnNames) || !precheckcontract.ValidSelectionIdentifiers(executionContext.Partitions) || (compatibilityMode != "MYSQL" && compatibilityMode != "ORACLE") ||
		!validPrecheckObjectName(executionContext.Database) {
		return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
	}
	// EX-I6：按输出类型复核路径边界——本地输出保持平台绝对路径；
	// 对象存储输出的路径字段是受控 URI，本地目录语义只适用于 --tmp-path。
	if executionContext.OutputKind == "" || executionContext.OutputKind == "LOCAL" {
		if executionContext.StorageTarget != nil || !validPrecheckOutputPath(platform, executionContext.OutputPath) || (executionContext.LogPath != "" && !validPrecheckOutputPath(platform, executionContext.LogPath)) {
			return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
		}
	} else {
		if executionContext.StorageTarget == nil || executionContext.StorageTarget.Provider != executionContext.OutputKind ||
			!oneOf(executionContext.OutputKind, "OSS", "S3", "COS", "OBS") || (executionContext.LogPath != "" && !validPrecheckOutputPath(platform, executionContext.LogPath)) ||
			!validPrecheckStorageURI(executionContext.OutputPath) {
			return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
		}
		if executionContext.StorageTarget.TmpPath != "" && !validPrecheckOutputPath(platform, executionContext.StorageTarget.TmpPath) {
			return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
		}
	}
	for _, object := range executionContext.Objects {
		if !validPrecheckObjectName(object) {
			return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
		}
	}
	if len(executionContext.ObjectTypes) != 0 && len(executionContext.ObjectTypes) != len(executionContext.Objects) {
		return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
	}
	for _, objectType := range executionContext.ObjectTypes {
		if !exportobject.ValidForMode(objectType, compatibilityMode) || executionContext.ContentKind == "DATA_ONLY" && objectType != "TABLE" {
			return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
		}
	}
	var allowedRoots []string
	if err := json.Unmarshal([]byte(allowedRootsJSON), &allowedRoots); err != nil || !ValidateExecutionNodeConfiguration(platform, allowedRoots) {
		return PrecheckExecutionContext{}, ErrPrecheckLeaseRejected
	}
	executionContext.CompatibilityMode = compatibilityMode
	executionContext.TargetPlatform = platform
	executionContext.AllowedRoots = append([]string(nil), allowedRoots...)
	executionContext.ResourceRequirement, err = readPrecheckResourceRequirement(ctx, tx, binding, configJSON)
	if err != nil {
		return PrecheckExecutionContext{}, err
	}
	return executionContext, nil
}

// parsePrecheckExecutionContext 按草稿配置版本解析固定检查上下文；任何结构缺失或越界都返回 ok=false 失败关闭。
func parsePrecheckExecutionContext(configVersion, configJSON string) (PrecheckExecutionContext, bool) {
	switch configVersion {
	case "v5":
		var config struct {
			Database     string `json:"database"`
			Table        string `json:"table"`
			Format       string `json:"format"`
			FilePath     string `json:"filePath"`
			LogPath      string `json:"logPath"`
			SkipCheckDir bool   `json:"skipCheckDir"`
		}
		if err := json.Unmarshal([]byte(configJSON), &config); err != nil || config.Format != "CSV" || config.Table == "" {
			return PrecheckExecutionContext{}, false
		}
		return PrecheckExecutionContext{
			Database: config.Database, Objects: []string{config.Table}, ContentKind: "DATA_ONLY",
			OutputPath: config.FilePath, LogPath: config.LogPath, SkipCheckDir: config.SkipCheckDir,
		}, true
	case "v6":
		var config struct {
			Database     string `json:"database"`
			ScopeKind    string `json:"scopeKind"`
			Table        string `json:"table"`
			ContentKind  string `json:"contentKind"`
			Format       string `json:"format"`
			FilePath     string `json:"filePath"`
			LogPath      string `json:"logPath"`
			SkipCheckDir bool   `json:"skipCheckDir"`
			Config       struct {
				ObjectScope struct {
					ObjectTypes []string           `json:"objectTypes"`
					Expressions []ObjectExpression `json:"expressions"`
				} `json:"objectScope"`
				OutputConfig struct {
					OutputKind string `json:"outputKind"`
					TmpPath    string `json:"tmpPath"`
				} `json:"outputConfig"`
				FilterConfig FilterConfig `json:"filterConfig"`
				DDLBehavior  DDLBehavior  `json:"ddlBehavior"`
			} `json:"config"`
		}
		if err := json.Unmarshal([]byte(configJSON), &config); err != nil {
			return PrecheckExecutionContext{}, false
		}
		switch config.ContentKind {
		case "DATA_ONLY", "DDL_ONLY", "DDL_AND_DATA":
		default:
			return PrecheckExecutionContext{}, false
		}
		switch config.ScopeKind {
		case "ALL":
			if config.Table != "" {
				return PrecheckExecutionContext{}, false
			}
		case "QUERY_RESULT":
			// 结果集由 --query-sql 定义；预检查只确认数据库连接，不假定查询语法或对象权限已验证。
			if config.Table != "" || config.ContentKind != "DATA_ONLY" || len(config.Config.ObjectScope.Expressions) != 0 || len(config.Config.ObjectScope.ObjectTypes) != 0 {
				return PrecheckExecutionContext{}, false
			}
		case "SPECIFIED":
		default:
			return PrecheckExecutionContext{}, false
		}
		executionContext := PrecheckExecutionContext{
			Database: config.Database, ContentKind: config.ContentKind,
			OutputPath: config.FilePath, LogPath: config.LogPath, SkipCheckDir: config.SkipCheckDir,
			OutputKind:         config.Config.OutputConfig.OutputKind,
			WeakRead:           config.Config.FilterConfig.WeakRead != nil && *config.Config.FilterConfig.WeakRead,
			EnableHiddenPk:     config.Config.FilterConfig.EnableHiddenPk != nil && *config.Config.FilterConfig.EnableHiddenPk,
			AddExtraMessage:    config.Config.DDLBehavior.AddExtraMessage != nil && *config.Config.DDLBehavior.AddExtraMessage,
			IncludeColumnNames: append([]string(nil), config.Config.FilterConfig.IncludeColumnNames...),
			ExcludeColumnNames: append([]string(nil), config.Config.FilterConfig.ExcludeColumnNames...),
		}
		if config.Config.FilterConfig.Partition != "" {
			for _, name := range strings.Split(config.Config.FilterConfig.Partition, ",") {
				executionContext.Partitions = append(executionContext.Partitions, strings.TrimSpace(name))
			}
		}
		// EX-I6：对象存储输出从受控 URI 派生存储目标段（不含密钥参数）。
		if executionContext.OutputKind != "" && executionContext.OutputKind != "LOCAL" {
			target, ok := parsePrecheckStorageTarget(executionContext.OutputKind, config.FilePath, config.Config.OutputConfig.TmpPath)
			if !ok {
				return PrecheckExecutionContext{}, false
			}
			executionContext.StorageTarget = target
		}
		if config.ScopeKind == "SPECIFIED" {
			objects := strings.Split(config.Table, ",")
			if len(objects) == 0 {
				return PrecheckExecutionContext{}, false
			}
			for _, object := range objects {
				if object == "" {
					return PrecheckExecutionContext{}, false
				}
			}
			executionContext.Objects = objects
			if len(config.Config.ObjectScope.Expressions) != len(objects) {
				return PrecheckExecutionContext{}, false
			}
			for index, expression := range config.Config.ObjectScope.Expressions {
				if expression.Name != objects[index] {
					return PrecheckExecutionContext{}, false
				}
				objectType := expression.ObjectType
				if objectType == "" && len(config.Config.ObjectScope.ObjectTypes) == 1 {
					objectType = config.Config.ObjectScope.ObjectTypes[0]
				}
				if !exportobject.Supported(objectType) || executionContext.ContentKind == "DATA_ONLY" && objectType != "TABLE" {
					return PrecheckExecutionContext{}, false
				}
				executionContext.ObjectTypes = append(executionContext.ObjectTypes, objectType)
			}
		}
		return executionContext, true
	default:
		return PrecheckExecutionContext{}, false
	}
}

// parsePrecheckStorageTarget 把受控对象存储 URI 解析为预检查目标段。
// 只接受白名单 scheme 与 endpoint/region/storage-class 参数；URI 不含 access-key/secret-key（草稿创建时已拒绝）。
// Endpoint 缺省（仅 region）时为空，Agent 端网络探测将回报 UNKNOWN。
func parsePrecheckStorageTarget(outputKind, uri, tmpPath string) (*PrecheckStorageTarget, bool) {
	scheme, ok := storageURIScheme(outputKind)
	if !ok {
		return nil, false
	}
	if !strings.HasPrefix(uri, scheme+"://") || len(uri) > 4096 || strings.ContainsAny(uri, "\x00\r\n") {
		return nil, false
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Host == "" || parsed.Scheme != scheme {
		return nil, false
	}
	query := parsed.Query()
	for key := range query {
		if key != "endpoint" && key != "region" && key != "storage-class" {
			return nil, false
		}
	}
	target := &PrecheckStorageTarget{Provider: outputKind, URI: uri, TmpPath: tmpPath}
	target.Endpoint = query.Get("endpoint")
	return target, true
}

// storageURIScheme 只接受四种受控输出类型的 URI scheme。
func storageURIScheme(outputKind string) (string, bool) {
	switch outputKind {
	case "OSS":
		return "oss", true
	case "S3":
		return "s3", true
	case "COS":
		return "cos", true
	case "OBS":
		return "obs", true
	default:
		return "", false
	}
}

func validPrecheckObjectName(value string) bool {
	return len(value) > 0 && len(value) <= 256 && value == strings.TrimSpace(value) && !strings.ContainsRune(value, '\x00') && !strings.ContainsAny(value, "\r\n")
}

func validPrecheckOutputPath(platform, value string) bool {
	if len(value) == 0 || len(value) > 4096 || value != strings.TrimSpace(value) || strings.ContainsRune(value, '\x00') || strings.ContainsAny(value, "\r\n") {
		return false
	}
	if platform == "WINDOWS_AMD64" {
		return outputpath.IsExportOutputPath(platform, value)
	}
	return (platform == "LINUX_AMD64" || platform == "LINUX_ARM64") && strings.HasPrefix(value, "/")
}

// validPrecheckStorageURI 只做结构失败关闭：受控 URI 非空、长度上限且不含控制字符。
// scheme 与参数白名单在 parsePrecheckStorageTarget 中复核，此处不重新解释 URI 语义。
func validPrecheckStorageURI(value string) bool {
	return value != "" && len(value) <= 4096 && !strings.ContainsAny(value, "\x00\r\n")
}

// ensurePrecheckAgentIdle 阻止单容量 Agent 在持有正式执行、预检查或连接测试租约时继续领取。
// 三类工作都会短时占用同一受控容量，不能借由并行检查或连接测试绕过执行租约的排他边界。
func ensurePrecheckAgentIdle(ctx context.Context, tx *sql.Tx, agentID string) error {
	var unreconciled int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_executions e JOIN execution_resource_allocations a ON a.execution_id = e.execution_id WHERE e.agent_id = ? AND e.reconciliation_required = 1 AND `+budgetStillHeld, agentID).Scan(&unreconciled); err != nil {
		return err
	}
	if unreconciled > 0 {
		return ErrPrecheckLeaseRejected
	}
	var activeLeaseCount int
	err := tx.QueryRowContext(ctx, `
        SELECT COUNT(*)
        FROM execution_leases
        WHERE agent_id = ?
          AND status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE')
    `, agentID).Scan(&activeLeaseCount)
	if err != nil {
		return fmt.Errorf("read Agent execution capacity: %w", err)
	}
	if activeLeaseCount != 0 {
		return ErrPrecheckLeaseRejected
	}
	var activePrecheckCount int
	err = tx.QueryRowContext(ctx, `
        SELECT COUNT(*)
        FROM precheck_runs
        WHERE agent_id = ?
          AND status = 'LEASED'
    `, agentID).Scan(&activePrecheckCount)
	if err != nil {
		return fmt.Errorf("read Agent precheck capacity: %w", err)
	}
	if activePrecheckCount != 0 {
		return ErrPrecheckLeaseRejected
	}
	var activeConnectionTestCount int
	err = tx.QueryRowContext(ctx, `
        SELECT COUNT(*)
        FROM data_source_connection_test_runs
        WHERE binding_agent_id = ? AND status = 'LEASED'
    `, agentID).Scan(&activeConnectionTestCount)
	if err != nil {
		return fmt.Errorf("read Agent data source connection test capacity: %w", err)
	}
	if activeConnectionTestCount != 0 {
		return ErrPrecheckLeaseRejected
	}
	return nil
}

// expireExecutionLeasesTx 用控制面时钟收口失效的正式执行租约。
// 租约一旦过期，Agent 不能再补写进程或结果事实；任务会失败并标记需要人工核对，避免陈旧 ISSUED 租约永久占满单容量节点。
func expireExecutionLeasesTx(ctx context.Context, tx *sql.Tx, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `
        UPDATE execution_leases
        SET status = 'EXPIRED', released_at = COALESCE(released_at, ?)
        WHERE status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE')
          AND expires_at <= ?
        RETURNING execution_id
    `, utcText(now), utcText(now))
	if err != nil {
		return fmt.Errorf("expire execution leases: %w", err)
	}
	defer rows.Close()
	executionIDs := make([]string, 0)
	for rows.Next() {
		var executionID string
		if err := rows.Scan(&executionID); err != nil {
			return fmt.Errorf("read expired execution lease: %w", err)
		}
		executionIDs = append(executionIDs, executionID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate expired execution leases: %w", err)
	}
	for _, executionID := range executionIDs {
		updated, err := tx.ExecContext(ctx, `
            UPDATE task_executions
            SET state = 'FAILED', reconciliation_required = 1, revision = revision + 1,
                finished_at = COALESCE(finished_at, ?), updated_at = ?
            WHERE execution_id = ? AND state IN ('STARTING', 'RUNNING', 'CANCELLING')
        `, utcText(now), utcText(now), executionID)
		if err != nil {
			return fmt.Errorf("fail expired execution: %w", err)
		}
		count, err := updated.RowsAffected()
		if err != nil {
			return fmt.Errorf("read expired execution update: %w", err)
		}
		if count == 1 {
			if err := insertAudit(ctx, tx, "SYSTEM", "control-plane", "TASK_EXECUTION_LEASE_EXPIRED", "TASK_EXECUTION", executionID, "FAILED", "execution-lease-expiry-"+executionID, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// markAgentRestartReconciliationRequiredTx 将仍由旧 Agent 进程持有的活跃执行标为待核对。
// 启动标识变化只能证明旧监管进程不再连续，不能证明工具已经结束，因此不得在这里伪造终态、释放租约或重新派发任务。
func markAgentRestartReconciliationRequiredTx(ctx context.Context, tx *sql.Tx, agentID string, occurredAt time.Time, requestID string) error {
	rows, err := tx.QueryContext(ctx, `
        UPDATE task_executions AS execution
        SET reconciliation_required = 1, revision = revision + 1, updated_at = ?
        WHERE execution.agent_id = ?
          AND execution.state IN ('STARTING', 'RUNNING', 'CANCELLING')
          AND execution.reconciliation_required = 0
          AND EXISTS (
              SELECT 1
              FROM execution_leases AS lease
              WHERE lease.execution_id = execution.execution_id
                AND lease.agent_id = ?
                AND lease.status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE')
          )
        RETURNING execution_id
    `, utcText(occurredAt), agentID, agentID)
	if err != nil {
		return fmt.Errorf("mark restarted agent executions for reconciliation: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var executionID string
		if err := rows.Scan(&executionID); err != nil {
			return fmt.Errorf("read restarted agent reconciliation execution: %w", err)
		}
		if err := insertAudit(ctx, tx, "AGENT", agentID, "TASK_EXECUTION_RECONCILIATION_REQUIRED", "TASK_EXECUTION", executionID, "SUCCEEDED", requestID+"-"+executionID, occurredAt); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate restarted agent reconciliation executions: %w", err)
	}
	return nil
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

// insertPrecheckExpiryAudit 将控制面时钟导致的过期作为失败关闭事实持久化。
// 预检查只能从 PENDING 或 LEASED 转入 EXPIRED 一次，因此稳定请求标识不会覆盖其他审计记录。
func insertPrecheckExpiryAudit(ctx context.Context, tx *sql.Tx, precheckID string, now time.Time) error {
	return insertAudit(ctx, tx, "SYSTEM", "control-plane", "EXPORT_PRECHECK_EXPIRED", "PRECHECK", precheckID, "FAILED", "precheck-expiry-"+precheckID, now)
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
// 当前七项/九项与历史六项均须固定顺序；历史结果不能用于新的提交证明。
func decodePrecheckResults(value string) []PrecheckCheckResult {
	var payload struct {
		Checks []PrecheckCheckResult `json:"checks"`
	}
	if value == "" || json.Unmarshal([]byte(value), &payload) != nil {
		return nil
	}
	if matchesDirectLoadShape(payload.Checks, "DIRECT_LOAD_FILES") || matchesDirectLoadShape(payload.Checks, "DIRECT_LOAD_PREFLIGHT") || matchesPrecheckShape(payload.Checks, precheckcontract.NormalImportChecks("NORMAL_IMPORT_FILES")) || matchesPrecheckShape(payload.Checks, precheckcontract.NormalImportChecks("NORMAL_IMPORT_PREFLIGHT")) || matchesPrecheckShape(payload.Checks, fixedPrecheckChecks) || matchesPrecheckShape(payload.Checks, storagePrecheckCheckList()) || matchesPrecheckShape(payload.Checks, precheckcontract.LegacyChecks(false)) || matchesPrecheckShape(payload.Checks, precheckcontract.LegacyChecks(true)) {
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

func (s *Store) initialize(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errors.New("SQLite store is nil")
	}
	if err := s.db.PingContext(ctx); err != nil {
		return withSQLiteCause(fmt.Errorf("ping SQLite database: %w", err))
	}
	if err := migrate.Apply(ctx, s.db); err != nil {
		if servicelog.ClassifiedCause(err).Code != "" {
			return err
		}
		err = withSQLiteCause(fmt.Errorf("initialize SQLite schema: %w", err))
		cause := servicelog.Diagnose(err, servicelog.Cause{Code: "SQLITE_MIGRATION_FAILED", Message: "SQLite 迁移或迁移账本校验失败，数据库未完成启动初始化"})
		cause.Message = "SQLite 迁移未完成，" + cause.Message
		return cause.Wrap(err)
	}
	var foreignKeys int
	if err := s.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		return fmt.Errorf("read SQLite foreign key setting: %w", err)
	}
	if foreignKeys != 1 {
		return servicelog.WithCause(errors.New("SQLite foreign_keys must remain enabled"), "SQLITE_FOREIGN_KEYS_DISABLED", "SQLite 外键校验未启用，已阻止启动")
	}
	return nil
}

func (s *Store) UpdateDraft(ctx context.Context, input DraftUpdate) (int64, error) {
	if err := validateDraftUpdate(input); err != nil {
		return 0, err
	}
	var revision int64
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
            UPDATE export_drafts
            SET revision = revision + 1,
                data_source_id = CASE WHEN ? THEN ? ELSE data_source_id END,
                node_id = CASE WHEN ? THEN NULLIF(?, '') ELSE node_id END,
                config_json = ?,
                config_fingerprint = ?,
                invalidation_json = ?,
                config_version = ?,
                metadata_version = COALESCE(NULLIF(?, ''), metadata_version),
                capability_version = COALESCE(NULLIF(?, ''), capability_version),
                object_scope_json = COALESCE(NULLIF(?, ''), '{}'),
                content_selection_json = COALESCE(NULLIF(?, ''), '{}'),
                data_format_json = COALESCE(NULLIF(?, ''), '{}'),
                output_config_json = COALESCE(NULLIF(?, ''), '{}'),
                performance_config_json = COALESCE(NULLIF(?, ''), '{}'),
                filter_config_json = COALESCE(NULLIF(?, ''), '{}'),
                ddl_behavior_json = COALESCE(NULLIF(?, ''), '{}'),
                updated_at = ?
            WHERE draft_id = ? AND revision = ? AND deleted_at IS NULL AND draft_kind = 'OBDUMPER_EXPORT'
              AND (? = '' OR (owner_subject_id = ? AND EXISTS(SELECT 1 FROM auth_subjects a WHERE a.subject_id = ? AND a.account_status = 'ACTIVE')))
              AND (? = 0 OR (capability_version = ? AND source_task_id IS NULL
                AND EXISTS (SELECT 1 FROM data_sources s WHERE s.data_source_id = ? AND s.state = 'ENABLED' AND s.last_test_status = 'SUCCEEDED' AND s.last_test_source = 'AGENT_JDBC')
                AND (? = '' OR EXISTS (SELECT 1 FROM execution_nodes n WHERE n.node_id = ? AND n.management_state = 'ENABLED'))))
        `, input.RebindEditing, input.DataSourceID, input.RebindEditing, input.NodeID,
			input.ConfigJSON, input.ConfigFingerprint, input.InvalidationJSON, input.ConfigVersion, input.MetadataVersion, input.CapabilityVersion,
			input.ObjectScopeJSON, input.ContentSelectionJSON, input.DataFormatJSON, input.OutputConfigJSON,
			input.PerformanceConfigJSON, input.FilterConfigJSON, input.DDLBehaviorJSON,
			utcText(input.UpdatedAt), input.DraftID, input.ExpectedRevision, input.ActorSubjectID, input.ActorSubjectID, input.ActorSubjectID, input.RebindEditing, ExportEditingCapabilityVersion,
			input.DataSourceID, input.NodeID, input.NodeID)
		if err != nil {
			return fmt.Errorf("update export draft: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read export draft update result: %w", err)
		}
		if affected != 1 {
			return ErrRevisionConflict
		}
		// 新配置撤销尚未用于任务的旧检查；历史任务的冻结证据不随草稿编辑改写。
		if _, err := tx.ExecContext(ctx, `UPDATE precheck_runs SET status='INVALIDATED' WHERE draft_id=? AND status IN ('PENDING','LEASED','SUCCEEDED') AND NOT EXISTS(SELECT 1 FROM tasks t WHERE t.precheck_id=precheck_runs.precheck_id)`, input.DraftID); err != nil {
			return err
		}
		revision = input.ExpectedRevision + 1
		if input.ActorSubjectID != "" {
			return insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXPORT_DRAFT_SAVED", "EXPORT_DRAFT", input.DraftID, "SUCCEEDED", input.RequestID, input.UpdatedAt)
		}
		return nil
	})
	return revision, err
}

// parseExecutionResultSummary 只把受控结果摘要 JSON 还原为安全投影。
// 空值、损坏 JSON 或越界字段返回 nil（失败关闭），绝不把未校验内容暴露给调用方。
func parseExecutionResultSummary(value sql.NullString) *ExecutionResultSummary {
	if !value.Valid || value.String == "" {
		return nil
	}
	var payload struct {
		NormalImport bool   `json:"normalImport"`
		DirectLoad   bool   `json:"directLoad"`
		Result       string `json:"result"`
		FileCount    uint64 `json:"fileCount"`
		TotalBytes   uint64 `json:"totalBytes"`
		Files        []struct {
			Path string `json:"path"`
			Size uint64 `json:"size"`
		} `json:"files"`
		CheckpointPresent *bool  `json:"checkpointPresent"`
		ObservedAt        string `json:"observedAt"`
	}
	if json.Unmarshal([]byte(value.String), &payload) != nil || (payload.Result != "VERIFIED" && payload.Result != "FAILED") {
		return nil
	}
	// 普通导入没有输出文件，不能把缺省数值投影为导出结果；其终态和证据由执行事实展示。
	if payload.NormalImport || payload.DirectLoad {
		return nil
	}
	if payload.Files != nil && len(payload.Files) > 100 {
		return nil
	}
	files := make([]ExecutionResultFile, 0, len(payload.Files))
	for _, file := range payload.Files {
		if file.Path == "" || len(file.Path) > 512 || strings.ContainsAny(file.Path, "\x00\r\n") || strings.HasPrefix(file.Path, "/") || strings.Contains(file.Path, "../") || strings.HasSuffix(file.Path, "/..") || strings.Contains(file.Path, "..\\") {
			return nil
		}
		files = append(files, ExecutionResultFile{Path: file.Path, Size: file.Size})
	}
	observedAt, err := parseTaskListTime(payload.ObservedAt, false)
	if err != nil {
		return nil
	}
	summary := &ExecutionResultSummary{Result: payload.Result, FileCount: payload.FileCount, TotalBytes: payload.TotalBytes, Files: files, ObservedAt: observedAt}
	if payload.CheckpointPresent != nil {
		summary.CheckpointPresent = *payload.CheckpointPresent
	}
	return summary
}

// GetTaskSummary 返回任务的冻结非敏感投影；控制面必须在调用后校验创建者范围。
func (s *Store) GetTaskSummary(ctx context.Context, taskID string) (TaskSummary, error) {
	if s == nil || s.db == nil {
		return TaskSummary{}, errors.New("SQLite store is nil")
	}
	var summary TaskSummary
	var submittedAt, startedAt, finishedAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT t.task_id, t.creator_subject_id, t.data_source_id, t.node_id, t.precheck_id,
		       t.config_fingerprint, t.tool_version, t.metadata_version, t.capability_version,
		       t.snapshot_version, t.task_type,
		       COALESCE(json_extract(t.snapshot_json, '$.config.database'), json_extract(t.snapshot_json, '$.database'), ''),
		       COALESCE(json_extract(t.snapshot_json, '$.config.table'), json_extract(t.snapshot_json, '$.table'), ''),
		       CASE WHEN t.task_type='OBLOADER_NORMAL_IMPORT' AND json_extract(t.snapshot_json,'$.config.content')='DDL_ONLY' THEN 'DDL' ELSE COALESCE(json_extract(t.snapshot_json, '$.config.format'),json_extract(t.snapshot_json, '$.format'), '') END,
		       t.planned_command_redacted, COALESCE(e.state, 'WAITING_SCHEDULE'),
		       COALESCE(e.execution_id, ''), COALESCE(e.reconciliation_required, 0),
		       t.submitted_at, COALESCE(e.started_at, ''), COALESCE(e.finished_at, ''),
		       COALESCE(e.updated_at, t.submitted_at)
        FROM tasks t
        LEFT JOIN task_executions e ON e.task_id = t.task_id
        WHERE t.task_id = ?
    `, taskID).Scan(&summary.TaskID, &summary.CreatorSubjectID, &summary.DataSourceID, &summary.NodeID,
		&summary.PrecheckID, &summary.ConfigFingerprint, &summary.ToolVersion, &summary.MetadataVersion,
		&summary.CapabilityVersion, &summary.SnapshotVersion, &summary.TaskType, &summary.Database, &summary.Table, &summary.Format,
		&summary.PlannedCommandRedacted, &summary.State, &summary.ExecutionID, &summary.ReconciliationRequired,
		&submittedAt, &startedAt, &finishedAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskSummary{}, ErrDataSourceNotFound
	}
	if err != nil {
		return TaskSummary{}, fmt.Errorf("read task summary: %w", err)
	}
	if summary.SubmittedAt, err = parseTaskListTime(submittedAt, true); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task submission time: %w", err)
	}
	if summary.StartedAt, err = parseTaskListTime(startedAt, false); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task start time: %w", err)
	}
	if summary.FinishedAt, err = parseTaskListTime(finishedAt, false); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task finish time: %w", err)
	}
	if summary.UpdatedAt, err = parseTaskListTime(updatedAt, true); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task update time: %w", err)
	}
	return summary, nil
}

// GetAuthorizedTaskSummary 只在当前主体拥有任务或具备对应数据源任务范围时返回详情投影。
// 无权对象与不存在对象使用同一错误，避免调用方泄露任务存在性。
func (s *Store) GetAuthorizedTaskSummary(ctx context.Context, taskID, subjectID string) (TaskSummary, error) {
	return s.readTaskSummary(ctx, taskID, subjectID, false)
}

// GetGlobalTaskSummary 仅供已复验全局读取能力的控制面使用，不改变秘密解析或任务操作权限。
func (s *Store) GetGlobalTaskSummary(ctx context.Context, taskID, subjectID string) (TaskSummary, error) {
	return s.readTaskSummary(ctx, taskID, subjectID, true)
}

func (s *Store) readTaskSummary(ctx context.Context, taskID, subjectID string, globalRead bool) (TaskSummary, error) {
	if s == nil || s.db == nil {
		return TaskSummary{}, errors.New("SQLite store is nil")
	}
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(subjectID) == "" {
		return TaskSummary{}, ErrDataSourceNotFound
	}
	var summary TaskSummary
	var submittedAt, startedAt, finishedAt, updatedAt, cancellationRequestedAt, cancellationDeadline string
	var cancellationRequestID sql.NullString
	var resultSummaryJSON, processEvidenceJSON, progressJSON sql.NullString
	var outputKind, outputPath string
	err := s.db.QueryRowContext(ctx, `
		SELECT t.task_id, t.creator_subject_id, t.data_source_id, t.node_id, t.precheck_id,
		       t.config_fingerprint, t.tool_version, t.metadata_version, t.capability_version,
		       t.snapshot_version, t.task_type,
		       COALESCE(json_extract(t.snapshot_json, '$.config.database'), json_extract(t.snapshot_json, '$.database'), ''),
		       COALESCE(json_extract(t.snapshot_json, '$.config.table'), json_extract(t.snapshot_json, '$.table'), ''),
		       CASE WHEN t.task_type='OBLOADER_NORMAL_IMPORT' AND json_extract(t.snapshot_json,'$.config.content')='DDL_ONLY' THEN 'DDL' ELSE COALESCE(json_extract(t.snapshot_json, '$.config.format'),json_extract(t.snapshot_json, '$.format'), '') END,
		       t.planned_command_redacted, COALESCE(e.state, 'WAITING_SCHEDULE'),
		       COALESCE(e.execution_id, ''), COALESCE(e.reconciliation_required, 0),
		       COALESCE(e.cancellation_request_id, ''), COALESCE(e.cancellation_requested_at, ''), COALESCE(e.cancellation_deadline, ''),
		       t.submitted_at, COALESCE(e.started_at, ''), COALESCE(e.finished_at, ''),
		       COALESCE(e.updated_at, t.submitted_at), e.result_summary_json, e.process_evidence_json,
		       COALESCE(json_extract(t.snapshot_json, '$.config.outputConfig.outputKind'), 'LOCAL'),
		       COALESCE(json_extract(t.snapshot_json, '$.filePath'), ''),
		       COALESCE(t.parent_task_id, ''), COALESCE(t.derivation_kind, ''), e.progress_json
        FROM tasks t
        LEFT JOIN task_executions e ON e.task_id = t.task_id
        WHERE t.task_id = ?
          AND EXISTS (
              SELECT 1 FROM auth_subjects subject
              WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE'
          )
          AND (
              (? = 1 AND `+managedGlobalTaskRead()+`) OR (t.creator_subject_id = ? AND `+managedTaskOwnerRead("t")+`)
              OR EXISTS (
                  SELECT 1 FROM subject_object_scopes task_scope
                  WHERE task_scope.subject_id = ?
                    AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("task_scope")+`
                    AND task_scope.object_id = t.data_source_id
              )
          )
    `, taskID, subjectID, globalRead, subjectID, subjectID, subjectID).Scan(&summary.TaskID, &summary.CreatorSubjectID, &summary.DataSourceID, &summary.NodeID,
		&summary.PrecheckID, &summary.ConfigFingerprint, &summary.ToolVersion, &summary.MetadataVersion,
		&summary.CapabilityVersion, &summary.SnapshotVersion, &summary.TaskType, &summary.Database, &summary.Table, &summary.Format,
		&summary.PlannedCommandRedacted, &summary.State, &summary.ExecutionID, &summary.ReconciliationRequired,
		&cancellationRequestID, &cancellationRequestedAt, &cancellationDeadline,
		&submittedAt, &startedAt, &finishedAt, &updatedAt, &resultSummaryJSON, &processEvidenceJSON, &outputKind, &outputPath,
		&summary.ParentTaskID, &summary.DerivationKind, &progressJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskSummary{}, ErrDataSourceNotFound
	}
	if err != nil {
		return TaskSummary{}, fmt.Errorf("read authorized task summary: %w", err)
	}
	if summary.State == "WAITING_SCHEDULE" {
		summary.SchedulingWaitReason = s.taskSchedulingWaitReason(ctx)
	}

	summary.ResultSummary = parseExecutionResultSummary(resultSummaryJSON)
	summary.ProcessEvidence = parseExecutionProcessEvidence(processEvidenceJSON.String)
	summary.Progress = projectTaskProgress(progressJSON.String, summary.TaskType, summary.ReconciliationRequired)
	summary.CancellationRequestID = cancellationRequestID.String
	if cancellationRequestedAt != "" {
		summary.CancellationRequested = true
	}
	if cancellationDeadline != "" {
		if summary.CancellationDeadline, err = parseTaskListTime(cancellationDeadline, false); err != nil {
			return TaskSummary{}, fmt.Errorf("parse task cancellation deadline: %w", err)
		}
	}
	if summary.TaskType == "OBDUMPER_EXPORT" {
		summary.OutputLocation = projectTaskOutputLocation(outputKind, outputPath, summary.CreatorSubjectID == subjectID)
	}
	if summary.SubmittedAt, err = parseTaskListTime(submittedAt, true); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task submission time: %w", err)
	}
	if summary.StartedAt, err = parseTaskListTime(startedAt, false); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task start time: %w", err)
	}
	if summary.FinishedAt, err = parseTaskListTime(finishedAt, false); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task finish time: %w", err)
	}
	if summary.UpdatedAt, err = parseTaskListTime(updatedAt, true); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task update time: %w", err)
	}
	return summary, nil
}

// RequestTaskCancellation 在同一事务内复验任务范围并记录一次有界取消意图。
// 排队任务直接投影为 CANCELLED；已领取任务先进入 CANCELLING，由 Agent 轮询后终止受控进程。
func (s *Store) RequestTaskCancellation(ctx context.Context, input TaskCancellationRequest) (TaskCancellationResult, error) {
	if s == nil || s.db == nil || !validTaskCancellationRequest(input) {
		return TaskCancellationResult{}, ErrEventRejected
	}
	result := TaskCancellationResult{TaskID: input.TaskID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var existingDigest, existingExecutionID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = 'CANCEL_EXPORT_TASK' AND idempotency_key = ?
        `, input.SubjectID, input.IdempotencyKey).Scan(&existingDigest, &existingExecutionID)
		if err == nil {
			if existingDigest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.Replayed = true
			result.ExecutionID = existingExecutionID
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read task cancellation idempotency: %w", err)
		}

		var state, taskDataSourceID, currentExecutionID, taskKind string
		var reconciliation int
		var currentRequestID, currentDeadline sql.NullString
		err = tx.QueryRowContext(ctx, `
            SELECT COALESCE(e.state, 'WAITING_SCHEDULE'), t.data_source_id,
                   COALESCE(e.execution_id, ''), COALESCE(e.reconciliation_required, 0),
                   COALESCE(e.cancellation_request_id, ''), COALESCE(e.cancellation_deadline, ''), t.task_type
            FROM tasks t
            LEFT JOIN task_executions e ON e.task_id = t.task_id
            WHERE t.task_id = ?
              AND EXISTS (SELECT 1 FROM auth_subjects subject WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE')
              AND ((t.creator_subject_id = ? AND `+managedTaskOwnerRead("t")+`) OR EXISTS (
                  SELECT 1 FROM subject_object_scopes task_scope
                  WHERE task_scope.subject_id = ? AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("task_scope")+`
                    AND task_scope.object_id = t.data_source_id
              ))
        `, input.TaskID, input.SubjectID, input.SubjectID, input.SubjectID).Scan(&state, &taskDataSourceID, &currentExecutionID, &reconciliation, &currentRequestID, &currentDeadline, &taskKind)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDataSourceNotFound
		}
		if err != nil {
			return fmt.Errorf("read task cancellation target: %w", err)
		}
		_ = taskDataSourceID
		// 旁路按表整体提交，本切片没有可靠的用户取消和回滚保证。
		if taskKind == directload.TaskType {
			return ErrEventRejected
		}
		if result.ExecutionID == "" {
			result.ExecutionID = currentExecutionID
		}
		if result.ExecutionID == "" {
			result.ExecutionID = input.ExecutionID
		}
		result.State = state
		result.CancellationRequestID = currentRequestID.String
		if currentDeadline.Valid {
			result.CancellationDeadline, _ = time.Parse(time.RFC3339Nano, currentDeadline.String)
		}
		result.CancelRequested = state == "CANCELLING"
		if result.Replayed || state == "SUCCEEDED" || state == "FAILED" || state == "CANCELLED" || reconciliation != 0 {
			if result.Replayed {
				return nil
			}
			if err := insertAudit(ctx, tx, "SUBJECT", input.SubjectID, "TASK_CANCELLATION_NOOP", "TASK", input.TaskID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
				return err
			}
		} else if state == "WAITING_SCHEDULE" {
			result.State = "CANCELLED"
			result.CancellationRequestID = input.RequestID
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO task_executions(
                    execution_id, task_id, node_id, agent_id, state, revision,
                    reconciliation_required, process_evidence_json, result_summary_json,
                    cancellation_request_id, cancellation_requested_at, cancellation_deadline, cancellation_reason,
                    created_at, started_at, finished_at, updated_at
                )
                SELECT ?, t.task_id, t.node_id, NULL, 'CANCELLED', 1, 0,
                       json(?), NULL, ?, ?, ?, 'USER_REQUEST', ?, NULL, ?, ?
                FROM tasks t WHERE t.task_id = ?
			`, result.ExecutionID, `{"errorCode":"`+ExecutionErrorCancelledByRequest+`"}`, input.RequestID, utcText(input.Now), utcText(input.Deadline), utcText(input.Now), utcText(input.Now), utcText(input.Now), input.TaskID); err != nil {
				return fmt.Errorf("create cancelled task execution: %w", err)
			}
			if err := insertAudit(ctx, tx, "SUBJECT", input.SubjectID, "TASK_CANCELLED", "TASK", input.TaskID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
				return err
			}
			result.CancelRequested = false
		} else if state == "STARTING" || state == "RUNNING" || state == "CANCELLING" {
			if state != "CANCELLING" {
				result.State = "CANCELLING"
				result.CancellationRequestID = input.RequestID
				result.CancellationDeadline = input.Deadline
				result.CancelRequested = true
				if _, err := tx.ExecContext(ctx, `
                    UPDATE task_executions
                    SET state = 'CANCELLING', revision = revision + 1,
                        cancellation_request_id = ?, cancellation_requested_at = ?, cancellation_deadline = ?, cancellation_reason = 'USER_REQUEST', updated_at = ?
                    WHERE execution_id = ? AND state IN ('STARTING', 'RUNNING')
                `, input.RequestID, utcText(input.Now), utcText(input.Deadline), utcText(input.Now), currentExecutionID); err != nil {
					return fmt.Errorf("request task cancellation: %w", err)
				}
				if err := insertAudit(ctx, tx, "SUBJECT", input.SubjectID, "TASK_CANCELLATION_REQUESTED", "TASK_EXECUTION", currentExecutionID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
					return err
				}
			}
			result.CancelRequested = true
		} else {
			return ErrEventRejected
		}
		if !result.Replayed {
			status := 202
			if result.State != "CANCELLING" {
				status = 200
			}
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO request_idempotency(
                    subject_id, operation, idempotency_key, request_digest, result_status,
                    resource_kind, resource_id, response_json, created_at, expires_at
                ) VALUES (?, 'CANCEL_EXPORT_TASK', ?, ?, ?, 'TASK_EXECUTION', ?, '{}', ?, ?)
            `, input.SubjectID, input.IdempotencyKey, input.RequestDigest, status, result.ExecutionID, utcText(input.Now), utcText(input.Now.Add(24*time.Hour))); err != nil {
				return fmt.Errorf("write task cancellation idempotency: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return TaskCancellationResult{}, err
	}
	return result, nil
}

// PollExecutionControl 只返回当前 Agent、租约和信封摘要绑定的取消意图。
// 过期取消请求不会继续等待进程，而是失败关闭为需要核对的 FAILED。
func (s *Store) PollExecutionControl(ctx context.Context, input ExecutionControlPoll) (ExecutionControl, error) {
	if s == nil || s.db == nil || !validExecutionControlPoll(input) {
		return ExecutionControl{}, ErrEventRejected
	}
	control := ExecutionControl{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var state, requestID, deadline, taskID, nodeID, plannedArgvJSON, configFingerprint, toolVersion, metadataVersion, capabilityVersion string
		err := tx.QueryRowContext(ctx, `
	            SELECT e.state, COALESCE(e.cancellation_request_id, ''), COALESCE(e.cancellation_deadline, ''),
                   t.task_id, e.node_id, t.planned_argv_json, t.config_fingerprint, t.tool_version,
                   t.metadata_version, t.capability_version
	            FROM task_executions e
	            JOIN tasks t ON t.task_id = e.task_id
	            JOIN execution_leases l ON l.execution_id = e.execution_id AND l.lease_id = ? AND l.lease_epoch = ?
	            WHERE e.execution_id = ? AND e.agent_id = ? AND l.agent_id = ?
	              AND l.status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE') AND l.expires_at > ?
	        `, input.LeaseID, input.LeaseEpoch, input.ExecutionID, input.AgentID, input.AgentID, utcText(input.Now)).Scan(
			&state, &requestID, &deadline, &taskID, &nodeID, &plannedArgvJSON, &configFingerprint,
			&toolVersion, &metadataVersion, &capabilityVersion,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEventRejected
		}
		if err != nil {
			return fmt.Errorf("read execution cancellation control: %w", err)
		}
		var plannedArgv []string
		if json.Unmarshal([]byte(plannedArgvJSON), &plannedArgv) != nil || !validExecutionArgv(plannedArgv) {
			return ErrEventRejected
		}
		expectedDigest, err := executionTaskEnvelopeDigest(ctx, tx, taskID, nodeID, configFingerprint, toolVersion, metadataVersion, capabilityVersion, plannedArgv)
		if err != nil || subtle.ConstantTimeCompare([]byte(expectedDigest), []byte(input.EnvelopeDigest)) != 1 {
			return ErrEventRejected
		}
		if state != "CANCELLING" || requestID == "" || deadline == "" {
			return nil
		}
		deadlineAt, err := time.Parse(time.RFC3339Nano, deadline)
		if err != nil {
			return ErrEventRejected
		}
		if !deadlineAt.After(input.Now) {
			evidence := `{"errorCode":"` + ExecutionErrorCancelTimeout + `"}`
			if _, err := tx.ExecContext(ctx, `
                UPDATE task_executions SET state = 'FAILED', reconciliation_required = 1, process_evidence_json = json(?), finished_at = ?, updated_at = ?
                WHERE execution_id = ? AND state = 'CANCELLING'
            `, evidence, utcText(input.Now), utcText(input.Now), input.ExecutionID); err != nil {
				return fmt.Errorf("project cancellation timeout: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE execution_leases SET status = 'RELEASED', released_at = ? WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ?`, utcText(input.Now), input.ExecutionID, input.LeaseID, input.LeaseEpoch); err != nil {
				return fmt.Errorf("release cancellation timeout lease: %w", err)
			}
			return insertAudit(ctx, tx, "SYSTEM", "control-plane", "TASK_CANCELLATION_TIMEOUT", "TASK_EXECUTION", input.ExecutionID, "FAILED", "cancel-timeout-"+input.ExecutionID, input.Now)
		}
		control.CancelRequested = true
		control.CancellationRequestID = requestID
		control.CancellationDeadline = deadlineAt
		return nil
	})
	if err != nil {
		return ExecutionControl{}, err
	}
	return control, nil
}

// GetAuthorizedTaskDerivationSource 只在当前主体拥有任务或具备对应数据源任务范围时
// 返回派生操作需要的冻结任务事实（配置/argv/执行摘要，不含凭据明文与日志原文）。
// 无权对象与不存在对象使用同一错误。
func (s *Store) GetAuthorizedTaskDerivationSource(ctx context.Context, taskID, subjectID string) (TaskDerivationSource, error) {
	if s == nil || s.db == nil {
		return TaskDerivationSource{}, errors.New("SQLite store is nil")
	}
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(subjectID) == "" {
		return TaskDerivationSource{}, ErrDataSourceNotFound
	}
	var source TaskDerivationSource
	var submittedAt string
	var resultSummaryJSON sql.NullString
	var storageCredentialID sql.NullString
	var storageCredentialRevision sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
        SELECT t.task_id, t.creator_subject_id, t.data_source_id, t.node_id, t.precheck_id,
               t.credential_id, t.credential_revision, t.config_fingerprint, t.tool_version,
               t.metadata_version, t.capability_version, t.snapshot_version, t.snapshot_json,
               t.planned_argv_json, t.planned_command_redacted, COALESCE(e.state, 'WAITING_SCHEDULE'), CASE WHEN e.reconciliation_required = 1 OR json_extract(e.process_evidence_json, '$.plannedActualMatch') = 'MISMATCHED' THEN 1 ELSE 0 END,
               COALESCE(t.parent_task_id, ''), COALESCE(t.derivation_kind, ''), t.submitted_at,
               e.result_summary_json, t.storage_credential_id, t.storage_credential_revision, t.task_type
        FROM tasks t
        LEFT JOIN task_executions e ON e.task_id = t.task_id
        WHERE t.task_id = ?
          AND EXISTS (
              SELECT 1 FROM auth_subjects subject
              WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE'
          )
          AND (
              t.creator_subject_id = ?
              OR EXISTS (
                  SELECT 1 FROM subject_object_scopes task_scope
                  WHERE task_scope.subject_id = ?
                    AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("task_scope")+`
                    AND task_scope.object_id = t.data_source_id
              )
          )
    `, taskID, subjectID, subjectID, subjectID).Scan(&source.TaskID, &source.CreatorSubjectID, &source.DataSourceID, &source.NodeID,
		&source.PrecheckID, &source.CredentialID, &source.CredentialRevision, &source.ConfigFingerprint, &source.ToolVersion,
		&source.MetadataVersion, &source.CapabilityVersion, &source.SnapshotVersion, &source.SnapshotJSON,
		&source.PlannedArgvJSON, &source.PlannedCommandRedacted, &source.State, &source.ReconciliationRequired,
		&source.ParentTaskID, &source.DerivationKind, &submittedAt, &resultSummaryJSON,
		&storageCredentialID, &storageCredentialRevision, &source.TaskType)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskDerivationSource{}, ErrDataSourceNotFound
	}
	if err != nil {
		return TaskDerivationSource{}, fmt.Errorf("read authorized task derivation source: %w", err)
	}
	source.ResultSummary = parseExecutionResultSummary(resultSummaryJSON)
	if source.SubmittedAt, err = parseTaskListTime(submittedAt, true); err != nil {
		return TaskDerivationSource{}, fmt.Errorf("parse task derivation submission time: %w", err)
	}
	if storageCredentialID.Valid {
		source.StorageCredentialID = storageCredentialID.String
	}
	if storageCredentialRevision.Valid {
		source.StorageCredentialRevision = storageCredentialRevision.Int64
	}
	return source, nil
}

// DeriveTaskFromCheckpoint 从失败导出任务的冻结快照创建检查点继续任务：
// 新任务继承原快照/凭据/节点/预检查绑定，追加官方 --retry，并记录 parent_task_id/derivation_kind。
// 资格条件：执行终态 FAILED、结果摘要确认 dump.ckpt 存在、原预检查曾成功完成。
// 当前事实（数据源/凭据/节点/Agent 事实版本）仍在领取执行时由 ClaimNextExecution 复验。
func (s *Store) DeriveTaskFromCheckpoint(ctx context.Context, input CheckpointResumeDerivation) (CheckpointResumeResult, error) {
	if err := validateCheckpointResumeDerivation(input); err != nil {
		return CheckpointResumeResult{}, err
	}
	result := CheckpointResumeResult{TaskID: input.TaskID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var digest, existingID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = 'RESUME_EXPORT_TASK' AND idempotency_key = ?`,
			input.CreatorSubjectID, input.IdempotencyKey).Scan(&digest, &existingID)
		switch {
		case err == nil:
			if digest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.TaskID, result.Replayed = existingID, true
			if err := tx.QueryRowContext(ctx, `SELECT node_id FROM tasks WHERE task_id = ?`, existingID).Scan(&result.NodeID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrCheckpointResumeUnavailable
				}
				return fmt.Errorf("read checkpoint resume replay node: %w", err)
			}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("read checkpoint resume idempotency: %w", err)
		}
		source, err := readTaskDerivationSourceTx(ctx, tx, input.SourceTaskID, input.CreatorSubjectID)
		if err != nil {
			return err
		}
		result.NodeID = source.NodeID
		// 检查点继续仅属于导出；导入快照不能借历史结果字段转为导出并追加 --retry。
		if source.TaskType != "OBDUMPER_EXPORT" || source.ReconciliationRequired || source.State != "FAILED" || source.ResultSummary == nil || !source.ResultSummary.CheckpointPresent {
			return ErrCheckpointResumeUnavailable
		}
		var precheckStatus, precheckIntegrity string
		if err := tx.QueryRowContext(ctx, `SELECT status, integrity_status FROM precheck_runs WHERE precheck_id = ?`, source.PrecheckID).Scan(&precheckStatus, &precheckIntegrity); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPrecheckInvalid
			}
			return fmt.Errorf("read checkpoint resume precheck: %w", err)
		}
		if precheckStatus != "SUCCEEDED" || precheckIntegrity != "COMPLETE" {
			return ErrPrecheckInvalid
		}
		var argv []string
		if err := json.Unmarshal([]byte(source.PlannedArgvJSON), &argv); err != nil || len(argv) == 0 {
			return ErrCheckpointResumeUnavailable
		}
		for _, token := range argv {
			if token == "--retry" {
				return ErrCheckpointResumeUnavailable
			}
		}
		resumedArgv := append(append([]string(nil), argv...), "--retry")
		if !validExecutionArgv(resumedArgv) {
			return ErrCheckpointResumeUnavailable
		}
		resumedArgvJSON, err := json.Marshal(resumedArgv)
		if err != nil {
			return fmt.Errorf("encode checkpoint resume argv: %w", err)
		}
		// 脱敏命令只追加固定官方令牌；原命令已通过密码遮蔽校验。
		resumedCommand := strings.TrimSpace(source.PlannedCommandRedacted) + " --retry"
		expertRequired, err := resumedTaskNeedsExpert(ctx, tx, source)
		if err != nil {
			return err
		}
		permissionRevision, permissionSnapshot, err := taskSubmissionPermissions(ctx, tx, input.CreatorSubjectID, source.DataSourceID, source.NodeID, expertRequired)
		if err != nil {
			return err
		}
		insert, err := tx.ExecContext(ctx, `
            INSERT INTO tasks(
                task_id, creator_subject_id, data_source_id, node_id, precheck_id,
                credential_id, credential_revision, config_fingerprint, tool_version,
                metadata_version, capability_version, snapshot_version, snapshot_json, planned_argv_json,
                planned_command_redacted, storage_credential_id, storage_credential_revision,
                parent_task_id, derivation_kind, submitted_at, submitted_permission_revision, submitted_permission_scope_json
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'CHECKPOINT_RESUME', ?, ?, ?)
        `, input.TaskID, input.CreatorSubjectID, source.DataSourceID, source.NodeID, source.PrecheckID,
			source.CredentialID, source.CredentialRevision, source.ConfigFingerprint, source.ToolVersion,
			source.MetadataVersion, source.CapabilityVersion, source.SnapshotVersion, source.SnapshotJSON, string(resumedArgvJSON),
			resumedCommand, nullableString(source.StorageCredentialID), nullableInt64(source.StorageCredentialRevision),
			source.TaskID, utcText(input.Now), permissionRevision, permissionSnapshot)
		if err != nil {
			return fmt.Errorf("insert checkpoint resume task: %w", err)
		}
		affected, err := insert.RowsAffected()
		if err != nil {
			return fmt.Errorf("read checkpoint resume insert result: %w", err)
		}
		if affected != 1 {
			return ErrCheckpointResumeUnavailable
		}
		if err := insertTaskDisplayFacts(ctx, tx, input.TaskID, source.DataSourceID, source.NodeID, utcText(input.Now)); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.AuditActorID, "TASK_RESUMED_FROM_CHECKPOINT", "TASK", input.TaskID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, 'RESUME_EXPORT_TASK', ?, ?, 201, 'TASK', ?, '{}', ?, ?)
        `, input.CreatorSubjectID, input.IdempotencyKey, input.RequestDigest, input.TaskID,
			utcText(input.Now), utcText(input.Now.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write checkpoint resume idempotency: %w", err)
		}
		return nil
	})
	if err != nil {
		return CheckpointResumeResult{}, err
	}
	return result, nil
}

// readTaskDerivationSourceTx 在同一事务内按授权谓词读取冻结任务事实（与 GetAuthorizedTaskDerivationSource 同口径）。
func readTaskDerivationSourceTx(ctx context.Context, tx *sql.Tx, taskID, subjectID string) (TaskDerivationSource, error) {
	var source TaskDerivationSource
	var submittedAt string
	var resultSummaryJSON sql.NullString
	var storageCredentialID sql.NullString
	var storageCredentialRevision sql.NullInt64
	err := tx.QueryRowContext(ctx, `
        SELECT t.task_id, t.creator_subject_id, t.data_source_id, t.node_id, t.precheck_id,
               t.credential_id, t.credential_revision, t.config_fingerprint, t.tool_version,
               t.metadata_version, t.capability_version, t.snapshot_version, t.snapshot_json,
               t.planned_argv_json, t.planned_command_redacted, COALESCE(e.state, 'WAITING_SCHEDULE'), CASE WHEN e.reconciliation_required = 1 OR json_extract(e.process_evidence_json, '$.plannedActualMatch') = 'MISMATCHED' THEN 1 ELSE 0 END,
               COALESCE(t.parent_task_id, ''), COALESCE(t.derivation_kind, ''), t.submitted_at,
               e.result_summary_json, t.storage_credential_id, t.storage_credential_revision, t.task_type
        FROM tasks t
        LEFT JOIN task_executions e ON e.task_id = t.task_id
        WHERE t.task_id = ?
          AND EXISTS (
              SELECT 1 FROM auth_subjects subject
              WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE'
          )
          AND (
              t.creator_subject_id = ?
              OR EXISTS (
                  SELECT 1 FROM subject_object_scopes task_scope
                  WHERE task_scope.subject_id = ?
                    AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("task_scope")+`
                    AND task_scope.object_id = t.data_source_id
              )
          )
    `, taskID, subjectID, subjectID, subjectID).Scan(&source.TaskID, &source.CreatorSubjectID, &source.DataSourceID, &source.NodeID,
		&source.PrecheckID, &source.CredentialID, &source.CredentialRevision, &source.ConfigFingerprint, &source.ToolVersion,
		&source.MetadataVersion, &source.CapabilityVersion, &source.SnapshotVersion, &source.SnapshotJSON,
		&source.PlannedArgvJSON, &source.PlannedCommandRedacted, &source.State, &source.ReconciliationRequired,
		&source.ParentTaskID, &source.DerivationKind, &submittedAt, &resultSummaryJSON,
		&storageCredentialID, &storageCredentialRevision, &source.TaskType)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskDerivationSource{}, ErrDataSourceNotFound
	}
	if err != nil {
		return TaskDerivationSource{}, fmt.Errorf("read task derivation source: %w", err)
	}
	source.ResultSummary = parseExecutionResultSummary(resultSummaryJSON)
	if source.SubmittedAt, err = parseTaskListTime(submittedAt, true); err != nil {
		return TaskDerivationSource{}, fmt.Errorf("parse task derivation submission time: %w", err)
	}
	if storageCredentialID.Valid {
		source.StorageCredentialID = storageCredentialID.String
	}
	if storageCredentialRevision.Valid {
		source.StorageCredentialRevision = storageCredentialRevision.Int64
	}
	return source, nil
}

// validateCheckpointResumeDerivation 校验检查点继续请求的固定输入。
func validateCheckpointResumeDerivation(input CheckpointResumeDerivation) error {
	if validAgentOpaqueValue(input.TaskID, 256) && validAgentOpaqueValue(input.CreatorSubjectID, 256) && validAgentOpaqueValue(input.AuditActorID, 256) && validAgentOpaqueValue(input.SourceTaskID, 256) && validAgentOpaqueValue(input.RequestID, 256) && validAgentOpaqueValue(input.IdempotencyKey, 256) && isSHA256(input.RequestDigest) && !input.Now.IsZero() {
		return nil
	}
	return errors.New("checkpoint resume derivation is invalid")
}

// CountAuthorizedTaskSummaries 只统计当前主体在任务列表可读取范围内的任务。
// 调用方只能据此派生授权范围的页数，不能将原始总数作为全局任务数量返回。
func (s *Store) CountAuthorizedTaskSummaries(ctx context.Context, subjectID string) (int, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("SQLite store is nil")
	}
	if strings.TrimSpace(subjectID) == "" {
		return 0, errors.New("task count subject is invalid")
	}
	var total int
	err := s.db.QueryRowContext(ctx, `
        SELECT COUNT(*)
        FROM tasks t
        WHERE EXISTS (
              SELECT 1 FROM auth_subjects subject
              WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE'
          )
          AND (
              t.creator_subject_id = ?
              OR EXISTS (
                  SELECT 1 FROM subject_object_scopes task_scope
                  WHERE task_scope.subject_id = ?
                    AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("task_scope")+`
                    AND task_scope.object_id = t.data_source_id
              )
          )
    `, subjectID, subjectID, subjectID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("count authorized tasks: %w", err)
	}
	return total, nil
}

func parseTaskListTime(value string, required bool) (time.Time, error) {
	if value == "" && !required {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC(), nil
}

// ResolveExecutionDatabaseConnection 只在当前 execution 的有效租约内返回加密数据库材料。
// 明文解密不在 SQLite 事务内发生；调用方必须在写出 HTTPS 响应前调用 FinishExecutionSecretResolution。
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
		// 旁路开关撤销后，已有租约也不能重新取得数据库材料。
		if kind == directload.TaskType && (!s.directLoadExecutionEnabled.Load() || validateDirectLoadExecutionTx(ctx, tx, taskID) != nil) {
			return ErrEventRejected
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
            JOIN tasks AS t ON t.task_id = e.task_id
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
		digest, err := executionEnvelopeDigestForStoredTask(ctx, tx, input.ExecutionID, argv)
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
            JOIN storage_credential_revisions AS ak
              ON ak.storage_credential_id = sc.storage_credential_id
             AND ak.revision = t.storage_credential_revision
             AND ak.secret_type = 'STORAGE_ACCESS_KEY' AND ak.status IN ('ACTIVE', 'SUPERSEDED')
            JOIN storage_credential_revisions AS sk
              ON sk.storage_credential_id = sc.storage_credential_id
             AND sk.revision = t.storage_credential_revision
             AND sk.secret_type = 'STORAGE_SECRET_KEY' AND sk.status IN ('ACTIVE', 'SUPERSEDED')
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

// FinishExecutionSecretResolution 保存无秘密槽位解析结果，并在成功前再次确认租约仍有效。
func (s *Store) FinishExecutionSecretResolution(ctx context.Context, input ExecutionSecretResolutionOutcome) error {
	if err := validateExecutionSecretResolutionOutcome(input); err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		if input.Succeeded {
			var kind, taskID string
			if tx.QueryRowContext(ctx, `SELECT t.task_type,t.task_id FROM tasks t JOIN task_executions e ON e.task_id=t.task_id WHERE e.execution_id=? AND e.agent_id=?`, input.ExecutionID, input.AgentID).Scan(&kind, &taskID) != nil || kind == directload.TaskType && (!s.directLoadExecutionEnabled.Load() || validateDirectLoadExecutionTx(ctx, tx, taskID) != nil) {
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

// RenewExecutionLease 仅续期尚未过期、摘要匹配且仍由同一 Agent 持有的当前租约。
// 不再比较提交前检查的有效期；执行已领取后只按当前执行租约与不可变输入续期。
func (s *Store) RenewExecutionLease(ctx context.Context, input LeaseRenewal) error {
	if input.ExecutionID == "" || input.LeaseID == "" || input.AgentID == "" || input.LeaseEpoch < 1 || input.Now.IsZero() || !input.ExpiresAt.After(input.Now) || !isSHA256(input.EnvelopeDigest) {
		return errors.New("execution lease renewal is invalid")
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		var taskID, nodeID, fingerprint, tool, metadata, capability, raw string
		if tx.QueryRowContext(ctx, `SELECT t.task_id,t.node_id,t.config_fingerprint,t.tool_version,t.metadata_version,t.capability_version,t.planned_argv_json FROM task_executions e JOIN tasks t ON t.task_id=e.task_id WHERE e.execution_id=?`, input.ExecutionID).Scan(&taskID, &nodeID, &fingerprint, &tool, &metadata, &capability, &raw) != nil {
			return ErrEventRejected
		}
		var argv []string
		if json.Unmarshal([]byte(raw), &argv) != nil {
			return ErrEventRejected
		}
		digest, err := executionTaskEnvelopeDigest(ctx, tx, taskID, nodeID, fingerprint, tool, metadata, capability, argv)
		if err != nil || digest != input.EnvelopeDigest {
			return ErrEventRejected
		}
		updated, err := tx.ExecContext(ctx, `
            UPDATE execution_leases
            SET expires_at = ?
            WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ? AND agent_id = ?
              AND status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE')
              AND julianday(expires_at) > julianday(?)
        `, utcText(input.ExpiresAt), input.ExecutionID, input.LeaseID, input.LeaseEpoch, input.AgentID, utcText(input.Now))
		if err != nil {
			return fmt.Errorf("renew execution lease: %w", err)
		}
		affected, err := updated.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution lease renewal result: %w", err)
		}
		if affected != 1 {
			return ErrEventRejected
		}
		return nil
	})
}

// AppendAuthenticatedExecutionEvent 以当前机器租约、连续序号和固定事实类型持久化正式执行事件。
// Agent 只能上报进程和结果事实；SQLite 根据证据组合投影任务状态，不能接受任意状态写入。
func (s *Store) AppendAuthenticatedExecutionEvent(ctx context.Context, agentID string, input ExecutionEvent) (string, error) {
	if strings.TrimSpace(agentID) == "" || validateExecutionEvent(input) != nil || !validProjectedExecutionEvent(input) {
		return "", ErrEventRejected
	}
	var state, previousState, taskID string
	var replayed, reconcile bool
	var reconcileCause servicelog.Cause
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var existing ExecutionEvent
		err := tx.QueryRowContext(ctx, `
            SELECT event_id, execution_id, lease_id, lease_epoch, event_seq, event_type, payload_json, received_at
            FROM execution_events WHERE event_id = ?
        `, input.EventID).Scan(&existing.EventID, &existing.ExecutionID, &existing.LeaseID, &existing.LeaseEpoch, &existing.EventSeq, &existing.EventType, &existing.PayloadJSON, new(string))
		if err == nil {
			if existing.ExecutionID == input.ExecutionID && existing.LeaseID == input.LeaseID && existing.LeaseEpoch == input.LeaseEpoch && existing.EventSeq == input.EventSeq && existing.EventType == input.EventType && existing.PayloadJSON == input.PayloadJSON {
				replayed = true
				return tx.QueryRowContext(ctx, `SELECT state FROM task_executions WHERE execution_id = ?`, input.ExecutionID).Scan(&state)
			}
			return ErrEventRejected
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read execution event replay: %w", err)
		}
		var currentState string
		var nextSequence int64
		err = tx.QueryRowContext(ctx, `
            SELECT e.state, COALESCE((SELECT MAX(event_seq) + 1 FROM execution_events WHERE execution_id = e.execution_id), 1)
            FROM task_executions AS e
            JOIN execution_leases AS l ON l.execution_id = e.execution_id AND l.lease_id = ? AND l.lease_epoch = ?
            WHERE e.execution_id = ? AND e.agent_id = ? AND l.agent_id = ?
              AND (
                  l.status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE') AND l.expires_at > ?
                  OR l.status = 'RELEASED' AND e.state = 'FAILED' AND ? = 'RESULT_FACTS_OBSERVED'
                     AND NOT EXISTS (
                         SELECT 1 FROM execution_events AS result_event
                         WHERE result_event.execution_id = e.execution_id
                           AND result_event.event_type = 'RESULT_FACTS_OBSERVED'
                           AND result_event.accepted = 1
                     )
              )
        `, input.LeaseID, input.LeaseEpoch, input.ExecutionID, agentID, agentID, utcText(input.ReceivedAt), input.EventType).Scan(&currentState, &nextSequence)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEventRejected
		}
		if err != nil {
			return fmt.Errorf("read current execution lease: %w", err)
		}
		if input.EventSeq != nextSequence {
			return ErrEventRejected
		}
		var taskKind string
		if tx.QueryRowContext(ctx, `SELECT t.task_type,t.task_id FROM tasks t JOIN task_executions e ON e.task_id=t.task_id WHERE e.execution_id=?`, input.ExecutionID).Scan(&taskKind, &taskID) != nil || taskKind == directload.TaskType && input.EventType == "PROCESS_CANCELLED" {
			return ErrEventRejected
		}
		if input.EventType == "RESULT_FACTS_OBSERVED" {
			var facts struct {
				NormalImport bool `json:"normalImport"`
				DirectLoad   bool `json:"directLoad"`
			}
			if json.Unmarshal([]byte(input.PayloadJSON), &facts) != nil || (taskKind == importdomain.TaskType) != facts.NormalImport || (taskKind == directload.TaskType) != facts.DirectLoad {
				return ErrEventRejected
			}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO execution_events(
                event_id, execution_id, lease_id, lease_epoch, event_seq, event_type,
                payload_json, received_at, accepted, rejection_code
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, NULL)
        `, input.EventID, input.ExecutionID, input.LeaseID, input.LeaseEpoch, input.EventSeq, input.EventType, input.PayloadJSON, utcText(input.ReceivedAt)); err != nil {
			return fmt.Errorf("append authenticated execution event: %w", err)
		}
		state, previousState = currentState, currentState
		plannedActualMismatch := false
		needsReconciliation := false
		if input.EventType != "LEASE_ACKNOWLEDGED" {
			var err error
			plannedActualMismatch, err = mergeExecutionProcessEvidenceTx(ctx, tx, input.ExecutionID, input)
			if err != nil {
				return err
			}
		}
		switch input.EventType {
		case "LEASE_ACKNOWLEDGED":
			if currentState != "STARTING" {
				return ErrEventRejected
			}
			if _, err := tx.ExecContext(ctx, `UPDATE execution_leases SET status = 'ACKNOWLEDGED', acknowledged_at = ? WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ?`, utcText(input.ReceivedAt), input.ExecutionID, input.LeaseID, input.LeaseEpoch); err != nil {
				return fmt.Errorf("acknowledge execution lease: %w", err)
			}
		case "START_REJECTED":
			if currentState != "STARTING" {
				return ErrEventRejected
			}
			state = "FAILED"
		case "PROCESS_STARTED":
			if currentState != "STARTING" {
				return ErrEventRejected
			}
			state = "RUNNING"
			if _, err := tx.ExecContext(ctx, `UPDATE execution_leases SET status = 'ACTIVE' WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ?`, input.ExecutionID, input.LeaseID, input.LeaseEpoch); err != nil {
				return fmt.Errorf("activate execution lease: %w", err)
			}
		case "PROCESS_CANCELLED":
			var cancelled struct {
				NoProcess    bool `json:"noProcess"`
				TreeObserved bool `json:"treeObserved"`
			}
			if err := json.Unmarshal([]byte(input.PayloadJSON), &cancelled); err != nil {
				return fmt.Errorf("decode process cancellation projection: %w", err)
			}
			// 无进程取消与已确认启动互斥，防止矛盾事实释放仍可能占用的共享预算。
			started := executionHasEvent(ctx, tx, input.ExecutionID, "PROCESS_STARTED")
			if cancelled.NoProcess == started {
				return ErrEventRejected
			}
			if cancelled.NoProcess && cancelled.TreeObserved {
				state = "CANCELLED"
			} else if !cancelled.TreeObserved {
				state = "FAILED"
				plannedActualMismatch = true
			}
		case "TOOL_TERMINAL_OBSERVED":
			if !executionHasConfirmedCancellation(ctx, tx, input.ExecutionID) && executionEventTerminal(input.PayloadJSON) == "FAILED" && executionHasEvent(ctx, tx, input.ExecutionID, "PROCESS_EXITED") {
				state = "FAILED"
			}
		case "RESULT_FACTS_OBSERVED":
			result := executionEventResult(input.PayloadJSON)
			if taskKind == directload.TaskType && result == "FAILED" {
				// 启动后的任何失败都可能已经整表提交；未观察到固定提交行不等于未写入。
				needsReconciliation = executionHasEvent(ctx, tx, input.ExecutionID, "PROCESS_STARTED")
			}
			if executionHasConfirmedCancellation(ctx, tx, input.ExecutionID) && executionHasEvent(ctx, tx, input.ExecutionID, "PROCESS_EXITED") {
				state = "CANCELLED"
			} else if result == "FAILED" && executionHasEvent(ctx, tx, input.ExecutionID, "PROCESS_EXITED") {
				state = "FAILED"
			}
			if result == "VERIFIED" && executionHasEvent(ctx, tx, input.ExecutionID, "PROCESS_EXITED") && executionHasTerminal(ctx, tx, input.ExecutionID, "SUCCEEDED") {
				if executionPlannedActualMatch(ctx, tx, input.ExecutionID) == "MISMATCHED" {
					state = "FAILED"
					plannedActualMismatch = true
				} else {
					state = "SUCCEEDED"
				}
			}
			// EX-I8：结果事实（含 dump.ckpt 存在性）合并为任务级结果摘要，
			// 供详情投影与检查点继续资格判定。
			if err := mergeExecutionResultSummaryTx(ctx, tx, input.ExecutionID, input.ReceivedAt); err != nil {
				return err
			}
		}
		// 即使结果事件尚未到达，启动后的失败终态也不能允许从头重跑覆盖潜在已提交的数据。
		if taskKind == directload.TaskType && state == "FAILED" && executionHasEvent(ctx, tx, input.ExecutionID, "PROCESS_STARTED") {
			needsReconciliation = true
		}
		if state != currentState || plannedActualMismatch || needsReconciliation {
			reconcile = plannedActualMismatch || needsReconciliation
			switch {
			case plannedActualMismatch && input.EventType == "PROCESS_CANCELLED":
				reconcileCause = servicelog.Cause{Code: "EXECUTION_CANCEL_UNVERIFIED", Message: "进程树终止未确认，执行待核对"}
			case plannedActualMismatch:
				reconcileCause = servicelog.Cause{Code: "EXECUTION_ARGUMENT_DIGEST_MISMATCH", Message: "启动参数摘要与计划不符，执行待核对"}
			case needsReconciliation:
				reconcileCause = servicelog.Cause{Code: "DIRECT_LOAD_RESULT_REQUIRES_REVIEW", Message: "旁路执行失败，提交状态待核对"}
			}
			finishedAt := any(nil)
			if state == "SUCCEEDED" || state == "FAILED" || state == "CANCELLED" {
				finishedAt = utcText(input.ReceivedAt)
			}
			if _, err := tx.ExecContext(ctx, `
                UPDATE task_executions
                SET state = ?, reconciliation_required = CASE WHEN ? THEN 1 ELSE reconciliation_required END,
                    revision = revision + 1, finished_at = COALESCE(?, finished_at),
                    started_at = CASE WHEN ? = 'RUNNING' THEN COALESCE(started_at, ?) ELSE started_at END,
                    updated_at = ?
                WHERE execution_id = ?
            `, state, plannedActualMismatch || needsReconciliation, finishedAt, state, utcText(input.ReceivedAt), utcText(input.ReceivedAt), input.ExecutionID); err != nil {
				return fmt.Errorf("project execution state: %w", err)
			}
			if state == "SUCCEEDED" || state == "FAILED" || state == "CANCELLED" {
				if _, err := tx.ExecContext(ctx, `UPDATE execution_leases SET status = 'RELEASED', released_at = ? WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ?`, utcText(input.ReceivedAt), input.ExecutionID, input.LeaseID, input.LeaseEpoch); err != nil {
					return fmt.Errorf("release terminal execution lease: %w", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	fields := []slog.Attr{
		slog.String("task_id", taskID), slog.String("execution_id", input.ExecutionID), slog.String("agent_id", agentID),
		slog.Int64("lease_epoch", input.LeaseEpoch), slog.Int64("event_seq", input.EventSeq), slog.String("event_type", input.EventType),
		slog.String("state", state),
	}
	switch {
	case replayed:
		servicelog.Event(ctx, slog.LevelDebug, "execution", "execution.event_replayed", "已确认重复执行事件", fields...)
	case state != previousState:
		message := "执行状态已更新"
		if state == "FAILED" {
			cause := committedExecutionFailure(input, reconcileCause)
			message = "执行状态更新为失败，" + cause.Message
			fields = append(fields, slog.String("error_code", cause.Code))
		}
		servicelog.Event(ctx, slog.LevelInfo, "execution", "execution.state_changed", message,
			append(fields, slog.String("previous_state", previousState))...)
	default:
		servicelog.Event(ctx, slog.LevelDebug, "execution", "execution.event_committed", "执行事件已持久化", fields...)
	}
	if reconcile {
		servicelog.Event(ctx, slog.LevelWarn, "execution", "execution.reconciliation_required", reconcileCause.Message,
			append(fields, slog.String("error_code", reconcileCause.Code), slog.Bool("reconciliation_required", true))...)
	}
	return state, nil
}

func committedExecutionFailure(input ExecutionEvent, reconciliation servicelog.Cause) servicelog.Cause {
	if input.EventType == "START_REJECTED" {
		return servicelog.Cause{Code: ExecutionErrorStartRejected, Message: "工具启动被拒绝"}
	}
	var payload struct {
		ErrorCode string `json:"errorCode"`
	}
	_ = json.Unmarshal([]byte(input.PayloadJSON), &payload)
	switch payload.ErrorCode {
	case ExecutionErrorProcessExitNonZero:
		return servicelog.Cause{Code: payload.ErrorCode, Message: "工具进程退出码非零"}
	case ExecutionErrorProcessWaitFailed:
		return servicelog.Cause{Code: payload.ErrorCode, Message: "工具退出或脱敏输出未确认"}
	case ExecutionErrorEvidenceUnavailable, normalImportResultEvidenceUnavailable:
		return servicelog.Cause{Code: ExecutionErrorEvidenceUnavailable, Message: "执行证据不完整"}
	case ExecutionErrorResultVerification:
		return servicelog.Cause{Code: payload.ErrorCode, Message: "执行结果核验失败"}
	}
	if reconciliation.Code != "" {
		return reconciliation
	}
	return servicelog.Cause{Code: ExecutionErrorToolFailed, Message: "工具终态未满足成功条件"}
}

func logBatchPositionOperator(includeAfter bool) string {
	if includeAfter {
		return ">="
	}
	return ">"
}

func validLogBatchIndex(input logstream.IndexedBatch) bool {
	return input.BatchID != "" && input.ExecutionID != "" && input.StreamID != "" && input.SourceRef != "" &&
		(input.SourceKind == "STDOUT" || input.SourceKind == "STDERR" || input.SourceKind == "TOOL_FILE" || input.SourceKind == "AGENT_EVENT") &&
		input.SourceEpoch > 0 && input.FirstSequence > 0 && input.LastSequence >= input.FirstSequence &&
		sha256Pattern.MatchString(input.Digest) && input.PolicyVersion != "" && input.ParserVersion != "" && input.RecordCount > 0 && !input.ReceivedAt.IsZero() &&
		(input.GapReasonCode == "" || validLogGapReasonCode(input.GapReasonCode))
}

func validOpenLogSegment(segment logstream.IndexedSegment) bool {
	return sha256Pattern.MatchString(segment.SegmentID) && segment.StorageKey == segment.SegmentID+".open" && segment.ByteLength >= 0 && segment.State == "OPEN"
}

func validLogGapReasonCode(value string) bool {
	if len(value) < 1 || len(value) > 64 {
		return false
	}
	for _, character := range value {
		if (character < 'A' || character > 'Z') && (character < '0' || character > '9') && character != '_' {
			return false
		}
	}
	return true
}

func logBatchGapSummary(reasonCode string) (any, error) {
	if reasonCode == "" {
		return nil, nil
	}
	if !validLogGapReasonCode(reasonCode) {
		return nil, logstream.ErrInvalidInput
	}
	value, err := json.Marshal(struct {
		ReasonCode string `json:"reasonCode"`
	}{ReasonCode: reasonCode})
	if err != nil {
		return nil, err
	}
	return string(value), nil
}

func parseLogGapSummary(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	var summary struct {
		ReasonCode string `json:"reasonCode"`
	}
	if err := json.Unmarshal([]byte(value), &summary); err != nil || !validLogGapReasonCode(summary.ReasonCode) {
		return "", logstream.ErrStorageCorrupt
	}
	return summary.ReasonCode, nil
}

func logStreamWatermark(ctx context.Context, tx *sql.Tx, streamID string) (int64, string, error) {
	var expected int64
	if err := tx.QueryRowContext(ctx, `SELECT expected_sequence FROM log_streams WHERE stream_id = ?`, streamID).Scan(&expected); err != nil {
		return 0, "", fmt.Errorf("read log stream watermark: %w", err)
	}
	digest, err := logStreamLastDigest(ctx, tx, streamID)
	return expected, digest, err
}

func logStreamLastDigest(ctx context.Context, tx *sql.Tx, streamID string) (string, error) {
	var digest string
	err := tx.QueryRowContext(ctx, `SELECT batch_digest FROM log_batches WHERE stream_id = ? AND gap_summary_json IS NULL ORDER BY last_sequence DESC LIMIT 1`, streamID).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read last log digest: %w", err)
	}
	return digest, nil
}

func logSegmentID(streamID string, ordinal int64) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("log-segment|%s|%d", streamID, ordinal)))
	return hex.EncodeToString(digest[:])
}

func validProjectedExecutionEvent(input ExecutionEvent) bool {
	var payload map[string]any
	if json.Unmarshal([]byte(input.PayloadJSON), &payload) != nil {
		return false
	}
	switch input.EventType {
	case "LEASE_ACKNOWLEDGED", "PROCESS_EXITED":
		return len(payload) == 0 || (input.EventType == "PROCESS_EXITED" && len(payload) == 1 && validExecutionExitCode(payload["exitCode"]))
	case "START_REJECTED":
		if payload["noProcess"] != true {
			return false
		}
		if len(payload) == 1 {
			return true
		}
		return len(payload) == 2 && payload["errorCode"] == ExecutionErrorStartRejected
	case "PROCESS_STARTED":
		if !validExecutionPID(payload["pid"]) || !validExecutionTime(payload["startedAt"]) || !validExecutionDigest(payload["executableDigest"]) || !validExecutionOpaque(payload["bootId"]) {
			return false
		}
		if len(payload) == 4 {
			return true
		}
		return len(payload) == 5 && validExecutionDigest(payload["argvDigest"])
	case "PROCESS_CANCELLED":
		noProcess, noProcessOK := payload["noProcess"].(bool)
		terminationCode, terminationOK := payload["terminationCode"].(string)
		treeObserved, treeOK := payload["treeObserved"].(bool)
		if !noProcessOK || !terminationOK || !treeOK || len(payload) != 3 {
			return false
		}
		if noProcess {
			return terminationCode == "NOT_STARTED" && treeObserved
		}
		return terminationCode == "PROCESS_TREE_TERMINATED" || terminationCode == "CANCEL_FAILED"
	case "TOOL_TERMINAL_OBSERVED":
		terminal, ok := payload["terminal"].(string)
		if !ok || (terminal != "SUCCEEDED" && terminal != "FAILED") {
			return false
		}
		if len(payload) == 1 {
			return true
		}
		return terminal == "FAILED" && len(payload) == 2 && validExecutionErrorCode(payload["errorCode"])
	case "RESULT_FACTS_OBSERVED":
		if payload["directLoad"] == true {
			result := payload["result"]
			_, commitObserved := payload["serverCommitObserved"].(bool)
			return payload["checkpointPresent"] == false && commitObserved && ((result == "VERIFIED" && payload["serverCommitObserved"] == true && len(payload) == 4) || (result == "FAILED" && len(payload) == 5 && validExecutionErrorCode(payload["errorCode"])))
		}
		if payload["normalImport"] == true {
			result := payload["result"]
			// 普通导入结果保留已公布的专用枚举，其他执行类型仍按通用枚举校验。
			return payload["checkpointPresent"] == false && ((result == "VERIFIED" && len(payload) == 3) ||
				(result == "FAILED" && len(payload) == 4 && (validExecutionErrorCode(payload["errorCode"]) || payload["errorCode"] == normalImportResultEvidenceUnavailable)))
		}
		_, checkpointPresent := payload["checkpointPresent"].(bool)
		result, resultOK := payload["result"].(string)
		if !resultOK || (result != "VERIFIED" && result != "FAILED") || !validExecutionCount(payload["fileCount"]) || !validExecutionBytes(payload["totalBytes"]) || !validExecutionOutputFiles(payload["files"]) || !checkpointPresent {
			return false
		}
		if len(payload) == 5 {
			return true
		}
		return result == "FAILED" && len(payload) == 6 && validExecutionErrorCode(payload["errorCode"])
	default:
		return false
	}
}

// validExecutionOutputFiles 只接受受限相对路径清单：数量上限、非负大小、长度与字符集边界。
// 相对路径禁止绝对前缀与回退段，避免把结果事实变成路径探测通道。
func validExecutionOutputFiles(value any) bool {
	items, ok := value.([]any)
	if !ok || len(items) > 100 {
		return false
	}
	for _, raw := range items {
		file, ok := raw.(map[string]any)
		if !ok || len(file) != 2 {
			return false
		}
		path, ok := file["path"].(string)
		if !ok || path == "" || len(path) > 512 || strings.ContainsAny(path, "\x00\r\n") || strings.HasPrefix(path, "/") || strings.Contains(path, "../") || strings.HasSuffix(path, "/..") || strings.Contains(path, "..\\") {
			return false
		}
		if !validExecutionBytes(file["size"]) {
			return false
		}
	}
	return true
}

func validExecutionPID(value any) bool {
	number, ok := value.(float64)
	return ok && number >= 1 && number == float64(int64(number))
}
func validExecutionExitCode(value any) bool {
	number, ok := value.(float64)
	return ok && number >= -1 && number <= 255 && number == float64(int64(number))
}
func validExecutionCount(value any) bool {
	number, ok := value.(float64)
	return ok && number >= 0 && number <= 1_000_000 && number == float64(int64(number))
}
func validExecutionBytes(value any) bool {
	number, ok := value.(float64)
	return ok && number >= 0 && number <= float64(^uint64(0)) && number == float64(uint64(number))
}
func validExecutionTime(value any) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, text)
	return err == nil
}
func validExecutionDigest(value any) bool { text, ok := value.(string); return ok && isSHA256(text) }

const normalImportResultEvidenceUnavailable = "EVIDENCE_UNAVAILABLE"

func validExecutionErrorCode(value any) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	switch text {
	case ExecutionErrorStartRejected, ExecutionErrorProcessExitNonZero, ExecutionErrorProcessWaitFailed, ExecutionErrorToolFailed, ExecutionErrorResultVerification, ExecutionErrorEvidenceUnavailable, ExecutionErrorCancelledByRequest, ExecutionErrorCancelTimeout, ExecutionErrorCancelFailed:
		return true
	default:
		return false
	}
}
func validExecutionOpaque(value any) bool {
	text, ok := value.(string)
	return ok && validAgentOpaqueValue(text, 256)
}

func executionHasEvent(ctx context.Context, tx *sql.Tx, executionID, eventType string) bool {
	var found int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM execution_events WHERE execution_id = ? AND event_type = ?`, executionID, eventType).Scan(&found)
	return err == nil && found == 1
}

func executionHasConfirmedCancellation(ctx context.Context, tx *sql.Tx, executionID string) bool {
	var payload string
	if err := tx.QueryRowContext(ctx, `SELECT payload_json FROM execution_events WHERE execution_id = ? AND event_type = 'PROCESS_CANCELLED' AND accepted = 1 ORDER BY event_seq DESC LIMIT 1`, executionID).Scan(&payload); err != nil {
		return false
	}
	var value struct {
		TreeObserved bool `json:"treeObserved"`
	}
	return json.Unmarshal([]byte(payload), &value) == nil && value.TreeObserved
}

func executionHasTerminal(ctx context.Context, tx *sql.Tx, executionID, terminal string) bool {
	var payload string
	err := tx.QueryRowContext(ctx, `SELECT payload_json FROM execution_events WHERE execution_id = ? AND event_type = 'TOOL_TERMINAL_OBSERVED' ORDER BY event_seq DESC LIMIT 1`, executionID).Scan(&payload)
	return err == nil && executionEventTerminal(payload) == terminal
}

// executionPlannedActualMatch 从已持久化的最小进程证据读取命令关系，不解析执行事件原文。
func executionPlannedActualMatch(ctx context.Context, tx *sql.Tx, executionID string) string {
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT process_evidence_json FROM task_executions WHERE execution_id = ?`, executionID).Scan(&raw); err != nil || !raw.Valid {
		return "UNAVAILABLE"
	}
	evidence := parseExecutionProcessEvidence(raw.String)
	if evidence == nil || evidence.PlannedActualMatch == "" {
		return "UNAVAILABLE"
	}
	return evidence.PlannedActualMatch
}

func executionEventTerminal(payload string) string {
	var value struct {
		Terminal string `json:"terminal"`
	}
	_ = json.Unmarshal([]byte(payload), &value)
	return value.Terminal
}

func executionEventResult(payload string) string {
	var value struct {
		Result string `json:"result"`
	}
	_ = json.Unmarshal([]byte(payload), &value)
	return value.Result
}

// mergeExecutionProcessEvidenceTx 把进程事件合并为最小安全证据。
// PROCESS_STARTED 只比较 argv 摘要，不保存实际命令；历史事件缺少摘要时保持 UNAVAILABLE。
func mergeExecutionProcessEvidenceTx(ctx context.Context, tx *sql.Tx, executionID string, input ExecutionEvent) (bool, error) {
	var existing sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT process_evidence_json FROM task_executions WHERE execution_id = ?`, executionID).Scan(&existing); err != nil {
		return false, fmt.Errorf("read execution process evidence: %w", err)
	}
	evidence := ExecutionProcessEvidence{}
	if existing.Valid && existing.String != "" {
		if parsed := parseExecutionProcessEvidence(existing.String); parsed != nil {
			evidence = *parsed
		}
	}
	mismatch := false
	switch input.EventType {
	case "START_REJECTED":
		evidence.ErrorCode = ExecutionErrorStartRejected
	case "PROCESS_STARTED":
		var payload struct {
			ArgvDigest string `json:"argvDigest"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode process start evidence: %w", err)
		}
		if payload.ArgvDigest == "" {
			evidence.PlannedActualMatch = "UNAVAILABLE"
			break
		}
		var argvJSON string
		if err := tx.QueryRowContext(ctx, `SELECT planned_argv_json FROM tasks WHERE task_id = (SELECT task_id FROM task_executions WHERE execution_id = ?)`, executionID).Scan(&argvJSON); err != nil {
			return false, fmt.Errorf("read planned argv for evidence: %w", err)
		}
		var argv []string
		if err := json.Unmarshal([]byte(argvJSON), &argv); err != nil || !validExecutionArgv(argv) {
			return false, ErrEventRejected
		}
		plannedDigest, err := executionArgvDigest(argv)
		if err != nil {
			return false, fmt.Errorf("digest planned argv: %w", err)
		}
		evidence.PlannedArgvDigest = plannedDigest
		evidence.ActualArgvDigest = payload.ArgvDigest
		evidence.PlannedActualMatch = "MATCHED"
		if plannedDigest != payload.ArgvDigest {
			evidence.PlannedActualMatch = "MISMATCHED"
			mismatch = true
		}
	case "PROCESS_CANCELLED":
		var payload struct {
			TreeObserved bool `json:"treeObserved"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode process cancellation evidence: %w", err)
		}
		if payload.TreeObserved {
			evidence.ErrorCode = ExecutionErrorCancelledByRequest
		} else {
			evidence.ErrorCode = ExecutionErrorCancelFailed
		}
	case "PROCESS_EXITED":
		var payload struct {
			ExitCode int `json:"exitCode"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode process exit evidence: %w", err)
		}
		evidence.ExitCode = &payload.ExitCode
	case "TOOL_TERMINAL_OBSERVED":
		var payload struct {
			Terminal  string `json:"terminal"`
			ErrorCode string `json:"errorCode"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode tool terminal evidence: %w", err)
		}
		if payload.Terminal == "FAILED" {
			evidence.ErrorCode = payload.ErrorCode
			if evidence.ErrorCode == "" {
				evidence.ErrorCode = ExecutionErrorToolFailed
			}
		}
	case "RESULT_FACTS_OBSERVED":
		var payload struct {
			Result       string `json:"result"`
			ErrorCode    string `json:"errorCode"`
			NormalImport bool   `json:"normalImport"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode result evidence: %w", err)
		}
		if payload.Result == "FAILED" {
			evidence.ErrorCode = payload.ErrorCode
			if payload.NormalImport && evidence.ErrorCode == normalImportResultEvidenceUnavailable {
				evidence.ErrorCode = ExecutionErrorEvidenceUnavailable
			}
			if evidence.ErrorCode == "" {
				evidence.ErrorCode = ExecutionErrorResultVerification
			}
		}
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return false, fmt.Errorf("encode execution process evidence: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_executions SET process_evidence_json = ?, updated_at = ? WHERE execution_id = ?`, string(raw), utcText(input.ReceivedAt), executionID); err != nil {
		return false, fmt.Errorf("write execution process evidence: %w", err)
	}
	return mismatch, nil
}

// parseExecutionProcessEvidence 只接受固定字段和安全范围，损坏或未知值一律不投影。
func parseExecutionProcessEvidence(raw string) *ExecutionProcessEvidence {
	var payload struct {
		ExitCode           *int   `json:"exitCode"`
		PlannedArgvDigest  string `json:"plannedArgvDigest"`
		ActualArgvDigest   string `json:"actualArgvDigest"`
		PlannedActualMatch string `json:"plannedActualMatch"`
		ErrorCode          string `json:"errorCode"`
	}
	if json.Unmarshal([]byte(raw), &payload) != nil {
		return nil
	}
	if payload.ExitCode != nil && (*payload.ExitCode < -1 || *payload.ExitCode > 255) {
		return nil
	}
	if payload.PlannedArgvDigest != "" && !isSHA256(payload.PlannedArgvDigest) {
		return nil
	}
	if payload.ActualArgvDigest != "" && !isSHA256(payload.ActualArgvDigest) {
		return nil
	}
	if payload.PlannedActualMatch != "" && payload.PlannedActualMatch != "MATCHED" && payload.PlannedActualMatch != "MISMATCHED" && payload.PlannedActualMatch != "UNAVAILABLE" {
		return nil
	}
	if payload.ErrorCode != "" && !validExecutionErrorCode(payload.ErrorCode) {
		return nil
	}
	if payload.ExitCode == nil && payload.PlannedArgvDigest == "" && payload.ActualArgvDigest == "" && payload.PlannedActualMatch == "" && payload.ErrorCode == "" {
		return nil
	}
	return &ExecutionProcessEvidence{ExitCode: payload.ExitCode, PlannedArgvDigest: payload.PlannedArgvDigest, ActualArgvDigest: payload.ActualArgvDigest, PlannedActualMatch: payload.PlannedActualMatch, ErrorCode: payload.ErrorCode}
}

// projectTaskOutputLocation 按主体范围裁剪输出位置；授权读者只能看到类型，避免路径成为越权探测通道。
func projectTaskOutputLocation(kind, path string, owner bool) *TaskOutputLocation {
	switch kind {
	case "LOCAL", "OSS", "S3", "COS", "OBS":
	default:
		return &TaskOutputLocation{Kind: "UNAVAILABLE", Redaction: "UNAVAILABLE"}
	}
	if owner && path != "" && len(path) <= 4096 && !strings.ContainsAny(path, "\x00\r\n") {
		return &TaskOutputLocation{Kind: kind, Value: path, Redaction: "FULL"}
	}
	return &TaskOutputLocation{Kind: kind, Redaction: "KIND_ONLY"}
}

// mergeExecutionResultSummaryTx 在同一事务内把已接受的结果事实（含 dump.ckpt 存在性）合并为任务级结果摘要。
// 摘要只含无秘密受控字段；读取失败或字段越界时保持已有摘要不变（失败关闭），不伪造结果。
func mergeExecutionResultSummaryTx(ctx context.Context, tx *sql.Tx, executionID string, observedAt time.Time) error {
	summary := map[string]any{}
	var factsPayload string
	err := tx.QueryRowContext(ctx, `
        SELECT payload_json FROM execution_events
        WHERE execution_id = ? AND event_type = 'RESULT_FACTS_OBSERVED' AND accepted = 1
        ORDER BY event_seq DESC LIMIT 1`, executionID).Scan(&factsPayload)
	if err == nil {
		var facts struct {
			NormalImport         bool   `json:"normalImport"`
			DirectLoad           bool   `json:"directLoad"`
			ServerCommitObserved bool   `json:"serverCommitObserved"`
			ErrorCode            string `json:"errorCode"`
			Result               string `json:"result"`
			FileCount            uint64 `json:"fileCount"`
			TotalBytes           uint64 `json:"totalBytes"`
			CheckpointPresent    bool   `json:"checkpointPresent"`
			Files                []struct {
				Path string `json:"path"`
				Size uint64 `json:"size"`
			} `json:"files"`
		}
		if json.Unmarshal([]byte(factsPayload), &facts) == nil && (facts.Result == "VERIFIED" || facts.Result == "FAILED") {
			summary["result"] = facts.Result
			if facts.DirectLoad {
				summary["directLoad"], summary["checkpointPresent"] = true, false
				// 同表提交观察必须随终态摘要保留，失败不能把已观察提交静默丢弃。
				summary["serverCommitObserved"] = facts.ServerCommitObserved
				if facts.ErrorCode != "" {
					summary["errorCode"] = facts.ErrorCode
				}
			} else if facts.NormalImport {
				summary["normalImport"], summary["checkpointPresent"] = true, false
			} else {
				summary["fileCount"] = facts.FileCount
				summary["totalBytes"] = facts.TotalBytes
				summary["checkpointPresent"] = facts.CheckpointPresent
				files := make([]map[string]any, 0, len(facts.Files))
				for _, file := range facts.Files {
					files = append(files, map[string]any{"path": file.Path, "size": file.Size})
				}
				summary["files"] = files
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read execution result facts: %w", err)
	}
	if len(summary) == 0 {
		return nil
	}
	summary["observedAt"] = utcText(observedAt)
	raw, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("encode execution result summary: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_executions SET result_summary_json = ?, updated_at = ? WHERE execution_id = ?`, string(raw), utcText(observedAt), executionID); err != nil {
		return fmt.Errorf("write execution result summary: %w", err)
	}
	return nil
}

// Backup creates a new, consistent SQLite snapshot using VACUUM INTO. It
// refuses to overwrite an existing file and does not include root-key material.
func (s *Store) Backup(ctx context.Context, destination string) error {
	if s == nil || s.db == nil {
		return errors.New("SQLite store is nil")
	}
	if strings.TrimSpace(destination) == "" {
		return errors.New("backup destination is required")
	}
	absDestination, err := filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("resolve backup destination: %w", err)
	}
	if _, err := os.Stat(absDestination); err == nil {
		return errors.New("backup destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect backup destination: %w", err)
	}
	if info, err := os.Stat(filepath.Dir(absDestination)); err != nil {
		return fmt.Errorf("backup directory is unavailable: %w", err)
	} else if !info.IsDir() {
		return errors.New("backup parent is not a directory")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var literal string
	if err := s.db.QueryRowContext(ctx, "SELECT quote(?)", absDestination).Scan(&literal); err != nil {
		return fmt.Errorf("quote backup destination: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO "+literal); err != nil {
		return fmt.Errorf("create SQLite backup: %w", err)
	}
	return verifyBackup(ctx, absDestination)
}

func (s *Store) withWrite(ctx context.Context, operation func(*sql.Tx) error) error {
	if s == nil || s.db == nil {
		return errors.New("SQLite store is nil")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return withSQLiteCause(fmt.Errorf("begin SQLite write transaction: %w", err))
	}
	defer tx.Rollback()
	if err := operation(tx); err != nil {
		return withSQLiteCause(err)
	}
	if err := tx.Commit(); err != nil {
		return withSQLiteCause(fmt.Errorf("commit SQLite write transaction: %w", err))
	}
	return nil
}

func insertAudit(ctx context.Context, tx *sql.Tx, actorType, actorID, action, objectType, objectID, result, requestID string, occurredAt time.Time) error {
	safeDiff, err := json.Marshal(map[string]string{"objectId": objectID})
	if err != nil {
		return fmt.Errorf("encode audit diff: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
        INSERT INTO audit_events(
            audit_event_id, actor_type, actor_id, action, object_type, object_id,
            result, request_id, safe_diff_json, occurred_at
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
    `, auditID(objectID, requestID), actorType, actorID, action, objectType, objectID, result, requestID, string(safeDiff), utcText(occurredAt)); err != nil {
		return fmt.Errorf("append audit event: %w", err)
	}
	return nil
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

func validateDraftUpdate(input DraftUpdate) error {
	if input.DraftID == "" || input.ExpectedRevision < 1 || input.ConfigFingerprint == "" || input.UpdatedAt.IsZero() {
		return errors.New("draft update identity is invalid")
	}
	if (input.MetadataVersion == "") != (input.CapabilityVersion == "") {
		return errors.New("draft metadata update must include capability version")
	}
	if input.RebindEditing && input.DataSourceID == "" {
		return errors.New("editing draft binding is invalid")
	}
	if (input.ActorSubjectID == "") != (input.RequestID == "") {
		return errors.New("draft audit identity is invalid")
	}
	if !validEditingExportMarker(input.ConfigJSON, input.CapabilityVersion) {
		return errors.New("editing draft marker is invalid")
	}
	if !oneOf(input.ConfigVersion, "v5", "v6") {
		return errors.New("draft configuration version is invalid")
	}
	if !isSHA256(input.ConfigFingerprint) {
		return errors.New("draft configuration fingerprint is invalid")
	}
	if err := validateSafeObjectJSON(input.ConfigJSON); err != nil {
		return fmt.Errorf("draft configuration is invalid: %w", err)
	}
	if err := validateSafeObjectJSON(input.InvalidationJSON); err != nil {
		return fmt.Errorf("draft invalidation is invalid: %w", err)
	}
	if err := validateDraftStructuredJSON(input.ObjectScopeJSON, input.ContentSelectionJSON, input.DataFormatJSON, input.OutputConfigJSON, input.PerformanceConfigJSON, input.FilterConfigJSON, input.DDLBehaviorJSON); err != nil {
		return err
	}
	return nil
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

// validateAgentEnrollmentIssue 防止将原始关联材料或无效时钟写入持久化边界。
func validateAgentEnrollmentIssue(input AgentEnrollmentIssue) error {
	if !validAgentOpaqueValue(input.EnrollmentID, 256) || !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.ActorID, 256) || !validAgentOpaqueValue(input.RequestID, 256) || len(input.TokenDigest) != sha256.Size || input.CreatedAt.IsZero() || input.ExpiresAt.IsZero() || !input.ExpiresAt.After(input.CreatedAt) {
		return errors.New("agent enrollment issue is invalid")
	}
	return nil
}

// validateAgentEnrollmentExchange 确保关联交换只使用短时摘要和固定协议版本。
func validateAgentEnrollmentExchange(input AgentEnrollmentExchange) error {
	if !validAgentOpaqueValue(input.EnrollmentID, 256) || !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.AgentID, 256) || !validAgentOpaqueValue(input.RequestID, 256) || !validAgentProtocolVersion(input.ProtocolVersion) || len(input.EnrollmentMaterialDigest) != sha256.Size || len(input.CredentialDigest) != sha256.Size || input.ExchangedAt.IsZero() {
		return errors.New("agent enrollment exchange is invalid")
	}
	return nil
}

// validateAgentHeartbeat 限制 Agent 可写的当前事实，避免心跳退化为任意 JSON 写入通道。
func validateAgentHeartbeat(input AgentHeartbeat) error {
	if !validAgentOpaqueValue(input.AgentID, 256) || !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.BootID, 256) || !validAgentOpaqueValue(input.RequestID, 256) || !validAgentProtocolVersion(input.ProtocolVersion) || input.ObservedAt.IsZero() || input.ReceivedAt.IsZero() || input.CapacityTotal < 0 || input.CapacityTotal > 1024 || input.CapacityUsed < 0 || input.CapacityUsed > input.CapacityTotal {
		return errors.New("agent heartbeat is invalid")
	}
	if !input.Facts.ObservedAt.Equal(input.ObservedAt) {
		return errors.New("agent heartbeat fact time does not match observation time")
	}
	return validateAgentEnvironmentFacts(input.Facts)
}

func validateAgentEnvironmentFacts(facts AgentEnvironmentFacts) error {
	if nodefacts.ValidateHost(facts.Host) != nil || nodefacts.ValidateInspection(facts.RuntimeInspection) != nil {
		return errors.New("agent node diagnostic facts are invalid")
	}
	if err := nodefacts.Validate(facts.StartedAt, facts.ObservedAt, facts.RuntimeVersions, facts.ExecutionObservation, facts.LogQueue); err != nil {
		return err
	}
	if facts.MemoryTotalBytes > 1<<53-1 || facts.MemoryAvailableBytes > facts.MemoryTotalBytes {
		return errors.New("agent physical memory facts are invalid")
	}
	if !oneOf(facts.OperatingSystem, "WINDOWS", "LINUX") || !oneOf(facts.Architecture, "AMD64", "ARM64") || !validAgentOpaqueValue(facts.AgentVersion, 128) || facts.ObservedAt.IsZero() {
		return errors.New("agent environment facts are invalid")
	}
	for _, percentage := range []*int{facts.CPUUsagePercent, facts.MemoryUsagePercent} {
		if percentage != nil && (*percentage < 0 || *percentage > 100) {
			return errors.New("agent resource percentage is invalid")
		}
	}
	if facts.RuntimeConfigurationDigest != "" && !isSHA256(facts.RuntimeConfigurationDigest) {
		return errors.New("agent runtime configuration digest is invalid")
	}
	if len(facts.DataRootUsages) > 32 {
		return errors.New("agent data root usages exceed limit")
	}
	seenRoots := make(map[string]struct{}, len(facts.DataRootUsages))
	for _, usage := range facts.DataRootUsages {
		if !isSHA256(usage.RootDigest) || usage.AvailableBytes > usage.TotalBytes {
			return errors.New("agent data root usage is invalid")
		}
		if _, exists := seenRoots[usage.RootDigest]; exists {
			return errors.New("agent data root usage is duplicated")
		}
		seenRoots[usage.RootDigest] = struct{}{}
	}
	return nil
}

// ExecutionNodeRuntimeConfigurationDigest 对注册页面声明的本机配置生成稳定摘要。
// 摘要只用于关联后配置漂移检测和空间采样映射，不替代 Agent 对真实路径的本机核验。
func ExecutionNodeRuntimeConfigurationDigest(node ExecutionNode) string {
	return executionNodeRuntimeConfigurationDigest(node.Platform, node.ToolHome, node.JavaPath, node.AllowedRoots)
}

func executionNodeRuntimeConfigurationDigest(platform, toolHome, javaPath string, allowedRoots []string) string {
	payload, err := json.Marshal(struct {
		Platform     string   `json:"platform"`
		ToolHome     string   `json:"toolHome"`
		JavaPath     string   `json:"javaPath"`
		AllowedRoots []string `json:"allowedRoots"`
	}{Platform: platform, ToolHome: toolHome, JavaPath: javaPath, AllowedRoots: allowedRoots})
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

func validAgentProtocolVersion(value string) bool {
	return validAgentOpaqueValue(value, 64)
}

func validAgentOpaqueValue(value string, maximum int) bool {
	return value != "" && len(value) <= maximum && value == strings.TrimSpace(value) && !strings.ContainsRune(value, '\x00') && !strings.ContainsAny(value, "\r\n")
}

// validateExecutionNodeCreate 约束节点配置只能表达受控路由信息。
// 平台与根目录在 Agent 上报前只是管理员声明，仍需严格限制为受支持的平台和绝对路径。
func validateExecutionNodeCreate(input ExecutionNodeCreate) error {
	if input.NodeID == "" || input.CreatorSubjectID == "" || input.DisplayName == "" || input.NormalizedName == "" || input.RequestID == "" || input.IdempotencyKey == "" || input.CreatedAt.IsZero() {
		return errors.New("execution node create identity is invalid")
	}
	if !isSHA256(input.RequestDigest) || !ValidateExecutionNodeRuntimeConfiguration(input.Platform, input.AllowedRoots, input.ToolHome, input.JavaPath) {
		return errors.New("execution node create configuration is invalid")
	}
	return nil
}

// validateExecutionNodeUpdate 复用创建时的平台与根目录约束，并补充乐观锁和审计主体。
func validateExecutionNodeUpdate(input ExecutionNodeUpdate) error {
	if input.NodeID == "" || input.ActorSubjectID == "" || input.ExpectedRevision < 1 || input.DisplayName == "" || input.NormalizedName == "" || input.RequestID == "" || input.UpdatedAt.IsZero() {
		return errors.New("execution node update identity is invalid")
	}
	if !ValidateExecutionNodeRuntimeConfiguration(input.Platform, input.AllowedRoots, input.ToolHome, input.JavaPath) {
		return errors.New("execution node update configuration is invalid")
	}
	return nil
}

// validateExecutionNodeEnvironmentCheckRequest 将浏览器动作限制为一次不可扩展的固定检查请求。
func validateExecutionNodeEnvironmentCheckRequest(input ExecutionNodeEnvironmentCheckRequest) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.ActorSubjectID, 256) ||
		!validAgentOpaqueValue(input.CheckID, 256) || !validAgentOpaqueValue(input.RequestID, 256) ||
		input.ExpectedRevision < 1 || input.RequestedAt.IsZero() {
		return errors.New("execution node environment check request is invalid")
	}
	return nil
}

// validateExecutionNodeEnvironmentCheckRefresh 限制自动续接请求只能绑定刚完成认证的当前 Agent 事实。
func validateExecutionNodeEnvironmentCheckRefresh(input ExecutionNodeEnvironmentCheckRefresh) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.AgentID, 256) ||
		!validAgentOpaqueValue(input.CheckID, 256) || !validAgentOpaqueValue(input.RequestID, 256) ||
		input.FactsRevision < 1 || input.RequestedAt.IsZero() {
		return errors.New("execution node environment check refresh is invalid")
	}
	return nil
}

// validateAgentExecutionNodeEnvironmentCheckCompletion 只允许三种固定稳定证据码。
func validateAgentExecutionNodeEnvironmentCheckCompletion(input AgentExecutionNodeEnvironmentCheckCompletion) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.AgentID, 256) ||
		!validAgentOpaqueValue(input.CheckID, 256) || !validAgentOpaqueValue(input.RequestID, 256) ||
		input.FactsRevision < 1 || input.CompletedAt.IsZero() {
		return errors.New("execution node environment check completion identity is invalid")
	}
	if input.Status == "PASSED" && input.Code == "TOOL_RUNTIME_READY" {
		return nil
	}
	if input.Status == "FAILED" && oneOf(input.Code, "TOOL_RUNTIME_INVALID", "TOOL_RUNTIME_UNAVAILABLE") {
		return nil
	}
	return errors.New("execution node environment check completion result is invalid")
}

// validateExecutionNodeEnable 约束启用动作必须带版本、审计主体和控制面在线窗口。
func validateExecutionNodeEnable(input ExecutionNodeEnable) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.ActorSubjectID, 256) ||
		!validAgentOpaqueValue(input.RequestID, 256) || input.ExpectedRevision < 1 || input.EnabledAt.IsZero() ||
		input.OnlineAfter.IsZero() || input.OnlineAfter.After(input.EnabledAt) {
		return errors.New("execution node enable is invalid")
	}
	return nil
}

// validateExecutionNodeDeletion 保证删除或归档经过对象版本、审计主体和明确时钟。
func validateExecutionNodeDeletion(input ExecutionNodeDeletion) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.ActorSubjectID, 256) ||
		!validAgentOpaqueValue(input.RequestID, 256) || input.ExpectedRevision < 1 || input.DeletedAt.IsZero() {
		return errors.New("execution node deletion identity is invalid")
	}
	return nil
}

// ValidateExecutionNodeConfiguration 只接受首条切片支持的平台及其对应的本机导出目录白名单。
// Windows 白名单兼容既有反斜杠根目录和 /E:/ 正斜杠盘符格式；控制面保存原文，不转换为 URI 或跨平台路径。
func ValidateExecutionNodeConfiguration(platform string, allowedRoots []string) bool {
	if !oneOf(platform, "WINDOWS_AMD64", "LINUX_AMD64", "LINUX_ARM64") || len(allowedRoots) == 0 || len(allowedRoots) > 32 {
		return false
	}
	seen := make(map[string]struct{}, len(allowedRoots))
	for _, root := range allowedRoots {
		if len(root) == 0 || len(root) > 4096 || root != strings.TrimSpace(root) || strings.ContainsRune(root, '\x00') || strings.ContainsAny(root, "\r\n") {
			return false
		}
		if platform == "WINDOWS_AMD64" {
			if !outputpath.IsAllowedRootPath(platform, root) {
				return false
			}
		} else if !strings.HasPrefix(root, "/") {
			return false
		}
		key := root
		if platform == "WINDOWS_AMD64" {
			key = strings.ToLower(root)
		}
		if _, exists := seen[key]; exists {
			return false
		}
		seen[key] = struct{}{}
	}
	return true
}

// ValidateExecutionNodeRuntimeConfiguration 校验浏览器登记的工具、Java 和导出数据目录声明。
// 这里只能验证路径格式；存在性、可执行性、可写性和空间必须由首次关联后的目标 Agent 复核。
func ValidateExecutionNodeRuntimeConfiguration(platform string, allowedRoots []string, toolHome, javaPath string) bool {
	if !ValidateExecutionNodeConfiguration(platform, allowedRoots) {
		return false
	}
	return validExecutionNodeLocalPath(platform, toolHome) && validExecutionNodeLocalPath(platform, javaPath)
}

func validExecutionNodeLocalPath(platform, value string) bool {
	if len(value) == 0 || len(value) > 4096 || value != strings.TrimSpace(value) || strings.ContainsRune(value, '\x00') || strings.ContainsAny(value, "\r\n") {
		return false
	}
	if platform == "WINDOWS_AMD64" {
		return windowsNativeAbsolutePathPattern.MatchString(value)
	}
	return strings.HasPrefix(value, "/")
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

// validateExportDraftCreate 拒绝秘密字段并核对阶段标记；编辑内容摘要与执行能力不能混用。
func validateExportDraftCreate(input ExportDraftCreate) error {
	if input.DraftID == "" || input.OwnerSubjectID == "" || input.DataSourceID == "" || (input.NodeID == "" && input.CapabilityVersion != ExportEditingCapabilityVersion) || input.ToolVersion == "" || input.MetadataVersion == "" || input.CapabilityVersion == "" || input.RequestID == "" || input.IdempotencyKey == "" || input.CreatedAt.IsZero() || input.UpdatedAt.IsZero() {
		return errors.New("export draft create identity is invalid")
	}
	if !validEditingExportMarker(input.ConfigJSON, input.CapabilityVersion) {
		return errors.New("editing draft marker is invalid")
	}
	if !oneOf(input.ConfigVersion, "v5", "v6") {
		return errors.New("export draft configuration version is invalid")
	}
	if !isSHA256(input.ConfigFingerprint) || !isSHA256(input.RequestDigest) {
		return errors.New("export draft create fingerprint is invalid")
	}
	if err := validateSafeObjectJSON(input.ConfigJSON); err != nil {
		return fmt.Errorf("export draft configuration is invalid: %w", err)
	}
	if err := validateSafeObjectJSON(input.InvalidationJSON); err != nil {
		return fmt.Errorf("export draft invalidation is invalid: %w", err)
	}
	if err := validateDraftStructuredJSON(input.ObjectScopeJSON, input.ContentSelectionJSON, input.DataFormatJSON, input.OutputConfigJSON, input.PerformanceConfigJSON, input.FilterConfigJSON, input.DDLBehaviorJSON); err != nil {
		return err
	}
	return nil
}

// validateDraftStructuredJSON 校验 v6 草稿的结构化子配置列。
// 每个值允许为空（写入时回退为 '{}'），非空时必须是安全 JSON 对象。
func validateDraftStructuredJSON(values ...string) error {
	for _, value := range values {
		if value == "" {
			continue
		}
		if err := validateSafeObjectJSON(value); err != nil {
			return fmt.Errorf("draft structured configuration is invalid: %w", err)
		}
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

// validatePrecheckAcknowledgement 只允许确认当前租约和控制面签发的冻结摘要。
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

func oneOf(value string, allowed ...string) bool {
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// nullableInt64 把可选的存储凭据修订映射为可空整数（0 表示未绑定）。
func nullableInt64(value int64) sql.NullInt64 {
	if value < 1 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: value, Valid: true}
}

// sysCredentialRevisionValue 把 sys 凭据修订映射为可空整数（0 表示未配置）。
func sysCredentialRevisionValue(revision int64) sql.NullInt64 {
	if revision < 1 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: revision, Valid: true}
}

func validateTaskSubmission(input TaskSubmission) error {
	if input.CapabilityVersion == ExportEditingCapabilityVersion {
		return errors.New("editing draft cannot be submitted")
	}
	if input.TaskID == "" || input.CreatorSubjectID == "" || input.AuditActorID == "" || input.DataSourceID == "" || input.NodeID == "" || input.PrecheckID == "" || input.CredentialID == "" || input.CredentialRevision < 1 || input.ToolVersion == "" || input.MetadataVersion == "" || input.CapabilityVersion == "" || input.RequestID == "" || input.SubmittedAt.IsZero() {
		return errors.New("task submission identity is invalid")
	}
	if !oneOf(taskType(input), "OBDUMPER_EXPORT", importdomain.TaskType, directload.TaskType) || taskType(input) == directload.TaskType && !validateDirectLoadSubmission(input) || taskType(input) == importdomain.TaskType && !validateNormalImportSubmission(input) || taskType(input) == "OBDUMPER_EXPORT" && !oneOf(input.SnapshotVersion, "v1", "v2") {
		return errors.New("task snapshot version is invalid")
	}
	if !isSHA256(input.ConfigFingerprint) {
		return errors.New("task configuration fingerprint is invalid")
	}
	if err := validateSafeObjectJSON(input.SnapshotJSON); err != nil {
		return fmt.Errorf("task snapshot is invalid: %w", err)
	}
	if err := validateArgvJSON(input.PlannedArgvJSON); err != nil {
		return fmt.Errorf("planned argv is invalid: %w", err)
	}
	if strings.TrimSpace(input.PlannedCommandRedacted) == "" || strings.Contains(input.PlannedCommandRedacted, "--password") {
		return errors.New("planned command must be redacted")
	}
	return nil
}

func validateExecutionClaimNext(input ExecutionClaimNext) error {
	if input.TaskType != "" && input.TaskType != "OBDUMPER_EXPORT" && input.TaskType != importdomain.TaskType && input.TaskType != directload.TaskType {
		return ErrClaimIneligible
	}
	if !isSHA256(input.RequestDigest) {
		return errors.New("execution claim digest is invalid")
	}
	if input.AgentID == "" || input.NodeID == "" || input.ExecutionID == "" || input.LeaseID == "" || input.ScheduledEventID == "" || input.RequestID == "" || input.LeaseTTL <= 0 || input.HeartbeatFreshAfter.IsZero() || input.Now.IsZero() {
		return errors.New("execution claim-next identity is invalid")
	}
	return nil
}

func validTaskCancellationRequest(input TaskCancellationRequest) bool {
	return validAgentOpaqueValue(input.TaskID, 256) && validAgentOpaqueValue(input.SubjectID, 256) &&
		validAgentOpaqueValue(input.RequestID, 256) && validAgentOpaqueValue(input.IdempotencyKey, 256) &&
		validAgentOpaqueValue(input.ExecutionID, 256) && isSHA256(input.RequestDigest) &&
		!input.Now.IsZero() && !input.Deadline.IsZero() && input.Deadline.After(input.Now) && input.Deadline.Sub(input.Now) <= 2*time.Minute
}

func validExecutionControlPoll(input ExecutionControlPoll) bool {
	return validAgentOpaqueValue(input.AgentID, 256) && validAgentOpaqueValue(input.ExecutionID, 256) &&
		validAgentOpaqueValue(input.LeaseID, 256) && input.LeaseEpoch > 0 && isSHA256(input.EnvelopeDigest) && !input.Now.IsZero()
}

func validateExecutionSecretResolutionRequest(input ExecutionSecretResolutionRequest) error {
	if input.AgentID == "" || input.ExecutionID == "" || input.LeaseID == "" || input.LeaseEpoch < 1 || !isSHA256(input.EnvelopeDigest) || input.RequestID == "" || !isSHA256(input.RequestDigest) || input.Now.IsZero() {
		return errors.New("execution secret resolution request is invalid")
	}
	return nil
}

func validateExecutionSecretResolutionOutcome(input ExecutionSecretResolutionOutcome) error {
	if input.AgentID == "" || input.ExecutionID == "" || input.LeaseID == "" || input.LeaseEpoch < 1 || !isSHA256(input.EnvelopeDigest) || input.RequestID == "" || !isSHA256(input.RequestDigest) || input.Now.IsZero() {
		return errors.New("execution secret resolution outcome is invalid")
	}
	return nil
}

func validExecutionArgv(argv []string) bool {
	return executionargv.Valid(argv)
}

func executionEnvelopeDigest(taskID, nodeID, configFingerprint, toolVersion, metadataVersion, capabilityVersion string, argv []string) (string, error) {
	payload, err := json.Marshal(struct {
		TaskID            string   `json:"taskId"`
		NodeID            string   `json:"nodeId"`
		ConfigFingerprint string   `json:"configFingerprint"`
		ToolVersion       string   `json:"toolVersion"`
		MetadataVersion   string   `json:"metadataVersion"`
		CapabilityVersion string   `json:"capabilityVersion"`
		Argv              []string `json:"argv"`
	}{TaskID: taskID, NodeID: nodeID, ConfigFingerprint: configFingerprint, ToolVersion: toolVersion, MetadataVersion: metadataVersion, CapabilityVersion: capabilityVersion, Argv: argv})
	if err != nil {
		return "", fmt.Errorf("encode execution envelope: %w", err)
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

// executionArgvDigest 对冻结信封中的 argv 做稳定摘要；摘要比较不保存也不返回命令内容。
func executionArgvDigest(argv []string) (string, error) {
	raw, err := json.Marshal(argv)
	if err != nil {
		return "", fmt.Errorf("encode argv evidence: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

// executionEnvelopeDigestForStoredTask 只从当前 execution 关联的不可变任务读取信封组成部分。
// 秘密解析前再次计算摘要，避免 Agent 用旧任务、旧节点或被替换的参数请求槽位。
func executionEnvelopeDigestForStoredTask(ctx context.Context, tx *sql.Tx, executionID string, argv []string) (string, error) {
	var taskID, nodeID, configFingerprint, toolVersion, metadataVersion, capabilityVersion string
	err := tx.QueryRowContext(ctx, `
        SELECT t.task_id, e.node_id, t.config_fingerprint, t.tool_version, t.metadata_version, t.capability_version
        FROM task_executions AS e
        JOIN tasks AS t ON t.task_id = e.task_id
        WHERE e.execution_id = ?
    `, executionID).Scan(&taskID, &nodeID, &configFingerprint, &toolVersion, &metadataVersion, &capabilityVersion)
	if err != nil {
		return "", err
	}
	return executionTaskEnvelopeDigest(ctx, tx, taskID, nodeID, configFingerprint, toolVersion, metadataVersion, capabilityVersion, argv)
}

func validateExecutionEvent(input ExecutionEvent) error {
	if input.EventID == "" || input.ExecutionID == "" || input.LeaseID == "" || input.LeaseEpoch < 1 || input.EventSeq < 1 || strings.TrimSpace(input.EventType) == "" || input.ReceivedAt.IsZero() {
		return errors.New("execution event identity is invalid")
	}
	if err := validateSafeObjectJSON(input.PayloadJSON); err != nil {
		return fmt.Errorf("execution event payload is invalid: %w", err)
	}
	return nil
}

func validateSafeObjectJSON(raw string) error {
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return errors.New("must be valid JSON")
	}
	if _, isObject := value.(map[string]any); !isObject {
		return errors.New("must be a JSON object")
	}
	if containsSecretValueKey(value) {
		return errors.New("must not contain a secret value")
	}
	return nil
}

func validateArgvJSON(raw string) error {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return errors.New("must be a JSON string array")
	}
	if values == nil {
		return errors.New("must be a JSON string array")
	}
	for _, value := range values {
		if value == "" || value == "--password" || value == "--sys-password" || strings.HasPrefix(value, "--sys-password=") {
			return errors.New("contains a forbidden command token")
		}
	}
	return nil
}

func containsSecretValueKey(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			switch strings.ToLower(key) {
			case "password", "passwordvalue", "plaintext", "secretvalue", "credentialvalue", "tokenvalue":
				return true
			}
			if containsSecretValueKey(nested) {
				return true
			}
		}
	case []any:
		for _, nested := range typed {
			if containsSecretValueKey(nested) {
				return true
			}
		}
	}
	return false
}

func verifyBackup(ctx context.Context, backupPath string) error {
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(backupPath))
	if err != nil {
		return fmt.Errorf("open SQLite backup: %w", err)
	}
	defer db.Close()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result); err != nil {
		return fmt.Errorf("check SQLite backup: %w", err)
	}
	if !strings.EqualFold(result, "ok") {
		return errors.New("SQLite backup integrity check failed")
	}
	var migrationCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&migrationCount); err != nil {
		return fmt.Errorf("read SQLite backup migration history: %w", err)
	}
	if migrationCount == 0 {
		return errors.New("SQLite backup has no migration history")
	}
	return nil
}

func sqliteDSN(path, mode string) string {
	options := sqlitePragmas
	if mode != "" {
		options = mode + "&" + options
	}
	return "file:" + filepath.ToSlash(path) + "?" + options
}

func sqliteReadOnlyDSN(path string) string {
	return "file:" + filepath.ToSlash(path) + "?mode=ro&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
}

func isSHA256(value string) bool {
	return sha256Pattern.MatchString(value)
}

func utcText(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func auditID(objectID, requestID string) string {
	return "audit-" + objectID + "-" + requestID
}

func isTaskExecutionUnique(err error) bool {
	return strings.Contains(err.Error(), "UNIQUE constraint failed: task_executions.task_id")
}

func isDataSourceNameConstraint(err error) bool {
	return strings.Contains(err.Error(), "UNIQUE constraint failed: data_sources.normalized_name")
}

func isExecutionNodeNameConstraint(err error) bool {
	return strings.Contains(err.Error(), "UNIQUE constraint failed: execution_nodes.normalized_name")
}

func isExecutionEventConstraint(err error) bool {
	message := err.Error()
	return strings.Contains(message, "UNIQUE constraint failed: execution_events.execution_id, execution_events.event_seq") ||
		strings.Contains(message, "FOREIGN KEY constraint failed")
}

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

// templateAuditResource 保持历史导出审计标识，同时为普通导入提供准确的资源与幂等命名空间。
func templateAuditResource(taskType string) string {
	if taskType == "OBLOADER_NORMAL_IMPORT" {
		return "NORMAL_IMPORT_CONFIG_TEMPLATE"
	}
	return "EXPORT_CONFIG_TEMPLATE"
}

// CreateExportConfigTemplate 在同一事务内写入同类型模板、审计与幂等记录。
// 配置不包含凭据、节点、预检查或风险确认；普通导入来源在本事务内再次复验。
func (s *Store) CreateExportConfigTemplate(ctx context.Context, input ExportConfigTemplateCreate) (ExportConfigTemplateCreateResult, error) {
	if input.TaskType == "" {
		input.TaskType = "OBDUMPER_EXPORT"
	}
	if err := validateExportConfigTemplateCreate(input); err != nil {
		return ExportConfigTemplateCreateResult{}, err
	}
	result := ExportConfigTemplateCreateResult{TemplateID: input.TemplateID}
	resourceKind := templateAuditResource(input.TaskType)
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var digest, existingID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = ? AND idempotency_key = ?`,
			input.OwnerSubjectID, "CREATE_"+resourceKind, input.IdempotencyKey).Scan(&digest, &existingID)
		switch {
		case err == nil:
			if digest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.TemplateID, result.Replayed = existingID, true
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("read export config template idempotency: %w", err)
		}
		if input.TaskType == "OBLOADER_NORMAL_IMPORT" {
			if err := validateNormalImportTemplateSource(ctx, tx, input); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO export_config_templates(
                template_id, owner_subject_id, display_name, capability_version, config_json,
                config_fingerprint, source_task_id, created_at, updated_at, revision, task_type
            ) VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, 1, ?)
        `, input.TemplateID, input.OwnerSubjectID, input.DisplayName, input.CapabilityVersion, input.ConfigJSON,
			input.ConfigFingerprint, input.SourceTaskID, utcText(input.CreatedAt), utcText(input.UpdatedAt), input.TaskType); err != nil {
			return fmt.Errorf("insert export config template: %w", err)
		}
		if err := grantCreatedObjectScopes(ctx, tx, input.OwnerSubjectID, "TEMPLATE", input.TemplateID, input.CreatedAt); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.OwnerSubjectID, resourceKind+"_CREATED", resourceKind, input.TemplateID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
			return err
		}
		if input.SourceTaskID != "" {
			if err := insertAudit(ctx, tx, "SUBJECT", input.OwnerSubjectID, "TASK_TEMPLATE_SAVED", "TASK", input.SourceTaskID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, ?, ?, ?, 201, ?, ?, '{}', ?, ?)
        `, input.OwnerSubjectID, "CREATE_"+resourceKind, input.IdempotencyKey, input.RequestDigest, resourceKind, input.TemplateID,
			utcText(input.CreatedAt), utcText(input.CreatedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write export config template idempotency: %w", err)
		}
		return nil
	})
	if err != nil {
		return ExportConfigTemplateCreateResult{}, err
	}
	return result, nil
}

// ListExportConfigTemplates 返回当前角色及范围可见的导出模板摘要，不含配置 JSON。
func (s *Store) ListExportConfigTemplates(ctx context.Context, ownerSubjectID string) ([]ExportConfigTemplate, error) {
	return s.listConfigTemplates(ctx, ownerSubjectID, true)
}

// ListConfigTemplates 返回当前主体可见的两类模板摘要，不包含配置或绑定事实。
func (s *Store) ListConfigTemplates(ctx context.Context, ownerSubjectID string) ([]ExportConfigTemplate, error) {
	return s.listConfigTemplates(ctx, ownerSubjectID, false)
}

func (s *Store) listConfigTemplates(ctx context.Context, ownerSubjectID string, exportOnly bool) ([]ExportConfigTemplate, error) {
	if ownerSubjectID == "" {
		return nil, errors.New("template owner is required")
	}
	predicate := ""
	if exportOnly {
		predicate = " AND task_type='OBDUMPER_EXPORT'"
	}
	rows, err := s.db.QueryContext(ctx, `
        SELECT template_id, owner_subject_id, display_name, capability_version, '' , config_fingerprint,
               COALESCE(source_task_id, ''), revision, created_at, updated_at, task_type
        FROM export_config_templates WHERE `+templatePermissionPredicate("READ")+predicate+` ORDER BY created_at DESC,template_id DESC`, ownerSubjectID)
	if err != nil {
		return nil, fmt.Errorf("list export config templates: %w", err)
	}
	defer rows.Close()
	var templates []ExportConfigTemplate
	for rows.Next() {
		var template ExportConfigTemplate
		var configJSON string
		var createdAt, updatedAt string
		if err := rows.Scan(&template.TemplateID, &template.OwnerSubjectID, &template.DisplayName, &template.CapabilityVersion,
			&configJSON, &template.ConfigFingerprint, &template.SourceTaskID, &template.Revision, &createdAt, &updatedAt, &template.TaskType); err != nil {
			return nil, fmt.Errorf("scan export config template: %w", err)
		}
		if template.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
			return nil, fmt.Errorf("parse export config template create time: %w", err)
		}
		if template.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
			return nil, fmt.Errorf("parse export config template update time: %w", err)
		}
		// 共享模板不披露来源任务；获得模板职责不等于获得历史任务读取权。
		if template.OwnerSubjectID != ownerSubjectID {
			template.SourceTaskID = ""
		}
		templates = append(templates, template)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate export config templates: %w", err)
	}
	return templates, nil
}

// GetAuthorizedExportConfigTemplate 供控制面内部读取当前授权模板，配置不直接返回浏览器。
// 类型核对可使用管理职责，真正派生仍须在入口单独检查模板使用权限；无权与不存在同错。
func (s *Store) GetAuthorizedExportConfigTemplate(ctx context.Context, templateID, subjectID string) (ExportConfigTemplate, error) {
	if templateID == "" || subjectID == "" {
		return ExportConfigTemplate{}, ErrDataSourceNotFound
	}
	var template ExportConfigTemplate
	var createdAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
        SELECT template_id, owner_subject_id, display_name, capability_version, config_json, config_fingerprint,
               COALESCE(source_task_id, ''), revision, created_at, updated_at, task_type
        FROM export_config_templates WHERE template_id = ? AND `+templatePermissionPredicate("READ"), templateID, subjectID).
		Scan(&template.TemplateID, &template.OwnerSubjectID, &template.DisplayName, &template.CapabilityVersion, &template.ConfigJSON,
			&template.ConfigFingerprint, &template.SourceTaskID, &template.Revision, &createdAt, &updatedAt, &template.TaskType)
	if errors.Is(err, sql.ErrNoRows) {
		return ExportConfigTemplate{}, ErrDataSourceNotFound
	}
	if err != nil {
		return ExportConfigTemplate{}, fmt.Errorf("read authorized export config template: %w", err)
	}
	if template.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
		return ExportConfigTemplate{}, fmt.Errorf("parse export config template create time: %w", err)
	}
	if template.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return ExportConfigTemplate{}, fmt.Errorf("parse export config template update time: %w", err)
	}
	if template.OwnerSubjectID != subjectID {
		template.SourceTaskID = ""
	}
	return template, nil
}

// UpdateExportConfigTemplate 只允许版本保护的模板名称更新；配置内容不可变。
func (s *Store) UpdateExportConfigTemplate(ctx context.Context, input ExportConfigTemplateUpdate) (int64, error) {
	if input.TemplateID == "" || input.ActorSubjectID == "" || input.ExpectedRevision < 1 || input.RequestID == "" || strings.TrimSpace(input.DisplayName) == "" || len(input.DisplayName) > 256 || input.UpdatedAt.IsZero() {
		return 0, errors.New("export config template update is invalid")
	}
	revision := int64(0)
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var owner, taskType string
		var currentRevision int64
		if err := tx.QueryRowContext(ctx, `SELECT owner_subject_id, revision, task_type FROM export_config_templates WHERE template_id = ?`, input.TemplateID).Scan(&owner, &currentRevision, &taskType); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrDataSourceNotFound
			}
			return fmt.Errorf("read export config template for update: %w", err)
		}
		if err := checkTemplateManagement(ctx, tx, input.ActorSubjectID, input.TemplateID); err != nil {
			return err
		}
		if currentRevision != input.ExpectedRevision {
			return ErrRevisionConflict
		}
		if _, err := tx.ExecContext(ctx, `UPDATE export_config_templates SET display_name = ?, revision = revision + 1, updated_at = ? WHERE template_id = ?`,
			strings.TrimSpace(input.DisplayName), utcText(input.UpdatedAt), input.TemplateID); err != nil {
			return fmt.Errorf("update export config template: %w", err)
		}
		revision = currentRevision + 1
		kind := templateAuditResource(taskType)
		return insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, kind+"_RENAMED", kind, input.TemplateID, "SUCCEEDED", input.RequestID, input.UpdatedAt)
	})
	return revision, err
}

// DeleteExportConfigTemplate 在同一事务复验模板管理职责和版本；无权与不存在同错。
func (s *Store) DeleteExportConfigTemplate(ctx context.Context, templateID, actorSubjectID string, expectedRevision int64, requestID string, deletedAt time.Time) error {
	if templateID == "" || actorSubjectID == "" || expectedRevision < 1 || requestID == "" || deletedAt.IsZero() {
		return errors.New("export config template deletion is invalid")
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		var owner, taskType string
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT owner_subject_id, revision, task_type FROM export_config_templates WHERE template_id = ?`, templateID).Scan(&owner, &revision, &taskType); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrDataSourceNotFound
			}
			return fmt.Errorf("read export config template for deletion: %w", err)
		}
		if err := checkTemplateManagement(ctx, tx, actorSubjectID, templateID); err != nil {
			return err
		}
		if revision != expectedRevision {
			return ErrRevisionConflict
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM export_config_templates WHERE template_id = ?`, templateID); err != nil {
			return fmt.Errorf("delete export config template: %w", err)
		}
		kind := templateAuditResource(taskType)
		return insertAudit(ctx, tx, "SUBJECT", actorSubjectID, kind+"_DELETED", kind, templateID, "SUCCEEDED", requestID, deletedAt)
	})
}

// validateExportConfigTemplateCreate 校验模板创建输入：名称、指纹与安全配置 JSON。
func validateExportConfigTemplateCreate(input ExportConfigTemplateCreate) error {
	if input.TaskType != "OBDUMPER_EXPORT" && input.TaskType != "OBLOADER_NORMAL_IMPORT" {
		return errors.New("模板类型不受支持")
	}
	if input.TemplateID == "" || input.OwnerSubjectID == "" || strings.TrimSpace(input.DisplayName) == "" || len(input.DisplayName) > 256 ||
		input.CapabilityVersion == "" || !isSHA256(input.ConfigFingerprint) || input.RequestID == "" || input.IdempotencyKey == "" || !isSHA256(input.RequestDigest) || input.CreatedAt.IsZero() {
		return errors.New("export config template create is incomplete")
	}
	if err := validateSafeObjectJSON(input.ConfigJSON); err != nil {
		return fmt.Errorf("export config template config is invalid: %w", err)
	}
	return nil
}
