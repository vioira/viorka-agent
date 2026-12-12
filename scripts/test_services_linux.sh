#!/bin/sh
# ONLY run in a disposable root Linux CI environment. Uses real init services.
set -eu
[ "${VIORKA_DISPOSABLE_SERVICE_TEST:-}" = yes ] || { echo 'Disposable CI environment required' >&2; exit 1; }
[ "$(id -u)" = 0 ]
export HOME=/root
agent_dir=/root/.viorka-agent
[ ! -e "$agent_dir" ]
mkdir -p "$agent_dir/state"
chmod 700 /root "$agent_dir" "$agent_dir/state"
config='{"probe_only":true}'
procd=0
if [ "$(cat /proc/1/comm)" = procd ]; then
    procd=1
else
    case "$(uname -m)" in x86_64|amd64|arm64|aarch64) config='{}' ;; esac
fi
printf '%s\n' "$config" > "$agent_dir/agent.json"
printf 'preserved identity\n' > "$agent_dir/state/identity.json"
cat > "$agent_dir/viorka-agent" <<'AGENT'
#!/bin/sh
set -eu
case "$1" in
version)
    if [ "${2:-}" = --openrc-syslog ]; then echo openrc.syslog.v1; exit 0; fi
    case "$(uname -m)" in
        x86_64|amd64) arch=amd64 ;;
        aarch64|arm64) arch=arm64 ;;
        armv6l) arch=armv6 ;;
        armv7l|armv8l) arch=armv7 ;;
        *mips*)
            header=$(od -An -t u1 -N 6 /proc/$$/exe 2>/dev/null || hexdump -n 6 -e '1/1 "%u "' /proc/$$/exe)
            set -- $header
            case "$5:$6" in
                1:1) arch=mipsle ;; 1:2) arch=mips ;;
                2:1) arch=mips64le ;; 2:2) arch=mips64 ;;
                *) exit 1 ;;
            esac ;;
        *) exit 1 ;;
    esac
    echo "viorka-agent 0.1.0-test (linux/$arch)" ;;
config-check)
    if [ "$(cat /proc/1/comm)" = procd ] || grep -q '"probe_only":true' "$3"; then
        [ "$4" = --require-probe-only ] && grep -q '"probe_only":true' "$3" || exit 1
    fi ;;
run)
    echo $$ > /root/.viorka-agent/fixture.pid
    echo started >> /root/.viorka-agent/starts
    trap 'exit 0' TERM INT
    while :; do sleep 1 & wait $!; done ;;
*) exit 1 ;;
esac
AGENT
chmod 700 "$agent_dir/viorka-agent"
sh install.sh service
sleep 2
first=$(cat "$agent_dir/fixture.pid")
kill -0 "$first"
# An existing service must never be overwritten or enrolled again.
if sh install.sh service; then echo 'existing service unexpectedly accepted' >&2; exit 1; fi
# Upgrade once, then repeat with the same version and unavailable assets.
fixture_dir=$(mktemp -d)
sed 's/0\.1\.0-test/0.1.1-test/' "$agent_dir/viorka-agent" > "$fixture_dir/payload"
cat > "$fixture_dir/curl" <<'CURL'
#!/bin/sh
set -eu
while [ "$1" != --output ]; do shift; done
output=$2
shift 2
case "$1" in
    *.sha256) sha256sum "$VIORKA_TEST_PAYLOAD" | cut -d ' ' -f 1 > "$output" ;;
    *) cp "$VIORKA_TEST_PAYLOAD" "$output" ;;
esac
CURL
chmod 700 "$fixture_dir/curl"
export VIORKA_TEST_PAYLOAD="$fixture_dir/payload"
for attempt in 1 2; do
    if [ "$attempt" -eq 2 ]; then rm "$fixture_dir/payload"; fi
    PATH="$fixture_dir:$PATH" sh install.sh install --url=https://localhost --version=v0.1.1-test
    sleep 2
    next=$(cat "$agent_dir/fixture.pid")
    [ "$next" != "$first" ]
    kill -0 "$next"
    first=$next
done
rm -rf "$fixture_dir"
if [ "$procd" -eq 0 ]; then
    starts_before=$(wc -l < "$agent_dir/starts")
    kill -KILL "$first"
    # Verify actual supervisor recovery, not just the invocation of its CLI.
    i=0
    while [ "$(wc -l < "$agent_dir/starts")" -le "$starts_before" ]; do
        i=$((i + 1)); [ "$i" -lt 20 ]; sleep 1
    done
    kill -0 "$(cat "$agent_dir/fixture.pid")"
fi
if [ "$procd" -eq 1 ]; then
    /etc/init.d/viorka-agent enabled
    /etc/init.d/viorka-agent status
    # A permanent refusal must not cause a respawn loop.
    if grep -q respawn /etc/init.d/viorka-agent; then exit 1; fi
    /etc/init.d/viorka-agent stop
elif [ -d /run/systemd/system ]; then
    systemctl is-enabled --quiet viorka-agent
    systemctl stop viorka-agent
else
    test -L /etc/runlevels/default/viorka-agent
    stop_output=$(timeout 35 rc-service -C viorka-agent stop)
    printf '%s\n' "$stop_output"
    printf '%s\n' "$stop_output" | grep -Eq 'Stopping Viorka Agent.*\[ *ok *\]'
    status=0
    rc-service viorka-agent status || status=$?
    [ "$status" -eq 3 ]
fi
sleep 2
if kill -0 "$(cat "$agent_dir/fixture.pid")" 2>/dev/null; then exit 1; fi
test "$(cat "$agent_dir/state/identity.json")" = 'preserved identity'
# Exercise uninstall against the real supervisor while an unrelated process lives.
sleep 120 &
unrelated_pid=$!
trap 'kill "$unrelated_pid" 2>/dev/null || :; wait "$unrelated_pid" 2>/dev/null || :' 0
if [ "$procd" -eq 1 ]; then
    /etc/init.d/viorka-agent start
elif [ -d /run/systemd/system ]; then
    systemctl start viorka-agent
else
    # Remove registrations from every populated runlevel, while leaving
    # unrelated empty runlevels alone (rc-update -a del fails on those).
    mkdir -p /etc/runlevels/viorka-test
    rc-update add viorka-agent viorka-test
    rc-service viorka-agent start
fi
sleep 2
agent_pid=$(cat "$agent_dir/fixture.pid")
kill -0 "$agent_pid"
sh install.sh uninstall
if kill -0 "$agent_pid" 2>/dev/null; then exit 1; fi
kill -0 "$unrelated_pid"
test ! -e "$agent_dir/viorka-agent"
test ! -e "$agent_dir/viorka-agent.previous"
test ! -e /etc/systemd/system/viorka-agent.service
test ! -e /etc/init.d/viorka-agent
test ! -L /etc/runlevels/default/viorka-agent
test ! -L /etc/runlevels/viorka-test/viorka-agent
test "$(cat "$agent_dir/state/identity.json")" = 'preserved identity'
test "$(cat "$agent_dir/agent.json")" = "$config"
if [ "$procd" -eq 1 ]; then
    test ! -L /etc/rc.d/S99viorka-agent
    test ! -L /etc/rc.d/K10viorka-agent
fi
sh install.sh uninstall
kill -0 "$unrelated_pid"
echo 'Service start, update, stop, uninstall and data preservation passed'
