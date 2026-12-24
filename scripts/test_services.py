#!/usr/bin/env python3
"""Installer service filesystem/command regression; no privileged host writes.

The separate Linux smoke test exercises real service managers.
"""
import hashlib
import json
import os
import re
import shutil
import socket
import sys
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]


class Services(unittest.TestCase):
    def exercise(self, manager, failure='', log_mode='missing', signed=False):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            home = root / 'root'
            install = home / '.viorka-agent'
            install.mkdir(parents=True)
            (install / 'state').mkdir()
            identity = '{"node_id":""}' if failure == 'pending' else '{"node_id":"node-1"}'
            (install / 'state/identity.json').write_text(identity)
            (install / 'agent.json').write_text('{}')
            agent = install / 'viorka-agent'
            agent.write_text('#!/bin/sh\nif [ "$1 $2" = "version --openrc-syslog" ] && [ "$TEST_NATIVE_LOG" = 1 ]; then echo openrc.syslog.v1; exit 0; fi\n[ "$1" != version ] || echo "viorka-agent 0.0.9 (linux/amd64)"\nexit 0\n')
            if signed:
                agent.write_text(agent.read_text().replace('\nexit 0', '\n[ "$1 $2" != "update-supervisor --supported" ] || echo agent.update.v1\nexit 0'))
            agent.chmod(0o700)
            bin_dir = root / 'bin'
            bin_dir.mkdir()
            def executable(name, text):
                p = bin_dir / name
                p.write_text('#!/bin/sh\n' + text)
                p.chmod(0o700)
            executable('uname', 'case "$1" in -s) echo Linux;; *) echo x86_64;; esac\n')
            executable('id', 'echo ' + ('1000' if failure == 'nonroot' else '0') + '\n')
            # macOS stat differs; the Linux integration uses the actual GNU/BusyBox stat.
            executable('stat', 'case "$2" in %u) echo 0;; %a) echo 700;; esac\n')
            executable('timeout', '[ "$1" != -k ] || shift 2\nshift\nexec "$@"\n')
            executable('systemctl', '''printf '%s\n' "$*" >> "$CALLS"
if [ "$1" = show ]; then
 case "$4" in
 LoadState) echo not-found;;
 FragmentPath) echo "$SERVICE";;
 DropInPaths) :;;
 esac
fi
if [ "$FAILURE" = rollback ] && [ "$1" = restart ]; then exit 1; fi
if [ "$FAILURE" = upgrade ] && [ "$1" = restart ] && [ ! -e "$MARKER" ]; then touch "$MARKER"; exit 1; fi
if [ "$FAILURE" = start ] && [ "$1" = enable ]; then exit 1; fi
if [ "$FAILURE" = status ] && [ "$1" = is-active ]; then exit 1; fi
exit 0
''')
            executable('rc-service', '''printf '%s\n' "$*" >> "$CALLS"
if [ "$FAILURE" = rollback ] && [ "$2" = restart ]; then exit 1; fi
if [ "$FAILURE" = upgrade ] && [ "$2" = restart ] && [ ! -e "$MARKER" ]; then touch "$MARKER"; exit 1; fi
if [ "$FAILURE" = start ] && [ "$2" = start ]; then exit 1; fi
if [ "$FAILURE" = status ] && [ "$2" = status ]; then exit 1; fi
exit 0
''')
            for name in ('rc-update', 'supervise-daemon'):
                executable(name, 'exit 0\n')
            service = root / ('etc/systemd/system/viorka-agent.service' if manager == 'systemd' else 'etc/init.d/viorka-agent')
            service.parent.mkdir(parents=True)
            if manager == 'openrc':
                log_socket = root / 'dev/log'
                log_socket.parent.mkdir()
                messages = root / 'var/log/messages'
                messages.parent.mkdir(parents=True)
                if log_mode in ('file', 'memory', 'both', 'custom'):
                    with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as syslog:
                        syslog.bind(str(log_socket))
                if log_mode in ('file', 'both', 'busybox'):
                    messages.write_text('existing log\n')
                if log_mode in ('syslog-service', 'busybox', 'occupied', 'linked-file', 'dangling'):
                    (root / 'etc/alpine-release').touch()
                    executable('busybox', '''printf 'busybox %s\\n' "$*" >> "$CALLS"
[ "$1" = --list ] && echo syslogd
''')
                if log_mode in ('syslog-service', 'linked-file'):
                    syslog_service = service.with_name('syslog')
                    syslog_service.touch(mode=0o700)
                if log_mode == 'occupied':
                    log_socket.touch()
                if log_mode in ('linked-file', 'dangling'):
                    target = root / 'log-target'
                    if log_mode == 'linked-file':
                        target.touch()
                    log_socket.symlink_to(target)
                executable('logread', "echo 'logread probe output'\nexit " + ('0' if log_mode in ('memory', 'both') else '1') + '\n')
            runtime = root / ('run/systemd/system' if manager == 'systemd' else 'run/openrc')
            runtime.mkdir(parents=True)
            openrc = root / 'sbin/openrc-run'
            openrc.parent.mkdir()
            openrc.write_text('#!/bin/sh\n')
            openrc.chmod(0o700)
            if failure == 'existing':
                service.write_text('do not touch')
            if failure == 'symlink':
                service.symlink_to(root / 'missing')
            script = (ROOT / 'install.sh').read_text()
            # Relocate only fixed filesystem constants, never add installer override knobs.
            script = re.sub(r'/(?:\.dockerenv|root|etc|run|sbin|proc|dev/log|var/log/messages)\b',
                            lambda match: str(root) + match[0], script)
            local = root / 'install.sh'
            local.write_text(script)
            calls = root / 'calls'
            env = dict(os.environ, HOME=str(home), PATH=f'{bin_dir}:' + os.environ['PATH'], CALLS=str(calls), FAILURE=failure, SERVICE=str(service), MARKER=str(root / "restart-failed"), TEST_NATIVE_LOG='0' if failure == 'unsupported-log' else '1')
            result = subprocess.run(['sh', str(local), 'service'], env=env, capture_output=True, timeout=10)
            self.assertEqual((install / 'state/identity.json').read_text(), identity)
            if failure:
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertNotIn('已启动并设为开机自启'.encode(), result.stdout)
                self.assertNotIn('常用命令'.encode(), result.stdout)
                if failure == 'existing':
                    self.assertEqual(service.read_text(), 'do not touch')
                if failure == 'symlink':
                    self.assertTrue(service.is_symlink())
                    self.assertFalse((root / 'missing').exists())
                if failure in ('nonroot', 'pending', 'unsupported-log'):
                    self.assertFalse(service.exists())
            else:
                self.assertEqual(result.returncode, 0, result.stderr.decode())
                self.assertIn(f'[2/2] 配置并启动 {manager} 服务'.encode(), result.stdout)
                self.assertIn('已启动并设为开机自启'.encode(), result.stdout)
                self.assert_commands(result.stdout.replace(os.fsencode(root), b''), manager, log_mode)
                self.assertTrue(service.exists())
                self.assertIn(str(install), service.read_text())
                self.assertEqual(service.stat().st_mode & 0o777, 0o644 if manager == 'systemd' else 0o755)
                if manager == 'openrc':
                    current = service.read_text()
                    self.assertNotIn('output_logger=', current)
                    self.assertIn('export VIORKA_OPENRC_SYSLOG=1', current)
                    dynamic = current.replace('export VIORKA_OPENRC_SYSLOG=1\n', f'''# Check the active binary so pinned versions and rollback keep their log path.
if [ "$({agent} version --openrc-syslog 2>/dev/null)" = openrc.syslog.v1 ]; then
    export VIORKA_OPENRC_SYSLOG=1
else
    output_logger="logger -t viorka-agent"
fi
''')
                    service.write_text(dynamic)
                    saved_digest = install / '.agent-service-sha256'
                    if signed:
                        saved_digest.write_text(hashlib.sha256(service.read_bytes()).hexdigest() + '\n')
                    failure_result = subprocess.run(['sh', str(local), 'service'], env=dict(env, FAILURE='rollback'), capture_output=True, timeout=10)
                    self.assertNotEqual(failure_result.returncode, 0)
                    self.assertEqual(service.read_text(), dynamic)
                    if signed:
                        self.assertEqual(saved_digest.read_text().strip(), hashlib.sha256(service.read_bytes()).hexdigest())
                    subprocess.run(['sh', str(local), 'service'], env=env, check=True, capture_output=True, timeout=10)
                    self.assertEqual(service.read_text(), current)
                    external = current.replace('export VIORKA_OPENRC_SYSLOG=1', 'output_logger="logger -t viorka-agent"')
                    target = install / ('viorka-agent-supervisor' if signed else 'viorka-agent')
                    args = 'update-supervisor' if signed else f'run --config {install}/agent.json'
                    dual = external.replace(f'agent={target}\ncommand=/bin/sh', f'command={target}')
                    dual = re.sub(r'^command_args=.*$', f'command_args="{args}"', dual, flags=re.MULTILINE)
                    dual = dual.replace('"$agent"', '"$command"').replace(
                        'output_logger="logger -t viorka-agent"',
                        'output_logger="logger -t viorka-agent"\nerror_logger="logger -t viorka-agent"')
                    legacy_end = dual.index('\n}', dual.index('start_pre()')) + 3
                    prior_calls = calls.read_bytes()
                    for obsolete in (external, dual, dual[:legacy_end]):
                        service.write_text(obsolete)
                        result = subprocess.run(['sh', str(local), 'service'], env=env, capture_output=True, timeout=10)
                        self.assertNotEqual(result.returncode, 0)
                        self.assertEqual(service.read_text(), obsolete)
                        self.assertEqual(calls.read_bytes(), prior_calls)
                    service.write_text(current)
                supervisor = install / 'viorka-agent-supervisor'
                digest = install / '.agent-service-sha256'
                if signed:
                    self.assertEqual(supervisor.read_bytes(), agent.read_bytes())
                    self.assertEqual(supervisor.stat().st_mode & 0o777, 0o700)
                    self.assertEqual(digest.read_text().strip(),
                                     hashlib.sha256(service.read_bytes()).hexdigest())
                    self.assertIn('update-supervisor', service.read_text())
                    self.assertIn(str(supervisor), service.read_text())
                    self.assertNotIn(' config-check --config ', service.read_text())
                    # A previous Panel update can leave the supervisor on an older build.
                    supervisor.write_bytes(agent.read_bytes() + b'# prior supervisor\n')
                    if manager == 'openrc':
                        executable('ln', 'exit 1\n')  # Exercise copy fallback on filesystems without links.
                if manager == 'openrc':
                    subprocess.run(['sh', '-n', str(service)], check=True)
                else:
                    self.assertIn('enable --now viorka-agent.service', calls.read_text())

                curl = bin_dir / 'curl'
                curl.write_text(f'''#!{sys.executable}
import hashlib, os, pathlib, sys
args=sys.argv[1:]
if os.environ['FAILURE']=='download': sys.exit(22)
data=b'#!/bin/sh\\n# new release\\nif [ "$1 $2" = "version --openrc-syslog" ]; then echo openrc.syslog.v1; exit 0; fi\\n[ "$1" != version ] || echo "viorka-agent 0.1.0 (linux/amd64)"\\nexit 0\\n'
if os.environ['SIGNED']=='1':
    data=data.replace(b'\\nexit 0', b'\\n[ "$1 $2" != "update-supervisor --supported" ] || echo agent.update.v1\\nexit 0')
if args[-1].endswith('.sha256'): data=(hashlib.sha256(data).hexdigest()+'\\n').encode()
pathlib.Path(args[args.index('--output')+1]).write_bytes(data)
''')
                curl.chmod(0o700)
                initial_service = service.read_bytes()
                initial_config = (install / 'agent.json').read_bytes()
                command = ['sh', str(local), 'install', '--version=v0.1.0']
                attempts = [(failure, signed) for failure in ('download', 'upgrade', 'rollback', '', 'rollback', '')]
                if log_mode == 'missing':
                    attempts.insert(2, ('upgrade', not signed))  # Switch the service entry point.
                artifacts = (supervisor, digest)
                for upgrade_failure, candidate_signed in attempts:
                    Path(env['MARKER']).unlink(missing_ok=True)
                    before = {p: (p.read_bytes(), p.stat().st_mode) for p in artifacts if p.exists()}
                    old_binary = agent.read_bytes()
                    current_version = '0.1.0' if b'new release' in old_binary else '0.0.9'
                    same_version = current_version == '0.1.0'
                    if same_version:
                        previous_binary = (install / 'viorka-agent.previous').read_bytes()
                    prior_calls = calls.read_text()
                    result = subprocess.run(command, env=dict(env, FAILURE=upgrade_failure, SIGNED=str(int(candidate_signed))),
                                            capture_output=True, timeout=15)
                    self.assertEqual(result.returncode == 0, not upgrade_failure, result.stderr.decode())
                    self.assertIn(f'当前版本（磁盘）  v{current_version} (linux/amd64)'.encode(), result.stdout)
                    self.assertIn('目标版本          v0.1.0 (linux/amd64)'.encode(), result.stdout)
                    restart_progress = f'[{2 if same_version else 5}/{2 if same_version else 5}] 配置并重启 {manager} 服务'.encode()
                    self.assertEqual(restart_progress in result.stdout, upgrade_failure != 'download')
                    self.assertEqual(service.read_bytes(), initial_service)
                    self.assertEqual((install / 'agent.json').read_bytes(), initial_config)
                    self.assertEqual((install / 'state/identity.json').read_text(), identity)
                    self.assertFalse(list(install.glob('.install-*')))
                    self.assertFalse(list(install.glob('.service-rollback-*')))
                    if same_version:
                        self.assertIn('跳过下载'.encode(), result.stdout)
                        self.assertEqual((install / 'viorka-agent.previous').read_bytes(), previous_binary)
                    if upgrade_failure:
                        self.assertNotRegex(result.stdout.decode(), r'==> (更新完成|已是目标版本)')
                        self.assertIn('失败'.encode(), result.stderr)
                        self.assertNotIn(b'\x1b', result.stderr)
                        self.assertEqual(agent.read_bytes(), old_binary)
                        self.assertEqual({p: (p.read_bytes(), p.stat().st_mode) for p in artifacts if p.exists()}, before)
                        if upgrade_failure in ('upgrade', 'rollback'):
                            self.assertEqual('已恢复旧 Agent 二进制'.encode() in result.stderr, not same_version)
                            restart = 'restart viorka-agent.service' if manager == 'systemd' else 'viorka-agent restart'
                            self.assertEqual(calls.read_text().count(restart) - prior_calls.count(restart), 2)
                            if upgrade_failure == 'upgrade':
                                self.assertIn('已重新启动 Agent 服务，状态检查通过'.encode(), result.stderr)
                            if signed != candidate_signed and manager == 'systemd':
                                events = calls.read_text()[len(prior_calls):].splitlines()
                                self.assertEqual([e for e in events if e in ('daemon-reload', restart)],
                                                 ['daemon-reload', restart, 'daemon-reload', restart])
                            if upgrade_failure == 'rollback':
                                self.assertIn('旧 Agent 服务恢复失败'.encode(), result.stderr)
                    self.assertNotIn('sing-box', calls.read_text())
                    self.assertNotIn('xray', calls.read_text())
                    if not upgrade_failure:
                        self.assertIn(b'new release', agent.read_bytes())
                        if signed:
                            self.assertEqual(supervisor.read_bytes(), agent.read_bytes())
                            self.assertEqual(digest.read_text().strip(), hashlib.sha256(service.read_bytes()).hexdigest())
                        title = '已是目标版本 (v0.1.0)' if same_version else '更新完成 (v0.0.9 -> v0.1.0)'
                        self.assertIn(title.encode(), result.stdout)
                        self.assert_commands(result.stdout.replace(os.fsencode(root), b''), manager, log_mode, brief=True)
                self.assertNotIn('syslog start', calls.read_text())
                self.assertNotIn('busybox syslogd', calls.read_text())

    def assert_commands(self, output, manager, log_mode, brief=False):
        for action in ('start', 'stop', 'restart', 'status'):
            command = f'systemctl {action} viorka-agent' if manager == 'systemd' else f'rc-service viorka-agent {action}'
            self.assertEqual(command.encode() in output, action == 'status' or not brief)
        if manager == 'systemd':
            self.assertIn(b'journalctl -u viorka-agent -n 100 --no-pager', output)
            self.assertIn(b'journalctl -u viorka-agent -f', output)
            self.assertNotIn(b'rc-service', output)
        else:
            log_commands = (
                (b"grep 'viorka-agent' /var/log/messages | tail -n 100", ('file', 'both')),
                (b"tail -f /var/log/messages | grep 'viorka-agent'", ('file', 'both')),
                (b"logread | grep 'viorka-agent' | tail -n 100", ('memory', 'both')),
                (b"logread -f | grep 'viorka-agent'", ('memory', 'both')),
                (b'rc-service syslog start', ('syslog-service',)),
                (b'busybox syslogd -O /var/log/messages', ('busybox',)),
                (b"tail -F /var/log/messages | grep 'viorka-agent'", ('busybox',)),
                ('请检查 syslog 配置中的实际日志去向'.encode(), ('custom',)),
                ('请启用系统 syslog 服务'.encode(), ('missing',)),
                ('/dev/log 已被占用'.encode(), ('occupied', 'linked-file', 'dangling')),
            )
            for command, modes in log_commands:
                self.assertEqual(command in output, log_mode in modes, output.decode())
            self.assertEqual('缺少 /dev/log 套接字'.encode() in output,
                             log_mode in ('missing', 'syslog-service', 'busybox'))
            self.assertNotIn(b'logread probe output', output)
            self.assertNotIn(b'systemctl', output)
        self.assertEqual(b"install.sh' | sh -s -- install\n" in output, not brief)
        self.assertEqual(b'curl -fsSL' in output, not brief)
        self.assertNotIn(b'--url=', output)
        self.assertNotIn(b'--token=', output)
        self.assertNotIn(b'--foreground', output)
        self.assertIn(b'Panel connected; session established', output)

    def test_signed_service_templates(self):
        for manager in ('systemd', 'openrc'):
            with self.subTest(manager=manager):
                self.exercise(manager, signed=True)

    def test_service_modes(self):
        for manager in ('systemd', 'openrc'):
            for failure in ('', 'nonroot', 'existing', 'symlink', 'start', 'status', 'pending'):
                with self.subTest(manager=manager, failure=failure):
                    self.exercise(manager, failure)

    def test_openrc_log_commands(self):
        for log_mode in ('file', 'memory', 'both', 'custom', 'syslog-service', 'busybox',
                         'occupied', 'linked-file', 'dangling'):
            with self.subTest(log_mode=log_mode):
                self.exercise('openrc', log_mode=log_mode)

    def test_openrc_rejects_binary_without_native_syslog(self):
        self.exercise('openrc', failure='unsupported-log')


