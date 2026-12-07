package store

import (
	"errors"

	"ob-data-orch/internal/servicelog"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// SQLiteCause 只使用驱动结果码。SQLite 的错误文本可能包含 SQL、参数或数据库路径。
func SQLiteCause(err error) servicelog.Cause {
	var result *sqlite.Error
	if !errors.As(err, &result) {
		return servicelog.Cause{}
	}
	code := result.Code()
	// 低八位是主结果码，日志另保留扩展结果码供定位。
	var cause servicelog.Cause
	switch code & 0xff {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
		cause = servicelog.Cause{Code: "SQLITE_LOCKED", Message: "SQLite 被其他连接或事务锁定"}
	case sqlite3.SQLITE_FULL:
		cause = servicelog.Cause{Code: "SQLITE_DISK_FULL", Message: "SQLite 无法继续写入，磁盘或数据库容量已达上限"}
	case sqlite3.SQLITE_READONLY:
		cause = servicelog.Cause{Code: "SQLITE_READ_ONLY", Message: "SQLite 或其日志文件处于只读状态"}
	case sqlite3.SQLITE_PERM, sqlite3.SQLITE_AUTH:
		cause = servicelog.Cause{Code: "SQLITE_ACCESS_DENIED", Message: "SQLite 拒绝当前访问"}
	case sqlite3.SQLITE_CORRUPT:
		cause = servicelog.Cause{Code: "SQLITE_CORRUPT", Message: "SQLite 检测到数据库结构损坏"}
	case sqlite3.SQLITE_NOTADB:
		cause = servicelog.Cause{Code: "SQLITE_INVALID_FILE", Message: "数据文件不是有效的 SQLite 数据库"}
	case sqlite3.SQLITE_CANTOPEN:
		cause = servicelog.Cause{Code: "SQLITE_CANNOT_OPEN", Message: "SQLite 无法打开数据库或其关联文件"}
	case sqlite3.SQLITE_IOERR:
		cause = servicelog.Cause{Code: "SQLITE_IO_ERROR", Message: "SQLite 读写数据库或关联文件时遇到 I/O 错误"}
	case sqlite3.SQLITE_CONSTRAINT:
		cause = servicelog.Cause{Code: "SQLITE_CONSTRAINT_REJECTED", Message: "SQLite 数据完整性约束拒绝了写入"}
	case sqlite3.SQLITE_INTERRUPT:
		cause = servicelog.Cause{Code: "SQLITE_INTERRUPTED", Message: "SQLite 操作被中断"}
	case sqlite3.SQLITE_SCHEMA:
		cause = servicelog.Cause{Code: "SQLITE_SCHEMA_CHANGED", Message: "SQLite 执行期间发现数据库结构发生变化"}
	case sqlite3.SQLITE_NOMEM:
		cause = servicelog.Cause{Code: "SQLITE_MEMORY_EXHAUSTED", Message: "SQLite 无法分配操作所需的内存"}
	default:
		cause = servicelog.Cause{Code: "SQLITE_OPERATION_REJECTED", Message: "SQLite 返回错误，操作未完成", CauseCode: servicelog.UnclassifiedCauseCode}
	}
	cause.SQLiteResultCode = code
	return cause
}

func withSQLiteCause(err error) error {
	if servicelog.ClassifiedCause(err).Code != "" {
		return err
	}
	if cause := SQLiteCause(err); cause.Code != "" {
		return cause.Wrap(err)
	}
	return err
}
