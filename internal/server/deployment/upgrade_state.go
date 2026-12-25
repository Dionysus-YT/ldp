package deployment

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"

	"ldp/internal/credential"
	"ldp/internal/server/store"
	"ldp/internal/servicehost"
	"ldp/internal/servicelog"
)

const (
	upgradeDatabase = "local-mvp.db"
	upgradeLogs     = "local-mvp-logs"
	restoreMarker   = ".ldp-restore-pending"
	upgradeMarker   = ".ldp-upgrade-pending"
)

var upgradeNamePattern = regexp.MustCompile(`^\.ldp-upgrade-[a-zA-Z0-9]{8,64}$`)

// CheckUpgradeRestore 阻止服务在数据库和日志恢复尚未成对完成时启动。
func CheckUpgradeRestore(directory string) error {
	_, err := os.Lstat(filepath.Join(directory, restoreMarker))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return servicelog.WithCause(errors.New("存在待完成的升级恢复"), "UPGRADE_RESTORE_PENDING", "升级恢复尚未完成，请先恢复备份中的数据库和日志")
}

func upgradePending(directory string) bool {
	_, err := os.Lstat(filepath.Join(directory, upgradeMarker))
	return !errors.Is(err, os.ErrNotExist)
}

// GuardUpgradeTraffic 在试启动期间只提供健康检查；提交后停止检查本次升级标记。
func GuardUpgradeTraffic(directory string, next http.Handler) http.Handler {
	if !upgradePending(directory) {
		return next
	}
	var pending atomic.Bool
	pending.Store(true)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pending.Load() && r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
			if upgradePending(directory) {
				w.Header().Set("Cache-Control", "no-store")
				http.Error(w, "服务端正在完成升级", http.StatusServiceUnavailable)
				return
			}
			pending.Store(false)
		}
		next.ServeHTTP(w, r)
	})
}

// CommitUpgradeState 在启动器核验健康后释放本次升级的流量隔离。
func CommitUpgradeState(directory, name string) error {
	if !upgradeNamePattern.MatchString(name) {
		return errors.New("升级备份名称无效")
	}
	path := filepath.Join(directory, upgradeMarker)
	content, err := os.ReadFile(path)
	if err != nil || string(content) != name {
		return errors.New("升级标记与本次备份不匹配")
	}
	// 解除隔离与留下提交回执是同一次重命名；启动器即使此刻退出，也不能再回退已开放业务的版本。
	return os.Rename(path, filepath.Join(directory, name, "committed"))
}

// BackupUpgradeState 在停服并独占数据目录后，冻结数据库和对应日志，不复制身份、凭据根密钥。
func BackupUpgradeState(ctx context.Context, directory, name string) error {
	if !upgradeNamePattern.MatchString(name) {
		return errors.New("升级备份名称无效")
	}
	lock, err := servicehost.LockServerData(directory)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := CheckUpgradeRestore(directory); err != nil {
		return err
	}
	if upgradePending(directory) {
		return errors.New("已有未完成的升级，请先处理原升级备份")
	}
	if err := CheckStopped(directory); err != nil {
		return err
	}
	backup := filepath.Join(directory, name)
	if err := os.Mkdir(backup, 0700); err != nil {
		return err
	}
	if err := credential.PreparePrivateDirectory(backup); err != nil {
		return err
	}
	if err := store.BackupStoppedDatabase(ctx, filepath.Join(directory, upgradeDatabase), filepath.Join(backup, upgradeDatabase)); err != nil {
		return err
	}
	if err := copyUpgradeLogs(directory, backup); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(backup, "complete"), nil, 0600); err != nil {
		return err
	}
	return writeUpgradeMarker(filepath.Join(directory, upgradeMarker), name)
}

// RestoreUpgradeState 在停服后恢复快照；保存原文件直到替换完成，中断时保留标记和快照供重试。
func RestoreUpgradeState(ctx context.Context, directory, name string) error {
	if !upgradeNamePattern.MatchString(name) {
		return errors.New("升级备份名称无效")
	}
	lock, err := servicehost.LockServerData(directory)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := CheckStopped(directory); err != nil {
		return err
	}
	if upgradePending(directory) {
		activeName, err := os.ReadFile(filepath.Join(directory, upgradeMarker))
		if err != nil || string(activeName) != name {
			return errors.New("升级标记与本次备份不匹配")
		}
	}
	backup := filepath.Join(directory, name)
	info, err := os.Lstat(backup)
	if err != nil || !info.IsDir() {
		return errors.New("升级备份目录不可用")
	}
	if info, err := os.Lstat(filepath.Join(backup, "complete")); err != nil || !info.Mode().IsRegular() {
		return errors.New("升级备份尚未完成")
	}
	if _, err := os.Lstat(filepath.Join(backup, "committed")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("该升级已提交，不能作为失败升级回退")
	}
	marker := filepath.Join(directory, restoreMarker)
	previous, err := os.ReadFile(marker)
	if err == nil && string(previous) != name || err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("已有其他升级恢复待完成")
	}
	stage, err := os.MkdirTemp(directory, ".ldp-restore-")
	if err != nil {
		return err
	}
	keepStage := false
	defer func() {
		if !keepStage {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := store.BackupStoppedDatabase(ctx, filepath.Join(backup, upgradeDatabase), filepath.Join(stage, upgradeDatabase)); err != nil {
		return err
	}
	if err := copyUpgradeLogs(backup, stage); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(stage, "previous"), 0700); err != nil {
		return err
	}
	// 在第一项替换之前持久化标记。未清除标记时，正常入口拒绝打开 SQLite 或恢复索引。
	if err := writeUpgradeMarker(marker, name); err != nil {
		return err
	}
	keepStage = true
	for _, component := range []string{upgradeDatabase, upgradeDatabase + "-wal", upgradeDatabase + "-shm", upgradeLogs} {
		path := filepath.Join(directory, component)
		if err := os.Rename(path, filepath.Join(stage, "previous", component)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("暂存升级后的本地状态失败: %w", err)
		}
	}
	for _, component := range []string{upgradeDatabase, upgradeLogs} {
		source := filepath.Join(stage, component)
		if err := os.Rename(source, filepath.Join(directory, component)); err != nil && !(component == upgradeLogs && errors.Is(err, os.ErrNotExist)) {
			return fmt.Errorf("安装恢复快照失败: %w", err)
		}
	}
	if err := os.Remove(filepath.Join(directory, upgradeMarker)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(marker); err != nil {
		return err
	}
	keepStage = false
	return nil
}

func copyUpgradeLogs(from, to string) error {
	source := filepath.Join(from, upgradeLogs)
	info, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return errors.New("升级日志目录不可用")
	}
	return os.CopyFS(filepath.Join(to, upgradeLogs), os.DirFS(source))
}

func writeUpgradeMarker(path, name string) error {
	if content, err := os.ReadFile(path); !errors.Is(err, os.ErrNotExist) {
		if err == nil && string(content) == name {
			return nil
		}
		return errors.New("已有不同的升级状态标记")
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".ldp-marker-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(name)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
