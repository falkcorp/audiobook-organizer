#!/usr/bin/env python3
# file: .github/workflows/scripts/test_release_channels.py
# guid: 5e2a8c17-3b94-4f60-a1d8-92c4e7b0f356
"""Tests for release_channels.py (release-channels.yml, prerelease.yml).

Runs against a throwaway git repository with plain version tags and a fake
GitHub, so every promotion rule is exercised without the network. Stdlib
``unittest``, like the other scripts here.
"""

from __future__ import annotations

import datetime as dt
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import release_channels as rc  # noqa: E402

DIGEST = "a" * 64


def git(repo: Path, *args: str) -> str:
    return subprocess.run(
        ["git", *args], cwd=repo, capture_output=True, text=True, check=True
    ).stdout.strip()


class FakeGitHub:
    def __init__(self, tags: list[str], drafts: tuple[str, ...] = ()):
        self.rels = {
            t: {
                "tag_name": t,
                "draft": t in drafts,
                "published_at": "2026-12-13T00:00:00Z",
                "html_url": f"https://example.invalid/{t}",
                "assets": [
                    {
                        "name": "audiobook-organizer_Linux_x86_64",
                        "size": 3,
                        "digest": f"sha256:{DIGEST}",
                        "browser_download_url": f"https://dl/{t}",
                    },
                    {
                        "name": "CHANGELOG.md",
                        "size": 1,
                        "digest": None,
                        "browser_download_url": f"https://dl/{t}/c",
                    },
                ],
            }
            for t in tags
        }

    def release(self, tag):
        return self.rels[tag]

    def releases(self):
        return list(self.rels.values())


