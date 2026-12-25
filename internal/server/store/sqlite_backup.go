package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ldp/internal/server/migrate"
)

// Backup 生成并验证一致的 SQLite 快照，不覆盖现有文件，也不复制根密钥。
func (s *Store) Backup(ctx context.Context, destination string) error {
	if s == nil || s.db == nil {
		return errors.New("SQLite store is nil")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return backupSQLite(ctx, s.db, destination)
}

// BackupStoppedDatabase 从已独占的旧数据库产生快照，不执行当前版本迁移。
func BackupStoppedDatabase(ctx context.Context, source, destination string) error {
	if err := VerifyBackup(ctx, source); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(source))
	if err != nil {
		return err
	}
	defer db.Close()
	return backupSQLite(ctx, db, destination)
}

func backupSQLite(ctx context.Context, db *sql.DB, destination string) error {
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

	var literal string
	if err := db.QueryRowContext(ctx, "SELECT quote(?)", absDestination).Scan(&literal); err != nil {
		return fmt.Errorf("quote backup destination: %w", err)
	}
	if _, err := db.ExecContext(ctx, "VACUUM INTO "+literal); err != nil {
		return fmt.Errorf("create SQLite backup: %w", err)
	}
	return VerifyBackup(ctx, absDestination)
}

// VerifyBackup 检查 SQLite 快照可读且匹配新库标识及迁移摘要，不执行迁移。
func VerifyBackup(ctx context.Context, backupPath string) error {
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
	return migrate.CheckLDP(ctx, db, false)
}
