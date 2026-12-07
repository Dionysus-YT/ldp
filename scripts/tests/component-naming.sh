#!/bin/sh
set -eu
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
test_root=$(mktemp -d)
trap 'rm -rf -- "$test_root"' EXIT HUP INT TERM
mkdir -p "$test_root/bin"
# 服务管理与账户切换完全使用夹具；仅将固定 unit 目录映射到本次临时目录。
cat > "$test_root/bin/systemctl" <<'EOF'
#!/bin/sh
printf 'systemctl %s\n' "$*" >> "$EVENTS"
case "$1" in
    cat) [ -f "$UNITS/$2.service" ] || exit 1; cat "$UNITS/$2.service" ;;
    show)
        case "$3" in
            WorkingDirectory) printf 'WorkingDirectory=%s\n' "$INSTALL" ;;
            User) printf 'User=%s\n' "$LEGACY" ;;
            FragmentPath) printf 'FragmentPath=%s/%s.service\n' "$UNITS" "$4" ;;
            DropInPaths) printf 'DropInPaths=%s\n' "${DROPINS:-}" ;;
            ActiveState) printf 'ActiveState=%s\n' "$(cat "$CONTROL/$4.state" 2>/dev/null || printf inactive)" ;;
        esac ;;
    is-enabled) cat "$CONTROL/$2.enabled" ;;
    stop)
        if [ "$SCENARIO" = stop-failure ] && [ "$2" = "$LEGACY" ]; then exit 9; fi
        if [ "$SCENARIO" = restore-failure ] && [ "$2" = "$COMPONENT" ]; then exit 9; fi
        printf inactive > "$CONTROL/$2.state" ;;
    start)
        printf active > "$CONTROL/$2.state"
        if [ "$SCENARIO" = start-failure ] && [ "$2" = "$COMPONENT" ]; then exit 9; fi ;;
    enable) printf enabled > "$CONTROL/$2.enabled" ;;
    disable) printf disabled > "$CONTROL/$2.enabled" ;;
esac
EOF
cat > "$test_root/bin/runuser" <<'EOF'
#!/bin/sh
printf 'runuser %s\n' "$*" >> "$EVENTS"
shift 3
exec "$@"
EOF
cat > "$test_root/bin/id" <<'EOF'
#!/bin/sh
printf '0\n'
EOF
cat > "$test_root/bin/install" <<'EOF'
#!/bin/sh
set -eu
[ "$#" -eq 7 ] && [ "$1" = -d ] && [ "$2" = -m ] && [ "$3" = 700 ] &&
    [ "$4" = -o ] && [ "$5" = "$LEGACY" ] && [ "$6" = -- ] && [ "$7" = "$INSTALL/logs" ]
printf 'install logs for %s\n' "$5" >> "$EVENTS"
mkdir -- "$7"
chmod 700 "$7"
EOF
chmod +x "$test_root/bin/"*
PATH="$test_root/bin:$PATH"
export PATH
for SCENARIO in server-success agent-success manual-success stopped-success health-failure port-busy start-failure stop-failure restore-failure missing-platform missing-launcher conflict drop-in unknown-state legacy-start; do
    base="$test_root/$SCENARIO"
    INSTALL="$base/installed"; source="$base/new"; UNITS="$base/units"; CONTROL="$base/control"; EVENTS="$base/events"
    COMPONENT=ldp_server; LEGACY=ob-data-orch; old_binary=control-plane
    if [ "$SCENARIO" = agent-success ]; then COMPONENT=ldp_agent; LEGACY=ob-data-orch-agent; old_binary=agent; fi
    mkdir -p "$INSTALL/data" "$source/web" "$source/agents/windows-x86_64" "$source/agents/linux-x86_64" "$source/agents/linux-aarch64" "$UNITS" "$CONTROL"
    for resource in windows-x86_64/ldp_agent.exe linux-x86_64/ldp_agent linux-aarch64/ldp_agent; do printf synthetic > "$source/agents/$resource"; done
    printf new-page > "$source/web/index.html"
    if [ "$COMPONENT" = ldp_server ]; then
        mkdir -p "$INSTALL/web" "$INSTALL/agents"
        printf original-resource > "$INSTALL/web/retained"
    else printf original-config > "$INSTALL/agent-config.json"; fi
    printf original-identity > "$INSTALL/data/identity"
    printf original-trust > "$INSTALL/ldp_server-ca.pem"
    sed "s|/etc/systemd/system|$UNITS|g" "$script_dir/../distribution/start.sh" > "$INSTALL/start.sh"
    cp "$INSTALL/start.sh" "$source/start.sh"
    cat > "$INSTALL/$old_binary" <<'EOF'
#!/bin/sh
printf 'old-binary %s\n' "$*" >> "$EVENTS"
[ "$1" = -migrate-trust ] && exit 0
[ "$1" = -health-check ] || exit 99
EOF
    cat > "$source/$COMPONENT" <<'EOF'
