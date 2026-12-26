#!/bin/sh
# Keep all work inside main: a truncated download must not start an installation.
main() {
    set +x
    set -eu
    umask 077
    export LC_ALL=C
    bold= green= cyan= yellow= reset= red_err= reset_err=
    if [ -z "${NO_COLOR+x}" ] && [ "${TERM:-}" != dumb ]; then
        if [ -t 1 ]; then
            bold=$(printf '\033[1m')
            green=$(printf '\033[32m')
            cyan=$(printf '\033[36m')
            yellow=$(printf '\033[33m')
            reset=$(printf '\033[0m')
        fi
        if [ -t 2 ]; then red_err=$(printf '\033[31m'); reset_err=$(printf '\033[0m'); fi
    fi
    step=0 total=0 stage= service_backup= service_touched=0 uninstall_staging=
    heading() { printf '\n%s==> %s%s\n\n' "$bold" "$1" "$reset"; }
    begin_step() {
        step=$((step + 1))
        stage=$1
        printf '  [%s/%s] %s…\n' "$step" "$total" "$stage"
    }
    end_step() {
        printf '        %s%s%s\n' "$green" "${1:-完成}" "$reset"
        stage=
    }
    failed_step() {
        if [ -n "$stage" ]; then
            printf '  %s[%s/%s] %s ... 失败%s\n' "$red_err" "$step" "$total" "$stage" "$reset_err" >&2
            stage=
        fi
    }
    fail() {
        failed_step
        printf '%s错误：%s%s\n' "$red_err" "$1" "$reset_err" >&2
        exit "${2:-1}"
    }
    plain_text() {
        case "$1" in *'
'*) fail '参数或路径不能包含换行。' ;; esac
        if printf '%s' "$1" | grep -q '[[:cntrl:]]'; then fail '参数或路径不能包含控制字符。'; fi
    }
    github_url() {
        # Some proxies rewrite GitHub URLs in the installer itself.
        case "$1" in
            "$github_proxy/"*) printf '%s' "$1" ;;
            *) printf '%s%s' "${github_proxy:+$github_proxy/}" "$1" ;;
        esac
    }
    download() {
        target=$(github_url "$1")
        shift
        curl --fail --silent --show-error --location --globoff --proto '=https' --proto-redir '=https' \
            --tlsv1.2 --connect-timeout 15 --max-time 180 "$@" "$target"
    }
    json_string() {
        # Paths containing control characters are rejected before reaching here.
        printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'
    }
    semver_pattern='(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+)(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?'
    validate_version() {
        printf '%s\n' "$1" | grep -Eq "^v${semver_pattern}$" || fail '版本须为 v 开头的 SemVer。'
        pre=${1%%+*}
        case "$pre" in *-*)
            pre=${pre#*-}
            if printf '%s\n' "$pre" | grep -Eq '(^|\.)0[0-9]+(\.|$)'; then fail '预发布数字标识不能有前导零。'; fi ;;
        esac
    }
    release_repo=https://github.com/vioira/viorka-agent/releases
    resolve_release() {
        [ -z "$release_tag" ] || return 0
        printf '正在查询 GitHub 上的最新正式版…\n'
        if [ -n "$github_proxy" ]; then
            # Read the tag redirect before a proxy tries to serve the HTML release page.
            release_url=$(download "$release_repo/latest" --no-location --max-filesize 1048576 \
                --output /dev/null --write-out '%{redirect_url}' 2>/dev/null) || release_url=
            release_repo=${release_repo#"$github_proxy/"}
            release_url=${release_url#"$github_proxy/"}
        else
            release_url=$(download "$release_repo/latest" --output /dev/null --write-out '%{url_effective}') ||
                fail '查询正式 Release 失败，请检查 GitHub 访问及发布状态。'
        fi
        case "$release_url" in
            "$release_repo/tag/"*) release_tag=${release_url#"$release_repo/tag/"} ;;
            *)
                [ -n "$github_proxy" ] ||
                    fail '未找到可用的正式 Release。请在 https://github.com/vioira/viorka-agent/releases 审核并发布含目标平台二进制及 .sha256 的正式版本；草稿不可下载，已公开的预发布需显式指定 --version=vX.Y.Z。'
                # Some proxies follow the redirect on their server and return HTML.
                metadata=$(download https://api.github.com/repos/vioira/viorka-agent/releases/latest \
                    --max-filesize 1048576) || fail '代理查询正式 Release 失败，请更换代理或显式指定 --version=vX.Y.Z。'
                release_tag=$(printf '%s\n' "$metadata" | sed -nE 's/(^|^.*[,{])[[:space:]]*"tag_name"[[:space:]]*:[[:space:]]*"([A-Za-z0-9.+-]+)"[[:space:]]*([,}].*|$)/\2/p')
                [ -n "$release_tag" ] || fail '代理未返回正式 Release 版本，请更换代理或显式指定 --version=vX.Y.Z。'
                ;;
        esac
        plain_text "$release_tag"
        validate_version "$release_tag"
        case "${release_tag%%+*}" in *-*) fail 'Latest 指向预发布，请显式指定 --version。' ;; esac
    }
    check_timeout() {
        # Older BusyBox timeout can send KILL directly but lacks GNU -k.
        if timeout -k 1 2 true >/dev/null 2>&1; then
            timeout_mode=grace
        elif timeout -s KILL 2 true >/dev/null 2>&1; then
            timeout_mode=kill
        else
            fail '需要支持 timeout -k 或 timeout -s KILL 的工具，请检查 BusyBox 或安装 coreutils-timeout。'
        fi
    }
    bounded() {
        if [ "$timeout_mode" = perl ]; then
            perl -e 'alarm shift; exec @ARGV or die "exec failed"' "$@"
        elif [ "$timeout_mode" = grace ]; then
            timeout -k 2 "$@"
        else
            timeout -s KILL "$@"
        fi
    }
    read_agent_version() {
        # Limit both runtime and stdout before reading the version into the shell.
        (ulimit -f 2 && bounded 10 "$1" version </dev/null > "$staging/version") || return 1
        cat "$staging/version"
    }
    probe_current_version() {
        if [ -x ./viorka-agent ]; then
            current_version=$(read_agent_version ./viorka-agent 2>/dev/null) || current_version=
        fi
        case "$current_version" in *'
'*) current_version= ;; esac
        if printf '%s\n' "$current_version" | grep -Eq "^viorka-agent ${semver_pattern} \(linux/(amd64|arm64|armv6|armv7|mips|mipsle|mips64|mips64le)\)$"; then
            current_display="v${current_version#viorka-agent }"
        else
            current_version=
            current_display='无法读取，将重新下载'
        fi
    }
    validate_token() {
        reg_token=${enrollment_token%%.*}
        [ "${#reg_token}" -eq 64 ] || fail '注册令牌格式无效。'
        case "$reg_token" in *[!a-f0-9]*) fail '注册令牌格式无效。' ;; esac
        if [ "$reg_token" != "$enrollment_token" ]; then
            [ "$token_stdin" -eq 1 ] || fail '带节点请求头的注册信息仅支持 --token-stdin。'
            reg_ua=${enrollment_token#*.}
            case "$reg_ua" in ''|*[!a-f0-9]*) fail '节点请求头格式无效。' ;; esac
            [ "${#reg_ua}" -le 384 ] && [ $((${#reg_ua} % 2)) -eq 0 ] || fail '节点请求头格式无效。'
            unset reg_ua
        fi
        unset reg_token
    }
    reinstall_help() {
        cat >&2 <<'HELP'
已退出，保留现有 Agent 配置和节点数据。
stop 只停止 Agent，不清除本地身份。面板删除旧节点后，旧身份会报：
agent identity rejected; contact administrator
如需绑定新节点，请重新运行新节点安装命令，选择「覆盖重新安装」。
覆盖前会停止本安装器管理的 Agent，备份旧配置和 state，再使用新令牌注册。
不会停止代理服务；旧节点历史和流量基线不会迁移。不要只删除 identity.json。
--reenroll-node 仅用于原节点换钥，不能用于新建节点。
手动恢复（默认路径）：
1. OpenRC 执行 rc-service viorka-agent stop 和 rc-service viorka-agent status；
   systemd 执行 systemctl stop viorka-agent 和 systemctl is-active viorka-agent；
   procd 执行 /etc/init.d/viorka-agent stop 和 /etc/init.d/viorka-agent status；
   DSM 执行 /usr/local/etc/rc.d/viorka-agent.sh stop 和 /usr/local/etc/rc.d/viorka-agent.sh status；
   无 init 容器执行 /root/.viorka-agent/viorka-agent container-service stop。
2. 确认已停止，且 agent.json 的 state_dir 是安装目录下的 state 后，备份隔离：
   (set -eu; umask 077; cd "$HOME/.viorka-agent"; test -d state; test ! -L state;
    backup=$(mktemp -d ./retired-node-XXXXXX); mv state "$backup/state";
    printf '备份位置：%s\n' "$backup")
3. 同一面板下重新执行新节点的有效安装命令；跨面板需另外核对配置。
以日志 Panel connected; session established 和面板新节点在线为成功依据。
详细步骤：docs/REGISTRATION.md
HELP
    }
    render_service() {
        if [ "$service_manager" = dsm ]; then
            cat <<'DSM'
#!/bin/sh
# Managed exclusively by Viorka Agent
set -eu
umask 077
export HOME=/root PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C
dir=/root/.viorka-agent
agent=$dir/viorka-agent
config=$dir/agent.json
pipe=$dir/.dsm-stop
case "${1:-}" in start|stop|restart|status) ;; *) echo "usage: $0 {start|stop|restart|status}" >&2; exit 2 ;; esac
[ "$(id -u)" = 0 ] || exit 1
for path in /root "$dir" "$agent"; do
    if [ "$path" = "$agent" ] && [ ! -e "$agent" ] && [ ! -L "$agent" ]; then continue; fi
    [ ! -L "$path" ] && [ "$(stat -c %u "$path")" = 0 ] || exit 1
    mode=$(stat -c %a "$path")
    case "$mode" in *[2367][0-7]|*[0-7][2367]) exit 1 ;; esac
done
cd "$dir"
exec 9<.
flock -n 9 || exit 1
if [ -d .install-lock ] && [ "${VIORKA_INSTALLER_CONTROL:-}" != 1 ] && [ "$1" != status ]; then
    echo 'Agent installation is busy' >&2
    exit 1
fi
[ ! -L "$pipe" ] && readlink /proc/self/exe >/dev/null || exit 1
if [ -e "$pipe" ]; then
    [ -p "$pipe" ] && [ "$(stat -c %u "$pipe")" = 0 ] && [ "$(stat -c %a "$pipe")" = 600 ] &&
        [ "$(stat -c %h "$pipe")" = 1 ] || exit 1
fi

# DSM kernels may lack pidfd. Never signal a PID from a file. Match the
# inherited private FIFO, executable and argv before writing a stop request.
agent_image() {
    case "$(readlink "$1/exe" 2>/dev/null || :)" in "$agent"|"$agent (deleted)") return 0 ;; *) return 1 ;; esac
}
read_state() {
    instance=
    [ -p "$pipe" ] || return 0
    for fd in /proc/[0-9]*/fd/3; do
        [ "$fd" -ef "$pipe" ] || continue
        proc=${fd%/fd/3}
        [ -z "$instance" ] && agent_image "$proc" &&
            printf '%s\000' "$agent" run --config "$config" | cmp -s - "$proc/cmdline" ||
            { echo 'DSM service ownership mismatch' >&2; exit 1; }
        instance=$proc
    done
}
read_state
case "$1" in
    status) if [ -n "$instance" ]; then echo running; else echo stopped; exit 3; fi; exit 0 ;;
    start) [ -z "$instance" ] || exit 0 ;;
    stop|restart)
        if [ -n "$instance" ]; then
            printf '!' 8<>"$pipe" >&8
            # The Agent closes fd 3 before finishing its final ledger write.
            remaining=20
            while agent_image "$instance"; do
                [ "$remaining" -gt 0 ] || exit 1
                sleep 1
                remaining=$((remaining - 1))
            done
        fi
        [ ! -p "$pipe" ] || rm "$pipe"
        [ "$1" != stop ] || exit 0 ;;
esac
[ -f "$agent" ] && [ -x "$agent" ] || exit 1
timeout -s KILL 15 "$agent" config-check --config "$config" --require-probe-only >/dev/null
[ "$(timeout -s KILL 10 "$agent" version --dsm-stop)" = dsm.stop.v1 ] || exit 1
[ -p "$pipe" ] || mkfifo -m 600 "$pipe"
VIORKA_DSM_SERVICE=1 VIORKA_OPENRC_SYSLOG=1 nohup "$agent" run --config "$config" 3<>"$pipe" 9>&- </dev/null >/dev/null 2>&1 &
started=$!
# A slow disk may leave nohup holding fd 3 while it loads the executable.
# Wait for this exact child before checking all owners of the FIFO.
remaining=5
while [ "$remaining" -gt 0 ]; do
    sleep 1
    if agent_image "/proc/$started" && [ "/proc/$started/fd/3" -ef "$pipe" ]; then
        read_state
        [ "$instance" = "/proc/$started" ] || exit 1
        exit 0
    fi
    remaining=$((remaining - 1))
done
exit 1
DSM
            return
        fi
        if [ "$service_manager" = container ]; then
            printf '%s\n' '# Managed exclusively by Viorka Agent' 'container agent'
            return
        fi
        if [ "$service_manager" = procd ]; then
            cat <<'PROCD'
#!/bin/sh /etc/rc.common
# Managed exclusively by Viorka Agent
START=99
STOP=10
USE_PROCD=1

start_service() {
PROCD
            if [ "${1:-}" = supervised ]; then
                # A broken trial executable must never gate boot recovery.
                cat <<'PROCD'
    timeout 15 /root/.viorka-agent/viorka-agent-supervisor config-check --config /root/.viorka-agent/agent.json --require-probe-only >/dev/null || exit 1
    procd_open_instance
    procd_set_param command /root/.viorka-agent/viorka-agent-supervisor update-supervisor
PROCD
            else
                cat <<'PROCD'
    timeout 15 /root/.viorka-agent/viorka-agent config-check --config /root/.viorka-agent/agent.json --require-probe-only >/dev/null || exit 1
    procd_open_instance
    procd_set_param command /root/.viorka-agent/viorka-agent run --config /root/.viorka-agent/agent.json
PROCD
            fi
            cat <<'PROCD'
    procd_set_param term_timeout 20
    procd_set_param stdout 1
    procd_set_param stderr 1
    procd_close_instance
}
PROCD
            return
        fi
        if [ "$service_manager" = systemd ]; then
            cat <<'UNIT'
