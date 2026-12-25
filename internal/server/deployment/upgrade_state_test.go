package deployment

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ldp/internal/server/store"
)

func TestUpgradeState恢复数据库和对应日志(t *testing.T) {
	ctx, directory := t.Context(), t.TempDir()
	writeTestListenSettings(t, directory, testSettings(t), "127.0.0.1:0")
	databasePath := filepath.Join(directory, upgradeDatabase)
	database, err := store.Open(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	writeFixture := func(value string) {
		t.Helper()
		db, err := sql.Open("sqlite", databasePath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec("CREATE TABLE IF NOT EXISTS upgrade_test (value TEXT); DELETE FROM upgrade_test"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO upgrade_test VALUES (?)", value); err != nil {
			t.Fatal(err)
		}
	}
	writeFixture("before")
	logDirectory := filepath.Join(directory, upgradeLogs)
	if err := os.Mkdir(logDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	for _, filename := range []string{"segment.jsonl", "root-key-fixture"} {
		parent := logDirectory
		if filename == "root-key-fixture" {
			parent = directory
		}
		if err := os.WriteFile(filepath.Join(parent, filename), []byte("before"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const backupName = ".ldp-upgrade-Synthetic1"
	if err := BackupUpgradeState(ctx, directory, backupName); err != nil {
		t.Fatal(err)
	}
	if !upgradePending(directory) {
		t.Fatal("试启动缺少流量隔离")
	}
	if _, err := os.Stat(filepath.Join(directory, backupName, "root-key-fixture")); !os.IsNotExist(err) {
		t.Fatal("升级备份不得复制身份材料")
	}
	writeFixture("after")
	if err := os.WriteFile(filepath.Join(logDirectory, "segment.jsonl"), []byte("after"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeUpgradeMarker(filepath.Join(directory, restoreMarker), backupName); err != nil {
		t.Fatal(err)
	}
	if CheckUpgradeRestore(directory) == nil {
		t.Fatal("恢复中断后必须阻止普通启动")
	}
	if err := RestoreUpgradeState(ctx, directory, backupName); err != nil {
		t.Fatal(err)
	}
	if upgradePending(directory) || CheckUpgradeRestore(directory) != nil {
		t.Fatal("完整恢复必须解除隔离")
	}
	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow("SELECT value FROM upgrade_test").Scan(&value); err != nil || value != "before" {
		t.Fatalf("数据库未恢复到备份位置: %q %v", value, err)
	}
	content, err := os.ReadFile(filepath.Join(logDirectory, "segment.jsonl"))
	if err != nil || string(content) != "before" {
		t.Fatalf("日志未与数据库一起恢复: %q %v", content, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	const committedName = ".ldp-upgrade-Synthetic3"
	if err := BackupUpgradeState(ctx, directory, committedName); err != nil {
		t.Fatal(err)
	}
	if err := CommitUpgradeState(directory, committedName); err != nil {
		t.Fatal(err)
	}
	if err := RestoreUpgradeState(ctx, directory, committedName); err == nil || !strings.Contains(err.Error(), "已提交") {
		t.Fatalf("已开放业务的升级仍可被当作失败升级回退: %v", err)
	}
}

func TestUpgradeTraffic健康通过后才开放业务(t *testing.T) {
	directory := t.TempDir()
	const backupName = ".ldp-upgrade-Synthetic2"
	if err := os.Mkdir(filepath.Join(directory, backupName), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeUpgradeMarker(filepath.Join(directory, upgradeMarker), backupName); err != nil {
		t.Fatal(err)
	}
	handler := GuardUpgradeTraffic(directory, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	check := func(path string, want int) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != want {
			t.Fatalf("%s: %d, want %d", path, response.Code, want)
		}
	}
	check("/healthz", http.StatusNoContent)
	check("/agent/v2/heartbeats", http.StatusServiceUnavailable)
	check("/api/v2/tasks", http.StatusServiceUnavailable)
	if err := CommitUpgradeState(directory, backupName); err != nil {
		t.Fatal(err)
	}
	if receipt, err := os.ReadFile(filepath.Join(directory, backupName, "committed")); err != nil || string(receipt) != backupName {
		t.Fatalf("试启动未留下升级提交回执: %q %v", receipt, err)
	}
	check("/agent/v2/heartbeats", http.StatusNoContent)
}