#!/bin/sh
printf 'new-binary %s\n' "$*" >> "$EVENTS"
if [ "$SCENARIO" = port-busy ] && [ "$1" = -check-stopped ]; then exit 9; fi
if { [ "$SCENARIO" = health-failure ] || [ "$SCENARIO" = restore-failure ]; } && [ "$1" = -health-check ]; then exit 9; fi
EOF
    chmod +x "$INSTALL/$old_binary" "$source/$COMPONENT"
    cat > "$UNITS/$LEGACY.service" <<EOF
[Unit]
Description=OB Data Orch
After=network-online.target
[Service]
User=$LEGACY
WorkingDirectory="$INSTALL"
ExecStart="$INSTALL/$old_binary" -data-dir "$INSTALL/data"
Environment=SYNTHETIC_FLAG=retained
Restart=on-failure
[Install]
WantedBy=multi-user.target
EOF
    cp "$UNITS/$LEGACY.service" "$CONTROL/original-unit"
    printf active > "$CONTROL/$LEGACY.state"
    printf enabled > "$CONTROL/$LEGACY.enabled"
    DROPINS=
    case "$SCENARIO" in
        manual-success) printf disabled > "$CONTROL/$LEGACY.enabled" ;;
        stopped-success) printf inactive > "$CONTROL/$LEGACY.state" ;;
        missing-platform) rm "$source/agents/linux-aarch64/ldp_agent" ;;
        missing-launcher) rm "$source/start.sh" ;;
        conflict) cp "$UNITS/$LEGACY.service" "$UNITS/$COMPONENT.service" ;;
        drop-in) DROPINS=/synthetic/override.conf ;;
        unknown-state) printf activating > "$CONTROL/$LEGACY.state" ;;
    esac
    : > "$EVENTS"
    export SCENARIO INSTALL UNITS CONTROL EVENTS COMPONENT LEGACY DROPINS
    status=0
    action=3
    if [ "$SCENARIO" = legacy-start ]; then action=1; fi
    printf '%s\n%s\n' "$action" "$source" | sh "$INSTALL/start.sh" > "$base/output" 2>&1 || status=$?
    case "$SCENARIO" in
        server-success|agent-success|manual-success|stopped-success)
            [ "$status" -eq 0 ]
            [ ! -e "$INSTALL/$old_binary" ] && [ ! -e "$UNITS/$LEGACY.service" ]
            cmp "$source/$COMPONENT" "$INSTALL/$COMPONENT"
            grep -Fx "User=$LEGACY" "$UNITS/$COMPONENT.service"
            grep -Fx "ExecStart=\"$INSTALL/$COMPONENT\" -data-dir \"$INSTALL/data\"" "$UNITS/$COMPONENT.service"
            grep -Fx 'Environment=SYNTHETIC_FLAG=retained' "$UNITS/$COMPONENT.service"
            if [ "$SCENARIO" = stopped-success ]; then
                [ "$(cat "$CONTROL/$COMPONENT.state" 2>/dev/null || printf inactive)" = inactive ]
                ! grep -q "systemctl start $COMPONENT" "$EVENTS"
            else [ "$(cat "$CONTROL/$COMPONENT.state")" = active ]; fi
            if [ "$SCENARIO" = manual-success ]; then [ ! -e "$CONTROL/$COMPONENT.enabled" ]; else [ "$(cat "$CONTROL/$COMPONENT.enabled")" = enabled ]; fi ;;
        restore-failure)
            [ "$status" -ne 0 ]
            [ "$(find "$INSTALL" -maxdepth 1 -type d -name '.ldp-migration.*' | wc -l)" -eq 1 ]
            grep -q '恢复尚未完成' "$base/output" ;;
        *)
            [ "$status" -ne 0 ]
            cmp "$UNITS/$LEGACY.service" "$CONTROL/original-unit"
            [ -e "$INSTALL/$old_binary" ]
            [ ! -e "$INSTALL/$COMPONENT" ]
            if [ "$SCENARIO" != conflict ]; then [ ! -e "$UNITS/$COMPONENT.service" ]; fi
            if [ "$COMPONENT" = ldp_server ]; then [ "$(cat "$INSTALL/web/retained")" = original-resource ]; fi
            case "$SCENARIO" in
                missing-platform|missing-launcher|conflict|drop-in|unknown-state|legacy-start) ! grep -Eq 'systemctl (stop|start)' "$EVENTS" ;;
                *) [ "$(cat "$CONTROL/$LEGACY.state")" = active ] ;;
            esac ;;
    esac
    [ "$(cat "$INSTALL/data/identity")" = original-identity ]
    [ "$(cat "$INSTALL/ldp_server-ca.pem")" = original-trust ]
    if [ "$COMPONENT" = ldp_agent ]; then [ "$(cat "$INSTALL/agent-config.json")" = original-config ]; fi
    if [ "$SCENARIO" != restore-failure ]; then [ "$(find "$INSTALL" -maxdepth 1 -type d -name '.ldp-migration.*' | wc -l)" -eq 0 ]; fi
    printf 'PASS: naming %s\n' "$SCENARIO"
done
