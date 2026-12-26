#!/usr/bin/env python3
# file: .github/workflows/scripts/collect_changelog.py
# guid: 0f0b443a-083f-489b-9615-a55cd143d07a
"""Collect pending notes for one stable promotion in a clean checkout of main."""

from __future__ import annotations

import argparse
import re
import shutil
import subprocess
import tempfile
from pathlib import Path

from release_channels import TAG_RE, git, tag_commit


def fragments(repo: Path, commit: str) -> dict[str, str]:
    """Map top-level fragment paths to blob IDs, excluding links and support files."""
    entries = git(repo, "ls-tree", "-z", commit, "--", "changelog.d/").stdout
    blobs = {}
    for entry in entries.split("\0"):
        if not entry:
            continue
        meta, name = entry.split("\t", 1)
        mode, _, blob = meta.split()
        if mode.startswith("100") and name.endswith(".md") and name != "changelog.d/README.md":
            blobs[name] = blob
    return blobs


def run_scriv(work: Path, tag: str) -> None:
    subprocess.run(["scriv", "collect", "--version", tag, "--no-add"], cwd=work, check=True)


def collect(repo: Path, tag: str, expected_commit: str | None = None) -> None:
    if not TAG_RE.fullmatch(tag):
        raise ValueError(f"Expected a plain release tag, got {tag!r}")
    commit = tag_commit(repo, tag)
    if expected_commit and commit != expected_commit:
        raise ValueError(f"{tag} moved since promotion from {expected_commit} to {commit}")

    changelog = repo / "CHANGELOG.md"
    if re.search(rf"^## {re.escape(tag)}(?:\s|$)", changelog.read_text(), re.MULTILINE):
        print(f"{tag} already collected.")
        return
    if git(
        repo, "diff", "--quiet", "HEAD", "--", "CHANGELOG.md", "changelog.d", check=False
    ).returncode:
        raise ValueError("Refusing to overwrite local changelog changes")

    # The previous stable collection may have landed AFTER this tag was cut.
    # Never resurrect fragments it removed, or pick up main-only additions.
    tagged = fragments(repo, commit)
    pending = fragments(repo, "HEAD")
    names = sorted(tagged.keys() & pending.keys())
    if not names:
        print(f"No pending fragments for {tag}.")
        return

    # Run main's configuration on the original texts, isolated from later notes.
    # Leave the checkout untouched if scriv fails.
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        (work / "changelog.d").mkdir()
        shutil.copyfile(repo / "changelog.d/scriv.ini", work / "changelog.d/scriv.ini")
        shutil.copyfile(changelog, work / "CHANGELOG.md")
        for name in names:
            (work / name).write_bytes(
                subprocess.check_output(["git", "cat-file", "blob", tagged[name]], cwd=repo)
            )
        run_scriv(work, tag)
        shutil.copyfile(work / "CHANGELOG.md", changelog)
        for name in names:
            # An edit on main belongs to a future release. Only remove files
            # scriv actually consumed and whose content still matches the tag.
            if tagged[name] == pending[name] and not (work / name).exists():
                (repo / name).unlink()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tag")
    parser.add_argument("--commit", help="commit recorded in the stable manifest")
    args = parser.parse_args()
    collect(Path.cwd(), args.tag, args.commit)
