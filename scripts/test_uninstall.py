#!/usr/bin/env python3
"""Uninstall through a real shell/filesystem, with isolated init/proc fixtures."""
import fcntl
import os
from pathlib import Path
import pty
import re
import select
import signal
import subprocess
import sys
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[1]


class Uninstall(unittest.TestCase):
    def exercise(self, manager, scenario='', tmp_parent=None):
        with tempfile.TemporaryDirectory(dir=tmp_parent) as tmp:
            root = Path(tmp).resolve()
            home = root / 'root'
            install = home / '.viorka-agent'
            install.mkdir(parents=True)
            home.chmod(0o700)
            install.chmod(0o700)
            (install / 'state').mkdir()
            (install / 'state').chmod(0o700)
            preserved = {
                install / 'agent.json': b'preserve configuration',
                install / 'state/identity.json': b'preserve identity',
                install / 'state/journal.json': b'preserve journal',
                install / 'state/tasks.json': b'preserve node task receipts',
                install / 'state/calibration-errors.json': b'preserve calibration diagnostics',
                install / 'proxy.conf': b'preserve proxy config',
            }
            for path, data in preserved.items():
                path.write_bytes(data)
            agent = install / 'viorka-agent'
            agent.write_text('''#!/bin/sh
if [ "$1 $2" = "version --openrc-syslog" ]; then
    echo openrc.syslog.v1
fi
exit 0
''')
            agent.chmod(0o700)
            previous = install / 'viorka-agent.previous'
            previous.write_text('previous binary')
            bin_dir = root / 'bin'
            bin_dir.mkdir()

            def executable(name, text):
                path = bin_dir / name
                path.write_text('#!/bin/sh\n' + text)
                path.chmod(0o700)

            executable('uname', 'case "$1" in -s) echo Linux;; -m) echo x86_64;; esac')
            executable('id', 'if [ "$FAILURE" = nonroot ]; then echo 1000; else echo 0; fi\n')
            executable('stat', f'''exec '{sys.executable}' -c 'import os,sys; s=os.stat(sys.argv[-1]); print(0 if sys.argv[2]=="%u" else format(s.st_mode & 0o777,"o"))' "$@"\n''')
            executable('timeout', '[ "$1" != -k ] || shift 2\nshift\nexec "$@"\n')
            executable('flock', f"exec '{sys.executable}' -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_EX | fcntl.LOCK_NB)'\n")
            executable('systemctl', '''printf '%s\n' "$*" >> "$CALLS"
case "$1" in
 show)
  case "$4" in
   LoadState) if [ -f "$SERVICE" ]; then echo loaded; else echo not-found; fi;;
   FragmentPath) if [ "$FAILURE" = fragment ]; then echo /foreign.service; else echo "$SERVICE"; fi;;
   DropInPaths) if [ "$FAILURE" = dropin ]; then echo /foreign.conf; fi;;
   ActiveState)
    if [ "$FAILURE" = status ]; then exit 1; fi
    if [ "$FAILURE" = active ] || [ ! -e "$STOPPED" ]; then echo active; else echo inactive; fi;;
  esac;;
 stop) [ "$FAILURE" != stop ] || exit 1; touch "$STOPPED";;
 disable) [ "$FAILURE" != disable ] || exit 1;;
 daemon-reload) [ "$FAILURE" != reload ] || exit 1;;
esac
exit 0
''')
            executable('rc-service', '''printf '%s\n' "$*" >> "$CALLS"
case "$2" in
 stop) [ "$FAILURE" != stop ] || exit 1; touch "$STOPPED";;
 status)
  [ "$FAILURE" != status ] || exit 1
  [ "$FAILURE" != active ] || exit 0
  if [ -e "$STOPPED" ]; then exit 3; fi;;
esac
exit 0
''')
            executable('rc-update', '''printf 'rc-update %s\n' "$*" >> "$CALLS"
if [ "$1" = -a ]; then
 # Real OpenRC reports failure for runlevels without the service.
 rm -f "$RUNLEVELS"/default/viorka-agent "$RUNLEVELS"/custom/viorka-agent
 exit 1
elif [ "$1" = del ] && [ "$2" = viorka-agent ]; then
 [ "$FAILURE" != disable ] || exit 1
 [ "$FAILURE" != residual ] || exit 0
 rm "$RUNLEVELS/$3/viorka-agent"
fi
''')
            executable('supervise-daemon', 'exit 0\n')
            # Default uninstall must not fetch or execute the Agent.
            executable('curl', 'echo unexpected-download >> "$CALLS"; exit 99\n')
            service = root / ('etc/systemd/system/viorka-agent.service' if manager == 'systemd' else 'etc/init.d/viorka-agent')
            service.parent.mkdir(parents=True)
            proxy_service = service.parent / 'sing-box'
            proxy_service.write_text('unrelated service')
            preserved[proxy_service] = proxy_service.read_bytes()
            (root / ('run/systemd/system' if manager == 'systemd' else 'run/openrc')).mkdir(parents=True)
            (root / 'sbin').mkdir()
            openrc = root / 'sbin/openrc-run'
            openrc.write_text('#!/bin/sh\n')
            openrc.chmod(0o700)
            proc = root / 'proc'
            (proc / 'self').mkdir(parents=True)
            (proc / 'self/exe').symlink_to(sys.executable)
            script = (ROOT / 'install.sh').read_text()
            script = re.sub(r'/(?:\.dockerenv|root|etc|run|sbin|proc|var)\b', lambda match: str(root) + match[0], script)
            # Relocate the ancestor-walk boundary along with /etc: the host's
            # temporary directory (often /tmp, mode 1777) is outside this fixture.
            boundary = 'while [ "$path" != / ]; do'
            self.assertEqual(script.count(boundary), 1)
            script = script.replace(boundary, f'while [ "$path" != "{root}" ]; do')
            local = root / 'install.sh'
            local.write_text(script)
            calls = root / 'calls'
            env = dict(os.environ, HOME=str(home), PATH=f'{bin_dir}:' + os.environ['PATH'],
                       CALLS=str(calls), SERVICE=str(service), STOPPED=str(root / 'stopped'),
                       RUNLEVELS=str(root / 'etc/runlevels'), FAILURE='')

            def run(*args, failure=''):
                return subprocess.run(
                    ['sh', str(local), *args], env=dict(env, FAILURE=failure),
                    stdin=subprocess.DEVNULL, capture_output=True, start_new_session=True, timeout=10,
                )

            foreground = scenario.startswith('foreground')
            if not foreground:
                result = run('service')
                self.assertEqual(result.returncode, 0, result.stderr.decode())
                if manager == 'openrc':
                    levels = () if scenario == 'disabled' else ('default', 'custom')
                    for level in levels:
                        link = root / 'etc/runlevels' / level / 'viorka-agent'
                        link.parent.mkdir(parents=True)
                        link.symlink_to(service)
            update_metadata = [install / '.agent-update.json', install / '.agent-update-history.json']
            if scenario != 'orphan_engines':
                for path in update_metadata:
                    path.write_bytes(b'update transaction')
            initial_service = service.read_bytes() if service.exists() else None
            agent.write_text('#!/bin/sh\necho unexpected-agent-execution >> "$CALLS"\nexit 99\n')
            before = agent.read_bytes()
            args = ['uninstall', *(['--foreground'] if foreground or scenario == 'bypass' else [])]
            with_tty = scenario in ('select', 'probe_select', 'agent_only')
            if with_tty or scenario in ('full', 'old_agent', 'orphan_engines', 'probe_full', 'invalid_mode'):
                probe = scenario.startswith('probe_')
                preserved[install / 'agent.json'] = (
                    b'{"panel_url":"https://panel.test","node_name":"test","state_dir":"state","probe_only":'
                    + (b'true' if probe else b'false') + b'}')
                (install / 'agent.json').write_bytes(preserved[install / 'agent.json'])
                for engine in ('sing-box', 'realm'):
                    engine_dir = root / 'var/lib/viorka-engines' / engine
                    engine_dir.mkdir(parents=True)
                    (engine_dir / 'state.json').touch()
                agent.write_text(f"""#!/bin/sh
case "$1 $2" in
 'uninstall-engine --mode')
  if [ "$FAILURE" = invalid_mode ]; then exit 1; fi
  if grep -q '"probe_only":true' agent.json; then echo protected; else echo managed; fi;;
 'uninstall-engine --supported') echo local-uninstall.v1;;
 'uninstall-engine sing-box'|'uninstall-engine realm')
  echo "$*" >> "$CALLS"
  if [ "$3" = purge ]; then rm -rf '{root}/var/lib/viorka-engines/'"$2"; fi;;
 *) exit 99;;
esac
""")
                # A same-name service without state does not belong to the Agent.
                foreign = service.parent / ('viorka-engine-xray.service' if manager == 'systemd' else 'viorka-engine-xray')
                foreign.write_text('third-party service')
                if scenario in ('old_agent', 'orphan_engines'):
                    asset = root / 'release-agent'
                    asset.write_text(agent.read_text().replace('case "$1 $2" in',
                        'if [ "$1" = version ]; then echo "viorka-agent 1.0.0 (linux/amd64)"; exit 0; fi\ncase "$1 $2" in'))
                    agent.write_text('#!/bin/sh\nexit 2\n')
                    executable('uname', 'case "$1" in -s) echo Linux;; -m) echo x86_64;; esac')
                    executable('curl', f"""for url do :; done
case "$url" in
 */latest) echo https://github.com/vioira/viorka-agent/releases/tag/v1.0.0; exit;;
esac
while [ "$1" != --output ]; do shift; done
case "$url" in
 *.sha256) sha256sum < '{asset}' | cut -d' ' -f1 > "$2";;
 */viorka-agent-linux-amd64) cp '{asset}' "$2";;
 *) exit 1;;
esac
""")
                if scenario == 'orphan_engines':
                    for path in preserved:
                        if path.is_relative_to(install):
                            path.unlink()
                    (install / 'state').rmdir()
                    agent.unlink()
                    previous.unlink()
                    install.rmdir()
                if scenario == 'agent_only':
                    # Even checking --mode would execute this sentinel.
                    agent.write_bytes(before)
                    args.append('--agent-only')
                elif not with_tty:
                    args.append('--full')
                calls.write_text('')
                if scenario == 'invalid_mode':
                    result = run(*args, failure=scenario)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertEqual(calls.read_text(), '')
                    self.assertTrue(service.exists() and agent.exists())
                    return
                if with_tty:
                    pid, fd = pty.fork()
                    if pid == 0:
                        # A piped installer reads answers from its controlling terminal.
                        # The sandbox may deny the tty alias while allowing its PTY path.
                        local.write_text(script.replace('/dev/tty', os.ttyname(1)))
                        with (root / 'stdout').open('wb') as redirected:
                            os.dup2(redirected.fileno(), 1)
                        with local.open('rb') as source:
                            os.dup2(source.fileno(), 0)
                        os.execvpe('sh', ['sh', '-s', '--', *args], env)
                    status = None
                    output = b''
                    sent = False
                    try:
                        deadline = time.monotonic() + 15
                        while time.monotonic() < deadline:
                            if select.select([fd], [], [], .05)[0]:
                                try:
                                    output += os.read(fd, 8192)
                                except OSError:
                                    pass
                                if not sent and (b'[y/N]' in output or b'[Y/n]' in output):
                                    os.write(fd, b'\n' if probe else b'y\nn\n\n')
                                    sent = True
                            done, value = os.waitpid(pid, os.WNOHANG)
                            if done:
                                status = value
                                break
                    finally:
                        if status is None:
                            os.kill(pid, signal.SIGKILL)
                            os.waitpid(pid, 0)
                        os.close(fd)
                    self.assertEqual(status, 0, output.decode())
                    if scenario == 'agent_only':
                        self.assertFalse(sent, output.decode())
                        self.assertNotIn('unexpected-', calls.read_text())
                        for engine in ('sing-box', 'realm'):
                            self.assertTrue((root / 'var/lib/viorka-engines' / engine / 'state.json').exists())
                    elif probe:
                        self.assertNotIn(b'[y/N]', output)
                        self.assertNotIn('uninstall-engine', calls.read_text())
                    else:
                        self.assertIn('uninstall-engine sing-box keep', calls.read_text())
                    self.assertNotIn('uninstall-engine realm', calls.read_text())
                    for path, data in preserved.items():
                        self.assertEqual(path.read_bytes(), data)
                else:
                    result = run(*args)
                    self.assertEqual(result.returncode, 0, result.stderr.decode())
                    for engine in ('sing-box', 'realm'):
                        if probe or scenario == 'orphan_engines':
                            self.assertNotIn('uninstall-engine', calls.read_text())
                            self.assertTrue((root / 'var/lib/viorka-engines' / engine / 'state.json').exists())
                        else:
                            self.assertIn('uninstall-engine ' + engine + ' purge', calls.read_text())
                    self.assertFalse((install / 'agent.json').exists())
                    self.assertFalse((install / 'state').exists())
                    if scenario == 'orphan_engines':
                        self.assertFalse(install.exists())
                    calls.write_text('')
                    repeat = run(*args)
                    self.assertEqual(repeat.returncode, 0, repeat.stderr.decode())
                    self.assertNotIn('uninstall-engine', calls.read_text())
                for path in update_metadata:
                    self.assertFalse(path.exists())
                self.assertEqual(foreign.read_text(), 'third-party service')
                self.assertFalse(agent.exists())
                self.assertFalse(service.exists())
                return
            if scenario == 'purge_locked':
                with (install / 'state/agent.lock').open('wb') as lock:
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    result = run(*args, '--full')
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('无法锁定 Agent 状态'.encode(), result.stderr)
                for path, data in preserved.items():
                    self.assertEqual(path.read_bytes(), data)
                self.assertTrue(service.exists())
                self.assertTrue(agent.exists())
                return
            if scenario == 'custom':
                service.write_text('third-party service')
                initial_service = service.read_bytes()
            if scenario in ('symlink', 'binary_symlink'):
                target = service if scenario == 'symlink' else agent
                target.unlink()
                target.symlink_to(proxy_service)
            if scenario == 'permissions':
                agent.chmod(0o777)
            if scenario == 'service_directory_permissions':
                service.parent.chmod(0o775)
            if scenario == 'service_ancestor_permissions':
                (root / 'etc').chmod(0o757)
            if scenario == 'locked':
                (install / '.install-lock').mkdir()
            if scenario in ('running', 'foreground_running'):
                (proc / '123').mkdir()
                (proc / '123/exe').symlink_to(str(agent) + ' (deleted)')
            if scenario == 'no_proc':
                (proc / 'self/exe').unlink()
            if scenario == 'bad_args':
                calls.write_text('')
                for invalid_args in (('install', '--agent-only'), ('service', '--agent-only'),
                                     ('uninstall', '--agent-only', '--full'), ('uninstall', '--full', '--agent-only')):
                    invalid = run(*invalid_args)
                    self.assertNotEqual(invalid.returncode, 0, invalid_args)
                    self.assertIn(b'--agent-only', invalid.stderr)
                    self.assertEqual(calls.read_text(), '')
                for arg in ('--url=', '--version=', '--token=', '--ca-file=', '--reenroll-node=', '--purge'):
                    invalid = run('uninstall', arg)
                    self.assertNotEqual(invalid.returncode, 0, arg)
                    self.assertEqual(agent.read_bytes(), before)
                args.append('--url=https://localhost')
            if scenario == 'stopped':
                (root / 'stopped').touch()
            calls.write_text('')
            result = run(*args, failure=scenario)
            success = scenario in ('', 'foreground', 'stopped', 'disabled')
            self.assertEqual(result.returncode == 0, success, result.stdout.decode() + result.stderr.decode())
            for path in update_metadata:
                self.assertEqual(path.exists(), not success, path.name)
            for path, data in preserved.items():
                self.assertEqual(path.read_bytes(), data)
            self.assertNotIn('unexpected-', calls.read_text())
            self.assertNotIn('sing-box', calls.read_text())
            if scenario in ('service_directory_permissions', 'service_ancestor_permissions'):
                self.assertIn('服务目录权限不安全。'.encode(), result.stderr)
                self.assertNotIn('stop', calls.read_text())
            if success:
                if manager == 'openrc' and not foreground:
                    self.assertNotIn('rc-update -a', calls.read_text())
                    for level in levels:
                        self.assertIn(f'rc-update del viorka-agent {level}\n', calls.read_text())
                self.assertFalse(service.exists())
                self.assertFalse(agent.exists())
                self.assertFalse(previous.exists())
                self.assertFalse(list((root / 'etc/runlevels').glob('*/viorka-agent')))
                steps = re.findall(rb'\[(\d+/\d+)\]', result.stdout)
                self.assertEqual(steps, [b'1/1'] if foreground else [b'1/3', b'2/3', b'3/3'])
                self.assertIn('Agent 卸载完成'.encode(), result.stdout)
                # Repeat uninstall, including a missing binary, must be harmless.
                result = run(*args)
                self.assertEqual(result.returncode, 0, result.stderr.decode())
                if foreground:
                    self.assertEqual(calls.read_text(), '')
                else:
                    self.assertIn('跳过（无服务文件）'.encode(), result.stdout)
            else:
                self.assertNotIn('Agent 卸载完成'.encode(), result.stdout)
                self.assertTrue(previous.exists())
                if scenario == 'binary_symlink':
                    self.assertTrue(agent.is_symlink())
                else:
                    self.assertEqual(agent.read_bytes(), before)
                if scenario == 'symlink':
                    self.assertTrue(service.is_symlink())
                elif scenario == 'reload':
                    self.assertFalse(service.exists())
                    retry = run(*args)
                    self.assertEqual(retry.returncode, 0, retry.stderr.decode())
                    self.assertFalse(agent.exists())
                elif initial_service is not None:
                    self.assertEqual(service.read_bytes(), initial_service)
            if scenario != 'locked':
                self.assertFalse((install / '.install-lock').exists())

    def test_uninstall(self):
        for manager in ('systemd', 'openrc'):
            scenarios = ('select', 'agent_only', 'full', 'probe_full', 'probe_select', 'invalid_mode', 'old_agent', 'orphan_engines', 'purge_locked', '', 'stopped', 'foreground', 'foreground_running', 'custom', 'symlink',
                         'binary_symlink', 'permissions', 'locked', 'running', 'no_proc',
                         'service_directory_permissions', 'service_ancestor_permissions',
                         'bad_args', 'nonroot', 'bypass', 'stop', 'status', 'active', 'disable')
            if manager == 'systemd':
                scenarios += ('dropin', 'fragment', 'reload')
            else:
                scenarios += ('disabled', 'residual')
            for scenario in scenarios:
                with self.subTest(manager=manager, scenario=scenario):
                    self.exercise(manager, scenario)

    def test_shared_temp_parent(self):
        with tempfile.TemporaryDirectory() as tmp:
            # Reproduce a Linux /tmp parent even on hosts with a private TMPDIR.
            Path(tmp).chmod(0o1777)
            for manager in ('systemd', 'openrc'):
                with self.subTest(manager=manager):
                    self.exercise(manager, tmp_parent=tmp)


if __name__ == '__main__':
    unittest.main()