class ProbeServiceFixture(unittest.TestCase):
    """Run the real installer against a temporary filesystem and offline payload."""
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = root = Path(temp.name).resolve()
        self.home = root / 'root'
        self.install = self.home / '.viorka-agent'
        self.service = root / 'etc/init.d/viorka-agent'
        self.link = root / 'etc/rc.d/S99viorka-agent'
        self.calls = root / 'calls'
        self.runtime = root / 'instance'
        for d in ('root', 'bin', 'etc/init.d', 'etc/rc.d', 'lib/functions', 'proc/1', 'proc/self'):
            (root / d).mkdir(parents=True)
        (root / 'proc/1/comm').write_text('procd\n')
        (root / 'proc/self/exe').symlink_to('/bin/sh')
        (root / 'lib/functions/procd.sh').touch()
        self.calls.touch()
        self.script = root / 'install.sh'
        script = re.sub(r'/(?:\.dockerenv|root|etc|run|proc|lib/functions|(?:usr/)?s?bin/ubus|var/lib)\b',
                        lambda m: str(root) + m[0], (ROOT / 'install.sh').read_text())
        self.script.write_text(script.replace('remaining=145', 'remaining=2'))

        def tool(name, body, interpreter='/bin/sh'):
            path = root / 'bin' / name
            path.write_text(f'#!{interpreter}\n' + body)
            path.chmod(0o700)

        tool('id', 'echo 0')
        tool('uname', 'case "$1" in -s) echo Linux;; *) echo aarch64;; esac')
        tool('stat', 'case "$2" in %u) echo 0;; %a) echo 700;; esac')
        tool('sleep', 'exit 0')
        tool('flock', 'exit 0')
        tool('tr', '''if [ "$2" = '[:space:]' ]; then cat; else exec /usr/bin/tr "$@"; fi''')
        # BusyBox without -k must still bound commands, including the version check.
        tool('timeout', '''[ "$1" != -k ] || exit 1
if [ "$1" = -s ]; then [ "$2" = KILL ] || exit 1; shift 2; fi
shift
exec "$@"
''')
        tool('ubus', '''[ "$1 $2 $3" = "call service list" ] && [ "$FAIL" != ubus ] || exit 1
if [ -f "$ROOT/instance" ]; then cat "$ROOT/instance"; else printf '{\\n\\t\\n}\\n'; fi
''')
        tool('jsonfilter', '''import json, sys
instance = json.load(sys.stdin)['viorka-agent']['instances']['instance1']
field = sys.argv[-1].split('.')[-1]
if field == 'command[*]':
    print(*instance['command'], sep='\\n')
elif field in ('running', 'pid'):
    print(json.dumps(instance[field]))
else:
    sys.exit(1)
''', sys.executable)
        (root / 'etc/rc.common').write_text('''set -eu
. "$1"
echo "$2" >> "$ROOT/calls"
[ "$2" != "$FAIL" ] || exit 1
procd_open_instance() { :; }
procd_set_param() {
    if [ "$1" = command ]; then
        if [ "$#" -eq 3 ]; then
            command=$(printf '"%s","%s"' "$2" "$3")
            mkdir -p "$ROOT/proc/123"
            ln -sf "$ROOT/root/.viorka-agent/viorka-agent" "$ROOT/proc/123/exe"
            ready=123
            if [ "$FAIL" = unready ]; then ready=321; fi
            echo "$ready" > "$ROOT/root/.viorka-agent/.agent-ready"
        else
            command=$(printf '"%s","%s","%s","%s"' "$2" "$3" "$4" "$5")
        fi
        printf '{"viorka-agent":{"instances":{"instance1":{"command":[%s],"running":%s,"pid":123}}}}' \\
            "$command" "$running" > "$ROOT/instance"
    fi
}
procd_close_instance() { :; }
cd "$ROOT/etc/rc.d"
case "$2" in
    enable) for f in S${START}viorka-agent K${STOP}viorka-agent; do ln -sf ../init.d/viorka-agent "$f"; done ;;
    enabled) test -L S${START}viorka-agent ;;
    start)
        running=true
        if [ "$FAIL" = dead ]; then running=false; fi
        if [ "$FAIL" = dead-update ] && [ ! -f "$ROOT/failed" ]; then touch "$ROOT/failed"; running=false; fi
        if [ "$FAIL" = update ] && [ ! -f "$ROOT/failed" ]; then touch "$ROOT/failed"; exit 1; fi
        start_service ;;
    stop) if [ "$FAIL" != stuck ]; then rm -f "$ROOT/instance" "$ROOT/proc/123/exe"; fi ;;
    disable) rm -f S${START}viorka-agent K${STOP}viorka-agent ;;
    *) exit 1 ;;
esac
''')
        tool('curl', '''set -eu
while [ "$1" != --output ]; do shift; done
case "$3" in
    *.sha256) sha256sum < "$ROOT/payload" | cut -d ' ' -f 1 > "$2" ;;
    *) cp "$ROOT/payload" "$2" ;;
esac
''')
        (root / 'payload').write_text('''#!/bin/sh
set -eu
case "$1" in
    version) echo 'viorka-agent 0.1.0 (linux/arm64)' ;;
    config-check)
        if [ "${4:-}" = --require-probe-only ]; then grep -q '"probe_only":true' "$3"; fi ;;
    run) test -f state/identity.json ;;
    register)
        [ "$4" = --token-stdin ] && [ "$(wc -c | tr -d ' ')" = 64 ] || exit 1
        echo register >> "$ROOT/calls"
        echo '{"node_id":"router"}' > state/identity.json ;;
    update-supervisor) echo agent.update.v1 ;;
    *) exit 1 ;;
esac
''')

    def invoke(self, *args, failure='', ok=True):
        env = dict(os.environ, ROOT=str(self.root), HOME=str(self.home), FAIL=failure,
                   PATH=f'{self.root}/bin:' + os.environ['PATH'])
        token = 'f' * 64
        result = subprocess.run(['sh', str(self.script), *args], env=env, input=token + '\n',
                                capture_output=True, text=True, start_new_session=True, timeout=15)
        self.assertNotIn(token, result.stdout + result.stderr)
        self.assertEqual(result.returncode == 0, ok, result.stdout + result.stderr)
        return result

    first = ('install', '--version=v0.1.0', '--url=https://panel.example', '--token-stdin')


