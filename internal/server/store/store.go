package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"ldp/internal/precheckcontract"
	"ldp/internal/server/migrate"
	"ldp/internal/servicelog"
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

	if existing, statErr := os.Stat(absPath); statErr == nil && existing.Size() > 0 && existing.Mode().IsRegular() {
		check, err := sql.Open("sqlite", sqliteReadOnlyDSN(absPath))
		if err != nil {
			return nil, err
		}
		err = migrate.CheckLDP(ctx, check, true)
		closeErr := check.Close()
		if err != nil {
			return nil, withSQLiteCause(err)
		}
		if closeErr != nil {
			return nil, closeErr
		}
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

func (s *Store) initialize(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errors.New("SQLite store is nil")
	}
	if err := s.db.PingContext(ctx); err != nil {
		return withSQLiteCause(fmt.Errorf("ping SQLite database: %w", err))
	}
	if err := migrate.ApplyLDP(ctx, s.db); err != nil {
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

const serverAuditActor = "ldp_server"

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
	return value.UTC().Format("2006-01-02T15:04:05.000000000Z")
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
