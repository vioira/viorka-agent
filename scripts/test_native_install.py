"""Offline bootstrap fixtures. No service or real installer is executed."""
import os
from pathlib import Path
import plistlib
import re
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]


class Bootstrap(unittest.TestCase):
    def test_templates(self):
        src = (ROOT / "internal/probeinstall/service_unix.go").read_text()
        plist = plistlib.loads(re.search(r'const launchPlist = `([^`]+)`', src)[1].encode())
        self.assertEqual(plist["Label"], "com.vioira.viorka-agent")
        self.assertTrue(plist["RunAtLoad"])
        self.assertNotIn("KeepAlive", plist)
        self.assertEqual(plist["ProgramArguments"][1:], ["run", "--config", "/var/db/viorka-agent/agent.json"])
        rc = re.search(r'const rcScript = `([^`]+)`', src)[1]
        subprocess.run(["sh", "-n"], input=rc, text=True, check=True)
        self.assertIn("viorka_agent_enable:=YES", rc)
        self.assertIn("daemon", rc)

    def test_release(self):
        for osname, machine, arch in (("Darwin", "arm64", "arm64"), ("FreeBSD", "amd64", "amd64"),
                                      ("FreeBSD", "aarch64", "arm64"), ("Darwin", "x86_64", "amd64")):
            for fault in ("", "checksum", "version", "engine"):
                with self.subTest(os=osname, arch=arch, fault=fault):
                    self.run_fixture(osname, machine, arch, fault)

    def test_registration_prompt(self):
        for status in ('registered', 'needs-registration', 'invalid'):
            with self.subTest(status=status):
                self.run_fixture('Darwin', 'arm64', 'arm64', '', status)

    def run_fixture(self, osname, machine, arch, fault, status=None):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)

            def tool(name, text):
                path = root / name
                path.write_text(text)
                path.chmod(0o700)

            tool("id", "#!/bin/sh\necho 0\n")
            tool("uname", f'#!/bin/sh\ncase "$1" in -s) echo {osname};; *) echo {machine};; esac\n')
            tool("sysctl", "#!/bin/sh\necho 0\n")
            tool("timeout", '#!/bin/sh\nshift 3; exec "$@"\n')
            tool("sha256", f'#!{sys.executable}\nimport hashlib,sys\nprint(hashlib.sha256(sys.stdin.buffer.read()).hexdigest())\n')
            tool("curl", f"""#!{sys.executable}
import sys, pathlib, hashlib
target=pathlib.Path(sys.argv[sys.argv.index('--output')+1])
assert '/v1.0.0/viorka-agent-{osname.lower()}-{arch}' in sys.argv[-1]
data=pathlib.Path('fixture').read_bytes()
if sys.argv[-1].endswith('.sha256'):
    data=('0'*64 if '{fault}'=='checksum' else hashlib.sha256(data).hexdigest()).encode()
target.write_bytes(data)
""")
            token = "b" * 64
            output = "invalid" if fault == "version" else f"viorka-agent 1.0.0 ({osname.lower()}/{arch})"
            tool("fixture", f"""#!/bin/sh
if [ "$1" = version ]; then echo '{output}'; exit; fi
if [ "$1 $2" = 'probe-install --registration-status' ]; then echo '{status}'; exit; fi
printf '%s\\n' "$@" > args
cat > stdin
""")
            args = ["sh", str(ROOT / "install.sh"), "install", "--version=v1.0.0",
                    "--url=https://panel.test", "--token-stdin"]
            if fault == "engine":
                args.append("--engine=realm")
            if status:
                # Give the prompt a separate simulated terminal. No fixture
                # receives the token from installer stdin or process arguments.
                tool("stty", "#!/bin/sh\nexit 0\n")
                terminal = root / "terminal"
                terminal.write_text(token + "\n")
                script = (ROOT / "install.sh").read_text().replace('/dev/tty', str(terminal))
                script = script.replace('>&3', '>&2')  # Keep prompts separate from simulated input.
                (root / "install.sh").write_text(script)
                args[1] = str(root / "install.sh")
                args.remove("--token-stdin")
            r = subprocess.run(args, input="" if status else token, cwd=root, env=dict(os.environ, PATH=tmp+":"+os.environ["PATH"]),
                               text=True, capture_output=True, timeout=10)
            self.assertNotIn(token, r.stdout + r.stderr)
            self.assertEqual(r.returncode == 0, not fault and status != 'invalid', r.stderr)
            if fault or status == 'invalid':
                self.assertFalse((root / "args").exists())
            elif status == 'registered':
                self.assertEqual((root / "args").read_text().splitlines(), ["probe-install", "--url=https://panel.test"])
                self.assertEqual((root / "stdin").read_text(), "")
            else:
                self.assertEqual((root / "args").read_text().splitlines(), ["probe-install", "--url=https://panel.test", "--token-stdin"])
                self.assertEqual((root / "stdin").read_text().strip(), token)


if __name__ == "__main__":
    unittest.main()
