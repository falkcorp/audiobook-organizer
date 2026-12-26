# file: scripts/tests/test_git_fetch_retry.py
# guid: adaed904-24c0-4378-a2b6-740e55014a72
"""Tests for scripts/ci/git_fetch_retry.sh, with a fake git on PATH."""

import os
import re
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "ci" / "git_fetch_retry.sh"


class GitFetchRetryTests(unittest.TestCase):
    def fetch(self, failures: int) -> tuple[int, list[str]]:
        """Run the script against a git that fails its first `failures` calls."""
        with tempfile.TemporaryDirectory() as tmp:
            calls = Path(tmp) / "calls"
            fake = Path(tmp) / "git"
            fake.write_text(
                f'#!/usr/bin/env bash\necho "$*" >> "{calls}"\n[ "$(wc -l < "{calls}")" -gt {failures} ] || exit 128\n'
            )
            fake.chmod(0o755)
            env = {
                **os.environ,
                "PATH": f"{tmp}:{os.environ['PATH']}",
                "GIT_FETCH_RETRY_DELAY": "0",
            }
            run = subprocess.run(
                [str(SCRIPT), "--depth=1", "origin", "main"],
                env=env,
                capture_output=True,
                check=False,
            )
            return run.returncode, calls.read_text().splitlines()

    def test_success_fetches_once(self):
        self.assertEqual(self.fetch(0), (0, ["fetch --depth=1 origin main"]))

    def test_dropped_connection_is_retried(self):
        rc, calls = self.fetch(2)
        self.assertEqual((rc, len(calls)), (0, 3))

    def test_gives_up_with_gits_exit_code(self):
        rc, calls = self.fetch(99)
        self.assertEqual((rc, len(calls)), (128, 4))

    def test_test_workflows_fetch_through_it(self):
        for name in ("ci.yml", "nightly.yml", "changelog-check.yml", "extraction-gates.yml"):
            text = (REPO_ROOT / ".github" / "workflows" / name).read_text()
            self.assertEqual(re.findall(r"^\s*git fetch .*", text, re.M), [], name)


if __name__ == "__main__":
    unittest.main()