class RelayConntrack(ProbeServiceFixture):
    """Run a new service install with procfs, modprobe and init all confined to the fixture."""

    def setUp(self):
        super().setUp()
        self.script.write_text(re.sub(r'/(?:usr/)?sbin/(?:modprobe|openrc-run)\b',
                                      lambda m: str(self.root) + m[0], self.script.read_text()))
        for d in ('run/systemd/system', 'etc/systemd/system', 'sbin', 'proc/self/ns', 'proc/sys/net/netfilter'):
            (self.root / d).mkdir(parents=True)
        (self.root / 'proc/1/comm').write_text('systemd\n')
        (self.root / 'proc/self/ns/pid').symlink_to('pid:[4026531836]')
        self.counter = self.root / 'proc/sys/net/netfilter/nf_conntrack_count'
        self.modules = self.root / 'proc/modules'
        self.modules.touch()
        self.conf = self.root / 'etc/modules-load.d/viorka-conntrack.conf'
        self.loader = self.root / 'sbin/modprobe'
        self.loader.write_text('''#!/bin/sh
echo "modprobe $*" >> "$ROOT/calls"
[ "$*" = "-b nf_conntrack" ] || exit 2
case "$FAIL" in denied) exit 1;; blacklist) exit 0;; esac
echo 0 > "$ROOT/proc/sys/net/netfilter/nf_conntrack_count"
echo "nf_conntrack 100 0 - Live" > "$ROOT/proc/modules"
''')
        self.loader.chmod(0o755)
        ctl = self.root / 'bin/systemctl'
        ctl.write_text('''#!/bin/sh
case "$1" in
    show) [ "$4" != LoadState ] || echo not-found ;;
    enable) echo start >> "$ROOT/calls"; [ "$FAIL" != start ] ;;
esac
''')
        ctl.chmod(0o755)

    def test_load_before_agent_start_and_persist(self):
        self.invoke(*self.first)
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'modprobe -b nf_conntrack', 'start'])
        self.assertEqual(self.conf.read_text(), 'nf_conntrack\n')
        self.assertEqual(self.conf.stat().st_mode & 0o777, 0o644)

    def test_openrc_realm(self):
        (self.root / 'run/systemd/system').rmdir()
        (self.root / 'run/openrc').mkdir()
        for path in ('sbin/openrc-run', 'bin/rc-service', 'bin/rc-update', 'bin/supervise-daemon'):
            tool = self.root / path
            tool.write_text('#!/bin/sh\nexit 0\n')
            tool.chmod(0o755)
        payload = self.root / 'payload'
        payload.write_text(payload.read_text().replace('version) echo', '''version)
        if [ "${2:-}" = --openrc-syslog ]; then echo openrc.syslog.v1; exit; fi
        echo'''))
        self.invoke(*self.first, '--engine=realm')
        self.assertEqual(self.conf.read_text(), 'nf_conntrack\n')

    def test_preloaded_module_keeps_admin_config(self):
        self.counter.write_text('42\n')
        self.modules.write_text('nf_conntrack 100 0 - Live\n')
        self.conf.parent.mkdir()
        self.conf.write_text('# local\nnf_conntrack\n')
        self.invoke(*self.first)
        self.assertNotIn('modprobe', self.calls.read_text())
        self.assertEqual(self.conf.read_text(), '# local\nnf_conntrack\n')

    def test_builtin_needs_no_boot_file(self):
        self.counter.write_text('0\n')
        self.invoke(*self.first)
        self.assertNotIn('modprobe', self.calls.read_text())
        self.assertFalse(self.conf.exists())

    def test_no_host_changes_on_other_profiles_or_container(self):
        for mode in ('--engine=sing-box', '--engine=xray', '--probe-only', '--skip-conntrack', '--foreground', 'container'):
            with self.subTest(mode=mode):
                if mode == 'container':
                    (self.root / 'run/systemd/container').write_text('lxc\n')
                self.invoke(*self.first, *([] if mode == 'container' else [mode]))
                self.assertNotIn('modprobe', self.calls.read_text())
                self.assertFalse(self.conf.exists())
                shutil.rmtree(self.install)
                (self.root / 'etc/systemd/system/viorka-agent.service').unlink(missing_ok=True)

    def test_optional_failure_does_not_claim_success(self):
        for failure, reason in (('denied', 'modprobe 加载失败'), ('blacklist', '模块禁用策略'),
                                ('missing', '未找到可执行的 modprobe')):
            with self.subTest(failure=failure):
                if failure == 'missing':
                    self.loader.unlink()
                result = self.invoke(*self.first, failure=failure)
                self.assertIn('无法启用 nf_conntrack', result.stderr)
                self.assertIn(reason, result.stderr)
                self.assertNotIn('已加载 nf_conntrack', result.stdout)
                self.assertFalse(self.conf.exists())
                shutil.rmtree(self.install)
                (self.root / 'etc/systemd/system/viorka-agent.service').unlink()

    def test_upgrade_reusing_config_does_not_change_host(self):
        (self.install / 'state').mkdir(parents=True)
        (self.install / 'agent.json').write_text('{"engine":"realm"}')
        (self.install / 'state/identity.json').write_text('{"node_id":"router"}')
        self.invoke('install', '--version=v0.1.0')
        self.assertEqual(self.calls.read_text().splitlines(), ['start'])
        self.assertFalse(self.conf.exists())

    def test_rejected_registration_does_not_change_host(self):
        payload = self.root / 'payload'
        payload.write_text(payload.read_text().replace('register)', 'register) exit 1;'))
        self.invoke(*self.first, ok=False)
        self.assertFalse(self.calls.read_text())
        self.assertFalse(self.conf.exists())

    def test_no_persistent_change_if_activation_fails(self):
        self.invoke(*self.first, failure='start', ok=False)
        self.assertFalse(self.conf.exists())

    def test_refuse_dangling_symlink(self):
        self.conf.parent.mkdir()
        target = self.root / 'must-not-create'
        self.conf.symlink_to(target)
        result = self.invoke(*self.first)
        self.assertIn('未确认开机加载', result.stderr)
        self.assertTrue(self.conf.is_symlink())
        self.assertFalse(target.exists())


