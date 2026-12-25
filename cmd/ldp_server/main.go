package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"ldp/internal/buildinfo"
	"ldp/internal/credential"
	"ldp/internal/logretention"
	"ldp/internal/logstream"
	"ldp/internal/server/deployment"
	"ldp/internal/server/httpapi"
	"ldp/internal/server/schedulingpolicy"
	"ldp/internal/server/securitypolicy"
	"ldp/internal/server/store"
	"ldp/internal/server/toolcompatibility"
	"ldp/internal/servicehost"
	"ldp/internal/servicelog"
)

var errRootKeyMissing = errors.New("数据库已存在但根密钥缺失，请恢复原密钥")

func main() {
	if err := run(); err != nil {
		servicehost.ReportCommandError(buildinfo.ServerName, err)
		os.Exit(1)
	}
}

func run() error {
	executable, err := os.Executable()
	if err != nil {
		return servicelog.WithOperationFailure(err, "SERVER_EXECUTABLE_PATH_UNAVAILABLE", "无法确定服务端程序所在目录，未启动服务")
	}
	base := filepath.Dir(executable)
	flags := flag.NewFlagSet(buildinfo.ServerName, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	version := flags.Bool("version", false, "显示版本")
	data := flags.String("data-dir", filepath.Join(base, "data"), "固定数据目录，升级时保留")
	initialize := flags.Bool("initialize", false, "仅完成首次安装配置")
	healthCheck := flags.Bool("health-check", false, "检查本机服务端 HTTP 健康状态")
	checkStopped := flags.Bool("check-stopped", false, "仅核验原服务端监听端口已释放")
	install := flags.Bool("install-service", false, "安装开机自启服务")
	devWeb := flags.String("dev-web-url", "", "仅供本机开发启动器代理 Vite")
	initialAudit := flags.Bool("bootstrap-audit-access", false, "仅从原安装入口显式完成一次审计读取授予")
	backupUpgrade := flags.String("upgrade-backup", "", "停服后创建指定名称的升级备份")
	restoreUpgrade := flags.String("upgrade-restore", "", "停服后恢复指定名称的升级备份")
	commitUpgrade := flags.String("upgrade-commit", "", "通过健康核验后解除本次升级的流量隔离")
	if err := flags.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(os.Stdout)
			flags.Usage()
			return nil
		}
		return servicelog.WithCause(err, "SERVER_ARGUMENTS_INVALID", "服务端启动参数无法解析，请用 -help 核对参数名和格式")
	}
	upgradeCommands := 0
	for _, name := range []string{*backupUpgrade, *restoreUpgrade, *commitUpgrade} {
		if name != "" {
			upgradeCommands++
		}
	}
	if upgradeCommands > 0 {
		if upgradeCommands != 1 || *version || *initialize || *healthCheck || *checkStopped || *install || *initialAudit || *devWeb != "" || flags.NArg() != 0 {
			return errors.New("升级操作必须单独执行")
		}
		switch {
		case *backupUpgrade != "":
			return deployment.BackupUpgradeState(context.Background(), *data, *backupUpgrade)
		case *restoreUpgrade != "":
			return deployment.RestoreUpgradeState(context.Background(), *data, *restoreUpgrade)
		default:
			return deployment.CommitUpgradeState(*data, *commitUpgrade)
		}
	}
	if *checkStopped {
		if *version || *initialize || *healthCheck || *install || *initialAudit || *devWeb != "" || flags.NArg() != 0 {
			return servicelog.WithCause(errors.New("停服核验不能与其他启动操作组合"), "STOP_CHECK_ARGUMENTS_CONFLICT", "-check-stopped 必须单独执行，可指定 -data-dir")
		}
		err := deployment.CheckStopped(*data)
		var bindError *deployment.ListenerCheckError
		if errors.As(err, &bindError) {
			ctx := servicelog.Context(context.Background(), servicelog.New(os.Stderr, buildinfo.ServerName, slog.LevelInfo))
			cause := servicelog.ListenCause(err)
			servicelog.Event(ctx, slog.LevelError, "service", "service.stop_check_failed", "停服核验失败，"+cause.Message+"，禁止替换程序",
				append(cause.Fields(err), slog.String("listen_address", bindError.Address))...)
			return servicehost.Reported(err)
		}
		return err
	}
	if *initialAudit {
		if *version || *initialize || *healthCheck || *checkStopped || *install || *devWeb != "" || flags.NArg() != 0 {
			return servicelog.WithCause(errors.New("首次审计授予不能与其他启动操作组合"), "AUDIT_BOOTSTRAP_ARGUMENTS_CONFLICT", "-bootstrap-audit-access 必须单独执行，可指定 -data-dir")
		}
		return deployment.BootstrapInitialAuditAccess(context.Background(), *data, os.Stdin, os.Stdout)
	}
	if *version {
		info := buildinfo.Current()
		fmt.Printf("%s %s (%s)\n", buildinfo.ServerName, info.Version, info.Commit)
		return nil
	}
	if flags.NArg() != 0 {
		return servicelog.WithCause(errors.New("启动参数无效"), "SERVER_POSITIONAL_ARGUMENT_REJECTED", "服务端启动入口只接受 -help 列出的选项，位置参数无效")
	}
	if *healthCheck {
		return deployment.CheckHealth(*data)
	}
	if *install {
		password, err := bufio.NewReader(io.LimitReader(os.Stdin, 1024)).ReadBytes('\n')
		if err != nil {
			credential.Zero(password)
			return servicelog.WithCause(err, "SERVICE_ACCOUNT_PASSWORD_INPUT_INCOMPLETE", "标准输入未提供以换行结束的完整服务账户密码，服务未安装")
		}
		defer credential.Zero(password)
		return servicehost.Install(buildinfo.ServerName, password, "-data-dir", *data)
	}
	if *initialize {
		lock, err := servicehost.LockServerData(*data)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := deployment.CheckUpgradeRestore(*data); err != nil {
			return err
		}
		_, err = deployment.OpenSettings(*data, os.Stdin, os.Stdout)
		if err != nil {
			cause := serverStartCause("settings", err)
			cause.Message = "首次配置未完成，" + cause.Message
			return cause.Wrap(err)
		}
		return nil
	}
	return servicehost.Run(buildinfo.ServerName, func(ctx context.Context) error { return serveWithDevelopment(ctx, base, *data, *devWeb) })
}

