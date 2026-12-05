#!/usr/bin/env python3
"""Installer service filesystem/command regression; no privileged host writes.

The separate Linux smoke test exercises real service managers.
"""
import hashlib
import os
import re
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
            script = re.sub(r'/(?:\.dockerenv|root|etc|run|sbin|dev/log|var/log/messages)\b',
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
                if signed:
                    supervisor = install / 'viorka-agent-supervisor'
                    self.assertEqual(supervisor.read_bytes(), agent.read_bytes())
                    self.assertEqual(supervisor.stat().st_mode & 0o777, 0o700)
                    self.assertEqual((install / '.agent-service-sha256').read_text().strip(),
                                     hashlib.sha256(service.read_bytes()).hexdigest())
                    self.assertIn('update-supervisor', service.read_text())
                    self.assertIn(str(supervisor), service.read_text())
                    self.assertNotIn(' config-check --config ', service.read_text())
                    return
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
if args[-1].endswith('.sha256'): data=(hashlib.sha256(data).hexdigest()+'\\n').encode()
pathlib.Path(args[args.index('--output')+1]).write_bytes(data)
''')
                curl.chmod(0o700)
                initial_service = service.read_bytes()
                initial_config = (install / 'agent.json').read_bytes()
                command = ['sh', str(local), 'install', '--version=v0.1.0']
                for upgrade_failure in ('download', 'upgrade', 'rollback', '', 'rollback', ''):
                    old_binary = agent.read_bytes()
                    current_version = '0.1.0' if b'new release' in old_binary else '0.0.9'
                    same_version = current_version == '0.1.0'
                    if same_version:
                        previous_binary = (install / 'viorka-agent.previous').read_bytes()
                    prior_calls = calls.read_text()
                    result = subprocess.run(command, env=dict(env, FAILURE=upgrade_failure), capture_output=True, timeout=15)
                    self.assertEqual(result.returncode == 0, not upgrade_failure, result.stderr.decode())
                    self.assertIn(f'当前版本（磁盘）  v{current_version} (linux/amd64)'.encode(), result.stdout)
                    self.assertIn('目标版本          v0.1.0 (linux/amd64)'.encode(), result.stdout)
                    restart_progress = f'[{2 if same_version else 5}/{2 if same_version else 5}] 配置并重启 {manager} 服务'.encode()
                    self.assertEqual(restart_progress in result.stdout, upgrade_failure != 'download')
                    self.assertEqual(service.read_bytes(), initial_service)
                    self.assertEqual((install / 'agent.json').read_bytes(), initial_config)
                    self.assertEqual((install / 'state/identity.json').read_text(), identity)
                    self.assertFalse(list(install.glob('.install-*')))
                    if same_version:
                        self.assertIn('跳过下载'.encode(), result.stdout)
                        self.assertEqual((install / 'viorka-agent.previous').read_bytes(), previous_binary)
                    if upgrade_failure:
                        self.assertNotRegex(result.stdout.decode(), r'==> (更新完成|已是目标版本)')
                        self.assertIn('失败'.encode(), result.stderr)
                        self.assertNotIn(b'\x1b', result.stderr)
                        self.assertEqual(agent.read_bytes(), old_binary)
                        if upgrade_failure in ('upgrade', 'rollback'):
                            self.assertEqual('已恢复旧 Agent 二进制'.encode() in result.stderr, not same_version)
                            restart = 'restart viorka-agent.service' if manager == 'systemd' else 'viorka-agent restart'
                            self.assertEqual(calls.read_text().count(restart) - prior_calls.count(restart), 2)
                            if upgrade_failure == 'rollback':
                                self.assertIn('旧 Agent 服务恢复失败'.encode(), result.stderr)
                    self.assertNotIn('sing-box', calls.read_text())
                    self.assertNotIn('xray', calls.read_text())
                    if not upgrade_failure:
                        self.assertIn(b'new release', agent.read_bytes())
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


if __name__ == '__main__':
    unittest.main()
