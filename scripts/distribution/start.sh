#!/bin/sh
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
cd "$root"
case "$root" in *'"'*|*'%'*|*'\'*|*[[:cntrl:]]* ) printf '安装目录含不支持的字符。\n'; exit 1;; esac
if [ -f agent-config.json ]; then
    kind=agent; canonical=ldp_agent; legacy_name=ob-data-orch-agent; legacy_binary=agent
else
    kind=server; canonical=ldp_server; legacy_name=ob-data-orch; legacy_binary=control-plane
fi
name=$canonical; binary=$canonical; service_user=$canonical; legacy=no; installed=no
if systemctl cat "$canonical" >/dev/null 2>&1; then installed=yes; fi
if systemctl cat "$legacy_name" >/dev/null 2>&1; then
    [ "$installed" = no ] || { printf '新旧服务同时存在，未操作任何服务；请核对安装状态。\n'; exit 1; }
    name=$legacy_name; binary=$legacy_binary; legacy=yes; installed=yes
fi
if [ "$installed" = yes ]; then
    service_user=$(systemctl show -p User "$name")
    service_user=${service_user#User=}
fi
agent_initialized=
prepare_log_directory() {
    # 安装根目录通常由管理员持有。只为 unit 的服务账户预建独立日志目录。
    if [ -L "$root/logs" ] || { [ -e "$root/logs" ] && [ ! -d "$root/logs" ]; }; then
        printf '日志目录不可用，请检查安装目录下的 logs。\n' >&2
        return 1
    fi
    if [ ! -d "$root/logs" ]; then
        install -d -m 700 -o "$service_user" -- "$root/logs"
    fi
}
check_agent_installation() {
    systemctl cat "$name" >/dev/null 2>&1 || { printf 'Agent 尚未安装，请选择“1 启动”完成首次注册与安装。\n'; return 1; }
    # 前台关联必须使用原目录和专用账户，不能为其他安装位置创建第二份身份。
    [ "$service_user" = "$canonical" ] || [ "$service_user" = "$legacy_name" ] || { printf '已有服务账户不匹配，未操作服务。\n'; return 1; }
    [ "$(systemctl show -p WorkingDirectory "$name")" = "WorkingDirectory=$root" ] &&
      [ "$(systemctl show -p User "$name")" = "User=$service_user" ] || { printf '已有服务的目录或账户不匹配，请使用原安装目录的启动入口。\n'; return 1; }
}
start_and_check() {
    prepare_log_directory || return 1
    # 停止的 Agent 先在专用账户下完成前台关联，不能让后台服务读取注册码。
    if [ "$kind" = agent ] && [ "${1:-}" != initialized ]; then
        case "$(systemctl show -p ActiveState "$name")" in
            ActiveState=inactive|ActiveState=failed)
                check_agent_installation
                "$root/$binary" -migrate-trust
                if ! runuser -u "$service_user" -- "$root/$binary" -initialize; then
                    printf 'Agent 关联未完成，未启动服务；请检查上方错误或 logs/ldp_agent.log。\n'
                    return 1
                fi ;;
            ActiveState=active|ActiveState=activating|ActiveState=deactivating|ActiveState=reloading) ;;
            *) printf '无法确认 Agent 服务状态，未初始化或启动服务。\n'; return 1 ;;
        esac
    fi
    systemctl start "$name" || return 1
    systemctl is-active "$name" || return 1
    if [ "$kind" = server ]; then
        # Type=simple 仅表示进程已启动。首次 SQLite 迁移需要更长时间，HTTPS 就绪后才报告成功。
        attempt=0
        until runuser -u "$service_user" -- "$root/$binary" -health-check >/dev/null 2>&1; do
            attempt=$((attempt + 1))
            [ "$attempt" -lt 31 ] || { printf '控制面健康检查未通过，请检查 logs/ldp_server.log 与访问地址。\n'; return 1; }
            sleep 1
        done
    fi
}