[Unit]
Description=Viorka Agent
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
Type=exec
WorkingDirectory=/root/.viorka-agent
ExecStartPre=/root/.viorka-agent/viorka-agent config-check --config /root/.viorka-agent/agent.json
ExecStart=/root/.viorka-agent/viorka-agent run --config /root/.viorka-agent/agent.json
Restart=on-failure
RestartSec=5
TimeoutStartSec=30
TimeoutStopSec=20
UMask=0077
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
UNIT
        else
            cat <<'RC'
#!/sbin/openrc-run
name="Viorka Agent"
supervisor=supervise-daemon
agent=/root/.viorka-agent/viorka-agent
command=/bin/sh
command_args="-c 'exec $agent run --config /root/.viorka-agent/agent.json 2>&1'"
directory=/root/.viorka-agent
pidfile=/run/viorka-agent.pid
umask=0077
respawn_delay=5
respawn_max=5
respawn_period=60
retry="TERM/20/KILL/5"
RC
            if [ "${1:-}" = previous ]; then
                cat <<'RC'
# Check the active binary so pinned versions and rollback keep their log path.
if [ "$(/root/.viorka-agent/viorka-agent version --openrc-syslog 2>/dev/null)" = openrc.syslog.v1 ]; then
    export VIORKA_OPENRC_SYSLOG=1
else
    output_logger="logger -t viorka-agent"
fi
RC
            else
                printf '%s\n' 'export VIORKA_OPENRC_SYSLOG=1'
            fi
            cat <<'RC'
