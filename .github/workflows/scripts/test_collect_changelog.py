#!/usr/bin/env python3
# file: .github/workflows/scripts/test_collect_changelog.py
# guid: 4e1e988a-b76e-4e5c-ba68-3003f2963294
"""Stable changelog collection against two local Git snapshots."""

from __future__ import annotations

import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import collect_changelog as cc  # noqa: E402

TAG = "v1.2.3"
HEADER = "# Changelog\n\n<!-- scriv-insert-here -->\n\n"
CONFIG = "[scriv]\nformat = md\noutput_file = CHANGELOG.md\nmd_header_level = 2\n"


class Collection(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.repo = Path(tmp.name)
        self.notes = self.repo / "changelog.d"
        self.notes.mkdir()
        self.log = self.repo / "CHANGELOG.md"
        self.log.write_text(HEADER)
        cc.git(self.repo, "init", "-q", "-b", "main")
        cc.git(self.repo, "config", "user.email", "test@example.invalid")
        cc.git(self.repo, "config", "user.name", "test")
        (self.notes / "scriv.ini").write_text(CONFIG)
        (self.notes / "README.md").write_text("documentation")
        (self.notes / "templates").mkdir()
        (self.notes / "templates/template.md").write_text("template")
        (self.notes / "first.md").write_text("### Added\n\n- Original\n")
        (self.notes / "edited.md").write_text("### Fixed\n\n- Tagged\n")
        (self.notes / "old.md").write_text("### Fixed\n\n- Already collected\n")
        self.commit("release")
        cc.git(self.repo, "tag", "-a", TAG, "-m", "release")
        self.sha = cc.git(self.repo, "rev-parse", "HEAD").stdout.strip()

        (self.notes / "old.md").unlink()
        (self.notes / "edited.md").write_text("### Fixed\n\n- Correction\n")
        (self.notes / "later.md").write_text("### Fixed\n\n- Later\n")
        self.log.write_text(HEADER + "## v1.2.2 — 2026-01-01\n\n- Already collected\n")
        self.commit("main advances and previous stable notes land")

    def commit(self, message):
        cc.git(self.repo, "add", "-A")
        cc.git(self.repo, "commit", "-qm", message)

    def test_only_pending_tagged_text_reaches_scriv_and_failure_is_atomic(self):
        def fail(work, tag):
            self.assertEqual(tag, TAG)
            self.assertEqual(
                sorted(p.name for p in (work / "changelog.d").iterdir()),
                ["edited.md", "first.md", "scriv.ini"],
            )
            self.assertIn("Tagged", (work / "changelog.d/edited.md").read_text())
            (work / "changelog.d/first.md").unlink()
            (work / "CHANGELOG.md").write_text("partial")
            raise subprocess.CalledProcessError(1, "scriv")

        with patch.object(cc, "run_scriv", fail), self.assertRaises(subprocess.CalledProcessError):
            cc.collect(self.repo, TAG, self.sha)
        self.assertEqual(cc.git(self.repo, "status", "--porcelain").stdout, "")

    def test_moved_tag_refused(self):
        cc.git(self.repo, "tag", "-f", TAG)
        with self.assertRaisesRegex(ValueError, "moved since promotion"):
            cc.collect(self.repo, TAG, self.sha)

    def test_uncommitted_fragment_is_not_deleted(self):
        fragment = self.notes / "first.md"
        fragment.write_text("local correction")
        with self.assertRaisesRegex(ValueError, "local changelog changes"):
            cc.collect(self.repo, TAG, self.sha)
        self.assertEqual(fragment.read_text(), "local correction")

    def test_no_pending_notes_and_existing_section_are_noops(self):
        with patch.object(cc, "run_scriv") as run:
            original = self.log.read_text()
            self.log.write_text(HEADER + f"## {TAG} — 2026-01-02\n")
            cc.collect(self.repo, TAG)
            self.log.write_text(original)
            (self.notes / "first.md").unlink()
            (self.notes / "edited.md").unlink()
            self.commit("collected elsewhere")
            cc.collect(self.repo, TAG)
            run.assert_not_called()
        self.assertEqual(cc.git(self.repo, "status", "--porcelain").stdout, "")

    @unittest.skipUnless(shutil.which("scriv"), "requires scriv on PATH")
    def test_real_collect_preserves_previous_section_and_newer_changes(self):
        cc.collect(self.repo, TAG, self.sha)
        result = self.log.read_text()
        self.assertLess(result.index(f"## {TAG}"), result.index("## v1.2.2"))
        self.assertIn("Original", result)
        self.assertIn("Tagged", result)
        self.assertEqual(result.count("Already collected"), 1)
        self.assertNotIn("Later", result)
        self.assertNotIn("Correction", result)
        self.assertEqual(
            cc.git(self.repo, "diff", "--name-status").stdout,
            "M\tCHANGELOG.md\nD\tchangelog.d/first.md\n",
        )
        cc.collect(self.repo, TAG, self.sha)
        self.assertEqual(self.log.read_text(), result)


if __name__ == "__main__":
    unittest.main()