migrate_service_name() (
    # 仅迁移现有安装器生成的独立 unit；带覆盖配置或其他布局的服务先拒绝。
    [ "$(systemctl show -p FragmentPath "$name")" = "FragmentPath=/etc/systemd/system/$name.service" ] &&
      [ "$(systemctl show -p DropInPaths "$name")" = 'DropInPaths=' ] || { printf '原服务使用非标准 unit 或覆盖配置，未迁移，请保留原安装。\n'; exit 1; }
    [ ! -e "/etc/systemd/system/$canonical.service" ] && [ ! -e "$root/$canonical" ] || { printf '新名称资源已存在，未迁移。\n'; exit 1; }
    original_state=$(systemctl show -p ActiveState "$name")
    case "$original_state" in ActiveState=active|ActiveState=inactive|ActiveState=failed) ;; *) printf '服务状态未知或正在转换，未迁移。\n'; exit 1;; esac
    original_enabled=$(systemctl is-enabled "$name" || :)
    case "$original_enabled" in enabled|disabled) ;; *) printf '无法确认原服务自启状态，未迁移。\n'; exit 1;; esac
    backup=$(mktemp -d "$root/.ldp-migration.XXXXXX")
    chmod 700 "$backup"
    stopped=no; committed=no; new_unit=no; new_started=no
    resources="start.sh $legacy_binary"
    if [ "$kind" = server ]; then resources="$resources web agents"; fi
    migration_cleanup() {
        result=$?
        trap - EXIT HUP INT TERM
        restored=yes
        if [ "$committed" != yes ] && [ "$stopped" = yes ]; then
            # 先确认新服务已停止，再恢复旧程序；恢复失败保留快照，不宣称完成。
            if [ "$new_started" = yes ] && { ! systemctl stop "$canonical" || [ "$(systemctl show -p ActiveState "$canonical")" != ActiveState=inactive ]; }; then
                restored=no
            else
                if [ "$new_unit" = yes ]; then systemctl disable "$canonical" || restored=no; fi
                rm -f -- "/etc/systemd/system/$canonical.service" "$root/$canonical" || restored=no
                cp -p -- "$backup/old-unit" "/etc/systemd/system/$legacy_name.service" || restored=no
                for resource in $resources; do
                    rm -rf -- "$root/$resource" || restored=no
                    if [ -e "$backup/$resource" ]; then cp -pR -- "$backup/$resource" "$root/$resource" || restored=no; fi
                done
                systemctl daemon-reload || restored=no
                if [ "$original_enabled" = enabled ]; then systemctl enable "$legacy_name" || restored=no; fi
                name=$legacy_name; binary=$legacy_binary
                if [ "$original_state" = ActiveState=active ] && [ "$restored" = yes ]; then start_and_check || restored=no; fi
            fi
        fi
        if [ "$committed" = yes ] || [ "$restored" = yes ]; then
            rm -rf -- "$backup"
            if [ "$committed" != yes ]; then printf '命名迁移未完成，原安装已保留或恢复。\n' >&2; fi
        else
            printf '命名迁移失败，恢复尚未完成；请保留恢复目录：%s\n' "$backup" >&2
        fi
        exit "$result"
    }
    trap migration_cleanup EXIT
    trap 'exit 1' HUP INT TERM
    cp -p -- "/etc/systemd/system/$name.service" "$backup/old-unit"
    for resource in $resources; do if [ -e "$root/$resource" ]; then cp -pR -- "$root/$resource" "$backup/$resource"; fi; done
    # 按字面前缀替换唯一 ExecStart，保留参数、账户、环境和其他 unit 设置，绝不 eval。
    awk -v component="$canonical" -v old="ExecStart=\"$root/$legacy_binary\"" -v replacement="ExecStart=\"$root/$canonical\"" '
        /^Description=OB Data Orch$/ { print "Description=" component; next }
        /^ExecStart=/ { total++; if (index($0, old) != 1 || (length($0) > length(old) && substr($0,length(old)+1,1) !~ /[ \t]/)) exit 1; print replacement substr($0,length(old)+1); replaced++; next }
        { print }
        END { if (total != 1 || replaced != 1) exit 1 }
    ' "$backup/old-unit" > "$backup/new-unit"
    systemctl stop "$name"
    [ "$(systemctl show -p ActiveState "$name")" = ActiveState=inactive ] || { printf '原服务尚未停止，未替换程序。\n'; exit 1; }
    stopped=yes
    if [ "$kind" = server ]; then "$source/$canonical" -check-stopped -data-dir "$root/data"; fi
    systemctl disable "$name"
    rm -- "$root/$legacy_binary"
    cp -p -- "$source/$canonical" "$root/$canonical"
    cmp -s "$source/$canonical" "$root/$canonical"
    if [ "$kind" = server ]; then
        for resource in web agents; do rm -rf -- "$root/$resource"; cp -pR -- "$source/$resource" "$root/$resource"; done
    fi
    launcher_tmp=$(mktemp "$root/.start.sh.XXXXXX")
    cp -- "$source/start.sh" "$launcher_tmp"; chmod 755 "$launcher_tmp"
    mv -f -- "$launcher_tmp" "$root/start.sh"
    cp -- "$backup/new-unit" "/etc/systemd/system/$canonical.service"
    new_unit=yes
    systemctl daemon-reload
    if [ "$original_enabled" = enabled ]; then systemctl enable "$canonical"; fi
    name=$canonical; binary=$canonical
    if [ "$original_state" = ActiveState=active ]; then
        new_started=yes
        start_and_check initialized
    fi
    rm -- "/etc/systemd/system/$legacy_name.service"
    systemctl daemon-reload
    committed=yes
    printf '命名迁移完成：%s。配置与身份已保留；Agent 请在原节点页面核对心跳。\n' "$canonical"
)

