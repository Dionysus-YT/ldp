package migrate

import (
	"context"
	"database/sql"
	"errors"

	"ldp/internal/servicelog"
	"ldp/migrations/ldp"
)

const applicationID = 0x4C445032

// CheckLDP 在开启 WAL 前以只读连接检查已有库。仅首装允许未初始化的空库。
func CheckLDP(ctx context.Context, db *sql.DB, allowEmpty bool) error {
	var id, objects int
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&objects); err != nil {
		return err
	}
	if allowEmpty && id == 0 && objects == 0 {
		return nil
	}
	if id != applicationID {
		return servicelog.WithCause(errors.New("incompatible SQLite application id"), "SQLITE_SCHEMA_INCOMPATIBLE", "此数据库不属于 LDP 新库系列，请使用独立空目录或匹配的备份")
	}
	applied, exists, err := loadApplied(ctx, db)
	if err != nil {
		return err
	}
	items, err := loadMigrations(ldp.Files)
	if err != nil {
		return err
	}
	if !exists || len(applied) == 0 || len(applied) > len(items) || (!allowEmpty && len(applied) != len(items)) {
		return servicelog.WithCause(errors.New("invalid LDP migration history"), "SQLITE_MIGRATION_FAILED", "新库迁移历史缺失或版本不匹配")
	}
	for _, item := range items[:len(applied)] {
		if applied[item.version] != item.checksum {
			return servicelog.WithCause(errors.New("LDP migration checksum mismatch"), "SQLITE_MIGRATION_CHECKSUM_MISMATCH", "新库迁移摘要不匹配，已拒绝打开")
		}
	}
	return nil
}

// ApplyLDP 只应用 V2 迁移，拒绝非本系列的已有数据库。
func ApplyLDP(ctx context.Context, db *sql.DB) error {
	if err := CheckLDP(ctx, db, true); err != nil {
		return err
	}
	if err := ApplyFS(ctx, db, ldp.Files); err != nil {
		return err
	}
	return CheckLDP(ctx, db, false)
}
