#!/usr/bin/env python3
"""Exercise the workflow gates offline with PyYAML and temporary Git repositories."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import yaml


def workflow(name):
    path = Path(__file__).resolve().parents[1] / ".github/workflows" / (name + ".yml")
    # Preserve GitHub's "on" key as a string.
    return yaml.load(path.read_text(), Loader=yaml.BaseLoader)


class ReleaseWorkflowTests(unittest.TestCase):
    def test_release_only_after_this_tags_ci(self):
        release = workflow("release")
        self.assertEqual(release["on"], {"push": {"tags": ["v*"]}})
        self.assertEqual(set(release["jobs"]), {"ci", "release"})
        self.assertEqual(release["jobs"]["ci"], {
            "uses": "./.github/workflows/ci.yml", "if": "github.event.deleted == false"})
        job = release["jobs"]["release"]
        self.assertEqual(job["needs"], "ci")
        self.assertEqual(job["if"], "needs.ci.result == 'success' && needs.ci.outputs.tested-sha == github.sha")
        self.assertEqual(job["environment"], "release")
        self.assertEqual(job["permissions"], {"contents": "write"})
        self.assertEqual(job["env"]["RELEASE_TAG"], "${{ github.ref_name }}")
        for name in ("ci", "native-probes", "service-tests", "release"):
            data = workflow(name)
            self.assertEqual(data["permissions"], {"contents": "read"})
            for task in data["jobs"].values():
                self.assertNotIn("continue-on-error", task)
                for step in task.get("steps", []):
                    self.assertNotIn("continue-on-error", step)
                    if step.get("uses", "").startswith("actions/checkout@"):
                        self.assertEqual(step["with"]["ref"], "${{ github.sha }}")
        ci = workflow("ci")
        self.assertIn("main", ci["on"]["push"]["branches"])
        self.assertIn("pull_request", ci["on"])
        self.assertNotIn("tags", ci["on"]["push"])
        self.assertEqual(ci["jobs"]["services"]["uses"], "./.github/workflows/service-tests.yml")
        self.assertEqual(ci["jobs"]["native-probes"]["uses"], "./.github/workflows/native-probes.yml")
        tests = ci["jobs"]["agent"]["steps"]
        required = "\n".join(step.get("run", "") for step in tests if "if" not in step)
        for command in ("scripts/check_installer.sh", "go test -race ./...", "go vet ./...",
                        "scripts/generate_protocol.py", "build_linux.py --tests", "build_linux.py --probes --tests"):
            self.assertIn(command, required)
        self.assertTrue(any(step.get("if") == "github.ref_type == 'tag'" and
                            step["run"] == "go test ./..." for step in tests))

    def test_failed_skipped_or_missing_checks_produce_no_tested_sha(self):
        sha = "a" * 40
        for name in ("ci", "service-tests", "native-probes"):
            data = workflow(name)
            output = data["on"]["workflow_call"]["outputs"]["tested-sha"]
            self.assertEqual(output["value"], "${{ jobs.gate.outputs.tested-sha }}")
            jobs = data["jobs"]
            gate = jobs["gate"]
            self.assertEqual(set(gate["needs"]), set(jobs) - {"gate"})
            self.assertEqual(gate["if"], "always()")
            self.assertEqual(gate["outputs"]["tested-sha"], "${{ steps.require.outputs.tested-sha }}")
            step, = gate["steps"]
            self.assertEqual(step["id"], "require")
            results = {"${{ needs." + dep + ".result }}": "success" for dep in gate["needs"]}
            for dep in gate["needs"]:
                if "uses" in jobs[dep]:
                    results["${{ needs." + dep + ".outputs.tested-sha }}"] = sha
            self.assertEqual(set(step["env"].values()), set(results))
            success = {key: results[value] for key, value in step["env"].items()}
            cases = [{}]
            for key, value in success.items():
                bad = ["failure", "skipped", "cancelled", ""] if value == "success" else ["b" * 40, ""]
                cases.extend({key: result} for result in bad)
            for change in cases:
                with self.subTest(name=name, change=change), tempfile.TemporaryDirectory() as tmp:
                    path = Path(tmp) / "output"
                    path.touch()
                    env = {**success, **change, "GITHUB_SHA": sha, "GITHUB_OUTPUT": str(path)}
                    result = subprocess.run(["bash", "-c", step["run"]], env=env, cwd=tmp)
                    self.assertEqual(result.returncode == 0, not change)
                    self.assertEqual(path.read_text(), "" if change else f"tested-sha={sha}\n")

    def test_recheck_annotated_tag_before_signing_and_upload(self):
        steps = workflow("release")["jobs"]["release"]["steps"]
        for step in steps:
            self.assertNotIn("if", step)
        sign = next(i for i, step in enumerate(steps) if "SIGNING_KEY" in step.get("env", {}))
        self.assertIn("--smoke", "\n".join(s.get("run", "") for s in steps[:sign]))
        self.assertIn("openssl pkeyutl -verify", steps[sign]["run"])
        self.assertIn("gh release upload", steps[-1]["run"])
        self.assertIn("gh release create", steps[-1]["run"])
        guard = steps[sign - 1]["run"]
        self.assertEqual(guard, steps[-2]["run"])
        with tempfile.TemporaryDirectory() as tmp:
            env = {"PATH": os.environ["PATH"], "HOME": tmp, "GIT_CONFIG_NOSYSTEM": "1",
                   "GIT_ALLOW_PROTOCOL": "file", "RELEASE_TAG": "v1.0.0"}
            origin, runner = Path(tmp) / "origin", Path(tmp) / "runner"

            def git(repo, *args):
                result = subprocess.run(["git", "-C", repo, *args], env=env, capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                return result.stdout.strip()

            def accepted():
                result = subprocess.run(["bash", "-c", guard], cwd=runner, env=env, capture_output=True)
                return result.returncode == 0

            for repo in (origin, runner):
                repo.mkdir()
                git(repo, "init", "-q", "-b", "main")
            git(runner, "remote", "add", "origin", str(origin))
            git(origin, "config", "user.name", "Test")
            git(origin, "config", "user.email", "test@example.invalid")
            git(origin, "commit", "--allow-empty", "-m", "tested")
            env["GITHUB_SHA"] = git(origin, "rev-parse", "HEAD")
            git(origin, "tag", "-a", env["RELEASE_TAG"], "-m", "release")
            self.assertTrue(accepted())
            git(origin, "commit", "--allow-empty", "-m", "untested")
            git(origin, "tag", "-f", env["RELEASE_TAG"])
            self.assertFalse(accepted())
            git(origin, "tag", "-d", env["RELEASE_TAG"])
            self.assertFalse(accepted())


if __name__ == "__main__":
    unittest.main()