func serve(ctx context.Context, base, data string) (result error) {
	return serveWithDevelopment(ctx, base, data, "")
}

func serveWithDevelopment(ctx context.Context, base, data, devWeb string) (result error) {
	started := time.Now()
	last := started
	// 仅向开发终端报告阶段耗时，不记录路径、配置和会话内容。
	mark := func(name string) {
		if devWeb != "" {
			now := time.Now()
			fmt.Printf("服务端 %s %d ms（累计 %d ms）\n", name, now.Sub(last).Milliseconds(), now.Sub(started).Milliseconds())
			last = now
		}
	}
	lock, err := servicehost.LockServerData(data)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := deployment.CheckUpgradeRestore(data); err != nil {
		return err
	}
	ctx, closeLog, err := servicehost.OpenLog(ctx, base, buildinfo.ServerName)
	if err != nil {
		return err
	}
	defer closeLog()
	stage, listening, shutdownIncomplete := "settings", false, false
	var listenAddress string
	defer func() {
		if result != nil {
			event := "service.start_failed"
			cause := serverStartCause(stage, result)
			fields := []slog.Attr{slog.String("stage", stage)}
			switch {
			case stage == "listen":
				event, cause = "service.listen_failed", servicelog.ListenCause(result)
				cause.Message += "，服务未启动"
				fields = append(fields, slog.String("listen_address", listenAddress))
			case listening:
				event = "service.runtime_failed"
			}
			if cause.SQLiteResultCode == 0 {
				cause.SQLiteResultCode = store.SQLiteCause(result).SQLiteResultCode
			}
			servicelog.Event(ctx, slog.LevelError, "service", event, cause.Message,
				append(fields, cause.Fields(result)...)...)
			result = servicehost.Reported(result)
		} else if listening && !shutdownIncomplete {
			servicelog.Event(ctx, slog.LevelInfo, "service", "service.stopped", "服务端正常停止")
		}
	}()
	settings, err := deployment.OpenSettings(data, os.Stdin, os.Stdout)
	if err != nil {
		return err
	}
	if devWeb != "" {
		stage = "development_configuration"
		address, parseErr := url.Parse(settings.PublicURL)
		if parseErr != nil || net.ParseIP(address.Hostname()) == nil || !net.ParseIP(address.Hostname()).IsLoopback() {
			return servicelog.WithCause(errors.New("开发服务须使用回环地址"), "DEVELOPMENT_ADDRESS_NOT_LOOPBACK", "服务端开发入口要求访问地址使用数值回环地址")
		}
		settings.ListenAddress = address.Host
		// 仅开发启动器写入固定停止标记，供源码重建前正常关闭数据库与日志。
		var cancel context.CancelFunc
		ctx, cancel = servicehost.DevelopmentContext(ctx, base)
		defer cancel()
	}
	mark("配置与目录锁")
	stage = "browser"
	browser, err := deployment.NewBrowser(settings)
	if err != nil {
		return err
	}
	mark("浏览器")
	stage = "credential"
	databasePath := filepath.Join(data, "local-mvp.db")
	keyPath := filepath.Join(data, "local-mvp-root-key.json")
	if _, err := os.Stat(databasePath); err == nil {
		if _, err := os.Stat(keyPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return errRootKeyMissing
			}
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	key, err := credential.LoadOrCreateRootKey(keyPath, deployment.CredentialKeyID)
	if err != nil {
		return err
	}
	defer credential.Zero(key)
	keyring, err := credential.NewKeyring(map[string][]byte{deployment.CredentialKeyID: key})
	if err != nil {
		return err
	}
	mark("密钥初始化")
	stage = "database"
	database, err := store.Open(ctx, databasePath)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			shutdownIncomplete = true
			cause := store.SQLiteCause(closeErr)
			if cause.Code == "" {
				cause = servicelog.Diagnose(closeErr, servicelog.Cause{Code: "SQLITE_CLOSE_FAILED", Message: "SQLite 连接池关闭失败"})
			}
			servicelog.Event(ctx, slog.LevelError, "database", "database.close_failed", cause.Message,
				cause.Fields(closeErr)...)
		}
	}()
	mark("SQLite 校验与迁移")
	stage = "browser_identity"
	now := time.Now().UTC()
	if err := database.EnsureAuthSubject(ctx, store.AuthSubject{SubjectID: deployment.SubjectID, ExternalSubject: deployment.SubjectID, DisplayName: "管理员", AccountStatus: "ACTIVE", CreatedAt: now, UpdatedAt: now}); err != nil {
		return err
	}
	// 只在当前可信初始身份首次接入时保存既有职责，重启不会恢复已撤销授权。
	stage = "browser_authorization"
	if err := database.BootstrapPermissionOwner(ctx, deployment.SubjectID, now); err != nil {
		return err
	}
	mark("身份与授权")
	stage = "log_storage"
	dependencies, err := deployment.ServerDependencies(database, keyring, browser, settings, filepath.Join(data, "local-mvp-logs"))
	if err != nil {
		return err
	}
	mark("命令规则与日志恢复")
	stage = "security_policy"
	dependencies.SecurityPolicy, err = securitypolicy.New(securitypolicy.Startup{
		LoadedAt: now, CredentialKeyID: deployment.CredentialKeyID,
	}, func() bool {
		for _, id := range keyring.KeyIDs() {
			if id == deployment.CredentialKeyID {
				return true
			}
		}
		return false
	})
	if err != nil {
		return err
	}
	stage = "tool_compatibility"
	dependencies.ToolCompatibility, err = toolcompatibility.New(time.Now().UTC())
	if err != nil {
		return err
	}
	stage = "log_retention"
	dependencies.LogRetention, err = logretention.New(database, settings.LogRetentionDays)
	if err != nil {
		return err
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := dependencies.PersistentLogs.Shutdown(shutdown); err != nil {
			cause := logstream.StorageCause(err, servicelog.Cause{Code: "LOG_SEAL_FAILED", Message: "活动日志段封存状态未确认"})
			servicelog.Event(ctx, slog.LevelError, "log_storage", "log.seal_failed", "任务日志封存失败，"+cause.Message+"，重启时核对索引",
				cause.Fields(err)...)
			shutdownIncomplete = true
		}
	}()
	dependencies.Logger = servicelog.Logger(ctx)
	api := httpapi.NewHandlerWithDependencies(buildinfo.Current(), dependencies)
	retentionContext, stopRetention := context.WithCancel(ctx)
	retentionStopped := make(chan struct{})
	go func() {
		defer close(retentionStopped)
		dependencies.PersistentLogs.RunRetention(retentionContext, dependencies.LogRetention, nil)
	}()
	defer func() { stopRetention(); <-retentionStopped }()
	schedulingContext, stopScheduling := context.WithCancel(ctx)
	schedulingStopped := make(chan struct{})
	go func() {
		defer close(schedulingStopped)
		schedulingpolicy.RunMonitor(schedulingContext, database, dependencies.HeartbeatTTL, nil)
	}()
	defer func() { stopScheduling(); <-schedulingStopped }()
	stage = "routes"
	var handler http.Handler
	if devWeb == "" {
		handler, err = browser.Handler(api, filepath.Join(base, "web"), filepath.Join(base, "agents"))
	} else {
		handler, err = browser.DevelopmentHandler(api, filepath.Join(base, "web"), filepath.Join(base, "agents"), devWeb)
	}
	if err != nil {
		return err
	}
	mark("策略与路由")
	stage = "listen"
	listenAddress = settings.ListenAddress
	listener, err := net.Listen("tcp", listenAddress)
	if err != nil {
		return err
	}
	defer listener.Close()
	logger := servicelog.Logger(ctx)
	handler = deployment.GuardUpgradeTraffic(data, handler)
	serviceHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(servicelog.Context(r.Context(), logger)))
	})
	server := &http.Server{Addr: settings.ListenAddress, Handler: serviceHandler, ErrorLog: httpapi.HTTPErrorLog(ctx), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	failures := make(chan error, 1)
	go func() { failures <- server.Serve(listener) }()
	stage, listening = "serve", true
	info := buildinfo.Current()
	servicelog.Event(ctx, slog.LevelInfo, "http", "service.listening", "服务端开始监听",
		slog.String("listen_address", listener.Addr().String()), slog.String("version", info.Version), slog.String("commit", info.Commit))
	select {
	case <-ctx.Done():
		stage = "shutdown"
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	case err := <-failures:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func serverStartCause(stage string, err error) servicelog.Cause {
	if cause := servicelog.ClassifiedCause(err); cause.Code != "" {
		return cause
	}
	switch {
	case errors.Is(err, deployment.ErrSettingsInvalid):
		return servicelog.Cause{Code: "SETTINGS_INVALID", Message: "settings.json 无法解析或未通过配置校验"}
	case errors.Is(err, deployment.ErrSettingsSetupRequired):
		return servicelog.Cause{Code: "SETTINGS_SETUP_REQUIRED", Message: "settings.json 缺失，需先完成首次配置"}
	case errors.Is(err, errRootKeyMissing):
		return servicelog.Cause{Code: "ROOT_KEY_MISSING", Message: "数据库已存在，根密钥缺失"}
	}
	if stage == "shutdown" && errors.Is(err, context.DeadlineExceeded) {
		return servicelog.Cause{Code: "SERVER_SHUTDOWN_TIMEOUT", Message: "服务端关闭超时"}
	}
	if cause := store.SQLiteCause(err); cause.Code != "" {
		return cause
	}
	fallback := serverStages[stage]
	cause := servicelog.Diagnose(err, fallback)
	if stage == "log_storage" {
		cause = logstream.StorageCause(err, fallback)
	}
	if cause.Code != fallback.Code {
		cause.Message = fallback.Message + "，" + cause.Message
	}
	return cause
}

var serverStages = map[string]servicelog.Cause{
	"settings":              {Code: "SETTINGS_LOAD_FAILED", Message: "安装配置加载或保存失败"},
	"browser":               {Code: "BROWSER_AUTH_SETUP_FAILED", Message: "浏览器认证配置初始化失败"},
	"credential":            {Code: "ROOT_KEY_LOAD_FAILED", Message: "根密钥加载或初始化失败"},
	"database":              {Code: "SQLITE_INITIALIZATION_FAILED", Message: "SQLite 启动初始化失败"},
	"browser_identity":      {Code: "BROWSER_IDENTITY_SETUP_FAILED", Message: "管理员身份记录初始化失败"},
	"browser_authorization": {Code: "BROWSER_AUTHORIZATION_SETUP_FAILED", Message: "初始管理员授权核验失败"},
	"log_storage":           {Code: "LOG_STORAGE_SETUP_FAILED", Message: "任务日志存储初始化失败"},
	"security_policy":       {Code: "SECURITY_POLICY_SETUP_FAILED", Message: "安全策略加载失败"},
	"tool_compatibility":    {Code: "TOOL_COMPATIBILITY_SETUP_FAILED", Message: "工具兼容状态初始化失败"},
	"log_retention":         {Code: "LOG_RETENTION_SETUP_FAILED", Message: "任务日志保留策略初始化失败"},
	"routes":                {Code: "SERVER_ROUTE_SETUP_FAILED", Message: "网页入口和 HTTP 路由初始化失败"},
	"serve":                 {Code: "SERVER_ACCEPT_LOOP_FAILED", Message: "HTTP 监听异常退出"},
	"shutdown":              {Code: "SERVER_SHUTDOWN_FAILED", Message: "HTTP 服务关闭失败"},
}
