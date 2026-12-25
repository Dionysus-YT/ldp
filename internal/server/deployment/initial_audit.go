package deployment

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"ldp/internal/credential"
	"ldp/internal/server/accesscontrol"
	"ldp/internal/server/store"
	"ldp/internal/servicehost"
	"ldp/internal/servicelog"
)

const initialAuditConfirmation = "GRANT_AUDIT_LOG admin"

// BootstrapInitialAuditAccess 是原安装入口的显式离线操作，不由服务启动、网页或 Agent 调用。
// 它不初始化配置或身份；只在服务端端口空闲、原口令及固定确认短语均通过后打开现有库。
func BootstrapInitialAuditAccess(ctx context.Context, directory string, input io.Reader, output io.Writer) error {
	content, err := os.ReadFile(filepath.Join(directory, "settings.json"))
	if err != nil {
		return passwordPersistenceError(err, "AUDIT_BOOTSTRAP_SETTINGS_READ_FAILED", "首次审计授权无法读取原安装配置")
	}
	var settings Settings
	if json.Unmarshal(content, &settings) != nil || validateSettings(settings) != nil {
		return servicelog.WithCause(ErrSettingsInvalid, "AUDIT_BOOTSTRAP_SETTINGS_INVALID", "原安装配置未通过校验，未执行首次审计授权")
	}
	databasePath := filepath.Join(directory, "local-mvp.db")
	if info, err := os.Stat(databasePath); err != nil || !info.Mode().IsRegular() {
		return passwordPersistenceError(err, "AUDIT_BOOTSTRAP_DATABASE_UNAVAILABLE", "原安装目录没有可读取的现役数据库，未执行首次审计授权")
	}
	// 持有监听端口直到操作结束，拒绝与现役服务端并行，也阻止其在授权中途启动。
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", settings.ListenAddress)
	if err != nil {
		cause := servicelog.ListenCause(err)
		cause.Message = "首次审计授权要求独占服务端监听地址，" + cause.Message
		return cause.Wrap(err)
	}
	defer listener.Close()
	lock, err := servicehost.LockServerData(directory)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := CheckUpgradeRestore(directory); err != nil {
		return err
	}
	if _, err = fmt.Fprintln(output, "将仅为固定 admin 显式授予 CAP_AUDIT_LOG（审计读取），不增加业务对象权限。此入口仅可使用一次，撤权后不能重授。请输入现有 admin 密码："); err != nil {
		return err
	}
	reader := bufio.NewReaderSize(io.LimitReader(input, 1024), 1024)
	password, readErr := reader.ReadSlice('\n')
	if readErr != nil {
		credential.Zero(password)
		return servicelog.WithCause(readErr, "AUDIT_BOOTSTRAP_PASSWORD_INPUT_INCOMPLETE", "未取得完整管理员密码，首次审计授权未执行")
	}
	secret := bytes.TrimSuffix(bytes.TrimSuffix(password, []byte{'\n'}), []byte{'\r'})
	if len(secret) == 0 || len(secret) > 256 {
		credential.Zero(password)
		return servicelog.WithCause(errors.New("管理员认证失败，首次授权未执行"), "AUDIT_BOOTSTRAP_AUTHENTICATION_REJECTED", "管理员密码未通过核验，首次审计授权未执行")
	}
	hash, err := passwordKey(secret, settings.PasswordSalt)
	credential.Zero(password)
	valid := err == nil && subtle.ConstantTimeCompare(hash, settings.PasswordHash) == 1
	credential.Zero(hash)
	if !valid {
		return servicelog.WithCause(errors.New("管理员认证失败，首次授权未执行"), "AUDIT_BOOTSTRAP_AUTHENTICATION_REJECTED", "管理员密码未通过核验，首次审计授权未执行")
	}
	if _, err = fmt.Fprintln(output, "确认上述主体、独立能力和一次性边界后，输入 GRANT_AUDIT_LOG admin；其他输入或中断均取消："); err != nil {
		return err
	}
	confirmation, err := reader.ReadSlice('\n')
	confirmed := err == nil && bytes.Equal(bytes.TrimSpace(confirmation), []byte(initialAuditConfirmation))
	credential.Zero(confirmation)
	if !confirmed {
		return servicelog.WithCause(errors.New("未取得明确确认，首次授权未执行"), "AUDIT_BOOTSTRAP_CONFIRMATION_REQUIRED", "未收到固定确认短语，首次审计授权未执行")
	}
	database, err := store.Open(ctx, databasePath)
	if err != nil {
		cause := servicelog.Diagnose(err, servicelog.Cause{Code: "AUDIT_BOOTSTRAP_DATABASE_OPEN_FAILED", Message: "现役数据库未通过启动校验"})
		cause.Message = "首次审计授权未执行，" + cause.Message
		return cause.Wrap(err)
	}
	defer database.Close()
	before, err := database.ReadInitialAuditAccess(ctx, SubjectID)
	if err != nil {
		return servicelog.WithOperationFailure(err, "AUDIT_BOOTSTRAP_PRECONDITION_REJECTED", "无法确认初始管理员具备首次审计授权条件")
	}
	if before.Granted || before.Consumed {
		return servicelog.WithCause(store.ErrInitialAuditAccessConsumed, "AUDIT_BOOTSTRAP_ALREADY_CONSUMED", "该安装实例的一次性审计授权入口已使用")
	}
	revision, err := database.GrantInitialAuditAccess(ctx, accesscontrol.InitialAuditGrant{SubjectID: SubjectID, ExpectedRevision: before.Revision, Confirmed: true, At: time.Now().UTC()})
	if err != nil {
		cause := servicelog.Diagnose(err, servicelog.Cause{Code: "AUDIT_BOOTSTRAP_COMMIT_UNCONFIRMED", Message: "首次审计授权事务未确认提交"})
		cause.Message += "，请核对现有授权状态"
		return cause.Wrap(err)
	}
	after, err := database.ReadInitialAuditAccess(ctx, SubjectID)
	if err != nil || !after.Granted || !after.Consumed || after.Revision != revision {
		return servicelog.WithCause(errors.New("首次授权已提交，当前状态待核对"), "AUDIT_BOOTSTRAP_COMMITTED_UNVERIFIED", "首次审计授权已提交，回读状态未通过核对")
	}
	_, err = fmt.Fprintf(output, "已显式授予 admin 审计读取，授权版本 %d；安全审计与一次性标记已提交。请从原启动入口恢复服务端并登录查看。\n", revision)
	return err
}
