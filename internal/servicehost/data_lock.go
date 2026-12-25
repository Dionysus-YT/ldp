package servicehost

import (
	"os"
	"path/filepath"

	"ldp/internal/credential"
	"ldp/internal/servicelog"
)

// LockServerData 独占服务端数据目录。关闭句柄释放系统锁，进程退出后不需要清理锁文件。
func LockServerData(directory string) (*os.File, error) {
	if err := credential.PreparePrivateDirectory(directory); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(directory, ".ldp-server.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := lockDataFile(file); err != nil {
		_ = file.Close()
		return nil, servicelog.WithCause(err, "SERVER_DATA_LOCK_UNAVAILABLE", "服务端数据目录无法独占，请确认原实例已停止")
	}
	return file, nil
}