class Repo(unittest.TestCase):
    """A repo whose main is c1..c5, tagged v1.0.1..v1.0.4 on c1..c4."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.repo = Path(self.tmp.name) / "repo"
        self.chan = Path(self.tmp.name) / "channels"
        self.repo.mkdir()
        git(self.repo, "init", "-q", "-b", "main")
        git(self.repo, "config", "user.email", "t@example.invalid")
        git(self.repo, "config", "user.name", "t")
        self.sha = {}
        for i in range(1, 6):
            (self.repo / "f").write_text(str(i))
            git(self.repo, "add", "f")
            git(self.repo, "commit", "-q", "-m", f"c{i}")
            self.sha[i] = git(self.repo, "rev-parse", "HEAD")
            if i <= 4:
                git(self.repo, "tag", f"v1.0.{i}")
        self.tags = [f"v1.0.{i}" for i in range(1, 5)]

    def tearDown(self):
        self.tmp.cleanup()

    def history(self, *entries):
        self.chan.mkdir(exist_ok=True)
        with open(self.chan / "history.jsonl", "w") as f:
            for channel, tag, at in entries:
                f.write(
                    json.dumps(
                        {
                            "channel": channel,
                            "tag": tag,
                            "commit": rc.tag_commit(self.repo, tag),
                            "at": at,
                        }
                    )
                    + "\n"
                )


class Versions(unittest.TestCase):
    def test_order_and_plain_only(self):
        self.assertEqual(
            sorted(["v1.0.10", "v1.0.9", "v1.1.0"], key=rc.version_key),
            ["v1.0.9", "v1.0.10", "v1.1.0"],
        )
        for bad in ("v1.0.0-rc.1", "1.0.0", "channels"):
            self.assertFalse(rc.is_plain(bad))
            with self.assertRaises(ValueError):
                rc.version_key(bad)


class Manifest(Repo):
    def test_bleeding_edge_writes_manifest_and_history(self):
        gh = FakeGitHub(self.tags)
        m = rc.promote(
            gh, self.chan, self.repo, "bleeding-edge", "v1.0.2", "2026-12-13T00:00:00+00:00"
        )
        self.assertEqual(m["commit"], self.sha[2])
        on_disk = json.loads((self.chan / "bleeding-edge.json").read_text())
        self.assertEqual(on_disk["version"], "1.0.2")
        self.assertTrue(on_disk["prerelease"])
        linux = next(
            a for a in on_disk["assets"] if a["name"] == "audiobook-organizer_Linux_x86_64"
        )
        self.assertEqual(linux["sha256"], DIGEST)
        self.assertIsNone(
            next(a for a in on_disk["assets"] if a["name"] == "CHANGELOG.md")["sha256"]
        )
        self.assertEqual(rc.read_history(self.chan)[-1]["tag"], "v1.0.2")

    def test_never_moves_backwards(self):
        gh = FakeGitHub(self.tags)
        rc.promote(gh, self.chan, self.repo, "nightly", "v1.0.3", "t1")
        self.assertIsNone(rc.promote(gh, self.chan, self.repo, "nightly", "v1.0.2", "t2"))
        self.assertIsNone(rc.promote(gh, self.chan, self.repo, "nightly", "v1.0.3", "t3"))
        self.assertEqual(rc.read_manifest(self.chan, "nightly")["tag"], "v1.0.3")
        self.assertEqual(len(rc.read_history(self.chan)), 1)

    def test_stable_manifest_is_not_prerelease(self):
        m = rc.promote(FakeGitHub(self.tags), self.chan, self.repo, "stable", "v1.0.1", "t")
        self.assertFalse(m["prerelease"])

    def test_draft_refused(self):
        with self.assertRaises(SystemExit):
            rc.promote(
                FakeGitHub(self.tags, drafts=("v1.0.4",)),
                self.chan,
                self.repo,
                "stable",
                "v1.0.4",
                "t",
            )


class Nightly(Repo):
    def test_newest_release_at_or_before_the_green_commit(self):
        gh = FakeGitHub(self.tags)
        self.assertEqual(rc.nightly_target(gh, self.repo, self.sha[5]), "v1.0.4")
        self.assertEqual(rc.nightly_target(gh, self.repo, self.sha[3]), "v1.0.3")

    def test_drafts_and_rc_tags_ignored(self):
        gh = FakeGitHub(self.tags + ["v1.0.5-rc.1"], drafts=("v1.0.3",))
        self.assertEqual(rc.nightly_target(gh, self.repo, self.sha[3]), "v1.0.2")

    def test_nothing_before_the_first_tag(self):
        git(self.repo, "checkout", "-q", "--orphan", "other")
        git(self.repo, "commit", "-q", "-m", "unrelated")
        self.assertIsNone(
            rc.nightly_target(FakeGitHub(self.tags), self.repo, git(self.repo, "rev-parse", "HEAD"))
        )


class Stable(Repo):
    NOW = dt.datetime(2026, 12, 20, tzinfo=dt.timezone.utc)

    def test_promotes_newest_nightly_that_held_n_days(self):
        self.history(
            ("nightly", "v1.0.1", "2026-12-10T00:00:00+00:00"),
            ("nightly", "v1.0.2", "2026-12-16T00:00:00+00:00"),
            ("nightly", "v1.0.3", "2026-12-18T00:00:00+00:00"),
        )
        self.assertEqual(rc.stable_target(self.chan, self.repo, "main", 3, self.NOW), "v1.0.2")
        self.assertEqual(rc.stable_target(self.chan, self.repo, "main", 1, self.NOW), "v1.0.3")
        self.assertIsNone(rc.stable_target(self.chan, self.repo, "main", 30, self.NOW))

    def test_nothing_when_stable_is_already_there(self):
        self.history(
            ("nightly", "v1.0.2", "2026-12-10T00:00:00+00:00"),
            ("stable", "v1.0.2", "2026-12-14T00:00:00+00:00"),
        )
        rc.write(
            self.chan,
            rc.manifest("stable", FakeGitHub(self.tags).release("v1.0.2"), self.sha[2], "t"),
        )
        self.assertIsNone(rc.stable_target(self.chan, self.repo, "main", 3, self.NOW))

    def test_a_reverted_commit_blocks_every_nightly_that_contains_it(self):
        self.history(
            ("nightly", "v1.0.1", "2026-12-01T00:00:00+00:00"),
            ("nightly", "v1.0.3", "2026-12-10T00:00:00+00:00"),
        )
        # c5 reverts c2: v1.0.3 contains c2, v1.0.1 does not.
        (self.repo / "g").write_text("x")
        git(self.repo, "add", "g")
        git(self.repo, "commit", "-q", "-m", f'Revert "c2"\n\nThis reverts commit {self.sha[2]}.')
        self.assertEqual(rc.stable_target(self.chan, self.repo, "main", 3, self.NOW), "v1.0.1")

    def test_a_revert_of_a_later_commit_does_not_block(self):
        self.history(("nightly", "v1.0.2", "2026-12-10T00:00:00+00:00"))
        git(
            self.repo,
            "commit",
            "-q",
            "--allow-empty",
            "-m",
            f"Revert\n\nThis reverts commit {self.sha[4]}.",
        )
        self.assertEqual(rc.stable_target(self.chan, self.repo, "main", 3, self.NOW), "v1.0.2")

    def test_a_commit_lost_to_a_history_rewrite_resolves_through_the_tag(self):
        self.history(("nightly", "v1.0.2", "2026-12-10T00:00:00+00:00"))
        lines = (self.chan / "history.jsonl").read_text().splitlines()
        entry = json.loads(lines[0])
        entry["commit"] = "0" * 40
        (self.chan / "history.jsonl").write_text(json.dumps(entry) + "\n")
        self.assertEqual(rc.stable_target(self.chan, self.repo, "main", 3, self.NOW), "v1.0.2")

    def test_an_entry_with_no_tag_and_no_commit_is_skipped(self):
        self.history(
            ("nightly", "v1.0.1", "2026-12-01T00:00:00+00:00"),
            ("nightly", "v1.0.2", "2026-12-10T00:00:00+00:00"),
        )
        lines = (self.chan / "history.jsonl").read_text().splitlines()
        entry = json.loads(lines[1])
        entry["commit"] = "0" * 40
        git(self.repo, "tag", "-d", "v1.0.2")
        lines[1] = json.dumps(entry)
        (self.chan / "history.jsonl").write_text("\n".join(lines) + "\n")
        self.assertEqual(rc.stable_target(self.chan, self.repo, "main", 3, self.NOW), "v1.0.1")


class Cli(Repo):
    def test_output_reports_the_change(self):
        out = Path(self.tmp.name) / "out"
        real = rc.GitHub
        rc.GitHub = lambda repo, token=None: FakeGitHub(self.tags)  # type: ignore[assignment]
        try:
            rc.main(
                [
                    "bleeding-edge",
                    "--tag",
                    "v1.0.4",
                    "--channels-dir",
                    str(self.chan),
                    "--repo-dir",
                    str(self.repo),
                    "--output",
                    str(out),
                ]
            )
            self.assertEqual(out.read_text(), f"changed=true\ntag=v1.0.4\ncommit={self.sha[4]}\n")
            out.write_text("")
            rc.main(
                [
                    "bleeding-edge",
                    "--tag",
                    "v1.0.4",
                    "--channels-dir",
                    str(self.chan),
                    "--repo-dir",
                    str(self.repo),
                    "--output",
                    str(out),
                ]
            )
            self.assertEqual(out.read_text(), "changed=false\n")
            with self.assertRaises(SystemExit):
                rc.main(["bleeding-edge", "--tag", "v1.0.4-rc.1", "--channels-dir", str(self.chan)])
        finally:
            rc.GitHub = real


if __name__ == "__main__":
    unittest.main()
