#!/bin/sh
# Boot recovery must work even when the installed Agent cannot execute.
# Run only on a disposable service-manager host with an empty installation.
set -eu
[ "${VIORKA_DISPOSABLE_SERVICE_TEST:-}" = yes ] && [ "$(id -u)" = 0 ]
export HOME=/root
dir=/root/.viorka-agent
[ ! -e "$dir" ] && [ ! -L "$dir" ]
mkdir -m 700 "$dir"
mkdir -m 700 "$dir/state"
test -f "$1"
cp "$1" "$dir/viorka-agent"
chmod 700 "$dir/viorka-agent"
umask 077
printf '{"panel_url":"https://127.0.0.1:1","node_name":"qa","state_dir":"%s/state","telemetry_v3":false}\n' "$dir" > "$dir/agent.json"
# This isolated identity has no corresponding Panel registration.
key=$(head -c 64 /dev/urandom | base64 | tr -d '\n')
printf '{"panel_url":"https://127.0.0.1:1","node_id":"test-node","private_key":"%s"}\n' "$key" > "$dir/state/identity.json"
unset key
sh install.sh service
service_action() {
    if [ -d /run/systemd/system ]; then systemctl "$1" viorka-agent.service
    else rc-service viorka-agent "$1"; fi
}
wait_for() {
    i=0
    until "$@"; do i=$((i+1)); [ "$i" -lt 45 ]; sleep 1; done
}
idle_agent() {
    pid=$(cat "$dir/.agent-ready" 2>/dev/null) || return 1
    [ "$(readlink "/proc/$pid/exe")" = "$dir/viorka-agent" ] || return 1
    for exe in /proc/[0-9]*/exe; do
        [ "$(readlink "$exe" 2>/dev/null)" != "$dir/viorka-agent-supervisor" ] || return 1
    done
}
wait_for idle_agent
# The idle service continues to own the supervisor lock across exec.
if error=$(timeout 5 "$dir/viorka-agent-supervisor" update-supervisor 2>&1); then
    echo 'concurrent update launcher unexpectedly succeeded' >&2
    exit 1
fi
printf '%s\n' "$error" | grep -q 'supervisor already active'
service_action stop
cp "$dir/viorka-agent" "$dir/viorka-agent.previous"
printf '#!/bin/sh\nexit 1\n' > "$dir/broken"
chmod 700 "$dir/broken"
mv "$dir/broken" "$dir/viorka-agent"
cat > "$dir/.agent-update.json" <<'JOURNAL'
{"task":"recovery-test","node":"test-node","target":{"version":"v9.9.9","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"deadline":"2026-01-01T00:00:00Z","phase":"trial"}
JOURNAL
ln -s .agent-update.json "$dir/.install-lock"
service_action start
wait_for grep -q update_rolled_back "$dir/.agent-update.json"
cmp "$dir/viorka-agent.previous" "$dir/viorka-agent"
wait_for test ! -L "$dir/.install-lock"
wait_for idle_agent
# A durable request left before handoff also re-enters the transaction on boot.
service_action stop
sed 's/update_rolled_back/pending/' "$dir/.agent-update.json" > "$dir/interrupted"
mv "$dir/interrupted" "$dir/.agent-update.json"
service_action start
wait_for grep -q update_failed "$dir/.agent-update.json"
wait_for idle_agent
sh install.sh uninstall
# Preserve the fixture and leave the path free for the other service tests.
saved=$(mktemp -d)
mv "$dir" "$saved/"
