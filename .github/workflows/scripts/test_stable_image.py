#!/usr/bin/env python3
# file: .github/workflows/scripts/test_stable_image.py
# guid: f3de8d28-e1ff-41b1-ae8c-10e38a83d9bc
"""Tests for stable_image.py and Dockerfile.release (release-channels.yml's stable image).

Stdlib ``unittest``, like the other scripts here; no network and no Docker.
"""

from __future__ import annotations

import hashlib
import json
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import stable_image as si  # noqa: E402

ROOT = Path(__file__).resolve().parents[3]
REPO = "falkcorp/audiobook-organizer"
TAG = "v1.2.3"
COMMIT = "c" * 40
AMD64 = b"amd64 binary bytes"
ARM64 = b"arm64 binary bytes"


def sha(b: bytes) -> str:
    return hashlib.sha256(b).hexdigest()


def manifest(tag: str = TAG, commit: str = COMMIT, **over) -> dict:
    def asset(name: str, digest):
        return {
            "name": name,
            "size": 1,
            "sha256": digest,
            "url": f"https://github.com/{REPO}/releases/download/{tag}/{name}",
        }

    m = {
        "schema": 1,
        "channel": "stable",
        "version": tag.removeprefix("v"),
        "tag": tag,
        "commit": commit,
        "prerelease": False,
        "assets": [
            asset("CHANGELOG.md", None),
            asset("audiobook-organizer_1.2.3_Linux_x86_64.tar.gz", "d" * 64),
            asset("audiobook-organizer_Linux_arm64", sha(ARM64)),
            asset("audiobook-organizer_Linux_x86_64", sha(AMD64)),
        ],
    }
    m.update(over)
    return m


def git(repo: Path, *args: str) -> str:
    return subprocess.run(
        ["git", *args], cwd=repo, capture_output=True, text=True, check=True
    ).stdout.strip()


class Select(unittest.TestCase):
    def test_picks_both_linux_binaries_by_exact_name(self):
        self.assertEqual(
            si.select(manifest(), TAG, COMMIT, REPO),
            [
                ("amd64", "audiobook-organizer_Linux_x86_64", sha(AMD64)),
                ("arm64", "audiobook-organizer_Linux_arm64", sha(ARM64)),
            ],
        )

    def test_refuses_a_manifest_for_another_promotion(self):
        for over in (
            {"tag": "v1.2.4"},
            {"commit": "e" * 40},
            {"channel": "nightly"},
            {"schema": 2},
            {"assets": None},
        ):
            with self.subTest(over=over), self.assertRaises(si.RefusedError):
                si.select(manifest(**over), TAG, COMMIT, REPO)

    def test_refuses_bad_tag_or_commit_arguments(self):
        with self.assertRaises(si.RefusedError):
            si.select(manifest(tag="v1.2.3-rc.1"), "v1.2.3-rc.1", COMMIT, REPO)
        with self.assertRaises(si.RefusedError):
            si.select(manifest(commit="abc"), TAG, "abc", REPO)

    def test_refuses_a_missing_or_duplicate_binary(self):
        m = manifest()
        m["assets"] = [a for a in m["assets"] if a["name"] != "audiobook-organizer_Linux_arm64"]
        with self.assertRaisesRegex(si.RefusedError, "0 times"):
            si.select(m, TAG, COMMIT, REPO)
        m = manifest()
        m["assets"].append(dict(m["assets"][-1]))
        with self.assertRaisesRegex(si.RefusedError, "2 times"):
            si.select(m, TAG, COMMIT, REPO)

    def test_refuses_a_binary_without_a_digest(self):
        # release_channels.manifest writes null when GitHub reported no digest.
        for digest in (None, "", "A" * 64, "d" * 63):
            m = manifest()
            m["assets"][-1]["sha256"] = digest
            with self.subTest(digest=digest), self.assertRaisesRegex(si.RefusedError, "no sha256"):
                si.select(m, TAG, COMMIT, REPO)

    def test_refuses_a_url_outside_this_repositorys_release(self):
        for url in (
            "https://github.com/someone/else/releases/download/v1.2.3/audiobook-organizer_Linux_x86_64",
            f"https://github.com/{REPO}/releases/download/v1.2.2/audiobook-organizer_Linux_x86_64",
            "https://example.invalid/audiobook-organizer_Linux_x86_64",
            None,
        ):
            m = manifest()
            m["assets"][-1]["url"] = url
            with self.subTest(url=url), self.assertRaisesRegex(si.RefusedError, "URL"):
                si.select(m, TAG, COMMIT, REPO)


