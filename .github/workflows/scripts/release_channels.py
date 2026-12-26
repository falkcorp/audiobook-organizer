#!/usr/bin/env python3
# file: .github/workflows/scripts/release_channels.py
# guid: 0c7f3e52-9a41-4d6b-8e25-6b1f9d3a7c84
"""Release tracks by promotion (issue #5306; owner decisions 2026-12-11 and 2026-12-13).

Three channels, one build. prerelease.yml publishes every push to main as the
next plain version (vX.Y.Z), as a GitHub *prerelease*. Nothing is rebuilt
after that: a channel is a pointer to a published release.

  bleeding-edge  every published build (prerelease.yml, right after the release).
  nightly        when Nightly Full CI finishes green on main, the newest
                 published release whose tag is that run's commit or an
                 ancestor of it. A red night leaves the previous nightly.
                 The release stays a GitHub prerelease.
  stable         the newest release that became the nightly at least N days
                 ago (STABLE_PROMOTE_DAYS) and none of whose commits has been
                 reverted on main since. Promotion clears the release's
                 prerelease flag and marks it Latest on GitHub, so GitHub's
                 labels always say which track a build is on. RELEASE_FREEZE
                 stops it (the workflow checks the variable).

Each channel is a manifest, <channel>.json, on the release-channels branch,
plus one line per promotion in history.jsonl (the audit log the stable rule
reads). A manifest names the release's assets with their sha256 digests, so a
consumer picks the asset by name instead of constructing one; the shape
follows 05-updater's deferred ReleaseManifest so a signature can be added.

This script only reads GitHub and writes files in --channels-dir; the workflow
checks the branch out, commits and pushes, and flips the release flag.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import re
import subprocess
import sys
import urllib.request
from pathlib import Path

SCHEMA = 1
CHANNELS = ("bleeding-edge", "nightly", "stable")
TAG_RE = re.compile(r"^v(\d+)\.(\d+)\.(\d+)$")
REVERT_RE = re.compile(r"This reverts commit ([0-9a-f]{7,40})")


def version_key(tag: str) -> tuple[int, int, int]:
    m = TAG_RE.match(tag)
    if not m:
        raise ValueError(f"not a plain release version: {tag!r}")
    return tuple(int(g) for g in m.groups())  # type: ignore[return-value]


def is_plain(tag: str) -> bool:
    return bool(TAG_RE.match(tag or ""))


class GitHub:
    """The few REST reads this needs; GITHUB_TOKEN when set."""

    def __init__(self, repo: str, token: str | None = None, api: str = "https://api.github.com"):
        self.repo, self.token, self.api = repo, token, api

    def get(self, path: str):
        req = urllib.request.Request(
            f"{self.api}/repos/{self.repo}{path}",
            headers={"Accept": "application/vnd.github+json", "User-Agent": "release-channels"},
        )
        if self.token:
            req.add_header("Authorization", f"Bearer {self.token}")
        with urllib.request.urlopen(req, timeout=60) as r:
            return json.load(r)

    def release(self, tag: str) -> dict:
        return self.get(f"/releases/tags/{tag}")

    def releases(self) -> list[dict]:
        out: list[dict] = []
        for page in range(1, 11):
            batch = self.get(f"/releases?per_page=100&page={page}")
            out.extend(batch)
            if len(batch) < 100:
                break
        return out


def manifest(channel: str, rel: dict, commit: str, now: str) -> dict:
    """The channel manifest for a published release."""
    tag = rel["tag_name"]
    assets = []
    for a in rel.get("assets", []):
        digest = (a.get("digest") or "").removeprefix("sha256:")
        assets.append(
            {
                "name": a["name"],
                "size": a.get("size"),
                "sha256": digest if re.fullmatch(r"[0-9a-f]{64}", digest) else None,
                "url": a.get("browser_download_url"),
            }
        )
    return {
        "schema": SCHEMA,
        "channel": channel,
        "version": tag.removeprefix("v"),
        "tag": tag,
        "commit": commit,
        "prerelease": channel != "stable",
        "published_at": rel.get("published_at"),
        "promoted_at": now,
        "release_url": rel.get("html_url"),
        "assets": sorted(assets, key=lambda a: a["name"]),
    }


def read_manifest(d: Path, channel: str) -> dict | None:
    p = d / f"{channel}.json"
    return json.loads(p.read_text()) if p.exists() else None


def read_history(d: Path) -> list[dict]:
    p = d / "history.jsonl"
    if not p.exists():
        return []
    return [json.loads(line) for line in p.read_text().splitlines() if line.strip()]


def write(d: Path, m: dict) -> None:
    d.mkdir(parents=True, exist_ok=True)
    (d / f"{m['channel']}.json").write_text(json.dumps(m, indent=2) + "\n")
    with open(d / "history.jsonl", "a") as f:
        f.write(
            json.dumps(
                {
                    "channel": m["channel"],
                    "tag": m["tag"],
                    "commit": m["commit"],
                    "at": m["promoted_at"],
                }
            )
            + "\n"
        )


def git(repo: Path, *args: str, check: bool = True) -> subprocess.CompletedProcess:
    return subprocess.run(["git", *args], cwd=repo, capture_output=True, text=True, check=check)


def tag_commit(repo: Path, tag: str) -> str:
    return git(repo, "rev-parse", f"refs/tags/{tag}^{{commit}}").stdout.strip()


def is_ancestor(repo: Path, a: str, b: str) -> bool:
    return git(repo, "merge-base", "--is-ancestor", a, b, check=False).returncode == 0


def advances(d: Path, channel: str, tag: str) -> bool:
    cur = read_manifest(d, channel)
    return cur is None or version_key(tag) > version_key(cur["tag"])


def promote(gh: GitHub, d: Path, repo: Path, channel: str, tag: str, now: str) -> dict | None:
    """Point channel at tag unless it already points there or further."""
    if not advances(d, channel, tag):
        print(
            f"{channel}: already at {read_manifest(d, channel)['tag']}; {tag} is not newer. Nothing to do."
        )
        return None
    rel = gh.release(tag)
    if rel.get("draft"):
        sys.exit(f"{channel}: {tag} is a draft release; refusing.")
    m = manifest(channel, rel, tag_commit(repo, tag), now)
    write(d, m)
    print(f"{channel}: now {tag} ({m['commit'][:12]}).")
    return m


def nightly_target(gh: GitHub, repo: Path, sha: str) -> str | None:
    """The newest published plain release whose tag is sha or an ancestor."""
    tags = [
        r["tag_name"]
        for r in gh.releases()
        if not r.get("draft") and is_plain(r.get("tag_name", ""))
    ]
    for tag in sorted(tags, key=version_key, reverse=True):
        if is_ancestor(repo, f"refs/tags/{tag}", sha):
            return tag
    return None


def reverted_in(repo: Path, commit: str, head: str) -> list[str]:
    """Commits in commit's history that a commit in (commit, head] reverts."""
    log = git(repo, "log", "--format=%H%x00%B%x01", f"{commit}..{head}").stdout
    hits = []
    for entry in log.split("\x01"):
        if "\x00" not in entry:
            continue
        sha, body = entry.split("\x00", 1)
        for target in REVERT_RE.findall(body):
            full = git(
                repo, "rev-parse", "--verify", "--quiet", f"{target}^{{commit}}", check=False
            ).stdout.strip()
            if full and is_ancestor(repo, full, commit):
                hits.append(f"{sha.strip()[:12]} reverts {full[:12]}")
    return hits


