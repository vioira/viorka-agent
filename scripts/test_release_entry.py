#!/usr/bin/env python3
"""Exercise the real Make targets with local Git and recorded build commands."""
import os
from pathlib import Path
import shutil
import signal
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]


class ReleaseEntryTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name)
        self.repo = root / "repo"
        self.repo.mkdir()
        self.trace = root / "trace"
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        self.env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, GIT_ALLOW_PROTOCOL="file",
                        TMPDIR=str(root), TRACE=str(self.trace), PATH=str(root) + os.pathsep + os.environ["PATH"])
        for tool in ("go", "gofmt"):
            path = root / tool
            path.write_text(f'#!/bin/sh\necho "{tool} $*" >> "$TRACE"\n'
                            'test "$MODE" != quick-fail\n')
            path.chmod(0o755)

        (self.repo / "scripts").mkdir()
        for name in ("Makefile", "scripts/release.py"):
            shutil.copyfile(ROOT / name, self.repo / name)
        version = self.repo / "internal/version/version.go"
        version.parent.mkdir(parents=True)
        version.write_text('package version\n\nconst Version = "0.1.0"\n')
        (self.repo / "install.sh").touch()
        # Stop at the validation boundary to avoid recursively running this suite.
        (self.repo / "scripts/validate.sh").write_text("""
echo validate >> "$TRACE"
case "$MODE" in
    fail) exit 17 ;;
    interrupt) kill -INT "$PPID" || exit 0 ;;
esac
""")
        self.git("init", "-b", "main")
        self.git("config", "user.name", "Release Test")
        self.git("config", "user.email", "test@example.invalid")
        self.git("add", ".")
        self.git("commit", "-m", "initial")
        self.head = self.git("rev-parse", "HEAD")
        self.git("clone", "--bare", ".", str(root / "remote.git"))
        self.git("remote", "add", "origin", str(root / "remote.git"))

    def git(self, *args):
        return subprocess.run(["git", *args], cwd=self.repo, env=self.env, check=True,
                              capture_output=True, text=True).stdout.strip()

    def exercise(self, target, mode="cancel"):
        result = subprocess.run(["make", target], cwd=self.repo, env=dict(self.env, MODE=mode),
                                input="1\nn\n", stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                text=True, timeout=30)
        self.assertEqual(result.returncode == 0, mode == "cancel", result.stdout)
        self.assertEqual("[y/N]" in result.stdout, mode == "cancel", result.stdout)
        if mode == "interrupt":
            self.assertIn("操作中断", result.stdout)
        self.assertEqual(self.git("status", "--porcelain"), "", result.stdout)
        self.assertEqual(self.git("rev-parse", "HEAD"), self.head)
        self.assertEqual(self.git("tag"), "")
        self.assertEqual(self.git("ls-remote", "--refs", "origin"), f"{self.head}\trefs/heads/main")
        return self.trace.read_text().splitlines()

    def test_default_only_runs_fast_checks(self):
        calls = self.exercise("release")
        self.assertTrue(any(call.startswith("gofmt -l") for call in calls))
        self.assertEqual([call for call in calls if not call.startswith("gofmt -l")],
                         ["go build ./internal/version"])

    def test_fast_failure_rolls_back(self):
        calls = self.exercise("release", "quick-fail")
        self.assertNotIn("validate", calls)

    def test_full_validation_and_cancel(self):
        calls = self.exercise("release-full")
        self.assertIn("validate", calls)

    def test_full_failure_rolls_back(self):
        self.assertIn("validate", self.exercise("release-full", "fail"))

    def test_full_sigint_rolls_back(self):
        # Bash ignores SIGINT for check_installer.sh's background jobs. Give
        # make the signal handling it would inherit from a foreground runner.
        previous = signal.signal(signal.SIGINT, signal.default_int_handler)
        self.addCleanup(signal.signal, signal.SIGINT, previous)
        self.assertIn("validate", self.exercise("release-full", "interrupt"))


if __name__ == "__main__":
    unittest.main()
