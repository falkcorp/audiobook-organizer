#!/usr/bin/env python3
# file: .github/workflows/scripts/stable_image.py
# guid: 803d6016-a159-4cd4-9e1a-94c85503fd7a
"""Stage the promoted release's own Linux binaries for the stable Docker image.

release-channels.yml's stable-image job runs this twice around a download:

  select  finds stable.json as it was written when TAG was promoted (the
          newest version of the file on the release-channels branch that names
          TAG), checks it names TAG at COMMIT, and writes one line per
          architecture: "<arch> <asset name> <sha256>". It refuses a missing or
          duplicate asset, an asset with no sha256 (GitHub gave no digest), and
          an asset URL that is not this repository's download path for TAG.
          It also reports whether that stable.json is still the current one.
  stage   copies each downloaded asset into an otherwise empty Docker build
          context as <arch>/audiobook-organizer, hashing the bytes it copies,
          and refuses any whose sha256 differs from the manifest's.

The image is built from those bytes and nothing else (Dockerfile.release), so
it holds the binary that held on nightly, not a rebuild.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import sys
from pathlib import Path

from release_channels import TAG_RE, git

# Docker's TARGETARCH -> the raw binary prerelease.yml publishes (.goreleaser.yml).
ARCH_ASSETS = {
    "amd64": "audiobook-organizer_Linux_x86_64",
    "arm64": "audiobook-organizer_Linux_arm64",
}
BINARY = "audiobook-organizer"
SHA256_RE = re.compile(r"[0-9a-f]{64}")
COMMIT_RE = re.compile(r"[0-9a-f]{40}")
CHUNK = 1 << 20


class RefusedError(Exception):
    """The manifest or a download is not what the promotion recorded."""


def find_manifest(channels_repo: Path, ref: str, tag: str) -> tuple[dict, bool]:
    """stable.json as written when tag was promoted, and whether it is still current."""
    commits = git(channels_repo, "log", "--format=%H", ref, "--", "stable.json").stdout.split()
    for i, c in enumerate(commits):
        shown = git(channels_repo, "show", f"{c}:stable.json", check=False)
        if shown.returncode != 0:
            continue  # the commit deleted the file
        m = json.loads(shown.stdout)
        if isinstance(m, dict) and m.get("tag") == tag:
            return m, i == 0
    raise RefusedError(f"no stable.json on {ref} names {tag}")


def select(m: dict, tag: str, commit: str, repo: str) -> list[tuple[str, str, str]]:
    """(arch, asset name, sha256) for each image platform, from a stable manifest."""
    if not TAG_RE.fullmatch(tag):
        raise RefusedError(f"not a plain release tag: {tag!r}")
    if not COMMIT_RE.fullmatch(commit):
        raise RefusedError(f"not a full commit id: {commit!r}")
    for key, want in (("schema", 1), ("channel", "stable"), ("tag", tag), ("commit", commit)):
        if m.get(key) != want:
            raise RefusedError(f"stable.json {key} is {m.get(key)!r}, expected {want!r}")
    assets = m.get("assets")
    if not isinstance(assets, list):
        raise RefusedError("stable.json has no asset list")
    out = []
    for arch, name in ARCH_ASSETS.items():
        found = [a for a in assets if isinstance(a, dict) and a.get("name") == name]
        if len(found) != 1:
            raise RefusedError(f"stable.json lists {name} {len(found)} times, expected once")
        a = found[0]
        digest = a.get("sha256")
        if not isinstance(digest, str) or not SHA256_RE.fullmatch(digest):
            raise RefusedError(f"{name} has no sha256 in stable.json ({digest!r})")
        url = f"https://github.com/{repo}/releases/download/{tag}/{name}"
        if a.get("url") != url:
            raise RefusedError(f"{name} URL is {a.get('url')!r}, expected {url!r}")
        out.append((arch, name, digest))
    return out


def stage(selected: list[tuple[str, str, str]], downloads: Path, context: Path) -> None:
    """Copy each verified download to <context>/<arch>/audiobook-organizer."""
    if context.exists() and any(context.iterdir()):
        raise RefusedError(f"build context {context} is not empty")
    for arch, name, digest in selected:
        src = downloads / name
        if src.is_symlink() or not src.is_file():
            raise RefusedError(f"{src} is not a regular file")
        dest = context / arch / BINARY
        dest.parent.mkdir(parents=True, exist_ok=True)
        h = hashlib.sha256()
        with open(src, "rb") as fin, open(dest, "xb") as fout:
            while chunk := fin.read(CHUNK):
                h.update(chunk)
                fout.write(chunk)
        if h.hexdigest() != digest:
            dest.unlink()
            raise RefusedError(f"{name} sha256 is {h.hexdigest()}, stable.json records {digest}")
        dest.chmod(0o755)
        print(f"{arch}: {name} sha256 {digest} OK")


def read_selection(path: Path) -> list[tuple[str, str, str]]:
    out = []
    for line in path.read_text().splitlines():
        arch, name, digest = line.split(" ")
        if ARCH_ASSETS.get(arch) != name or not SHA256_RE.fullmatch(digest):
            raise RefusedError(f"bad selection line: {line!r}")
        out.append((arch, name, digest))
    if sorted(a for a, _, _ in out) != sorted(ARCH_ASSETS):
        raise RefusedError(f"selection must list each of {sorted(ARCH_ASSETS)} once")
    return out


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = p.add_subparsers(dest="command", required=True)
    s = sub.add_parser("select")
    s.add_argument("--channels-repo", type=Path, required=True)
    s.add_argument("--ref", default="origin/release-channels")
    s.add_argument("--tag", required=True)
    s.add_argument("--commit", required=True)
    s.add_argument("--repo", required=True)
    s.add_argument("--out", type=Path, required=True)
    s.add_argument(
        "--github-output",
        type=Path,
        default=os.environ.get("GITHUB_OUTPUT") and Path(os.environ["GITHUB_OUTPUT"]),
    )
    t = sub.add_parser("stage")
    t.add_argument("--selection", type=Path, required=True)
    t.add_argument("--downloads", type=Path, required=True)
    t.add_argument("--context", type=Path, required=True)
    a = p.parse_args(argv)
    try:
        if a.command == "select":
            m, current = find_manifest(a.channels_repo, a.ref, a.tag)
            chosen = select(m, a.tag, a.commit, a.repo)
            a.out.write_text("".join(f"{arch} {name} {d}\n" for arch, name, d in chosen))
            print(f"{a.tag}: {', '.join(n for _, n, _ in chosen)}; current stable: {current}")
            if a.github_output:
                with open(a.github_output, "a") as f:
                    f.write(f"current={'true' if current else 'false'}\n")
        else:
            stage(read_selection(a.selection), a.downloads, a.context)
    except RefusedError as e:
        print(f"::error::{e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