def nightly_commit(repo: Path, h: dict) -> str | None:
    """The commit a history entry's tag names now, else its recorded commit.

    The tag comes first: a history rewrite (2026-12-16) moved every tag onto
    its rewritten commit, so a commit recorded before it is no longer in the
    repo and `git log <old>..main` fails. None when neither resolves.
    """
    for ref in (f"refs/tags/{h['tag']}^{{commit}}", f"{h['commit']}^{{commit}}"):
        out = git(repo, "rev-parse", "--verify", "--quiet", ref, check=False).stdout.strip()
        if out:
            return out
    return None


def stable_target(d: Path, repo: Path, head: str, days: int, now: dt.datetime) -> str | None:
    """The newest nightly that has held for `days` with nothing in it reverted since."""
    cutoff = now - dt.timedelta(days=days)
    seen = set()
    for h in reversed(read_history(d)):
        if h["channel"] != "nightly" or h["tag"] in seen:
            continue
        seen.add(h["tag"])
        if dt.datetime.fromisoformat(h["at"]) > cutoff:
            continue
        if not advances(d, "stable", h["tag"]):
            return None
        commit = nightly_commit(repo, h)
        if commit is None:
            print(
                f"stable: skipping {h['tag']}: neither its tag nor its recorded commit is in this repo"
            )
            continue
        hits = reverted_in(repo, commit, head)
        if hits:
            print(f"stable: skipping {h['tag']}: {'; '.join(hits)}")
            continue
        return h["tag"]
    return None