if [ "$installed" = yes ]; then check_agent_installation; fi
printf '1 启动（首次自动安装）  2 停止  3 升级  4 查看状态\n'
if [ "$kind" = agent ]; then printf '5 重新注册（关联到新节点）\n'; fi
if [ "$kind" = server ]; then printf '6 首次授权 admin 审计读取（需先停止控制面）\n'; fi
read -r action
if [ "$legacy" = yes ]; then
    case "$action" in
      2|3|4) ;;
      *) printf '检测到旧名称服务，请从原安装目录选择“3 升级”完成命名迁移。\n'; exit 1 ;;
    esac
fi
case "$action" in
  2) systemctl stop "$name"; exit ;;
  4) systemctl status "$name"; exit ;;
  6)
    [ "$kind" = server ] || { printf '首次审计授权仅适用于控制面。\n'; exit 1; }
    [ "$(id -u)" = 0 ] || { printf '首次审计授权请使用 sudo 运行同一个启动入口。\n'; exit 1; }
    systemctl cat "$name" >/dev/null 2>&1 || { printf '请先完成控制面安装与首次启动。\n'; exit 1; }
    [ "$(systemctl show -p WorkingDirectory "$name")" = "WorkingDirectory=$root" ] &&
      [ "$(systemctl show -p User "$name")" = "User=$service_user" ] || { printf '已有服务目录或账户不匹配，请使用原安装目录。\n'; exit 1; }
    [ "$(systemctl show -p ActiveState "$name")" = ActiveState=inactive ] || { printf '请先选择“2 停止”并确认控制面停止。\n'; exit 1; }
    printf '仅为固定 admin 授予 CAP_AUDIT_LOG 审计读取，不增加业务对象权限。入口只可使用一次，撤权后不能重授。\n'
    printf '确认请输入 GRANT_AUDIT_LOG admin，其他输入取消：'; read -r confirmation
    [ "$confirmation" = 'GRANT_AUDIT_LOG admin' ] || { printf '已取消首次审计授权。\n'; exit 1; }
    printf '现有 admin 密码（不会重置密码）：'
    terminal_state=$(stty -g)
    trap 'stty "$terminal_state"; unset password' EXIT HUP INT TERM
    stty -echo
    read -r password
    stty "$terminal_state"
    trap - EXIT HUP INT TERM
    printf '\n'
    status=0
    printf '%s\n%s\n' "$password" "$confirmation" | runuser -u "$service_user" -- "$root/$binary" -bootstrap-audit-access || status=$?
    unset password
    exit "$status" ;;
  5)
    [ "$kind" = agent ] || { printf '重新注册仅适用于 Agent，请使用 Agent 原安装目录的启动入口。\n'; exit 1; }
    [ "$(id -u)" = 0 ] || { printf '重新注册请使用 sudo 运行同一个启动入口。\n'; exit 1; }
    check_agent_installation
    prepare_log_directory
    printf '请先在平台删除旧节点，再新建节点并生成未使用的注册码。此操作会停止服务并替换本机节点身份，保留安装目录、配置、信任和日志。\n'
    systemctl stop "$name"
    [ "$(systemctl show -p ActiveState "$name")" = ActiveState=inactive ] || { printf 'Agent 服务尚未停止，未替换身份；请检查服务状态后重试。\n'; exit 1; }
    if ! runuser -u "$service_user" -- "$root/$binary" -register -initialize; then
      printf '重新注册未完成，服务保持停止；请选择“1 启动”继续已有待关联请求。不要删除身份目录。\n'
      exit 1
    fi
    start_and_check initialized
    printf '重新注册完成，Agent 服务已启动；请在新节点页面确认心跳、完成环境检查并启用节点。\n'
    exit ;;
  3)
    printf '输入新版安装包解压目录：'; read -r source
    source=$(CDPATH= cd -- "$source" && pwd)
    [ "$(id -u)" = 0 ] || { printf '升级请使用 sudo 运行原安装入口。\n'; exit 1; }
    [ "$installed" = yes ] || { printf '服务尚未安装，不能升级。\n'; exit 1; }
    case "$source/" in "$root/"*) printf '新版安装包须位于原安装目录之外。\n'; exit 1;; esac
    [ -f "$source/$canonical" ] || exit 1
    "$source/$canonical" -version
    [ -f "$source/start.sh" ] || { printf '新版安装包缺少启动入口，未停止原服务。\n'; exit 1; }
    if [ "$kind" = server ]; then
        for resource in web/index.html agents/windows-x86_64/ldp_agent.exe agents/linux-x86_64/ldp_agent agents/linux-aarch64/ldp_agent; do
            [ -f "$source/$resource" ] || { printf '新版安装包缺少必需资源，未停服。\n'; exit 1; }
        done
    fi
    prepare_log_directory
    if [ "$legacy" = yes ]; then migrate_service_name; exit; fi
    systemctl stop "$name"
    [ "$(systemctl show -p ActiveState "$name")" = ActiveState=inactive ] || exit 1
    if [ "$kind" = server ]; then "$source/$canonical" -check-stopped -data-dir "$root/data"; fi
    rm -- "$root/$binary"
    cp -- "$source/$binary" "$root/$binary"
    cmp -s "$source/$binary" "$root/$binary"
    if [ "$kind" = agent ]; then "$root/$binary" -migrate-trust -trust-source "$source"; fi
    if [ "$kind" = server ]; then cp -R -- "$source/web" "$source/agents" "$root/"; fi
    # 通过原子重命名更新入口，正在解释的旧脚本文件保持完整。
    launcher_tmp=$(mktemp "$root/.start.sh.XXXXXX")
    trap 'rm -f -- "$launcher_tmp"' EXIT HUP INT TERM
    cp -- "$source/start.sh" "$launcher_tmp"
    chmod 755 "$launcher_tmp"
    cmp -s "$source/start.sh" "$launcher_tmp"
    mv -f -- "$launcher_tmp" "$root/start.sh"
    trap - EXIT HUP INT TERM
    start_and_check; exit ;;