class ContainerServices(ProbeServiceFixture):
    def setUp(self):
        super().setUp()
        (self.root / 'proc/1/comm').write_text('sh\n')
        for process in ('1', 'self'):
            (self.root / 'proc' / process / 'ns').mkdir()

        payload = self.root / 'payload'
        payload.write_text(payload.read_text().replace('    run)', """    container-service)
        case "$2" in
            --supported) [ "$FAIL" != unsupported ] && echo container.service.v1 ;;
            status)
                if [ "$FAIL" = mismatch ]; then echo "container process executable mismatch" >&2; exit 1; fi
                [ -f "$ROOT/running" ] || exit 3 ;;
            start|restart)
                if [ "$FAIL" = crash ]; then echo "signal: segmentation fault" >&2; exit 1; fi
                if [ "$FAIL" = logged ]; then echo "start failed" > container.log; exit 1; fi
                if [ "$FAIL" = upgrade ] && [ ! -f "$ROOT/failed" ]; then touch "$ROOT/failed"; exit 1; fi
                touch "$ROOT/running"
                echo "$2" >> "$ROOT/calls" ;;
            stop)
                [ "$FAIL" != stop ] || exit 1
                rm -f "$ROOT/running"
                echo stop >> "$ROOT/calls" ;;
            *) exit 1 ;;
        esac ;;
    run)"""))

    def namespace(self, init, current):
        for process, target in [('1', init), ('self', current)]:
            link = self.root / 'proc' / process / 'ns/pid'
            link.unlink(missing_ok=True)
            if target:
                link.symlink_to(target)

    def test_private_pid_namespace(self):
        self.namespace('pid:[4026532209]', 'pid:[4026532209]')
        result = self.invoke(*self.first, '--engine=xray')
        self.assertIn('已在当前容器后台运行', result.stdout)
        self.assertEqual(json.loads((self.install / 'agent.json').read_text())['engine'], 'xray')
        self.assertTrue((self.install / '.container-service').is_file())
        self.invoke('uninstall')
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'start', 'stop'])
        self.assertTrue((self.install / 'state/identity.json').is_file())

    def test_start_failure_preserves_registration_and_checks_log(self):
        self.namespace('pid:[4026532209]', 'pid:[4026532209]')
        result = self.invoke(*self.first, failure='crash', ok=False)
        self.assertIn('signal: segmentation fault', result.stderr)
        self.assertIn('尚无可用日志', result.stderr)
        self.assertNotIn('请查看', result.stderr)
        self.assertTrue((self.install / 'state/identity.json').is_file())
        result = self.invoke('install', '--version=v0.1.0', failure='logged', ok=False)
        self.assertIn(str(self.install / 'container.log'), result.stderr)
        self.assertEqual(self.calls.read_text().splitlines(), ['register'])

    def prepare_upgrade(self):
        self.namespace('pid:[4026532209]', 'pid:[4026532209]')
        self.invoke(*self.first)
        agent = self.install / 'viorka-agent'
        # Simulate a legacy controller that sees only PRoot's loader.
        agent.write_text(agent.read_text().replace('status)', 'status) exit 1'))
        payload = self.root / 'payload'
        payload.write_text(payload.read_text().replace('0.1.0', '0.1.1'))
        return agent

    def test_upgrade_uses_verified_controller_and_preserves_identity(self):
        agent = self.prepare_upgrade()
        old = agent.read_bytes()
        identity = (self.install / 'state/identity.json').read_bytes()
        result = self.invoke('install', '--version=v0.1.1')
        self.assertNotIn('未检测到正在运行', result.stdout)
        self.assertIn('已核实容器 Agent 正在运行', result.stdout)
        self.assertEqual(agent.read_bytes(), (self.root / 'payload').read_bytes())
        self.assertEqual((self.install / 'viorka-agent.previous').read_bytes(), old)
        self.assertEqual((self.install / 'state/identity.json').read_bytes(), identity)
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'start', 'restart'])

    def enable_signed_container(self):
        payload = self.root / 'payload'
        payload.write_text(payload.read_text().replace(
            'update-supervisor) echo agent.update.v1',
            'update-supervisor) if [ "$2" = --container ]; then echo container.update.v1; else echo agent.update.v1; fi'))

    def test_signed_container_migration_and_uninstall(self):
        agent = self.prepare_upgrade()
        marker = self.install / '.container-service'
        supervisor = self.install / 'viorka-agent-supervisor'
        digest = self.install / '.agent-service-sha256'
        identity = (self.install / 'state/identity.json').read_bytes()
        self.assertFalse(supervisor.exists())  # --supported without --container
        self.enable_signed_container()
        self.invoke('install', '--version=v0.1.1')
        self.assertEqual(marker.read_text(), '# Managed exclusively by Viorka Agent\ncontainer agent update-supervisor\n')
        self.assertEqual(digest.read_text().strip(), hashlib.sha256(marker.read_bytes()).hexdigest())
        self.assertEqual(supervisor.read_bytes(), agent.read_bytes())
        self.assertFalse(supervisor.samefile(agent))
        self.invoke('install', '--version=v0.1.1')
        self.invoke('uninstall', '--agent-only')
        self.assertEqual(self.calls.read_text().splitlines(),
                         ['register', 'start', 'stop', 'restart', 'stop', 'restart', 'stop'])
        self.assertEqual((self.install / 'state/identity.json').read_bytes(), identity)
        for path in (marker, supervisor, digest, agent):
            self.assertFalse(path.exists())

    def test_signed_container_failed_migration_restores_direct_service(self):
        agent = self.prepare_upgrade()
        old = agent.read_bytes()
        marker = self.install / '.container-service'
        template = marker.read_bytes()
        self.enable_signed_container()
        result = self.invoke('install', '--version=v0.1.1', failure='upgrade', ok=False)
        self.assertIn('回滚：已重新启动 Agent 服务', result.stderr)
        self.assertEqual(agent.read_bytes(), old)
        self.assertEqual(marker.read_bytes(), template)
        for name in ('viorka-agent-supervisor', '.agent-service-sha256'):
            self.assertFalse((self.install / name).exists())

    def test_signed_container_refuses_modified_service(self):
        self.namespace('pid:[4026532209]', 'pid:[4026532209]')
        self.enable_signed_container()
        self.invoke(*self.first)
        marker = self.install / '.container-service'
        self.assertIn('update-supervisor', marker.read_text())
        marker.write_text(marker.read_text() + 'extra\n')
        self.invoke('install', '--version=v0.1.0', ok=False)
        self.invoke('uninstall', '--agent-only', ok=False)
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'start'])

    def test_mismatch_rejected_before_swap_or_restart(self):
        agent = self.prepare_upgrade()
        original = agent.stat().st_ino
        result = self.invoke('install', '--version=v0.1.1', failure='mismatch', ok=False)
        self.assertIn('container process executable mismatch', result.stderr)
        self.assertIn('未替换程序', result.stderr)
        self.assertNotIn('回滚', result.stderr)
        self.assertEqual(agent.stat().st_ino, original)
        self.assertFalse((self.install / 'viorka-agent.previous').exists())
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'start'])

    def test_unmanaged_agent_rejected_before_swap(self):
        agent = self.prepare_upgrade()
        (self.root / 'running').unlink()
        proc = self.root / 'proc/123'
        proc.mkdir()
        (proc / 'exe').symlink_to(agent)
        result = self.invoke('install', '--version=v0.1.1', ok=False)
        self.assertIn('未由容器服务管理', result.stderr)
        self.assertFalse((self.install / 'viorka-agent.previous').exists())
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'start'])

    def test_failed_upgrade_keeps_stopped_service_stopped(self):
        agent = self.prepare_upgrade()
        old = agent.read_bytes()
        (self.root / 'running').unlink()
        result = self.invoke('install', '--version=v0.1.1', failure='upgrade', ok=False)
        self.assertIn('已恢复旧 Agent 二进制', result.stderr)
        self.assertEqual(agent.read_bytes(), old)
        self.assertFalse((self.root / 'running').exists())
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'start'])

    def test_copy_backup_stops_before_swap_and_restores_on_failure(self):
        agent = self.prepare_upgrade()
        old = agent.read_bytes()
        link = self.root / 'bin/ln'
        link.write_text('#!/bin/sh\nexit 1\n')
        link.chmod(0o700)
        result = self.invoke('install', '--version=v0.1.1', failure='stop', ok=False)
        self.assertIn('未替换程序', result.stderr)
        self.assertEqual(agent.read_bytes(), old)
        self.assertTrue((self.root / 'running').exists())
        result = self.invoke('install', '--version=v0.1.1', failure='upgrade', ok=False)
        self.assertIn('回滚：已重新启动 Agent 服务', result.stderr)
        self.assertEqual(agent.read_bytes(), old)
        self.assertTrue((self.root / 'running').exists())
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'start', 'stop', 'restart'])

    def test_interrupted_swap_stops_before_replacing_previous(self):
        agent = self.prepare_upgrade()
        previous = self.install / 'viorka-agent.previous'
        previous.write_bytes(b'active image')
        previous.chmod(0o700)
        old = agent.read_bytes()
        self.invoke('install', '--version=v0.1.1', failure='stop', ok=False)
        self.assertEqual(previous.read_bytes(), b'active image')
        self.assertEqual(agent.read_bytes(), old)
        self.invoke('install', '--version=v0.1.1')
        self.assertEqual(previous.read_bytes(), old)
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'start', 'stop', 'restart'])

    def test_unconfirmed_namespace(self):
        for init, current in [(None, None), ('pid:[4026531836]', 'pid:[4026531836]'),
                              ('pid:[4026532209]', None), ('pid:[4026532209]', 'pid:[4026532210]'),
                              ('pid:[invalid]', 'pid:[invalid]')]:
            with self.subTest(init=init, current=current):
                self.namespace(init, current)
                result = self.invoke(*self.first, ok=False)
                self.assertIn('未检测到 DSM', result.stderr)
                self.assertFalse(self.install.exists())

    def test_unsupported_binary_before_registration(self):
        self.namespace('pid:[4026532209]', 'pid:[4026532209]')
        result = self.invoke(*self.first, failure='unsupported', ok=False)
        self.assertIn('pidfd', result.stderr)
        self.assertNotIn('register', self.calls.read_text())