def utcnow() -> dt.datetime:
    return dt.datetime.now(dt.timezone.utc).replace(microsecond=0)


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("command", choices=("bleeding-edge", "nightly", "stable"))
    p.add_argument(
        "--channels-dir", type=Path, required=True, help="checkout of the release-channels branch"
    )
    p.add_argument(
        "--repo-dir", type=Path, default=Path("."), help="clone of the repo with tags and main"
    )
    p.add_argument(
        "--repo", default=os.environ.get("GITHUB_REPOSITORY", "falkcorp/audiobook-organizer")
    )
    p.add_argument(
        "--tag", help="bleeding-edge: the release just published; stable: promote this one"
    )
    p.add_argument("--sha", help="nightly: the green run's head commit")
    p.add_argument("--head", default="origin/main", help="stable: where to look for reverts")
    p.add_argument("--days", type=int, default=int(os.environ.get("STABLE_PROMOTE_DAYS") or 3))
    p.add_argument(
        "--output",
        type=Path,
        default=os.environ.get("GITHUB_OUTPUT") and Path(os.environ["GITHUB_OUTPUT"]),
    )
    a = p.parse_args(argv)
    gh = GitHub(a.repo, os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN"))
    now = utcnow()
    stamp = now.isoformat()

    if a.command == "bleeding-edge":
        if not a.tag or not is_plain(a.tag):
            sys.exit(f"bleeding-edge needs --tag vX.Y.Z, got {a.tag!r}")
        m = promote(gh, a.channels_dir, a.repo_dir, "bleeding-edge", a.tag, stamp)
    elif a.command == "nightly":
        if not a.sha:
            sys.exit("nightly needs --sha")
        tag = nightly_target(gh, a.repo_dir, a.sha)
        if tag is None:
            print(f"nightly: no published release at or before {a.sha[:12]}. Nothing to do.")
            m = None
        else:
            m = promote(gh, a.channels_dir, a.repo_dir, "nightly", tag, stamp)
    else:
        if a.tag:
            if not is_plain(a.tag):
                sys.exit(f"stable --tag needs vX.Y.Z, got {a.tag!r}")
            tag = a.tag
            print(f"stable: promoting {tag} by hand (the N-day hold does not apply).")
        else:
            tag = stable_target(a.channels_dir, a.repo_dir, a.head, a.days, now)
            if tag is None:
                print(
                    f"stable: no nightly has held for {a.days} days ahead of stable. Nothing to do."
                )
        m = promote(gh, a.channels_dir, a.repo_dir, "stable", tag, stamp) if tag else None

    if a.output:
        with open(a.output, "a") as f:
            f.write(f"changed={'true' if m else 'false'}\n")
            if m:
                f.write(f"tag={m['tag']}\n")
                f.write(f"commit={m['commit']}\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