class Stage(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dl = Path(self.tmp.name) / "dl"
        self.ctx = Path(self.tmp.name) / "ctx"
        self.dl.mkdir()
        (self.dl / "audiobook-organizer_Linux_x86_64").write_bytes(AMD64)
        (self.dl / "audiobook-organizer_Linux_arm64").write_bytes(ARM64)
        self.chosen = si.select(manifest(), TAG, COMMIT, REPO)

    def tearDown(self):
        self.tmp.cleanup()

    def test_copies_verified_binaries_executable_into_the_context(self):
        si.stage(self.chosen, self.dl, self.ctx)
        for arch, body in (("amd64", AMD64), ("arm64", ARM64)):
            out = self.ctx / arch / "audiobook-organizer"
            self.assertEqual(out.read_bytes(), body)
            self.assertEqual(out.stat().st_mode & 0o777, 0o755)
        self.assertEqual(
            sorted(str(p.relative_to(self.ctx)) for p in self.ctx.rglob("*") if p.is_file()),
            ["amd64/audiobook-organizer", "arm64/audiobook-organizer"],
        )

    def test_refuses_bytes_that_do_not_match_the_manifest(self):
        (self.dl / "audiobook-organizer_Linux_arm64").write_bytes(b"something else")
        with self.assertRaisesRegex(si.RefusedError, "sha256"):
            si.stage(self.chosen, self.dl, self.ctx)
        self.assertFalse((self.ctx / "arm64" / "audiobook-organizer").exists())

    def test_refuses_a_missing_download_or_a_link(self):
        (self.dl / "audiobook-organizer_Linux_arm64").unlink()
        with self.assertRaisesRegex(si.RefusedError, "regular file"):
            si.stage(self.chosen, self.dl, self.ctx)
        (self.dl / "audiobook-organizer_Linux_arm64").symlink_to(
            self.dl / "audiobook-organizer_Linux_x86_64"
        )
        with self.assertRaisesRegex(si.RefusedError, "regular file"):
            si.stage(self.chosen, self.dl, Path(self.tmp.name) / "ctx2")

    def test_refuses_a_context_that_already_has_files(self):
        self.ctx.mkdir()
        (self.ctx / "Dockerfile").write_text("FROM scratch\n")
        with self.assertRaisesRegex(si.RefusedError, "not empty"):
            si.stage(self.chosen, self.dl, self.ctx)

    def test_selection_round_trips_and_rejects_tampering(self):
        sel = Path(self.tmp.name) / "sel"
        sel.write_text("".join(f"{a} {n} {d}\n" for a, n, d in self.chosen))
        self.assertEqual(si.read_selection(sel), self.chosen)
        for bad in (
            f"amd64 ../../etc/passwd {sha(AMD64)}\n",
            f"amd64 audiobook-organizer_Linux_x86_64 {sha(AMD64)}\n",
            f"arm64 audiobook-organizer_Linux_x86_64 {sha(AMD64)}\n"
            f"amd64 audiobook-organizer_Linux_x86_64 {sha(AMD64)}\n",
        ):
            sel.write_text(bad)
            with self.subTest(bad=bad), self.assertRaises(si.RefusedError):
                si.read_selection(sel)


class FindManifest(unittest.TestCase):
    """A release-channels branch where stable moved v1.2.3 -> v1.2.4."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.repo = Path(self.tmp.name)
        git(self.repo, "init", "-q", "-b", "release-channels")
        git(self.repo, "config", "user.email", "t@example.invalid")
        git(self.repo, "config", "user.name", "t")
        for tag in ("v1.2.3", "v1.2.4"):
            (self.repo / "stable.json").write_text(json.dumps(manifest(tag=tag)))
            (self.repo / "nightly.json").write_text(json.dumps({"tag": "v9.9.9"}))
            git(self.repo, "add", "-A")
            git(self.repo, "commit", "-q", "-m", f"stable -> {tag}")

    def tearDown(self):
        self.tmp.cleanup()

    def test_current_promotion(self):
        m, current = si.find_manifest(self.repo, "HEAD", "v1.2.4")
        self.assertEqual(m["tag"], "v1.2.4")
        self.assertTrue(current)

    def test_promotion_overtaken_by_a_newer_one(self):
        m, current = si.find_manifest(self.repo, "HEAD", "v1.2.3")
        self.assertEqual(m["tag"], "v1.2.3")
        self.assertFalse(current)

    def test_never_promoted(self):
        with self.assertRaises(si.RefusedError):
            si.find_manifest(self.repo, "HEAD", "v9.9.9")

    def test_cli_writes_selection_and_output(self):
        out = self.repo / "sel.txt"
        gho = self.repo / "gho.txt"
        rc = si.main(
            [
                "select",
                "--channels-repo", str(self.repo),
                "--ref", "HEAD",
                "--tag", "v1.2.3",
                "--commit", COMMIT,
                "--repo", REPO,
                "--out", str(out),
                "--github-output", str(gho),
            ]
        )  # fmt: skip
        self.assertEqual(rc, 0)
        self.assertEqual(len(out.read_text().splitlines()), 2)
        self.assertEqual(gho.read_text(), "current=false\n")
        rc = si.main(
            [
                "select",
                "--channels-repo", str(self.repo),
                "--ref", "HEAD",
                "--tag", "v1.2.3",
                "--commit", "e" * 40,
                "--repo", REPO,
                "--out", str(out),
            ]
        )  # fmt: skip
        self.assertEqual(rc, 1)


def runtime_stage(path: Path) -> list[str]:
    """What the final stage's image is built from: its instructions, after those
    of the stages of this file it starts FROM, so the first line names the
    external base. Continuation lines joined, comments dropped."""
    text = re.sub(r"\\\n\s*", " ", path.read_text())
    lines = [ln.strip() for ln in text.splitlines()]
    lines = [ln for ln in lines if ln and not ln.startswith("#")]
    stages: list[list[str]] = []
    named: dict[str, list[str]] = {}
    for ln in lines:
        if not ln.upper().startswith("FROM "):
            if stages:  # else an ARG before the first FROM
                stages[-1].append(ln)
            continue
        base, alias = re.fullmatch(r"(?i)from\s+(?:--\S+\s+)*(\S+)(?:\s+as\s+(\S+))?", ln).groups()
        stages.append(list(named.get(base.lower(), [f"FROM {base}"])))
        if alias:
            named[alias.lower()] = stages[-1]
    return stages[-1]


class DockerfileRelease(unittest.TestCase):
    def test_runtime_matches_dockerfiles_final_stage_except_the_binary(self):
        def without_binary(lines):
            return [ln for ln in lines if ln.split()[0].upper() not in ("ARG", "COPY")]

        prod = runtime_stage(ROOT / "Dockerfile")
        rel = runtime_stage(ROOT / "Dockerfile.release")
        self.assertEqual(without_binary(rel), without_binary(prod))

    def test_copies_only_the_target_architectures_binary(self):
        rel = runtime_stage(ROOT / "Dockerfile.release")
        copies = [ln for ln in rel if ln.upper().startswith("COPY ")]
        self.assertEqual(len(copies), 1)
        self.assertIn("${TARGETARCH}/audiobook-organizer /app/", copies[0])
        self.assertIn("ARG TARGETARCH", rel)
        self.assertEqual(sum(ln.upper().startswith("FROM ") for ln in rel), 1)
        self.assertEqual(
            len(re.findall(r"(?im)^FROM ", (ROOT / "Dockerfile.release").read_text())), 1
        )


if __name__ == "__main__":
    unittest.main()