depend() {
    use net logger
}
start_pre() {
    "$agent" config-check --config /root/.viorka-agent/agent.json
}
# PID 1 in a container may leave an exited process visible in /proc.
process_exited() {
    [ ! -d "/proc/$1" ] || grep -q '^State:[[:space:]]*Z' "/proc/$1/status"
}
stop_agent() {
    local supervisor_pid child_pid service_arg remaining pid
    read -r supervisor_pid < "$pidfile" || return 1
    child_pid=$(service_get_value child_pid)
    for pid in "$supervisor_pid" "$child_pid"; do
        case "$pid" in ''|0*|1|*[!0-9]*) return 1 ;; esac
    done
    [ "$(readlink "/proc/$supervisor_pid/exe")" = /sbin/supervise-daemon ] || return 1
    service_arg=$(tr '\000' '\n' < "/proc/$supervisor_pid/cmdline" | sed -n '2p')
    [ "$service_arg" = "$RC_SVCNAME" ] || return 1

    # The supervisor handles its child's TERM/KILL schedule and removes its
    # pidfile on shutdown. Its native --stop client waits for PID reaping too.
    kill -TERM "$supervisor_pid" || return 1
    remaining=30
    while [ "$remaining" -gt 0 ]; do
        if [ ! -e "$pidfile" ] && process_exited "$supervisor_pid" && process_exited "$child_pid"; then
            return 0
        fi
        sleep 1
        remaining=$((remaining - 1))
    done
    return 1
}
stop() {
    ebegin "Stopping ${name}"
    stop_agent
    eend $? "Could not confirm that Viorka Agent stopped"
}
RC
        fi
    }
    render_update_service() {
        if [ "$service_manager" = container ]; then
            printf '%s\n' '# Managed exclusively by Viorka Agent' 'container agent update-supervisor'
            return
        fi
        if [ "$service_manager" = procd ]; then
            render_service supervised
            return
        fi
        render_service "$@" | sed \
            -e 's|^ExecStartPre=.*|ExecStartPre=/root/.viorka-agent/viorka-agent-supervisor version|' \
            -e 's|^ExecStart=.*|ExecStart=/root/.viorka-agent/viorka-agent-supervisor update-supervisor|' \
            -e 's|^agent=/root/.viorka-agent/viorka-agent$|&-supervisor|' \
            -e 's|exec \$agent run --config /root/.viorka-agent/agent.json|exec $agent update-supervisor|' \
            -e 's|^    "\$agent" config-check .*|    "$agent" version >/dev/null|'
    }
    render_install_service() {
        if [ "${update_service:-0}" = 1 ]; then render_update_service; else render_service; fi
    }
    check_service_binary() {
        if [ "$service_manager" = dsm ] && [ "$(bounded 10 "$1" version --dsm-stop 2>/dev/null || :)" != dsm.stop.v1 ]; then
            fail 'DSM 后台服务要求支持私有停止管道的 Agent 版本。'
        fi
        if [ "$service_manager" = container ] && [ "$(bounded 10 "$1" container-service --supported 2>/dev/null || :)" != container.service.v1 ]; then
            fail '容器后台模式需要支持 container-service 的 Agent 版本和可用的 Linux pidfd。'
        fi
        if [ "$service_manager" = openrc ] && [ "$(bounded 10 "$1" version --openrc-syslog 2>/dev/null || :)" != openrc.syslog.v1 ]; then
            fail 'OpenRC 服务要求支持内置 syslog 的 Agent 版本。'
        fi
    }
    check_install_config() {
        if [ "$probe_only" -eq 1 ]; then
            bounded 15 "$1" config-check --config "$2" --require-probe-only ||
                fail '纯探针模式需要支持 --require-probe-only 的 Agent 和有效配置。请核对 agent.json，设置 "probe_only":true 并移除 engine 和 engine_session_limits；已有配置不会自动改写。' "$?"
        else
            "$1" config-check --config "$2" || fail '配置校验失败，请根据上方诊断检查配置后重试。' "$?"
        fi
    }
    backup_service() {
        template=current
        if [ "$migrate_logging_service" = 1 ]; then template=previous; fi
        service_backup=$(mktemp -d ./.service-rollback-XXXXXX) || fail '无法备份 Agent 服务。'
        [ ! -L "$service_file" ] && cp -p "$service_file" "$service_backup/unit" || fail '无法备份 Agent 服务模板。'
        if [ "$existing_update_service" = 1 ]; then
            render_update_service "$template" | cmp -s - "$service_backup/unit" || fail 'Agent 服务模板在安装期间发生变化。'
        else
            render_service "$template" | cmp -s - "$service_backup/unit" || fail 'Agent 服务模板在安装期间发生变化。'
        fi
        # The supervisor may be older than the main binary after a Panel update.
        # Both files are replaced by rename, so links keep their original contents.
        for artifact in viorka-agent-supervisor .agent-service-sha256; do
            if [ -e "$artifact" ] || [ -L "$artifact" ]; then
                [ -f "$artifact" ] && [ ! -L "$artifact" ] && [ "$(stat -c %u "$artifact")" = 0 ] ||
                    fail '更新监管文件类型或归属不安全。'
                mode=$(stat -c %a "$artifact")
                case "$mode" in *[2367][0-7]|*[0-7][2367]) fail '更新监管文件权限不安全。' ;; esac
                if ! ln "$artifact" "$service_backup/$artifact" 2>/dev/null; then
                    artifact_size=$(wc -c < "$artifact")
                    check_space "$((required + (artifact_size + 1023) / 1024))"
                    cp -p "$artifact" "$service_backup/$artifact" || fail '无法备份更新监管文件。'
                fi
            fi
        done
    }
    finish_service() {
        [ -n "$service_backup" ] || return 0
        if [ "$1" -ne 0 ] && [ "$service_touched" = 1 ]; then
            [ -f "$service_file" ] && [ ! -L "$service_file" ] || return 1
            for artifact in viorka-agent-supervisor .agent-service-sha256; do
                [ ! -L "$artifact" ] && [ ! -d "$artifact" ] || return 1
                if [ -f "$service_backup/$artifact" ]; then
                    [ "$service_backup/$artifact" -ef "$artifact" ] || mv -f "$service_backup/$artifact" "$artifact" || return 1
                else
                    rm -f "$artifact" || return 1
                fi
            done
            if ! cmp -s "$service_backup/unit" "$service_file"; then
                render_install_service | cmp -s - "$service_file" || return 1
                tmp_service=$(mktemp "$service_file.XXXXXX") || return 1
                if ! cp -p "$service_backup/unit" "$tmp_service" || ! mv -f "$tmp_service" "$service_file"; then
                    rm -f "$tmp_service"
                    return 1
                fi
                if [ "$service_manager" = systemd ]; then timeout 30 systemctl daemon-reload || return 1; fi
            fi
        fi
        rm -rf "$service_backup"
    }
    release_lock() {
        code=$?
        if [ "$code" -ne 0 ]; then failed_step; fi
        finish_service "$code" || printf '回滚未完成：请检查 %s 中的 Agent 服务备份。\n' "$service_backup" >&2
        if [ -n "${uninstall_staging:-}" ]; then rm -rf "$uninstall_staging"; fi
        rmdir .install-lock
        exit "$code"
    }
    agent_running() {
        for proc in /proc/[0-9]*/exe; do
            executable=$(readlink "$proc" 2>/dev/null || :)
            case "$executable" in
                "$1/viorka-agent"|"$1/viorka-agent (deleted)"|"$1/viorka-agent-supervisor"|"$1/viorka-agent-supervisor (deleted)") return 0 ;;
            esac
        done
        return 1
    }
    # rc.common's disable removes S??/K?? entries. Refuse even dangling or
    # nonstandard links before delegating enable/disable to it.
    procd_links() {
        for link in /etc/rc.d/[SK]??viorka-agent; do
            if [ ! -e "$link" ] && [ ! -L "$link" ]; then continue; fi
            [ "$1" != absent ] && [ -L "$link" ] || return 1
            case "$link" in /etc/rc.d/S99viorka-agent|/etc/rc.d/K10viorka-agent) ;; *) return 1 ;; esac
            case "$(readlink "$link")" in ../init.d/viorka-agent|"$service_file") ;; *) return 1 ;; esac
        done
        if [ "$1" = enabled ]; then
            [ -L /etc/rc.d/S99viorka-agent ] && [ -L /etc/rc.d/K10viorka-agent ]
        fi
    }
    procd_template_matches() {
        [ -f "$service_file" ] && [ ! -L "$service_file" ] && render_service "$1" | cmp -s - "$service_file"
    }
    # A successful rc.common status may just mean "active with no instances".
    # Query only this service and verify the single instance's command, too.
    read_procd_state() {
        procd_info=$(bounded 5 "$ubus" call service list '{"name":"viorka-agent"}') || return 1
        # Minimal OpenWrt BusyBox tr omits character class support.
        if [ "$(printf '%s' "$procd_info" | tr -d ' \t\r\n')" = '{}' ]; then
            procd_state=absent
            return 0
        fi
        procd_command=$(printf '%s' "$procd_info" | jsonfilter -e '@["viorka-agent"].instances[*].command[*]') || return 1
        case "$procd_command" in
            '/root/.viorka-agent/viorka-agent
run
--config
/root/.viorka-agent/agent.json') procd_template=legacy ;;
            '/root/.viorka-agent/viorka-agent-supervisor
update-supervisor') procd_template=supervised ;;
            *) return 1 ;;
        esac
        procd_template_matches "$procd_template" || return 1
        procd_state=$(printf '%s' "$procd_info" | jsonfilter -e '@["viorka-agent"].instances[*].running') || return 1
        case "$procd_state" in true|false) ;; *) return 1 ;; esac
    }
    running_procd() {
        [ "$(cat /proc/1/comm 2>/dev/null || :)" = procd ] || [ "$(readlink /proc/1/exe 2>/dev/null || :)" = /sbin/procd ]
    }
    procd_preflight() {
        probe_only=1
        [ -r /etc/rc.common ] && [ -r /lib/functions/procd.sh ] || fail '缺少 OpenWrt 的 rc.common 或 procd.sh，请检查系统或使用 install --foreground --probe-only。'
        for part in /etc /etc/init.d /etc/rc.d; do
            [ -d "$part" ] && [ ! -L "$part" ] && [ "$(stat -c %u "$part")" = 0 ] || fail 'procd 服务目录必须归 root 所有且不能为符号链接。'
            mode=$(stat -c %a "$part") || fail '无法检查 procd 服务目录权限。'
            case "$mode" in *[2367][0-7]|*[0-7][2367]) fail 'procd 服务目录权限不安全。' ;; esac
        done
        for tool in jsonfilter flock cmp; do
            command -v "$tool" >/dev/null || fail "procd 服务需要 $tool。"
        done
        cmp -s - /dev/null </dev/null || fail 'procd 服务模板校验需要支持 cmp -s 的工具。'
        for ubus in /bin/ubus /sbin/ubus /usr/bin/ubus /usr/sbin/ubus; do
            if [ -x "$ubus" ]; then break; fi
        done
        [ -x "$ubus" ] || fail 'procd 服务需要 ubus。'
        read_procd_state || fail '无法核实 procd 服务状态或已有同名第三方实例，请检查 ubus。'
        if [ ! -e "$service_file" ]; then
            [ "$procd_state" = absent ] && procd_links absent || fail '存在非本安装器管理的 procd 实例或启动链接，拒绝接管。'
        else
            [ -x "$service_file" ] && procd_links existing || fail 'procd 服务文件不可执行或自启链接不符，拒绝接管。'
        fi
    }
    procd_control() {
        procd_template_matches legacy || procd_template_matches supervised || return 1
        IPKG_INSTROOT= bounded 30 "$service_file" "$1"
    }
    stop_procd() {
        read_procd_state || return 1
        if [ "$procd_state" = absent ]; then return 0; fi
        procd_control stop || return 1
        # Deletion is asynchronous. Let the old Agent save its ledger and
        # release the state lock before a restart or identity change.
        remaining=21
        while [ "$remaining" -gt 0 ]; do
            read_procd_state || return 1
            if [ "$procd_state" = absent ] && ! agent_running /root/.viorka-agent; then return 0; fi
            sleep 1
            remaining=$((remaining - 1))
        done
        return 1
    }
    wait_procd_ready() {
        # Early boot on a router without an RTC can spend up to 120 seconds
        # synchronizing time. A live launcher alone is not a healthy Agent.
        remaining=145
        while [ "$remaining" -gt 0 ]; do
            sleep 1
            read_procd_state && [ "$procd_state" = true ] || return 1
            [ "$procd_template" = supervised ] || return 0
            pid=$(printf '%s' "$procd_info" | jsonfilter -e '@["viorka-agent"].instances[*].pid') || return 1
            case "$pid" in ''|0|1|*[!0-9]*) return 1 ;; esac
            if [ -f .agent-ready ] && [ ! -L .agent-ready ] && [ "$(cat .agent-ready)" = "$pid" ] &&
                [ "$(readlink "/proc/$pid/exe")" = /root/.viorka-agent/viorka-agent ]; then return 0; fi
            remaining=$((remaining - 1))
        done
        return 1
    }
    start_procd() {
        read_procd_state && [ "$procd_state" = absent ] || return 1
        if procd_control start && wait_procd_ready; then return 0; fi
        # Remove a failed instance while its exact template still matches.
        # Cleanup may be about to restore a different (legacy) command.
        stop_procd || printf '无法确认启动失败的 procd 实例已停止，请检查 ubus。\n' >&2
        return 1
    }
    is_dsm() {
        { [ -f /etc.defaults/synoinfo.conf ] || [ -f /etc/synoinfo.conf ]; } &&
            { [ -f /etc.defaults/VERSION ] || [ -f /etc/VERSION ]; }
    }
    dsm_preflight() {
        probe_only=1
        for tool in mkfifo nohup flock cmp; do
            command -v "$tool" >/dev/null || fail "DSM 后台服务需要 $tool，请补齐或使用 install --foreground。"
        done
        readlink /proc/self/exe >/dev/null || fail '无法读取 DSM 的 /proc 进程信息。'
        for part in /usr /usr/local /usr/local/etc /usr/local/etc/rc.d; do
            if [ "$part" = /usr/local/etc/rc.d ] && [ ! -e "$part" ] && [ ! -L "$part" ]; then
                [ "$action" != uninstall ] || break
                mkdir -m 755 "$part" || fail '无法创建 DSM 开机脚本目录。'
            fi
            [ -d "$part" ] && [ ! -L "$part" ] && [ "$(stat -c %u "$part")" = 0 ] || fail 'DSM 服务目录必须归 root 所有且不能为符号链接。'
            mode=$(stat -c %a "$part") || fail '无法检查 DSM 服务目录权限。'
            case "$mode" in *[2367][0-7]|*[0-7][2367]) fail 'DSM 服务目录权限不安全。' ;; esac
        done
        for path in /etc/init.d/viorka-agent /usr/syno/etc/rc.d/viorka-agent.sh /var/packages/viorka-agent \
            /usr/local/etc/rc.d/[SK][0-9][0-9]viorka-agent.sh /run/systemd/transient/viorka-agent.service \
            /etc/systemd/system/viorka-agent.service /run/systemd/system/viorka-agent.service \
            /usr/local/lib/systemd/system/viorka-agent.service /usr/lib/systemd/system/viorka-agent.service /lib/systemd/system/viorka-agent.service; do
            [ ! -e "$path" ] && [ ! -L "$path" ] || fail '检测到同名 init 服务或群晖套件，拒绝接管。'
        done
        if [ -e "$service_file" ]; then
            [ -x "$service_file" ] || fail '已有 DSM 服务文件不可执行，拒绝接管。'
        else
            [ ! -e /root/.viorka-agent/.dsm-stop ] && [ ! -L /root/.viorka-agent/.dsm-stop ] ||
                fail '发现无所属服务的 DSM 停止管道，请先检查已有安装。'
        fi
    }
    dsm_control() {
        [ -f "$service_file" ] && [ ! -L "$service_file" ] && [ -x "$service_file" ] &&
            render_service | cmp -s - "$service_file" || return 1
        VIORKA_INSTALLER_CONTROL=1 bounded 35 "$service_file" "$1"
    }
    stop_dsm() {
        dsm_control stop && ! agent_running /root/.viorka-agent
    }
    start_dsm() {
        dsm_control start && dsm_control status >/dev/null
    }
    # Some runtimes omit both marker files. Require procfs to show PID 1
    # in our own non-initial PID namespace (Linux PID_NS_INIT_INO).
    private_pid_namespace() {
        pid_ns=$(readlink /proc/1/ns/pid 2>/dev/null) || return 1
        case "$pid_ns" in
            'pid:[4026531836]') return 1 ;;
            'pid:['*']') ;;
            *) return 1 ;;
        esac
        ns_number=${pid_ns#pid:\[}
        case "${ns_number%\]}" in ''|0*|*[!0-9]*) return 1 ;; esac
        [ "$pid_ns" = "$(readlink /proc/self/ns/pid 2>/dev/null)" ]
    }
    # The foreground installer must identify the same host without touching init.
    detect_manager() {
        detected_manager=
        in_container=0
        if [ -f /.dockerenv ] || [ -f /run/.containerenv ] || private_pid_namespace; then
            in_container=1
        fi
        if is_dsm; then
            detected_manager=dsm
        elif running_procd; then
            detected_manager=procd
        elif [ -d /run/systemd/system ] && command -v systemctl >/dev/null &&
            { [ "$in_container" = 0 ] || [ -S /run/systemd/private ]; }; then
            detected_manager=systemd
        elif [ -d /run/openrc ] && [ -x /sbin/openrc-run ] && command -v rc-service >/dev/null &&
            { [ "$in_container" = 0 ] || [ -f /run/openrc/softlevel ]; }; then
            detected_manager=openrc
        elif [ "$in_container" = 1 ]; then
            detected_manager=container
        fi
    }
    service_preflight() {
        existing_service=0 existing_update_service=0 migrate_logging_service=0
        [ "$(uname -s)" = Linux ] || fail '后台服务仅支持 Linux。'
        [ "$(id -u)" -eq 0 ] || fail '后台服务安装需要 root；无 root 请使用 install --foreground。'
        # Fixed root-owned location avoids privileged execution from user-controlled paths.
        [ "$HOME" = /root ] || fail '后台服务要求 HOME=/root；其他目录请使用 --foreground。'
        for part in /root /root/.viorka-agent; do
            [ ! -L "$part" ] || fail '后台服务路径不能包含符号链接。'
            if [ -e "$part" ]; then
                [ "$(stat -c %u "$part")" = 0 ] || fail '后台服务路径必须归 root 所有。'
                mode=$(stat -c %a "$part")
                case "$mode" in *[2367][0-7]|*[0-7][2367]) fail '后台服务路径不能允许组或其他用户写入。' ;; esac
            fi
        done
        command -v timeout >/dev/null || fail '后台服务安装需要 timeout。'
        check_timeout
        detect_manager
        service_manager=$detected_manager
        if [ "$service_manager" = dsm ]; then
            service_file=/usr/local/etc/rc.d/viorka-agent.sh
            dsm_preflight
        elif [ -e /usr/local/etc/rc.d/viorka-agent.sh ] || [ -L /usr/local/etc/rc.d/viorka-agent.sh ]; then
            fail '检测到已有 DSM 启动脚本，但无法确认 DSM 环境，请检查原安装。'
        elif [ "$service_manager" = systemd ]; then
            service_file=/etc/systemd/system/viorka-agent.service
            load_state=$(timeout 15 systemctl show viorka-agent.service -p LoadState --value) || fail '无法访问 systemd。'
            [ "$load_state" = not-found ] || [ -f "$service_file" ] || fail '存在非本安装器服务，拒绝接管。'
        elif [ "$service_manager" = openrc ]; then
            service_file=/etc/init.d/viorka-agent
            service_tools='rc-update supervise-daemon'
            [ "$action" != uninstall ] || service_tools=rc-update
            for tool in $service_tools; do
                command -v "$tool" >/dev/null || fail "OpenRC 后台服务需要 $tool。"
            done
            [ ! -e /etc/conf.d/viorka-agent ] && [ ! -L /etc/conf.d/viorka-agent ] || fail '已有 OpenRC 配置，拒绝接管。'
        elif [ "$service_manager" = procd ]; then
            service_file=/etc/init.d/viorka-agent
            procd_preflight
        elif [ "$service_manager" = container ]; then
            service_file=/root/.viorka-agent/.container-service
            for path in /etc/init.d/viorka-agent /etc/conf.d/viorka-agent /etc/systemd/system/viorka-agent.service; do
                [ ! -e "$path" ] && [ ! -L "$path" ] || fail '检测到已有 init 服务，拒绝创建第二个 Agent 服务。'
            done
        else
            fail '未检测到 DSM、运行中的 systemd/OpenRC/procd 或受支持的容器；请使用 install --foreground 或外部 supervisor。'
        fi
        if [ "$service_manager" != container ] && { [ -e /root/.viorka-agent/.container-service ] || [ -L /root/.viorka-agent/.container-service ]; }; then
            fail '检测到已有容器后台服务，请先用原方式卸载 Agent 服务。'
        fi
        if [ -e "$service_file" ] || [ -L "$service_file" ]; then
            [ -f "$service_file" ] && [ ! -L "$service_file" ] || fail '服务文件不安全。'
            [ "$(stat -c %u "$service_file")" = 0 ] || fail '服务文件必须归 root 所有。'
            mode=$(stat -c %a "$service_file")
            case "$mode" in *[2367][0-7]|*[0-7][2367]) fail '服务文件权限不安全。' ;; esac
            if render_service | cmp -s - "$service_file"; then
                [ "$action" != service ] || fail '服务文件已存在，请使用服务管理器管理。'
            elif [ "$service_manager" != dsm ] && render_update_service | cmp -s - "$service_file"; then
                existing_update_service=1
                [ "$action" != service ] || fail '服务文件已存在，请使用服务管理器管理。'
            elif [ "$service_manager" = openrc ] && render_service previous | cmp -s - "$service_file"; then
                migrate_logging_service=1
            elif [ "$service_manager" = openrc ] && render_update_service previous | cmp -s - "$service_file"; then
                migrate_logging_service=1
                existing_update_service=1
            else
                fail '已有服务与安装器模板不符，拒绝覆盖。'
            fi
            if [ "$service_manager" = systemd ]; then
                [ "$(timeout 15 systemctl show viorka-agent.service -p FragmentPath --value)" = "$service_file" ] || fail 'systemd 服务来源不符。'
                drop_ins=$(timeout 15 systemctl show viorka-agent.service -p DropInPaths --value) || fail '无法检查 systemd 覆盖配置。'
                [ -z "$drop_ins" ] || fail '存在自定义 systemd 配置，请手动更新。'
            fi
            existing_service=1
        fi
    }
    container_service() {
        VIORKA_INSTALLER_CONTROL=1 timeout 35 "${2:-./viorka-agent}" container-service "$1"
    }
    check_container_service() {
        # Across PRoot sessions /proc/PID/exe can point to a loader. Use the
        # verified candidate, not the old controller that may reject it.
        container_status=0
        container_service status "$1" >/dev/null || container_status=$?
        case "$container_status" in
            0) [ "$registered" -eq 1 ] || fail 'Agent 正在运行但身份不完整，请先检查已有进程。'
               running=1
               printf '        已核实容器 Agent 正在运行。\n' ;;
            3) [ "$running" -eq 0 ] || fail '检测到未由容器服务管理的 Agent，请先停止前台进程。'
               printf '        容器 Agent 已停止。\n' ;;
            *) fail '无法核实容器 Agent 进程归属，未替换程序。请检查上方错误。' ;;
        esac
    }
    container_start_failed() {
        if [ -f /root/.viorka-agent/container.log ] && [ ! -L /root/.viorka-agent/container.log ] && [ -s /root/.viorka-agent/container.log ]; then
            fail "容器 Agent ${1}失败，身份已保留。请查看 /root/.viorka-agent/container.log。"
        fi
        fail "容器 Agent ${1}失败，尚无可用日志。身份已保留，请检查上方错误，勿重复注册。"
    }
    restart_service() {
        if [ "$service_manager" = systemd ]; then
            timeout 45 systemctl restart viorka-agent.service &&
                timeout 15 systemctl is-active --quiet viorka-agent.service
        elif [ "$service_manager" = container ]; then
            container_service restart
        elif [ "$service_manager" = procd ]; then
            stop_procd && start_procd
        elif [ "$service_manager" = dsm ]; then
            stop_dsm && start_dsm
        else
            timeout 45 rc-service viorka-agent restart && timeout 15 rc-service viorka-agent status
        fi
    }
    detect_mips() {
        # uname often omits endianness, and a 64-bit kernel can run an o32
        # userland. Read the executing shell, not a possibly foreign /bin/sh.
        elf=$(od -An -v -t u1 -N 40 "/proc/$$/exe" 2>/dev/null) ||
            elf=$(hexdump -v -n 40 -e '1/1 "%u "' "/proc/$$/exe" 2>/dev/null) ||
            fail '无法读取 MIPS 用户空间 ELF，请挂载 /proc 并安装 od 或 hexdump。'
        # The format above yields only decimal bytes and whitespace.
        set -- $elf
        [ "$#" -eq 40 ] && [ "$1 $2 $3 $4 $7" = '127 69 76 70 1' ] || fail '无法识别 MIPS ELF 头。'
        case "$6 ${19} ${20}" in
            '1 8 0') endian=le; flags=$((${37} + ${38} * 256)) ;;
            '2 0 8') endian=; flags=$((${40} + ${39} * 256)) ;;
            *) fail '无法确认 MIPS ELF 字节序或机器类型。' ;;
        esac
        case "$machine:$endian" in
            *el:|*le:|*eb:le) fail 'MIPS 内核架构和用户空间字节序不一致。' ;;
        esac
        case "$5:$machine" in
            1:*)
                # ELF32 e_flags: reject ABI2 (n32) and explicit non-o32 ABIs.
                [ "$((flags & 32))" = 0 ] && [ "$((flags & 61440))" -le 4096 ] ||
                    fail '32 位 MIPS 仅支持 o32 ABI，不支持 n32 等其他 ABI。'
                arch=mips$endian ;;
            2:mips64*) arch=mips64$endian ;;
            *) fail '无法确认 MIPS 内核和用户空间的位数。' ;;
        esac
    }
    detect_arch() {
        machine=$(uname -m)
        case "$machine" in
            x86_64|amd64) arch=amd64 ;;
            aarch64|arm64) arch=arm64 ;;
            armv6l) arch=armv6 ;;
            armv7l|armv8l) arch=armv7 ;;
            arm*) fail "无法选择 ARM 安装包（$machine），需要明确的小端 armv6l、armv7l、armv8l 或 arm64。" ;;
            lmips|lmips64) machine=${machine#l}le; detect_mips ;;
            mips|mipsel|mipsle|mipseb|mips64|mips64el|mips64le|mips64eb) detect_mips ;;
            *) fail "不支持的 Linux 架构 $machine。支持 amd64、arm64、ARMv6/v7 小端和 MIPS 32/64 位。" ;;
        esac
        case "$arch" in
            amd64|arm64) ;;
            *) probe_only=1
               [ -z "$engine_profile" ] || fail "Linux $arch 仅支持纯探针，请移除 --engine。" ;;
        esac
    }
    check_space() {
        # Leave 1 MiB for state, checksum and metadata. Check again after
        # staging because some versions of curl only enforce known lengths.
        usage=$(df -Pk "$install_dir") || fail '无法读取安装目录的可用空间。'
        available=$(printf '%s\n' "$usage" | awk 'NR == 2 {print $4}')
        case "$available" in ''|*[!0-9]*) fail '无法检查安装目录可用空间，请检查 df -Pk 和 awk。' ;; esac
        [ "$available" -gt "$1" ] || fail "安装目录空间不足，剩余 ${available} KiB，需要超过 $1 KiB。请清理空间后重试。"
        download_limit=134217728
        if [ "$available" -lt 132096 ]; then download_limit=$(((available - 1024) * 1024)); fi
    }
    prepare_activation() {
        update_service=0
        required=1024
        case "$service_manager:$arch" in
            container:amd64|container:arm64)
                # Older signed versions have no container supervisor entry point.
                if update_support=$(bounded 10 "$1" update-supervisor --container 2>/dev/null) && [ "$update_support" = container.update.v1 ]; then
                    update_service=1
                fi ;;
            systemd:amd64|systemd:arm64|openrc:amd64|openrc:arm64|procd:amd64|procd:arm64)
                if update_support=$(bounded 10 "$1" update-supervisor --supported 2>/dev/null) && [ "$update_support" = agent.update.v1 ]; then
                    update_service=1
                fi ;;
        esac
        if [ "$update_service" = 1 ]; then
            supervisor_size=$(wc -c < "$1")
            required=$((1024 + (supervisor_size + 1023) / 1024))
        fi
        if [ "${existing_service:-0}" = 1 ] && { [ "$update_service" = 1 ] ||
            [ "$existing_update_service" = 1 ] || [ "$migrate_logging_service" = 1 ]; }; then
            backup_service
        fi
        check_space "$required"
    }
    fetch_agent_asset() {
        asset="viorka-agent-${native_os:-linux}-$arch"
        base="$release_repo/download/$release_tag"
        check_space 1024
        download "$base/$asset" --max-filesize "$download_limit" --output "$staging/viorka-agent" || {
            case "$?" in 63|23) fail "下载 $asset 超过大小限制或写入失败，请检查安装目录空间与权限。" ;; esac
            fail "下载 Agent 失败：请确认 Release $release_tag 及 $asset 已发布（版本标签必须精确匹配），可直接重试。"
        }
        download "$base/$asset.sha256" --max-filesize 128 --output "$staging/viorka-agent.sha256" || fail '下载校验文件失败，可直接重试。'
    }
    verify_agent_asset() {
        checksum=$(cat "$staging/viorka-agent.sha256")
        [ "${#checksum}" -eq 64 ] || fail '安装包校验文件无效。'
        case "$checksum" in *[!a-fA-F0-9]*) fail '安装包校验文件无效。' ;; esac
        # GNU sha256sum escapes filenames containing backslashes and prefixes the
        # digest with a backslash. Hash stdin so path spelling cannot affect parsing.
        case "${native_os:-linux}" in
            darwin) actual=$(shasum -a 256 < "$staging/viorka-agent") ;;
            freebsd) actual=$(sha256 -q < "$staging/viorka-agent") ;;
            linux) actual=$(sha256sum < "$staging/viorka-agent") ;;
        esac
        actual=${actual%% *}
        checksum=$(printf '%s' "$checksum" | tr 'A-F' 'a-f')
        [ "$actual" = "$checksum" ] || fail '安装包 SHA-256 校验失败。'
        chmod 700 "$staging/viorka-agent"
        binary_version=$(read_agent_version "$staging/viorka-agent") || fail "无法执行下载的 ${native_os:-linux}/$arch Agent，请检查内核版本、CPU、ABI 和目录执行权限。"
        [ "$binary_version" = "$target_version" ] || fail '下载的 Agent 版本或平台与指定 Release 不符。'
    }
    uninstall_answer() {
        while :; do
            printf '%s ' "$1" >&3
            IFS= read -r answer <&3 || fail '终端输入中断，已取消卸载。'
            case "$answer" in
                '') answer=$2; return ;;
                y|Y|yes|YES) answer=y; return ;;
                n|N|no|NO) answer=n; return ;;
                *) printf '请输入 y 或 n，直接回车使用默认值。\n' >&3 ;;
            esac
        done
    }
    choose_uninstall() {
        selected_engines= config_action=keep interactive=0
        if [ "$agent_only" -eq 1 ]; then return 0; fi
        if [ "$full" -eq 1 ]; then
            config_action=purge
        elif { [ -t 0 ] || [ -t 1 ] || [ -t 2 ]; } && (exec 3<>/dev/tty) 2>/dev/null; then
            exec 3<>/dev/tty
            interactive=1
        else
            return 0
        fi
        case "$(uname -m)" in
            x86_64|amd64|aarch64|arm64) if is_dsm || running_procd; then probe_only=1; fi ;;
            *) probe_only=1 ;;
        esac
        engine_helper=
        if [ "$(id -u)" -eq 0 ] && [ "$probe_only" -eq 0 ] && [ -f "$install_dir/agent.json" ]; then
            for engine in sing-box realm xray; do
                dir=/var/lib/viorka-engines/$engine
                # A similarly named file or service is not evidence of ownership.
                if [ ! -e "$dir/state.json" ] && [ ! -L "$dir/state.json" ]; then continue; fi
                if [ -z "$engine_helper" ]; then
                    prepare_engine_uninstaller
                    if [ "$uninstall_mode" = protected ]; then
                        printf '  已保护    当前配置不允许卸载托管引擎。\n'
                        break
                    fi
                fi
                if [ "$interactive" -eq 1 ]; then
                    uninstall_answer "卸载 $engine 的托管程序与服务（如已卸载则处理残留配置）？[y/N]" n
                    [ "$answer" = y ] || continue
                fi
                selected_engines="${selected_engines:+$selected_engines }$engine"
            done
        fi
        if [ "$interactive" -eq 1 ]; then
            uninstall_answer '保留 Agent 配置、身份、状态及所选引擎的配置？[Y/n]' y
            [ "$answer" = y ] || config_action=purge
            exec 3>&-
        fi
    }
    lock_uninstall() {
        cd "$install_dir"
        mkdir .install-lock 2>/dev/null || fail '另一个安装或卸载正在进行；请确认无安装进程后再处理残留锁。'
        trap release_lock 0
        trap 'exit 1' 1 2 15
    }
    prepare_engine_uninstaller() {
        command -v timeout >/dev/null || fail '卸载引擎需要 timeout。'
        check_timeout
        engine_helper="$install_dir/viorka-agent"
        uninstall_mode=protected
        if [ "$HOME" = /root ] && [ -x "$engine_helper" ]; then
            mode_status=0
            uninstall_mode=$(bounded 10 "$engine_helper" uninstall-engine --mode </dev/null) || mode_status=$?
            case "$mode_status:$uninstall_mode" in
                0:managed|0:protected) return ;;
                2:) ;; # Legacy command without the configuration check.
                *) fail '无法核实引擎卸载权限，已停止卸载。' ;;
            esac
        fi
        if [ "$interactive" -eq 1 ]; then
            uninstall_answer '需要下载并校验新版助手才能核实引擎卸载权限，继续检查？[y/N]' n
            if [ "$answer" != y ]; then uninstall_mode=protected; return; fi
        fi
        # Older (or previously removed) Agents need the verified release helper.
        for tool in curl sha256sum mktemp; do
            command -v "$tool" >/dev/null || fail "下载卸载程序需要 $tool。"
        done
        detect_arch
        [ "$probe_only" -eq 0 ] || fail '此环境仅支持纯探针，不能卸载引擎。'
        resolve_release
        staging=$(mktemp -d "$install_dir/.uninstall-XXXXXX")
        uninstall_staging=$staging
        target_version="viorka-agent ${release_tag#v} (linux/$arch)"
        fetch_agent_asset
        verify_agent_asset
        engine_helper="$staging/viorka-agent"
        uninstall_mode=$(bounded 10 "$engine_helper" uninstall-engine --mode </dev/null) || fail '助手无法核实引擎卸载权限，已停止卸载。'
        case "$uninstall_mode" in managed|protected) ;; *) fail '助手未返回有效的引擎卸载权限。' ;; esac
    }
    uninstall_agent() {
        [ "$(uname -s)" = Linux ] || fail '卸载脚本仅支持 Linux。'
        case "${HOME:-}" in /*) ;; *) fail 'HOME 必须为绝对路径。' ;; esac
        plain_text "$HOME"
        for tool in stat readlink cmp; do
            command -v "$tool" >/dev/null || fail "卸载需要 $tool。"
        done
        # Reject symlinked ancestors as well as the individual deletion targets.
        [ "$(cd "$HOME" && pwd -P)" = "$HOME" ] || fail 'HOME 必须是无符号链接的规范路径。'
        install_dir="$HOME/.viorka-agent"
        for path in "$HOME" "$install_dir" "$install_dir/viorka-agent" "$install_dir/viorka-agent.previous"; do
            [ ! -L "$path" ] || fail '卸载路径不能包含符号链接。'
            if [ -e "$path" ]; then
                case "$path" in
                    "$HOME"|"$install_dir") [ -d "$path" ] || fail '安装路径不是目录。' ;;
                    *) [ -f "$path" ] || fail 'Agent 程序不是普通文件。' ;;
                esac
                [ "$(stat -c %u "$path")" = "$(id -u)" ] || fail '卸载路径必须归当前用户所有。'
                mode=$(stat -c %a "$path")
                case "$mode" in *[2367][0-7]|*[0-7][2367]) fail '卸载路径不能允许组或其他用户写入。' ;; esac
            fi
        done
        # Without a local configuration, a repeated purge must leave host engines alone.
        if [ -d "$install_dir" ]; then
            lock_uninstall
        fi
        heading "Viorka Agent 卸载"
        printf '  安装目录  %s\n' "$install_dir"
        choose_uninstall
        total=1
        [ "$foreground" -eq 1 ] || total=3
        [ -d /proc ] && readlink /proc/self/exe >/dev/null || fail '无法检查 /proc 中的 Agent 进程，停止卸载。'
        if [ "$foreground" -eq 0 ]; then
            service_preflight
            # Privileged service removal is limited to trusted parent directories.
            path=$(dirname "$service_file")
            if [ "$service_manager" = container ] && [ ! -d "$path" ]; then path=/root; fi
            if [ "$service_manager" = dsm ] && [ ! -d "$path" ]; then path=/usr/local/etc; fi
            while [ "$path" != / ]; do
                [ "$(cd "$path" && pwd -P)" = "$path" ] || fail '服务目录包含符号链接。'
                [ "$(stat -c %u "$path")" = 0 ] || fail '服务目录必须归 root 所有。'
                mode=$(stat -c %a "$path")
                case "$mode" in *[2367][0-7]|*[0-7][2367]) fail '服务目录权限不安全。' ;; esac
                path=$(dirname "$path")
            done
            heading 执行步骤
            begin_step "停止 $service_manager 服务"
            if [ "$existing_service" -eq 1 ]; then
                if [ "$service_manager" = systemd ]; then
                    timeout 45 systemctl stop viorka-agent.service || fail '停止 Agent 服务失败，保留服务文件和程序。'
                    active_state=$(timeout 15 systemctl show viorka-agent.service -p ActiveState --value) || fail '无法确认 Agent 已停止，保留服务文件和程序。'
                    case "$active_state" in inactive|failed) ;; *) fail 'Agent 服务尚未停止，保留服务文件和程序。' ;; esac
                    timeout 30 systemctl disable viorka-agent.service || fail '取消 Agent 开机自启失败，保留服务文件和程序。'
                elif [ "$service_manager" = container ]; then
                    container_service stop || fail '停止容器 Agent 失败，保留服务文件和程序。'
                elif [ "$service_manager" = dsm ]; then
                    stop_dsm || fail '无法确认 DSM Agent 已停止，保留服务文件和程序。'
                elif [ "$service_manager" = procd ]; then
                    stop_procd || fail '无法确认 procd Agent 已停止，保留服务文件和程序。'
                    procd_links existing && procd_control disable && procd_links absent ||
                        fail '无法确认 procd Agent 开机自启已取消，保留服务文件和程序。'
                else
                    timeout 45 rc-service viorka-agent stop || fail '停止 Agent 服务失败，保留服务文件和程序。'
                    status_code=0
                    timeout 15 rc-service viorka-agent status || status_code=$?
                    [ "$status_code" -eq 3 ] || fail '无法确认 OpenRC Agent 已停止，保留服务文件和程序。'
                    for link in /etc/runlevels/*/viorka-agent; do
                        if [ -e "$link" ] || [ -L "$link" ]; then
                            # -a also visits runlevels without this service and can
                            # return failure even after removing existing links.
                            runlevel=${link%/viorka-agent}
                            runlevel=${runlevel##*/}
                            timeout 30 rc-update del viorka-agent "$runlevel" || fail '取消 Agent 开机自启失败，保留服务文件和程序。'
                        fi
                    done
                fi
            fi
            if [ "$service_manager" = openrc ]; then
                for link in /etc/runlevels/*/viorka-agent; do
                    [ ! -e "$link" ] && [ ! -L "$link" ] || fail '仍有 Agent 开机自启链接，保留文件并停止卸载。'
                done
            fi
            if [ "$existing_service" -eq 1 ]; then
                end_step
            else
                end_step "跳过（无服务文件）"
            fi
        elif [ "$HOME" = /root ]; then
            for path in /etc/systemd/system/viorka-agent.service /etc/init.d/viorka-agent /etc/conf.d/viorka-agent /root/.viorka-agent/.container-service /usr/local/etc/rc.d/viorka-agent.sh; do
                [ ! -e "$path" ] && [ ! -L "$path" ] || fail '检测到后台 Agent 服务，请使用 uninstall（不加 --foreground）。'
            done
        fi
        for proc in /proc/[0-9]*/exe; do
            executable=$(readlink "$proc" 2>/dev/null || :)
            case "$executable" in
                "$install_dir/viorka-agent"|"$install_dir/viorka-agent (deleted)"|"$install_dir/viorka-agent.previous"|"$install_dir/viorka-agent.previous (deleted)"|"$install_dir/viorka-agent-supervisor"|"$install_dir/viorka-agent-supervisor (deleted)")
                    fail '仍有 Agent 进程运行，请通过原终端或 supervisor 停止后重试；未删除程序。' ;;
            esac
        done
        for engine in $selected_engines; do
            timeout -k 5 130 "$engine_helper" uninstall-engine "$engine" "$config_action" </dev/null || fail "$engine 卸载失败，已停止后续清理。"
            printf '  已处理托管引擎  %s\n' "$engine"
        done
        if [ "$config_action" = purge ]; then
            [ ! -L "$install_dir/state" ] && [ ! -L "$install_dir/state/agent.lock" ] || fail '状态目录或锁不能为符号链接。'
            if [ -e "$install_dir/state" ]; then
                [ -d "$install_dir/state" ] && [ "$(stat -c %u "$install_dir/state")" = "$(id -u)" ] || fail '状态目录类型或归属不符。'
                case "$(stat -c %a "$install_dir/state")" in *00) ;; *) fail '状态目录权限不安全。' ;; esac
                [ ! -e "$install_dir/state/agent.lock" ] || [ -f "$install_dir/state/agent.lock" ] || fail '状态锁类型不安全。'
                exec 9>>"$install_dir/state/agent.lock"
                flock -n 9 || fail '无法锁定 Agent 状态，请确认 Agent 已停止并安装 flock。'
            fi
        fi
        if [ "$foreground" -eq 0 ]; then
            if [ "$service_manager" = systemd ]; then
                begin_step "移除服务文件并重载 systemd"
            else
                begin_step "移除 $service_manager 服务文件"
            fi
            if [ "$existing_service" -eq 1 ]; then
                if [ "$service_manager" = dsm ]; then
                    [ ! -L "$service_file" ] && render_service | cmp -s - "$service_file" || fail 'DSM 启动脚本已变化，拒绝移除。'
                fi
                rm "$service_file" || fail '删除 Agent 服务文件失败，程序已保留。'
            fi
            if [ "$service_manager" = systemd ]; then
                timeout 30 systemctl daemon-reload || fail '刷新 systemd 失败；服务文件可能已移除，程序已保留，请重试卸载。'
            fi
            if [ "$existing_service" -eq 0 ] && { [ "$service_manager" = openrc ] || [ "$service_manager" = procd ] || [ "$service_manager" = dsm ]; }; then
                end_step "跳过（无服务文件）"
            else
                end_step
            fi
        else
            heading 执行步骤
        fi
        begin_step "移除 Agent 程序文件"
        if [ "$config_action" = purge ]; then
            rm -f "$install_dir/agent.json" || fail '删除 Agent 配置失败。'
            rm -rf "$install_dir/state" || fail '删除 Agent 状态失败。'
        fi
        rm -f "$install_dir/viorka-agent" "$install_dir/viorka-agent.previous" "$install_dir/viorka-agent-supervisor" "$install_dir/.agent-service-sha256" "$install_dir/.agent-next" "$install_dir/.agent-next.partial" "$install_dir/.agent-ready" "$install_dir/.agent-update.json" "$install_dir/.agent-update-history.json" "$install_dir/.supervisor-lock" || fail '删除 Agent 程序失败，请检查权限后重试。'
        end_step
        heading "Agent 卸载完成（可重复执行）"
        if [ "$config_action" = keep ]; then
            printf '  已保留    Agent 配置、身份和状态（%s）\n' "$install_dir"
        else
            printf '  已清理    Agent 配置、身份和状态；其他备份请自行检查。\n'
        fi
        printf '  后续提醒  如需移除节点记录，请在 Panel 面板单独操作。\n'
    }
    print_openrc_log_commands() {
        if [ "$(/root/.viorka-agent/viorka-agent version --openrc-syslog 2>/dev/null || :)" = openrc.syslog.v1 ]; then
            printf '  syslog 不可用时的日志：tail -n 100 /root/.viorka-agent/openrc-fallback.log（上限 256 KiB）。\n'
        fi
        if [ ! -S /dev/log ]; then
            if [ -e /dev/log ] || [ -L /dev/log ]; then
                printf '  /dev/log 已被占用，请先检查文件类型、符号链接目标和 syslog 配置。\n'
                return
            fi
            printf '  系统日志缺少 /dev/log 套接字。\n'
            if [ -x /etc/init.d/syslog ]; then
                printf '  启用系统日志：rc-service syslog start\n'
                printf '  启用后按 syslog 配置查看新日志。\n'
            elif [ -f /etc/alpine-release ] && command -v busybox >/dev/null &&
                busybox --list 2>/dev/null | grep -qx syslogd; then
                printf '  可临时启动 BusyBox syslog，再查看新日志：\n'
                printf '    busybox syslogd -O /var/log/messages\n'
                printf "    tail -F /var/log/messages | grep 'viorka-agent'\n"
            else
                printf '  请启用系统 syslog 服务，然后按其配置查看新日志。\n'
            fi
            return
        fi
        readable_log_file=0
        if [ -f /var/log/messages ] && [ -r /var/log/messages ]; then
            readable_log_file=1
            printf "  文件最近日志：grep 'viorka-agent' /var/log/messages | tail -n 100\n"
            printf "  跟踪日志文件：tail -f /var/log/messages | grep 'viorka-agent'\n"
        fi
        if command -v logread >/dev/null && timeout -k 1 2 logread </dev/null >/dev/null 2>&1; then
            printf "  缓冲区最近日志：logread | grep 'viorka-agent' | tail -n 100\n"
            printf "  跟踪日志缓冲区：logread -f | grep 'viorka-agent'\n"
        elif [ "$readable_log_file" -eq 0 ]; then
            printf '  未发现可读的默认日志文件或内存缓冲区，请检查 syslog 配置中的实际日志去向。\n'
        fi
    }
    print_commands() {
        if [ -n "${service_result:-}" ]; then printf '  服务状态  %s\n' "$service_result"; fi
        printf '  面板确认  请查看面板在线状态，或核对本次启动后的握手日志 Panel connected; session established。\n'
        printf '\n%s常用命令（请使用本次安装用户执行）%s\n' "$cyan" "$reset"
        case "${service_manager:-foreground}" in
            systemd)
                if [ "$command_detail" = full ]; then
                    printf '  启动：systemctl start viorka-agent\n'
                    printf '  停止：systemctl stop viorka-agent\n'
                    printf '  重启：systemctl restart viorka-agent\n'
                fi
                printf '  状态：systemctl status viorka-agent\n'
                printf '  最近日志：journalctl -u viorka-agent -n 100 --no-pager\n'
                printf '  实时日志：journalctl -u viorka-agent -f\n'
                ;;
            openrc)
                printf '  状态：rc-service viorka-agent status\n'
                if [ "$command_detail" = full ]; then
                    printf '  启动：rc-service viorka-agent start\n'
                    printf '  停止：rc-service viorka-agent stop\n'
                    printf '  重启：rc-service viorka-agent restart\n'
                fi
                print_openrc_log_commands
                ;;
            procd)
                printf '  状态：/etc/init.d/viorka-agent status\n'
                if [ "$command_detail" = full ]; then
                    printf '  启动：/etc/init.d/viorka-agent start\n'
                    printf '  停止：/etc/init.d/viorka-agent stop\n'
                    printf '  重启：/etc/init.d/viorka-agent restart\n'
                fi
                printf "  最近日志：logread | grep 'viorka-agent' | tail -n 100\n"
                printf "  实时日志：logread -f | grep 'viorka-agent'\n"
                if [ "$update_service" = 1 ]; then
                    printf '  procd 纯探针已配置签名更新，请在面板「Agent 健康」中确认自更新能力。\n'
                else
                    printf '  procd 纯探针未配置签名更新，请使用安装器升级。\n'
                fi
                ;;
            dsm)
                printf '  状态：%s status\n' "$service_file"
                if [ "$command_detail" = full ]; then
                    printf '  启动：%s start\n  停止：%s stop\n  重启：%s restart\n' "$service_file" "$service_file" "$service_file"
                fi
                printf "  最近日志：grep 'viorka-agent' /var/log/messages | tail -n 100\n"
                printf '  DSM 仅运行探针，不支持 Panel 自更新。\n'
                ;;
            container)
                if [ "$update_service" = 1 ]; then
                    printf '  已配置容器签名更新，请在面板「Agent 健康」中确认自更新能力。\n'
                fi
                printf '  状态：/root/.viorka-agent/viorka-agent container-service status\n'
                printf '  启动：/root/.viorka-agent/viorka-agent container-service start\n'
                printf '  停止：/root/.viorka-agent/viorka-agent container-service stop\n'
                printf '  重启：/root/.viorka-agent/viorka-agent container-service restart\n'
                printf '  实时日志：tail -f /root/.viorka-agent/container.log\n'
                printf '  容器重启后需重新启动 Agent 和所需引擎。\n'
                ;;
            foreground)
                if [ "$command_detail" = brief ]; then
                    printf '  日志：查看原终端或外部 supervisor 的日志。\n'
                    return
                fi
                printf '  启动："$HOME/.viorka-agent/viorka-agent" run --config "$HOME/.viorka-agent/agent.json"\n'
                printf '  停止：在运行 Agent 的终端按 Ctrl+C；若由外部 supervisor 管理，请使用其停止命令。\n'
                printf '  重启：停止后重新执行启动命令；若由外部 supervisor 管理，请使用其重启命令。\n'
                printf '  运行日志：直接显示在运行 Agent 的终端；外部 supervisor 的日志请按其配置查看。\n'
                ;;
        esac
        [ "$command_detail" = full ] || return 0
        printf '\n更新 Agent（保留配置和身份，无需注册令牌）：\n'
        installer_url=$(github_url https://raw.githubusercontent.com/vioira/viorka-agent/main/install.sh)
        printf "  curl -fsSL --proto '=https' --proto-redir '=https' '%s' | sh -s -- install" "$installer_url"
        [ -z "$github_proxy" ] || printf " --github-proxy='%s'" "$github_proxy"
        [ "$foreground" -eq 0 ] || printf ' --foreground'
        printf '\n  默认更新至最新正式版；指定版本可在命令末尾追加 --version=vX.Y.Z。\n'
        if [ "$foreground" -eq 0 ]; then
            printf '  更新成功后自动重启 Agent 服务。\n'
        else
            printf '  已运行的前台进程需自行重启才能使用新版。\n'
        fi
        printf '\n仅卸载 Agent（保留配置、身份、状态和代理服务）：\n'
        printf "  curl -fsSL --proto '=https' --proto-redir '=https' '%s' | sh -s -- uninstall --agent-only" "$installer_url"
        [ "$foreground" -eq 0 ] || printf ' --foreground'
        printf '\n'
    }
    # Only a newly generated configuration tells us the engine scope without
    # having to parse an existing agent.json in the shell. Never change a
    # container host's kernel or turn a probe/update into a privileged setup.
    prepare_relay_conntrack() {
        [ "$config_path" != agent.json ] && [ "$probe_only" = 0 ] && [ "$skip_conntrack" = 0 ] || return 0
        case "$engine_profile" in ''|realm) ;; *) return 0 ;; esac
        case "$service_manager" in systemd|openrc) ;; *) return 0 ;; esac
        if [ "$in_container" = 1 ] || [ -e /run/systemd/container ] ||
            [ "$(readlink /proc/self/ns/pid 2>/dev/null)" != 'pid:[4026531836]' ]; then
            printf '  未确认处于宿主机，跳过 nf_conntrack 配置。独享中转需要宿主机提供连接跟踪。\n' >&2
            return 0
        fi
        counter=/proc/sys/net/netfilter/nf_conntrack_count
        if [ ! -e "$counter" ]; then
            loader=/sbin/modprobe
            [ -x "$loader" ] || loader=/usr/sbin/modprobe
            if [ ! -x "$loader" ]; then
                conntrack_error='未找到可执行的 modprobe，请检查宿主机的模块加载工具。'
            elif ! bounded 10 "$loader" -b nf_conntrack </dev/null; then
                conntrack_error='modprobe 加载失败，请检查内核模块和加载权限。'
            elif [ ! -e "$counter" ]; then
                conntrack_error='加载后仍未发现 nf_conntrack_count，请检查模块禁用策略和内核支持。'
            else
                printf '  已加载 nf_conntrack。\n'
                persist_conntrack=1
                return 0
            fi
            printf '  无法启用 nf_conntrack，独享中转准入不可用。%s修复后请重启 Agent。\n' "$conntrack_error" >&2
        elif grep -q '^nf_conntrack ' /proc/modules 2>/dev/null; then
            # A previously loaded module may not survive reboot. Built-in
            # conntrack has the same procfs interface but no module entry.
            persist_conntrack=1
        fi
    }
    persist_relay_conntrack() {
        modules_dir=/etc/modules-load.d
        modules_file=$modules_dir/viorka-conntrack.conf
        if [ ! -e "$modules_dir" ] && [ ! -L "$modules_dir" ]; then
            mkdir -m 755 "$modules_dir" || return 1
        fi
        for entry in "$modules_dir" "$modules_file"; do
            [ ! -L "$entry" ] || return 1
            [ -e "$entry" ] || continue
            [ "$(stat -c %u "$entry")" = 0 ] || return 1
            permissions=$(stat -c %a "$entry") || return 1
            case "$permissions" in *[2367][0-7]|*[0-7][2367]) return 1 ;; esac
        done
        [ -d "$modules_dir" ] || return 1
        if [ ! -e "$modules_file" ]; then
            (umask 022; set -C; echo nf_conntrack > "$modules_file") || return 1
        fi
        [ -f "$modules_file" ] && grep -Eq '^[[:space:]]*nf_conntrack[[:space:]]*$' "$modules_file"
    }
    install_service() {
        if [ "${existing_service:-0}" -eq 1 ]; then
            begin_step "配置并重启 $service_manager 服务"
        else
            begin_step "配置并启动 $service_manager 服务"
        fi
        check_service_binary ./viorka-agent
        if [ "$service_manager" = dsm ]; then
            if [ "$existing_service" -eq 1 ]; then
                restart_service || fail 'DSM Agent 重启或状态检查失败，请检查系统日志。'
                service_result='已重启，状态检查通过 (DSM)'
            else
                (set -C; render_service > "$service_file") || fail '创建 DSM 启动脚本失败，身份已保留。'
                chmod 755 "$service_file"
                if ! start_dsm; then
                    if ! stop_dsm || ! rm "$service_file"; then
                        printf '请手动检查 DSM 服务脚本 %s 和运行状态。\n' "$service_file" >&2
                    fi
                    fail 'DSM Agent 启动失败；身份已保留，请检查系统日志，勿重新注册。'
                fi
                service_result='已启动并设为开机自启 (DSM rc.d)'
            fi
            end_step
            return
        fi
        # The old instance and service file must still match when we stop it.
        if [ "$service_manager" = procd ] && [ "$existing_service" -eq 1 ]; then
            stop_procd || fail '无法确认 procd Agent 已停止，请检查 ubus。'
        fi
        if [ -n "$service_backup" ]; then
            if [ -L "$service_file" ] || ! cmp -s "$service_backup/unit" "$service_file"; then
                recover_service=0
                fail 'Agent 服务模板在安装期间发生变化。'
            fi
            service_touched=1
        fi
        if [ "$update_service" = 1 ]; then
            helper_tmp=$(mktemp ./supervisor-XXXXXX)
            if ! cp ./viorka-agent "$helper_tmp" || ! chmod 700 "$helper_tmp" || ! mv -f "$helper_tmp" ./viorka-agent-supervisor; then
                rm -f "$helper_tmp"
                fail '写入更新监管程序失败。'
            fi
            digest_tmp=$(mktemp ./.service-digest-XXXXXX)
            if ! render_update_service > "$digest_tmp" || ! digest=$(sha256sum < "$digest_tmp") ||
                ! printf '%s\n' "${digest%% *}" > "$digest_tmp" || ! mv -f "$digest_tmp" .agent-service-sha256; then
                rm -f "$digest_tmp"
                fail '写入更新服务校验文件失败。'
            fi
        elif { [ "$service_manager" = procd ] || [ "$service_manager" = container ]; } && [ "$existing_update_service" = 1 ]; then
            # Explicit downgrade to a legacy binary. The rollback directory
            # still owns the original files until the new service has started.
            rm -f viorka-agent-supervisor .agent-service-sha256 || fail '移除旧监管程序失败。'
        fi
        if [ "${existing_service:-0}" = 1 ] && { [ "${existing_update_service:-0}" != "$update_service" ] || [ "${migrate_logging_service:-0}" = 1 ]; }; then
            tmp_service=$(mktemp "$service_file.XXXXXX")
            mode=644
            if [ "$service_manager" != systemd ]; then mode=755; fi
            if [ "$service_manager" = container ]; then mode=600; fi
            render_install_service > "$tmp_service" && chmod "$mode" "$tmp_service" && mv -f "$tmp_service" "$service_file" || fail '更新 Agent 服务模板失败。'
        fi
        if [ "$service_manager" = container ]; then
            if [ "$existing_service" -eq 1 ]; then
                restart_service || container_start_failed 重启
            else
                (set -C; render_install_service > "$service_file") || fail '创建容器服务标记失败。'
                container_service start || container_start_failed 启动
            fi
            service_result="已在当前容器后台运行"
            end_step
            return
        fi
        if [ "$service_manager" = procd ]; then
            if [ "$existing_service" -eq 0 ]; then
                (set -C; render_install_service > "$service_file") || fail '创建 procd 服务失败，身份已保留。'
                chmod 755 "$service_file"
            fi
            procd_links existing && procd_control enable && procd_control enabled && procd_links enabled ||
                fail '无法确认 procd Agent 开机自启，请检查 /etc/rc.d。'
            start_procd || fail 'procd Agent 启动或状态检查失败，身份已保留，请检查 logread。'
            if [ "$existing_service" -eq 1 ]; then
                service_result='已重启，状态检查通过 (procd)'
            else
                service_result='已启动并设为开机自启 (procd)'
            fi
            end_step
            return
        fi
        if [ "${existing_service:-0}" -eq 1 ]; then
            if [ "$service_manager" = systemd ]; then
                timeout 30 systemctl daemon-reload && timeout 30 systemctl enable viorka-agent.service || fail '设置 Agent 服务失败。'
            else
                timeout 30 rc-update add viorka-agent default || fail '设置 Agent 服务失败。'
            fi
            restart_service || fail 'Agent 服务重启或状态检查失败。'
            service_result="已重启，状态检查通过 ($service_manager)"
            end_step
            return
        fi
        # Do not clobber existing files, including dangling symlinks, on retries.
        if [ "$service_manager" = systemd ]; then
            (set -C; render_install_service > "$service_file") || fail '创建 systemd 服务失败，身份已保留。'
            chmod 644 "$service_file"
            timeout 30 systemctl daemon-reload && timeout 45 systemctl enable --now viorka-agent.service &&
                timeout 15 systemctl is-active --quiet viorka-agent.service || fail '服务启动失败；身份已保留，请运行 journalctl -u viorka-agent 检查，勿重新注册。'
        else
            (set -C; render_install_service > "$service_file") || fail '创建 OpenRC 服务失败，身份已保留。'
            chmod 755 "$service_file"
            timeout 30 rc-update add viorka-agent default && timeout 45 rc-service viorka-agent start &&
                timeout 15 rc-service viorka-agent status || fail '服务启动失败；身份已保留，请检查 rc-service viorka-agent status 和系统日志，勿重新注册。'
        fi
        service_result="已启动并设为开机自启 ($service_manager)"
        end_step
    }
    native_probe() {
        heading "Viorka Agent 纯探针服务"
        [ "$(id -u)" = 0 ] || fail '安装系统探针服务需要 root。'
        [ -z "$engine_profile" ] && [ "$foreground" -eq 0 ] && [ "$full" -eq 0 ] ||
            fail '此平台仅支持纯探针系统服务，不接受 --engine、--foreground 或 --full。'
        if [ "$action" = uninstall ]; then
            [ ! -L /var/db/viorka-agent ] && [ ! -L /var/db/viorka-agent/viorka-agent ] &&
                [ "$(stat -f '%u:%Lp' /var/db/viorka-agent)" = 0:700 ] &&
                [ "$(stat -f '%u:%Lp:%l' /var/db/viorka-agent/viorka-agent)" = 0:700:1 ] ||
                fail '未找到受保护的 Agent 安装。'
            /var/db/viorka-agent/viorka-agent probe-install --uninstall
            return
        fi
        [ "$action" = install ] || fail '请使用 install 安装或恢复探针服务。'
        case "$(uname -m)" in
            amd64|x86_64) arch=amd64 ;;
            arm64|aarch64) arch=arm64 ;;
            *) fail '仅支持 amd64 和 arm64。' ;;
        esac
        case "$native_os" in
            darwin)
                if [ "$(sysctl -n hw.optional.arm64 2>/dev/null || :)" = 1 ]; then arch=arm64; fi
                command -v shasum >/dev/null && command -v perl >/dev/null || fail '需要 shasum 和 perl。'
                timeout_mode=perl ;;
            freebsd) command -v sha256 >/dev/null || fail '需要 sha256。'; check_timeout ;;
        esac
        [ "$token_supplied" -eq 0 ] || [ "$token_stdin" -eq 1 ] || fail '注册令牌仅接受 --token-stdin。'
        install_dir=/tmp
        staging=$(mktemp -d /tmp/viorka-probe.XXXXXXXX)
        tty_state=
        trap 'if [ -n "$tty_state" ]; then stty "$tty_state" <&3; fi; rm -rf "$staging"' 0
        trap 'exit 1' 1 2 15
        resolve_release
        target_version="viorka-agent ${release_tag#v} ($native_os/$arch)"
        fetch_agent_asset
        verify_agent_asset
        set -- probe-install
        if [ -n "$panel_url" ]; then set -- "$@" "--url=$panel_url"; fi
        if [ -n "$ca_file" ]; then set -- "$@" "--ca-file=$ca_file"; fi
        if [ -n "$reenroll_node" ]; then set -- "$@" "--reenroll-node=$reenroll_node"; fi
        if [ "$registration" -eq 1 ]; then set -- "$@" --registration; fi
        registration_status=
        if [ "$token_supplied" -eq 0 ] && [ -n "$panel_url" ]; then
            registration_status=needs-registration
            if [ -z "$reenroll_node" ] && [ "$registration" -eq 0 ]; then
                registration_status=$(bounded 10 "$staging/viorka-agent" probe-install --registration-status </dev/null) ||
                    fail '无法核实本地注册状态，请检查身份文件与权限。'
                case "$registration_status" in registered|needs-registration) ;; *) fail '无法识别本地注册状态。' ;; esac
            fi
        fi
        if [ "$registration_status" = needs-registration ]; then
            exec 3<>/dev/tty
            tty_state=$(stty -g <&3)
            stty -echo <&3
            printf '粘贴注册令牌后按 Enter（输入已隐藏）：' >&3
            IFS= read -r enrollment_token <&3
            stty "$tty_state" <&3
            tty_state=
            printf '\n' >&3
            validate_token
            token_supplied=1
        fi
        if [ "$token_supplied" -eq 1 ]; then
            printf '%s\n' "$enrollment_token" | "$staging/viorka-agent" "$@" --token-stdin
        else
            "$staging/viorka-agent" "$@" </dev/null
        fi
        if [ "$native_os" = darwin ]; then
            printf '%s\n' 'launchctl print system/com.vioira.viorka-agent'
        else
            printf '%s\n' 'service viorka_agent status'
        fi
        printf '%s\n' 'tail -n 100 /var/db/viorka-agent/agent.log'
    }
    current_display= service_result= service_manager=
    command_detail=full
    url_given=0 ca_given=0
    action=${1:-}
    case "$action" in install|service|uninstall) ;; *) fail '用法：sh install.sh install --url=https://panel.example.com [--probe-only | --engine=realm|sing-box|xray] [--skip-conntrack] [--version=vX.Y.Z] [--github-proxy=https://proxy.example.com] [--ca-file=/path/ca.pem] [--foreground] [--reenroll-node=ID] [--registration] [--token-stdin]；已有安装转后台：sh install.sh service；卸载：sh install.sh uninstall [--foreground] [--agent-only | --full]' ;; esac
    shift
    panel_url= release_tag= github_proxy= ca_file= engine_profile= probe_only=0 enrollment_token= token_supplied=0 foreground=0 reenroll_node= registration=0 token_stdin=0 full=0 agent_only=0
    skip_conntrack=0 persist_conntrack=0
    for arg do
        plain_text "$arg"
        if [ "$action" = uninstall ]; then
            case "$arg" in --foreground|--agent-only|--full) ;; *) fail 'uninstall 仅接受 --foreground、--agent-only 和 --full。' ;; esac
        fi
        case "$arg" in
            --agent-only) [ "$action" = uninstall ] || fail '--agent-only 仅用于 uninstall。'; agent_only=1 ;;
            --full) [ "$action" = uninstall ] || fail '--full 仅用于 uninstall。'; full=1 ;;
            --registration) registration=1 ;;
            --token-stdin) token_stdin=1 ;;
            --foreground) foreground=1 ;;
            --reenroll-node=*) reenroll_node=${arg#*=} ;;
            --url=*|-url=*) panel_url=${arg#*=}; url_given=1 ;;
            --version=*)
                release_tag=${arg#*=}
                [ -n "$release_tag" ] || fail '请为 --version 提供 v 开头的 SemVer。' ;;
            --github-proxy=*)
                [ "$action" = install ] || fail 'service 不接受安装参数。'
                [ -z "$github_proxy" ] || fail '请勿重复指定 --github-proxy。'
                github_proxy=${arg#*=}
                printf '%s\n' "$github_proxy" | grep -Eq '^https://([A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?|\[[0-9A-Fa-f:]+\])(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$' ||
                    fail '--github-proxy 需要 HTTPS 前缀，可带端口和路径，不含凭证、查询或片段。'
                while [ "${github_proxy%/}" != "$github_proxy" ]; do github_proxy=${github_proxy%/}; done ;;
            --ca-file=*) ca_file=${arg#*=}; ca_given=1 ;;
            --skip-conntrack)
                [ "$action" = install ] || fail '--skip-conntrack 仅用于 install。'
                skip_conntrack=1 ;;
            --probe-only)
                [ "$action" = install ] && [ "$probe_only" -eq 0 ] || fail '--probe-only 只接受一次安装参数。'
                probe_only=1 ;;
            --engine=*)
                [ "$action" = install ] && [ -z "$engine_profile" ] || fail '--engine 只接受一次安装参数。'
                engine_profile=${arg#*=}
                case "$engine_profile" in realm|sing-box|xray) ;; *) fail '--engine 需要 realm、sing-box 或 xray。' ;; esac ;;
            --token=*)
                [ "$token_supplied" -eq 0 ] || fail '请勿重复指定 --token。'
                enrollment_token=${arg#*=}
                token_supplied=1 ;;
            *) fail '不支持的参数。仅支持 --url、--token、--version、--github-proxy、--ca-file、--engine、--probe-only、--skip-conntrack、--foreground、--reenroll-node、--registration、--token-stdin。' ;;
        esac
    done
    unset arg
    set --
    [ "$agent_only" -eq 0 ] || [ "$full" -eq 0 ] || fail '--agent-only 与 --full 不能同时使用。'
    [ "$probe_only" -eq 0 ] || [ -z "$engine_profile" ] || fail '--probe-only 与 --engine 不能同时使用。'
    native_os=
    case "$(uname -s)" in
        Darwin) native_os=darwin ;;
        FreeBSD) native_os=freebsd ;;
    esac
    if [ -n "$native_os" ] && [ "$action" != install ]; then native_probe; return; fi
    if [ "$action" = uninstall ]; then
        uninstall_agent
        return
    fi
    if [ "$action" = service ]; then
        [ -z "$panel_url$release_tag$ca_file$enrollment_token$reenroll_node" ] && [ "$token_supplied" -eq 0 ] && [ "$foreground" -eq 0 ] && [ "$registration" -eq 0 ] && [ "$token_stdin" -eq 0 ] || fail 'service 不接受安装参数。'
        heading "Viorka Agent 后台服务配置"
        service_preflight
        detect_arch
        cd /root/.viorka-agent
        install_dir=$(pwd -P)
        mkdir .install-lock 2>/dev/null || fail '另一个安装或卸载正在进行，请稍后重试。'
        trap release_lock 0
        trap 'exit 1' 1 2 15
        for path in viorka-agent agent.json state state/identity.json; do
            [ -e "$path" ] && [ ! -L "$path" ] || fail '已有安装不完整或包含符号链接。'
            [ "$(stat -c %u "$path")" = 0 ] || fail '已有安装必须归 root 所有。'
            mode=$(stat -c %a "$path")
            case "$mode" in *[2367][0-7]|*[0-7][2367]) fail '已有安装不能允许组或其他用户写入。' ;; esac
        done
        if grep -Eq '"node_id"[[:space:]]*:[[:space:]]*""' state/identity.json; then
            fail '注册尚未完成，请先使用原配置和密钥完成 register，再安装服务。'
        fi
        if { [ "$service_manager" = procd ] || [ "$service_manager" = dsm ]; } && agent_running /root/.viorka-agent; then
            fail "请先停止前台 Agent 或外部 supervisor 后再创建 $service_manager 服务。"
        fi
        total=2
        heading 执行步骤
        begin_step "校验 Agent 配置"
        check_install_config ./viorka-agent agent.json
        prepare_activation ./viorka-agent
        end_step
        install_service
        heading "后台服务配置完成"
        print_commands
        return
    fi
    if [ "$registration" -eq 1 ]; then
        [ -z "$reenroll_node" ] || fail '批量注册不能用于原节点换钥。'
        [ -n "$panel_url" ] || fail '批量注册需要 --url=https://面板地址。'
        [ "$token_supplied" -eq 0 ] || fail '批量注册请通过交互输入或 --token-stdin 提供令牌，不要放入命令参数。'
    fi
    # Reject an impossible engine request before reading a token or registering.
    if [ -z "$native_os" ]; then
        [ "$(uname -s)" = Linux ] || fail '仅支持 Linux、FreeBSD 和 macOS。Windows 请使用 install.ps1。'
        detect_arch
        detect_manager
        if [ "$detected_manager" = dsm ] && [ "$foreground" -eq 1 ] && [ "${HOME:-}" = /root ] &&
            { [ -e /usr/local/etc/rc.d/viorka-agent.sh ] || [ -L /usr/local/etc/rc.d/viorka-agent.sh ]; }; then
            fail '检测到已有 DSM 启动脚本，请使用后台安装方式更新。'
        fi
        if [ "$detected_manager" = procd ] && [ "$foreground" -eq 1 ] && [ "${HOME:-}" = /root ] &&
            { [ -e /etc/init.d/viorka-agent ] || [ -L /etc/init.d/viorka-agent ]; }; then
            fail '检测到已有 procd 服务，请使用后台安装方式更新。'
        fi
        case "$(id -u):$detected_manager" in
            0:openrc|0:systemd|0:container) ;;
            *) probe_only=1 ;;
        esac
    else
        probe_only=1
    fi
    [ "$probe_only" -eq 0 ] || [ -z "$engine_profile" ] || fail '此环境仅支持纯探针，请移除 --engine。'
    if [ "$token_stdin" -eq 1 ]; then
        [ "$token_supplied" -eq 0 ] || fail '--token 与 --token-stdin 不能同时使用。'
        enrollment_token=$(dd bs=1 count=512 2>/dev/null) || fail '无法读取注册令牌。'
        token_supplied=1
    fi
    if [ "$token_supplied" -eq 1 ]; then validate_token; fi
    if [ -n "$reenroll_node" ]; then
        [ "$token_supplied" -eq 1 ] || [ -n "$native_os" ] || fail '重新注册必须通过 --token-stdin 提供面板生成的令牌。'
        case "$reenroll_node" in *[!a-zA-Z0-9_-]*) fail '重新注册节点 ID 无效。' ;; esac
        [ "${#reenroll_node}" -le 128 ] || fail '重新注册节点 ID 过长。'
    fi
    # Only an HTTPS origin, never a WebSocket path or credentials.
    if [ -n "$panel_url" ]; then
        printf '%s\n' "$panel_url" | grep -Eq '^https://([A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?|\[[0-9A-Fa-f:]+\])(:[0-9]{1,5})?$' || fail '请提供 HTTPS Origin，不含路径、凭证、查询或片段。'
    fi
    if [ -n "$release_tag" ]; then
        validate_version "$release_tag"
    fi
    if [ -n "$native_os" ]; then native_probe; return; fi
    missing=
    for tool in curl sha256sum stat readlink cmp mktemp timeout df awk wc; do
        command -v "$tool" >/dev/null || missing="${missing:+$missing }$tool"
    done
    if [ -n "$missing" ]; then
        if running_procd; then
            fail "OpenWrt 缺少 $missing。请从固件软件源补齐，stat 和 timeout 可分别由 coreutils-stat 和 coreutils-timeout 提供。"
        fi
        fail "请先安装 $missing。"
    fi
    case "${HOME:-}" in /*) ;; *) fail 'HOME 必须为绝对路径。' ;; esac
    plain_text "$HOME"
    plain_text "$ca_file"
    if [ -n "$ca_file" ]; then
        case "$ca_file" in /*) ;; *) fail '--ca-file 必须为绝对路径。' ;; esac
        [ -r "$ca_file" ] || fail '无法读取 CA 文件。'
    fi
    install_dir="$HOME/.viorka-agent"
    if [ ! -e "$install_dir" ] && { [ -e "$HOME/.local/share/viorka-agent" ] || [ -L "$HOME/.local/share/viorka-agent" ]; }; then
        fail '检测到旧目录 ~/.local/share/viorka-agent；请先按 packaging/README.md 迁移配置与身份到 ~/.viorka-agent，勿重复注册。'
    fi
    if [ "$foreground" -eq 0 ]; then service_preflight; else check_timeout; fi
    # Validate even foreground paths before writing or executing anything there.
    for path in "$HOME" "$install_dir" "$install_dir/state"; do
        [ ! -L "$path" ] || fail '安装路径不能包含符号链接。'
        if [ -e "$path" ]; then
            [ -d "$path" ] || fail '安装路径不是目录。'
            [ "$(stat -c %u "$path")" = "$(id -u)" ] || fail '安装路径必须归当前用户所有。'
            mode=$(stat -c %a "$path")
            case "$mode" in *[2367][0-7]|*[0-7][2367]) fail '安装路径不能允许组或其他用户写入。' ;; esac
        fi
    done
    for name in agent.json viorka-agent state/identity.json viorka-agent.previous; do
        path="$install_dir/$name"
        [ ! -L "$path" ] || fail '安装文件不能为符号链接。'
        if [ -e "$path" ]; then
            [ -f "$path" ] && [ "$(stat -c %u "$path")" = "$(id -u)" ] || fail '安装文件类型或归属不安全。'
            mode=$(stat -c %a "$path")
            case "$mode" in *[2367][0-7]|*[0-7][2367]) fail '安装文件权限不安全。' ;; esac
        fi
    done
    if [ -z "$panel_url" ]; then
        [ -f "$install_dir/agent.json" ] && [ -f "$install_dir/state/identity.json" ] &&
            grep -Eq '"node_id"[[:space:]]*:[[:space:]]*"[a-zA-Z0-9_-]+"' "$install_dir/state/identity.json" ||
            fail '首次安装或注册未完成，请提供 --url=https://面板地址。'
        [ "$token_supplied" -eq 0 ] && [ -z "$reenroll_node" ] ||
            fail '使用令牌重新安装或重新注册时，请提供 --url=https://面板地址。'
    fi
    # Keep failed Release lookups from leaving a new installation directory.
    if [ ! -d "$install_dir" ]; then resolve_release; fi
    mkdir -p "$install_dir"
    cd "$install_dir"
    install_dir=$(pwd -P)
    mkdir .install-lock 2>/dev/null || fail '另一个安装正在进行；若此前被强制中断，确认无安装进程后删除 .install-lock 空目录。'
    staging= tty_state= current_version= swapped=0 recover_service=0 committed=0 reinstall=0 retired=
    cleanup() {
        code=$?
        trap - 0
        if [ "$code" -ne 0 ]; then failed_step; fi
        if [ "$code" -ne 0 ] && [ -n "$current_display" ] && [ -z "$release_tag" ]; then
            printf '  当前版本（磁盘）  %s\n' "$current_display" >&2
        fi
        if [ -n "$tty_state" ]; then stty "$tty_state" <&3 || :; fi
        unset enrollment_token
        if [ "$swapped" -eq 1 ] && [ "$committed" -eq 0 ] && [ -f viorka-agent.previous ]; then
            if mv -f viorka-agent.previous viorka-agent &&
                { [ -z "$current_version" ] || [ "$(read_agent_version ./viorka-agent 2>/dev/null)" = "$current_version" ]; }; then
                printf '回滚：已恢复旧 Agent 二进制%s。\n' "${current_version:+（${current_display%% *}）}" >&2
            else
                recover_service=0
                printf '%s回滚未完成：旧 Agent 二进制恢复或版本核对失败，请检查安装目录。%s\n' "$red_err" "$reset_err" >&2
            fi
        fi
        template_status=$code
        if [ "$committed" -eq 1 ]; then template_status=0; fi
        if ! finish_service "$template_status"; then
            recover_service=0
            printf '回滚未完成：请检查 %s 中的 Agent 服务备份。\n' "$service_backup" >&2
        fi
        if [ "$recover_service" -eq 1 ] && [ "$committed" -eq 0 ] && [ -z "$retired" ]; then
            if restart_service >&2; then
                printf '回滚：已重新启动 Agent 服务，状态检查通过。\n' >&2
            else
                printf '%s回滚未完成：旧 Agent 服务恢复失败，需要人工处理。%s\n' "$red_err" "$reset_err" >&2
            fi
        fi
        if [ "$code" -ne 0 ] && [ "$recover_service" -eq 1 ]; then
            if [ "$service_manager" = systemd ]; then
                printf '排查：journalctl -u viorka-agent -n 100 --no-pager\n' >&2
            elif [ "$service_manager" = container ]; then
                printf '排查：/root/.viorka-agent/viorka-agent container-service status\n' >&2
            elif [ "$service_manager" = procd ]; then
                printf "排查：/etc/init.d/viorka-agent status 和 logread | grep 'viorka-agent'\n" >&2
            elif [ "$service_manager" = dsm ]; then
                printf "排查：%s status 和 grep 'viorka-agent' /var/log/messages\n" "$service_file" >&2
            else
                printf '排查：rc-service viorka-agent status\n' >&2
                print_openrc_log_commands >&2
            fi
        fi
        if [ "$code" -ne 0 ] && [ -n "$retired" ]; then
            printf '重新安装未完成。请核对备份目录 %s 和安装目录中的配置与状态。\n' "$retired" >&2
            if [ -d "$retired/state" ] && [ -f state/identity.json ]; then
                printf '新注册的本地身份文件已保留，请先核对 Panel 节点状态再重试。\n' >&2
            fi
        fi
        [ -z "$staging" ] || rm -rf "$staging"
        rmdir .install-lock
        exit "$code"
    }
    trap cleanup 0
    trap 'exit 1' 1 2 15
    if [ -f viorka-agent ]; then
        staging=$(mktemp -d "$install_dir/.install-XXXXXX")
        probe_current_version
    fi
    operation=安装
    identity_plan=使用注册令牌注册节点
    registered=0
    if [ -f "$install_dir/state/identity.json" ]; then
        [ -f "$install_dir/agent.json" ] || fail '身份存在但配置缺失，请恢复原配置，勿重复注册。'
        registered=1
        # Identity is persisted before the enrollment request. An empty node_id
        # in the Agent-written JSON is a pending key, not a registered node.
        # This is only a retry hint: enroll validates the full identity under
        # the state lock and refuses to overwrite an already registered node.
        if [ -z "$reenroll_node" ] && grep -Eq '"node_id"[[:space:]]*:[[:space:]]*""' state/identity.json; then
            registered=0
            operation=继续注册
            identity_plan=检测到未完成注册，将复用已有配置和密钥
        elif [ -z "$reenroll_node" ]; then
            [ "$registration" -eq 0 ] || fail '此 Agent 已注册，批量注册不会替换已有身份。升级时请去掉 --registration 和令牌。'
            if [ "$token_supplied" -eq 1 ]; then
                # Script stdin may be curl's pipe. Never read confirmation there.
                if ! (exec 3<>/dev/tty) 2>/dev/null; then
                    reinstall_help
                    fail '没有交互终端，无法确认覆盖；请在服务器交互终端重新执行。'
                fi
                exec 3<>/dev/tty
                printf '! 检测到已有节点数据（%s/state）\n\n' "$install_dir" >&3
                printf '1) 覆盖重新安装：停止本安装器管理的 Agent，备份旧配置和状态，使用新令牌注册。\n   已运行的代理服务不受影响。旧节点历史和流量基线不会迁移。\n2) 退出并查看恢复说明（默认）\n\n' >&3
                printf '请选择 [1/2，默认 2]：' >&3
                choice=
                IFS= read -r choice <&3 || choice=
                exec 3>&-
                case "$choice" in
                    1) reinstall=1; operation=覆盖重装; identity_plan=备份旧配置和状态，使用新令牌注册 ;;
                    *) reinstall_help; exit 1 ;;
                esac
            else
                operation=更新
                identity_plan=保留已有身份与配置
                command_detail=brief
            fi
        else
            operation=原节点换钥
            identity_plan=保留原配置，注册成功后替换原节点密钥
            command_detail=brief
        fi
    fi
    running=0
    if agent_running "$install_dir"; then running=1; fi
    [ "$running" -eq 0 ] || [ "$registered" -eq 1 ] || fail 'Agent 正在运行但身份不完整，请先检查已有进程。'
    if [ "$running" -eq 1 ] && [ "$foreground" -eq 0 ] && [ "${existing_service:-0}" -eq 0 ]; then
        fail '检测到未由本安装器服务管理的 Agent，请先停止前台进程再转为后台。'
    fi
    if [ "$service_manager" = dsm ] && [ "$existing_service" -eq 1 ]; then
        dsm_status=0
        dsm_control status >/dev/null || dsm_status=$?
        case "$running:$dsm_status" in
            1:0|0:3) ;;
            *) fail '无法核实 DSM 服务归属或运行状态，拒绝更新。' ;;
        esac
    fi
    resolve_release
    if [ -z "$staging" ]; then staging=$(mktemp -d "$install_dir/.install-XXXXXX"); fi
    target_version="viorka-agent ${release_tag#v} (linux/$arch)"
    heading "Viorka Agent $operation"
    if [ -n "${current_display:-}" ]; then printf '  当前版本（磁盘）  %s\n' "$current_display"; fi
    target_note=
    total=1  # Every install validates configuration.
    if [ "$current_version" = "$target_version" ]; then
        target_note='（已是目标版本，跳过下载）'
    else
        total=$((total + 3))  # Download, verify, replace.
    fi
    needs_registration=0
    if [ "$registered" -eq 0 ] || [ -n "$reenroll_node" ] || [ "$reinstall" -eq 1 ]; then
        needs_registration=1
        total=$((total + 1))
    fi
    if [ -n "$reenroll_node" ] && [ "${existing_service:-0}" -eq 1 ]; then total=$((total + 1)); fi
    [ "$reinstall" -eq 0 ] || total=$((total + 1))
    [ "$foreground" -eq 1 ] || total=$((total + 1))
    printf '  目标版本          %s (linux/%s)%s\n' "$release_tag" "$arch" "$target_note"
    printf '  安装目录          %s\n  身份与配置        %s\n' "$install_dir" "$identity_plan"
    if [ -f agent.json ] && [ "$reinstall" -eq 0 ]; then
        ignored=
        [ "$url_given" -eq 0 ] || ignored=--url
        [ "$ca_given" -eq 0 ] || ignored="${ignored:+$ignored 和 }--ca-file"
        if [ -n "$ignored" ]; then printf '  %s沿用原配置，忽略本次 %s。%s\n' "$yellow" "$ignored" "$reset"; fi
    fi
    if [ "$running" -eq 1 ]; then
        process_status='检测到正在运行的 Agent 进程'
    elif [ "$service_manager" = container ] && [ "$existing_service" -eq 1 ]; then
        process_status='将在配置校验时核对容器服务锁'
    else
        process_status='未检测到正在运行的 Agent 进程'
    fi
    printf '  进程检查          %s\n' "$process_status"
    printf '  运行方式          %s\n' "${service_manager:-前台}"
    if [ "$probe_only" -eq 1 ]; then printf '  节点模式          纯探针（不托管引擎）\n'; fi
    if [ "$foreground" -eq 0 ]; then
        if [ "${existing_service:-0}" -eq 1 ]; then
            printf '  服务操作          重启已有服务\n'
        else
            printf '  服务操作          创建并启动服务\n'
        fi
    fi
    if [ -n "$github_proxy" ]; then printf '  下载代理          %s\n' "$github_proxy"; fi
    heading 执行步骤
    if [ "$current_version" = "$target_version" ]; then
        candidate=./viorka-agent
    else
        begin_step "下载安装包与 SHA-256 校验文件"
        fetch_agent_asset
        end_step
        begin_step "校验安装包完整性、版本与架构"
        verify_agent_asset
        end_step
        candidate="$staging/viorka-agent"
    fi
    begin_step "校验 Agent 配置"
    config_path=agent.json
    if [ ! -f "$config_path" ] || [ "$reinstall" -eq 1 ]; then
        # The verified binary also checks fixed tool paths and kernel support.
        if [ "$probe_only" -eq 0 ]; then
            host_mode=$(bounded 10 "$candidate" version --engine-mode </dev/null) || fail '无法核实托管引擎支持。'
            case "$host_mode" in
                managed|"$target_version") ;; # Older releases print their normal version.
                probe-only)
                    [ -z "$engine_profile" ] || fail '此环境仅支持纯探针，请移除 --engine。'
                    probe_only=1
                    printf '  节点模式          纯探针（不托管引擎）\n' ;;
                *) fail '无法识别 Agent 的引擎支持状态。' ;;
            esac
        fi
        config_path="$staging/agent.json"
        engine_json=
        if [ -n "$engine_profile" ]; then engine_json=,"\"engine\":\"$engine_profile\""; fi
        if [ "$probe_only" -eq 1 ]; then engine_json=',"probe_only":true'; fi
        printf '{"panel_url":"%s","node_name":"viorka-node","state_dir":"%s/state","log_level":"warn","ca_file":"%s"%s}\n' \
            "$panel_url" "$(json_string "$install_dir")" "$(json_string "$ca_file")" "$engine_json" > "$config_path"
    elif [ -n "$engine_profile" ]; then
        fail '已有配置。请在 agent.json 中显式设置 engine，再重启 Agent。'
    fi
    check_install_config "$candidate" "$config_path" >/dev/null
    check_service_binary "$candidate"
    if [ "$service_manager" = container ] && [ "$existing_service" -eq 1 ]; then
        container_controller="$candidate"
        # Old candidates cannot identify a signed supervisor. Use the current
        # controller while its executable and template are still intact.
        if [ "$existing_update_service" = 1 ]; then container_controller=./viorka-agent; fi
        check_container_service "$container_controller"
    fi
    if [ "$candidate" != ./viorka-agent ] && [ -f viorka-agent ]; then
        # Link the running executable before switching it out. Flash filesystems
        # without hard links still get a complete backup before any service stop.
        if ! ln viorka-agent "$staging/previous" 2>/dev/null; then
            old_size=$(wc -c < viorka-agent)
            check_space "$((1024 + (old_size + 1023) / 1024))"
            cp viorka-agent "$staging/previous" || fail '无法备份现有 Agent，请检查可用空间。'
        fi
    fi
    prepare_activation "$candidate"
    end_step
    if [ "$reinstall" -eq 1 ]; then
        begin_step "隔离并备份旧节点配置和状态"
        command -v flock >/dev/null || fail '覆盖安装需要 flock，以确认旧状态未被 Agent 使用。'
        if [ "${existing_service:-0}" -eq 1 ]; then
            if [ "$service_manager" = systemd ]; then
                timeout 45 systemctl stop viorka-agent.service || fail '停止 Agent 管理服务失败。'
                active_state=$(timeout 15 systemctl show viorka-agent.service -p ActiveState --value) || fail '无法确认 Agent 已停止。'
                case "$active_state" in inactive|failed) ;; *) fail 'Agent 服务尚未停止，未覆盖数据。' ;; esac
            elif [ "$service_manager" = container ]; then
                container_service stop "$container_controller" || fail '停止容器 Agent 失败。'
                recover_service=$running
            elif [ "$service_manager" = procd ]; then
                stop_procd || fail '无法确认 procd Agent 已停止，未覆盖数据。'
            elif [ "$service_manager" = dsm ]; then
                stop_dsm || fail '无法确认 DSM Agent 已停止，未覆盖数据。'
                recover_service=$running
            else
                timeout 45 rc-service viorka-agent stop || fail '停止 Agent 管理服务失败。'
                status_code=0
                timeout 15 rc-service viorka-agent status || status_code=$?
                [ "$status_code" -eq 3 ] || fail '无法确认 OpenRC Agent 已停止，未覆盖数据。'
            fi
        fi
        if agent_running "$install_dir"; then fail 'Agent 仍在运行，请先停止前台 Agent 或外部 supervisor 后重试。'; fi
        [ ! -L state/agent.lock ] || fail '状态锁不能为符号链接。'
        [ ! -e state/agent.lock ] || [ -f state/agent.lock ] || fail '状态锁类型不安全。'
        exec 9>>state/agent.lock
        flock -n 9 || fail '旧状态仍被占用，未覆盖任何数据。'
        retired=$(mktemp -d "$install_dir/retired-node-XXXXXX")
        cp -p agent.json "$retired/agent.json"
        mv state "$retired/state"
        # Keep the old state lock until exit, including while enrolling the new identity.
        registered=0
        running=0
        printf '旧节点配置和状态已备份至：%s\n' "$retired"
        end_step
    fi
    mkdir -p state
    if [ "$config_path" != agent.json ]; then
        mv "$config_path" agent.json
    fi
    # Stop before replacing a launcher, changing the lease holder or losing
    # the inode PRoot uses to identify a running direct service.
    if [ "$service_manager" = container ] && [ "$running" -eq 1 ] &&
        { [ "$existing_update_service" = 1 ] || [ "$update_service" = 1 ] ||
          { [ "$candidate" != ./viorka-agent ] && { [ ! "$staging/previous" -ef viorka-agent ] || [ -f viorka-agent.previous ]; }; }; }; then
        container_service stop "$container_controller" || fail '停止容器 Agent 失败，未替换程序。'
        recover_service=1
    fi
    if [ "$candidate" != ./viorka-agent ]; then
        begin_step "写入 Agent 程序"
        if [ -f "$staging/previous" ] && [ ! "$staging/previous" -ef viorka-agent.previous ]; then
            mv -f "$staging/previous" viorka-agent.previous
        fi
        swapped=1
        mv -f "$staging/viorka-agent" viorka-agent
        if [ -n "$current_display" ]; then end_step "完成（旧程序已备份）"; else end_step; fi
    fi
    recover_service=${existing_service:-0}
    if [ "$service_manager" = dsm ] || [ "$service_manager" = container ]; then recover_service=$running; fi
    if [ -n "$reenroll_node" ] && [ "${existing_service:-0}" -eq 1 ]; then
        begin_step "换钥前停止 $service_manager 服务"
        if [ "$service_manager" = systemd ]; then
            timeout 45 systemctl stop viorka-agent.service || fail '停止 Agent 管理服务失败。'
        elif [ "$service_manager" = container ]; then
            container_service stop || fail '停止容器 Agent 失败。'
        elif [ "$service_manager" = procd ]; then
            stop_procd || fail '无法确认 procd Agent 已停止，未换钥。'
        elif [ "$service_manager" = dsm ]; then
            stop_dsm || fail '无法确认 DSM Agent 已停止，未换钥。'
        else
            timeout 45 rc-service viorka-agent stop || fail '停止 Agent 管理服务失败。'
        fi
        end_step
    fi
    if [ "$needs_registration" -eq 1 ]; then
        if [ "$token_supplied" -eq 0 ]; then
            command -v stty >/dev/null || fail '请先安装 stty。'
            exec 3<>/dev/tty
            tty_state=$(stty -g <&3) || fail '需要交互终端以隐藏输入令牌。'
            stty -echo <&3
            printf '粘贴注册令牌后按 Enter（输入已隐藏）：' >&3
            IFS= read -r enrollment_token <&3
            stty "$tty_state" <&3
            printf '\n' >&3
        fi
        validate_token
        begin_step "向 Panel 提交节点注册"
        if [ -n "$reenroll_node" ]; then
            printf '%s' "$enrollment_token" | ./viorka-agent register --config agent.json --token-stdin --replace-node="$reenroll_node"
        else
            printf '%s' "$enrollment_token" | ./viorka-agent register --config agent.json --token-stdin
        fi || fail '注册未完成，请核对 Panel 节点状态和上方诊断后再决定是否重试。' "$?"
        end_step
        unset enrollment_token
        if [ "$token_supplied" -eq 0 ]; then tty_state=; exec 3>&-; fi
    fi
    if [ "$reinstall" -eq 1 ]; then exec 9>&-; fi
    if [ "$foreground" -eq 0 ]; then
        prepare_relay_conntrack
        install_service
        if [ "$persist_conntrack" = 1 ]; then
            if persist_relay_conntrack; then
                printf '  已配置 nf_conntrack 开机加载 (%s)。\n' "$modules_file"
            else
                printf '  nf_conntrack 当前可用，但未确认开机加载。请检查 %s 的内容、归属和写入权限。\n' "$modules_file" >&2
            fi
        fi
    fi
    committed=1
    result_title="${operation}完成"
    if [ "$operation" = 更新 ] && [ "$swapped" -eq 0 ]; then result_title=已是目标版本; fi
    versions=$release_tag
    if [ "$operation" = 更新 ] && [ "$swapped" -eq 1 ] && [ -n "$current_version" ]; then
        versions="${current_display%% *} -> $release_tag"
    fi
    heading "$result_title ($versions)"
    if [ "$foreground" -eq 0 ]; then
        print_commands
        return
    fi
    rm -rf "$staging"
    staging=
    rmdir .install-lock
    trap - 0 1 2 15
    if [ "$running" -eq 1 ]; then
        if [ "$swapped" -eq 1 ]; then
            printf '磁盘上的 Agent 已更新。请通过原 supervisor 或终端重启已有进程以加载本次安装的程序。\n'
        else
            printf '已有 Agent 进程正在运行。如需加载磁盘上的程序或新身份，请通过原 supervisor 或终端重启。\n'
        fi
        print_commands
        return
    fi
    print_commands
    printf '正在以前台方式启动 Agent。请保持终端运行，是否在线以面板状态为准。\n'
    exec ./viorka-agent run --config "$install_dir/agent.json"
}
main "$@"