class ProcdServices(ProbeServiceFixture):
    def assert_supervised(self):
        helper = self.install / 'viorka-agent-supervisor'
        self.assertEqual(helper.read_bytes(), (self.install / 'viorka-agent').read_bytes())
        self.assertEqual(helper.stat().st_mode & 0o777, 0o700)
        self.assertEqual(self.service.stat().st_mode & 0o777, 0o755)
        self.assertEqual((self.install / '.agent-service-sha256').read_text().strip(),
                         hashlib.sha256(self.service.read_bytes()).hexdigest())
        self.assertIn(f'{helper} config-check --config {self.install}/agent.json --require-probe-only', self.service.read_text())
        self.assertNotIn('respawn', self.service.read_text())
        instance = json.loads(self.runtime.read_text())['viorka-agent']['instances']['instance1']
        self.assertEqual(instance['command'], [str(helper), 'update-supervisor'])
        self.assertTrue(instance['running'])
        self.assertIs(json.loads((self.install / 'agent.json').read_text())['probe_only'], True)

    def test_signed_amd64_and_rollback_to_previous_supervisor(self):
        uname = self.root / 'bin/uname'
        uname.write_text(uname.read_text().replace('aarch64', 'x86_64'))
        payload = self.root / 'payload'
        payload.write_bytes(payload.read_bytes().replace(b'linux/arm64', b'linux/amd64'))
        result = self.invoke(*self.first)
        self.assertIn('已配置签名更新', result.stdout)
        self.assert_supervised()
        self.invoke('install', '--version=v0.1.0', '--foreground', ok=False)
        self.invoke('install', '--version=v0.1.0')
        self.assert_supervised()
        # A previous Panel update may have left an older helper on disk.
        helper = self.install / 'viorka-agent-supervisor'
        older = helper.read_bytes() + b'\n# original supervisor\n'
        helper.write_bytes(older)
        original = payload.read_bytes()
        payload.write_bytes(original.replace(b'0.1.0', b'0.1.1'))
        self.invoke('install', '--version=v0.1.1', failure='update', ok=False)
        self.assertEqual(helper.read_bytes(), older)
        self.assertEqual((self.install / 'viorka-agent').read_bytes(), original)
        self.assertTrue(self.runtime.exists())
        self.invoke('install', '--version=v0.1.1')
        self.assert_supervised()
        self.invoke('uninstall')
        self.assertFalse(helper.exists() or (self.install / '.agent-service-sha256').exists())
        self.assertFalse(self.link.is_symlink() or self.service.exists())

    def test_legacy_arm64_migration_and_failed_start(self):
        payload = self.root / 'payload'
        signed = payload.read_bytes()
        legacy = signed.replace(b'echo agent.update.v1', b'exit 2')
        payload.write_bytes(legacy)
        result = self.invoke(*self.first)
        self.assertIn('未配置签名更新', result.stdout)
        saved = [self.service, self.runtime, self.install / 'viorka-agent',
                 self.install / 'agent.json', self.install / 'state/identity.json']
        before = [path.read_bytes() for path in saved]
        self.assertNotIn(b'update-supervisor', before[0])
        payload.write_bytes(signed.replace(b'0.1.0', b'0.1.1'))
        for failure in ('dead-update', 'unready'):
            self.invoke('install', '--version=v0.1.1', failure=failure, ok=False)
            self.assertEqual([path.read_bytes() for path in saved], before)
            self.assertFalse((self.install / 'viorka-agent-supervisor').exists())
            self.assertFalse((self.install / '.agent-service-sha256').exists())
        self.invoke('install', '--version=v0.1.1')
        self.assert_supervised()
        self.assertEqual([path.read_bytes() for path in saved[-2:]], before[-2:])
        self.assertEqual(self.calls.read_text().splitlines().count('register'), 1)
        # Do not accept either known command with the other template.
        current = self.runtime.read_bytes()
        self.runtime.write_bytes(before[1])
        self.invoke('uninstall', ok=False)
        self.assertEqual(self.runtime.read_bytes(), before[1])
        self.runtime.write_bytes(current)
        payload.write_bytes(legacy)
        self.invoke('install', '--version=v0.1.0')
        self.assertEqual([path.read_bytes() for path in saved], before)
        self.assertFalse((self.install / 'viorka-agent-supervisor').exists())
        self.assertFalse((self.install / '.agent-service-sha256').exists())
        self.invoke('uninstall')

    def test_failed_capability_probe_and_low_flash_space(self):
        payload = self.root / 'payload'
        signed = payload.read_bytes()
        payload.write_bytes(signed.replace(b'echo agent.update.v1', b'echo agent.update.v1; exit 2'))
        self.invoke(*self.first)
        self.assertNotIn('update-supervisor', self.service.read_text())
        before = self.runtime.read_bytes()
        payload.write_bytes(signed.replace(b'0.1.0', b'0.1.1') + b'#' + b' ' * 4096)
        df = self.root / 'bin/df'
        df.write_text("#!/bin/sh\necho 'Filesystem 1024-blocks Used Available Capacity Mounted on'\necho 'overlay 2048 1020 1028 50% /'\n")
        df.chmod(0o700)
        result = self.invoke('install', '--version=v0.1.1', ok=False)
        self.assertIn('空间不足', result.stderr)
        self.assertEqual(self.runtime.read_bytes(), before)
        self.assertNotIn('stop', self.calls.read_text())
        self.assertFalse((self.install / 'viorka-agent-supervisor').exists())

    def test_mipsle_auto_selection_and_reuse(self):
        # A generic uname and an ELF32 little-endian BusyBox shell. Exercise
        # the actual hexdump fallback when present, otherwise use native od.
        command = self.root / 'bin/uname'
        command.write_text(command.read_text().replace('aarch64', 'mips'))
        if shutil.which('hexdump'):
            (self.root / 'bin/od').write_text('#!/bin/sh\nexit 1\n')
            (self.root / 'bin/od').chmod(0o700)
        header = bytearray(40)
        header[:7] = b'\x7fELF\x01\x01\x01'
        header[18] = 8
        header[37] = 16
        (self.root / 'shell').write_bytes(header)
        self.script.write_text(self.script.read_text().replace(str(self.root) + '/proc/$$/exe', str(self.root / 'shell')))
        payload = self.root / 'payload'
        payload.write_bytes(payload.read_bytes().replace(b'linux/arm64', b'linux/mipsle'))
        self.invoke(*self.first)
        self.assertTrue(self.link.is_symlink())
        self.assertFalse((self.install / 'viorka-agent-supervisor').exists())
        self.assertTrue(json.loads((self.install / 'agent.json').read_text())['probe_only'])
        payload.unlink()
        result = self.invoke('install', '--version=v0.1.0')
        self.assertIn('跳过下载', result.stdout)
        self.invoke('uninstall')
        self.assertTrue((self.install / 'state/identity.json').exists())

    def test_install_upgrade_rollback_uninstall(self):
        payload = self.root / 'payload'
        payload.write_bytes(payload.read_bytes().replace(b'echo agent.update.v1', b'exit 2'))
        result = self.invoke(*self.first)
        self.assertIn('logread', result.stdout)
        self.assertIn('procd', result.stdout)
        self.assertNotIn('rc-service', result.stdout)
        self.assertTrue(self.link.is_symlink())
        self.assertEqual(self.service.stat().st_mode & 0o777, 0o755)
        for word in ('respawn', 'killall', 'update-supervisor'):
            self.assertNotIn(word, self.service.read_text())
        self.assertFalse((self.install / 'viorka-agent-supervisor').exists())
        cfg = self.install / 'agent.json'
        self.assertIs(json.loads(cfg.read_text())['probe_only'], True)
        identity = self.install / 'state/identity.json'
        previous = self.install / 'viorka-agent'
        old = previous.read_bytes()
        payload.write_bytes(old.replace(b'0.1.0', b'0.1.1'))
        self.invoke('install', '--version=v0.1.1', failure='update', ok=False)
        self.assertEqual(previous.read_bytes(), old)
        self.assertTrue(self.runtime.exists())
        self.invoke('install', '--version=v0.1.1')
        self.assertEqual(previous.read_bytes(), payload.read_bytes())
        self.assertEqual(self.calls.read_text().splitlines().count('register'), 1)
        self.invoke('uninstall', failure='stuck', ok=False)
        self.assertTrue(previous.exists() and self.link.is_symlink())
        self.invoke('uninstall')
        self.invoke('uninstall')
        self.assertFalse(previous.exists() or self.service.exists() or self.link.is_symlink())
        self.assertEqual(json.loads(identity.read_text())['node_id'], 'router')
        self.assertIs(json.loads(cfg.read_text())['probe_only'], True)

    def test_preflight_and_ownership(self):
        self.invoke(*self.first, '--engine=realm', ok=False)
        self.invoke(*self.first, '--foreground', '--engine=xray', ok=False)
        self.invoke(*self.first, failure='ubus', ok=False)
        self.link.symlink_to('../init.d/foreign')
        self.invoke(*self.first, ok=False)
        self.assertEqual(os.readlink(self.link), '../init.d/foreign')
        self.link.unlink()
        self.assertFalse(self.install.exists())
        self.invoke(*self.first, failure='dead', ok=False)
        self.assertTrue((self.install / 'state/identity.json').exists())
        self.assertFalse(self.runtime.exists())
        self.invoke('install', '--version=v0.1.0')
        calls = self.calls.read_bytes()
        saved = self.runtime.read_text()
        self.runtime.write_text(saved.replace('/viorka-agent-supervisor"', '/other"'))
        self.invoke('uninstall', ok=False)
        self.assertEqual(self.calls.read_bytes(), calls)
        self.runtime.write_text(saved)
        self.service.write_text('# custom service\n')
        self.invoke('uninstall', ok=False)
        self.assertEqual(self.service.read_text(), '# custom service\n')
        self.assertEqual(self.calls.read_bytes(), calls)

    def test_foreground_auto_probe_converts_to_service(self):
        self.invoke(*self.first, '--foreground')
        config = self.install / 'agent.json'
        self.assertIs(json.loads(config.read_text())['probe_only'], True)
        self.invoke('service')
        self.assertTrue(self.runtime.exists())
        self.assertEqual(self.calls.read_text().splitlines().count('register'), 1)

    def test_no_init_foreground(self):
        (self.root / 'proc/1/comm').write_text('init\n')
        self.invoke(*self.first, '--foreground', '--engine=xray', ok=False)
        self.assertFalse(self.install.exists())
        self.assertNotIn('register', self.calls.read_text())
        self.invoke(*self.first, '--foreground')
        self.assertIs(json.loads((self.install / 'agent.json').read_text())['probe_only'], True)

    def test_foreground_manager_capability(self):
        (self.root / 'proc/1/comm').write_text('init\n')
        (self.root / '.dockerenv').touch()
        payload = self.root / 'payload'
        original = payload.read_text()
        payload.write_text(original.replace('version) echo', '''version)
        if [ "${2:-}" = --engine-mode ]; then echo probe-only; exit; fi
        echo'''))
        self.invoke(*self.first, '--foreground', '--engine=xray', ok=False)
        self.assertNotIn('register', self.calls.read_text())
        self.assertFalse((self.install / 'agent.json').exists())
        payload.write_text(original.replace('version) echo', '''version)
        if [ "${2:-}" = --engine-mode ]; then echo managed; exit; fi
        echo'''))
        self.invoke(*self.first, '--foreground', '--engine=xray')
        cfg = json.loads((self.install / 'agent.json').read_text())
        self.assertEqual(cfg['engine'], 'xray')
        self.assertNotIn('probe_only', cfg)

    def test_existing_install_requires_probe_only(self):
        self.invoke(*self.first, '--foreground')
        config = self.install / 'agent.json'
        original = json.loads(config.read_text())
        del original['probe_only']  # Legacy foreground installation.
        config.write_text(json.dumps(original))
        self.invoke('service', ok=False)
        self.assertFalse(self.service.exists())
        self.assertEqual(json.loads(config.read_text()), original)
        original['probe_only'] = True
        config.write_text(json.dumps(original, separators=(',', ':')))
        self.invoke('service')
        self.assertTrue(self.runtime.exists())


