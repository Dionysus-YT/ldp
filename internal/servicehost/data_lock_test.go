package servicehost

import (
	"path/filepath"
	"testing"
)

func TestServerDataLock独占并可释放(t *testing.T) {
	data := t.TempDir()
	first, err := LockServerData(data)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := LockServerData(filepath.Join(data, ".")); err == nil {
		second.Close()
		t.Fatal("同一数据目录允许了第二个所有者")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := LockServerData(data)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
}