esac
if ! systemctl cat "$name" >/dev/null 2>&1; then
    [ "$(id -u)" = 0 ] || { printf '首次安装请使用 sudo 运行同一个启动入口。\n'; exit 1; }
    # 固定专用账户与安装路径；不能通过复制 data 到新路径创建第二份身份。
    id "$name" >/dev/null 2>&1 || useradd --system --no-create-home --shell /sbin/nologin "$name"
    mkdir -p "$root/data"
    chown "$name:$name" "$root/data"
    chmod 700 "$root/data"
    prepare_log_directory
    chmod 755 "$root" "$root/$binary"
    if [ "$kind" = server ]; then chmod -R a+rX "$root/web" "$root/agents"; fi
    if [ "$kind" = agent ]; then
        "$root/$binary" -migrate-trust
        chmod 644 "$root/agent-config.json" "$root/ldp_server-ca.pem"
    fi
    if [ "$kind" = server ] && [ ! -f "$root/data/settings.json" ]; then
        printf '控制面访问地址：'; read -r address
        printf '设置 admin 密码（至少 8 个字符）：'
        stty -echo
        trap 'stty echo' EXIT HUP INT TERM
        read -r password
        stty echo
        trap - EXIT HUP INT TERM
        printf '\n'
        printf '%s\n%s\n' "$address" "$password" | runuser -u "$name" -- "$root/$binary" -initialize
        unset password
    else
        runuser -u "$name" -- "$root/$binary" -initialize
        if [ "$kind" = agent ]; then agent_initialized=initialized; fi
    fi
    # WorkingDirectory 接收路径原值；与 ExecStart 的参数解析不同，外层引号会成为路径内容。
    printf '[Unit]\nDescription=%s\nAfter=network-online.target\nWants=network-online.target\n[Service]\nType=simple\nUser=%s\nWorkingDirectory=%s\nExecStart="%s/%s"\nRestart=on-failure\nRestartSec=15\nTimeoutStopSec=60\nUMask=0077\n[Install]\nWantedBy=multi-user.target\n' "$canonical" "$service_user" "$root" "$root" "$binary" > "/etc/systemd/system/$name.service"
    systemctl daemon-reload
    systemctl enable "$name"
fi
start_and_check "$agent_initialized"
printf '服务已启动；配置与身份保留在原安装目录。\n'
