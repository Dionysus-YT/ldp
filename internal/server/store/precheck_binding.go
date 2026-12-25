package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"ldp/internal/directload"
	"ldp/internal/exportobject"
	"ldp/internal/importdomain"
	"ldp/internal/outputpath"
	"ldp/internal/precheckcontract"
)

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
	if binding.StorageCredentialID != "" {
		var valid int
		err := tx.QueryRowContext(ctx, `
            SELECT 1 FROM storage_credentials sc
            JOIN task_drafts d ON d.owner_subject_id=sc.owner_subject_id
            WHERE d.draft_id=? AND sc.storage_credential_id=? AND sc.current_revision=?
              AND (SELECT COUNT(*) FROM storage_credential_revisions r
                   WHERE r.storage_credential_id=sc.storage_credential_id AND r.revision=sc.current_revision
                     AND r.secret_type IN ('STORAGE_ACCESS_KEY','STORAGE_SECRET_KEY') AND r.status='ACTIVE')=2
        `, binding.DraftID, binding.StorageCredentialID, binding.StorageCredentialRevision).Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPrecheckLeaseRejected
		}
		if err != nil {
			return fmt.Errorf("check precheck storage credential: %w", err)
		}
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
        FROM task_drafts AS d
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
        FROM task_drafts AS d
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