class DSMServices(ProbeServiceFixture):
    """DSM markers override systemd. The fake Agent holds an actual private FIFO."""
    def setUp(self):
        super().setUp()
        root = self.root
        for path in ('etc.defaults', 'usr/local/etc', 'run/systemd/system', 'etc/systemd/system'):
            (root / path).mkdir(parents=True)
        (root / 'etc.defaults/VERSION').touch()
        (root / 'etc/synoinfo.conf').touch()
        (root / 'proc/1/comm').write_text('systemd\n')
        self.service = root / 'usr/local/etc/rc.d/viorka-agent.sh'
        self.pipe = self.install / '.dsm-stop'
        script = re.sub(r'(?<![\w./])/(?:\.dockerenv|root|etc|run|proc|usr|lib/systemd|var/lib|var/packages)\b',
                        lambda m: str(root) + m[0], (ROOT / 'install.sh').read_text())
        self.script.write_text(re.sub(r'PATH=\S+ LC_ALL=C', f'PATH={root}/bin:/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C', script))
        binary = root / 'payload'
        binary.write_text(binary.read_text().replace('version) echo', '''version)
        if [ "${2:-}" = --dsm-stop ]; then echo dsm.stop.v1; exit 0; fi
        echo'''))
        (root / 'bin/stat').write_text('''#!/bin/sh
case "$2" in
    %u) echo 0 ;;
    %h) echo 1 ;;
    %a) if [ -p "$3" ]; then echo 600; else echo 700; fi ;;
esac
''')
        (root / 'bin/sleep').write_text('#!/bin/sh\nexec /bin/sleep 0.3\n')
        # Simulate Linux procfs on macOS. The Linux container test uses a real
        # Agent and procfs, including a live binary replacement.
        stub = root / 'bin/nohup'
        stub.write_text(f'#!{sys.executable}\n' + r'''
import os, pathlib, select, shutil, sys, time
root = pathlib.Path(os.environ['ROOT'])
if os.environ['FAIL'] == 'slow':
    time.sleep(0.5)
assert os.environ['VIORKA_DSM_SERVICE'] == os.environ['VIORKA_OPENRC_SYSLOG'] == '1'
assert sys.argv[2:4] == ['run', '--config']
if os.environ['FAIL'] == 'dead' or (os.environ['FAIL'] == 'update' and b'0.1.1' in pathlib.Path(sys.argv[1]).read_bytes()):
    sys.exit(1)
proc = root / 'proc' / str(os.getpid())
(proc / 'fd').mkdir(parents=True)
try:
    (proc / 'exe').symlink_to(sys.argv[1])
    (proc / 'cmdline').write_bytes(b'\0'.join(os.fsencode(x) for x in sys.argv[1:]) + b'\0')
    (proc / 'fd/3').symlink_to(pathlib.Path.cwd() / '.dsm-stop')
    with (root / 'calls').open('a') as f:
        print('start', file=f)
    if select.select([3], [], [], 30)[0]:
        assert os.read(3, 1) == b'!'
        with (root / 'calls').open('a') as f:
            print('stop', file=f)
finally:
    shutil.rmtree(proc, ignore_errors=True)
''')
        stub.chmod(0o700)
        self.addCleanup(self.stop_fixture)

    def stop_fixture(self):
        if self.pipe.is_fifo() and not self.pipe.is_symlink():
            fd = os.open(self.pipe, os.O_RDWR | os.O_NONBLOCK)
            try:
                os.write(fd, b'!')
            finally:
                os.close(fd)

    def test_install_upgrade_rollback_uninstall(self):
        result = self.invoke(*self.first)
        self.assertIn('DSM rc.d', result.stdout)
        self.assertEqual(self.service.stat().st_mode & 0o777, 0o755)
        self.assertTrue(self.pipe.is_fifo())
        self.assertFalse((self.install / 'viorka-agent-supervisor').exists())
        self.assertNotIn('kill ', self.service.read_text())
        self.assertNotIn('update-supervisor', self.service.read_text())
        config = self.install / 'agent.json'
        identity = self.install / 'state/identity.json'
        self.assertIs(json.loads(config.read_text())['probe_only'], True)
        original = identity.read_bytes()
        agent = self.install / 'viorka-agent'
        payload = self.root / 'payload'
        old = agent.read_bytes()
        payload.write_bytes(old.replace(b'0.1.0', b'0.1.1'))
        self.invoke('install', '--version=v0.1.1', failure='update', ok=False)
        self.assertEqual(agent.read_bytes(), old)
        self.assertEqual(self.calls.read_text().splitlines(), ['register', 'start', 'stop', 'start'])
        self.invoke('install', '--version=v0.1.1')
        self.assertEqual(agent.read_bytes(), payload.read_bytes())
        self.invoke('uninstall', '--foreground', ok=False)
        self.invoke('uninstall')
        self.invoke('uninstall')
        self.assertFalse(agent.exists() or self.service.exists() or self.pipe.exists())
        self.assertEqual(identity.read_bytes(), original)
        self.assertIs(json.loads(config.read_text())['probe_only'], True)
        self.assertEqual(self.calls.read_text().splitlines().count('register'), 1)

    def test_conflicts_and_failed_start(self):
        self.invoke(*self.first, '--engine=realm', ok=False)
        self.invoke(*self.first, '--foreground', '--engine=xray', ok=False)
        other = self.root / 'etc/systemd/system/viorka-agent.service'
        other.write_text('foreign service')
        self.invoke(*self.first, ok=False)
        self.assertEqual(other.read_text(), 'foreign service')
        other.unlink()
        self.service.symlink_to(self.root / 'never-created')
        self.invoke(*self.first, ok=False)
        self.assertTrue(self.service.is_symlink())
        self.service.unlink()
        self.assertFalse(self.install.exists())
        self.invoke(*self.first, failure='dead', ok=False)
        self.assertFalse(self.service.exists() or self.pipe.exists())
        self.assertTrue((self.install / 'state/identity.json').exists())
        self.invoke('service')
        calls = self.calls.read_text()
        cmdline = next((self.root / 'proc').glob('*/cmdline'))
        saved = cmdline.read_bytes()
        cmdline.write_bytes(b'foreign\0')
        self.invoke('uninstall', ok=False)
        self.invoke('install', '--version=v0.1.0', ok=False)
        cmdline.write_bytes(saved)
        script = self.service.read_bytes()
        self.service.write_text('# foreign DSM service\n')
        self.invoke('uninstall', ok=False)
        self.assertEqual(self.service.read_text(), '# foreign DSM service\n')
        self.assertEqual(self.calls.read_text(), calls)
        self.service.write_bytes(script)
        self.invoke('uninstall')

    def test_foreground_conversion(self):
        self.invoke(*self.first, '--foreground')
        cfg = self.install / 'agent.json'
        original = cfg.read_bytes()
        self.assertIs(json.loads(original)['probe_only'], True)
        cfg.write_text('{}')
        self.invoke('service', ok=False)
        self.assertEqual(cfg.read_text(), '{}')
        cfg.write_bytes(original)
        self.pipe.symlink_to(self.install / 'state/identity.json')
        self.invoke('service', ok=False)
        self.assertFalse(self.service.exists())
        self.assertTrue(self.pipe.is_symlink())
        self.pipe.unlink()
        self.invoke('service', failure='slow')
        self.invoke('uninstall')


if __name__ == '__main__':
    unittest.main()
