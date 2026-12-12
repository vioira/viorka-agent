#!/bin/sh
# Use a disposable Linux container, never an actual Synology installation.
set -eu
[ "${VIORKA_DISPOSABLE_SERVICE_TEST:-}" = yes ] && [ "$(id -u)" = 0 ] && [ -f /.dockerenv ] || exit 1
export HOME=/root
dir=$HOME/.viorka-agent
unit=/usr/local/etc/rc.d/viorka-agent.sh
for path in "$dir" "$unit" /etc.defaults /etc/synoinfo.conf; do
    [ ! -e "$path" ] && [ ! -L "$path" ] || exit 1
done
mkdir -p /usr/local/etc /etc.defaults
touch /etc.defaults/synoinfo.conf /etc.defaults/VERSION
umask 077
mkdir -p "$dir/state"
cp "$1" "$dir/viorka-agent"
chmod 700 "$dir/viorka-agent"
if "$dir/viorka-agent" update-supervisor --supported >/dev/null 2>&1; then
    echo 'unexpected DSM self-update capability' >&2
    exit 1
fi
printf '{"panel_url":"https://127.0.0.1:1","node_name":"qa","state_dir":"%s/state","probe_only":true}\n' "$dir" > "$dir/agent.json"
# An isolated identity without a corresponding Panel node.
key=$(head -c 64 /dev/urandom | base64 | tr -d '\n')
printf '{"panel_url":"https://127.0.0.1:1","node_id":"dsm-test","private_key":"%s"}\n' "$key" > "$dir/state/identity.json"
unset key
identity=$(sha256sum "$dir/state/identity.json")
sh install.sh service
[ -x "$unit" ] && [ ! -e "$dir/viorka-agent-supervisor" ] || exit 1
"$unit" status
"$unit" start
"$unit" stop
[ ! -e "$dir/.dsm-stop" ]
status=0
"$unit" status || status=$?
[ "$status" = 3 ]
sed 's/"probe_only":true/"probe_only":false/' "$dir/agent.json" > "$dir/not-probe.json"
if "$dir/viorka-agent" config-check --config "$dir/not-probe.json" >/dev/null 2>&1; then
    echo 'DSM accepted a non-probe configuration' >&2
    exit 1
fi
"$unit" start
# Match the installer swap. /proc/<pid>/exe now refers to a deleted entry.
ln "$dir/viorka-agent" "$dir/viorka-agent.previous"
cp "$1" "$dir/replacement"
chmod 700 "$dir/replacement"
mv -f "$dir/replacement" "$dir/viorka-agent"
"$unit" status
"$unit" restart
"$unit" status
sh install.sh uninstall
sh install.sh uninstall
[ ! -e "$unit" ] && [ ! -e "$dir/viorka-agent" ] && [ ! -e "$dir/.dsm-stop" ] || exit 1
[ "$identity" = "$(sha256sum "$dir/state/identity.json")" ]
