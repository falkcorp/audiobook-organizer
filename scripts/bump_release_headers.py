#!/usr/bin/env python3
# file: scripts/bump_release_headers.py
# version: 1.0.0
# guid: 6f0d2b8e-3c71-4a95-b2e4-8d1f7a5c9e03
# last-edited: 2026-12-08
"""Bump file-header versions once per production release.

File headers (file/version/guid/last-edited) are NOT bumped in normal PRs: a
version line every PR rewrites is a guaranteed merge conflict between any two
PRs that touch the same file, and re-cutting PRs over those lines was a large,
pointless time sink. Instead this script runs once per release and bumps the
header of every file that changed between two release refs.

For each file changed between --from and --to that still exists in the working
tree:

  * skipped if it has no header (a `file:` line and a `version: X.Y.Z` line in
    the same comment syntax within the first lines of the file);
  * skipped if it is generated (a "Code generated" / "DO NOT EDIT" marker, a
    *.golden file, or a path in the exclude file): a generator or a golden test
    owns those headers, and bumping them by hand breaks the comparison;
  * skipped if it did not exist at --from (a new file starts at its 1.0.0);
  * skipped if its version already differs from the one at --from (someone
    bumped it during the cycle; one bump per release is the rule, not two);
  * otherwise its patch version is bumped and `last-edited` set to --date.

Only the two header lines are ever rewritten. Defaults: --to is the newest
stable tag (vX.Y.Z, no suffix) and --from the stable tag before it, which is
exactly what the release workflow wants right after it tags. Before tagging,
run it by hand with `--to HEAD` (from defaults to the newest stable tag then).

Stdlib only. Exit 0 whether or not anything changed; the counts are printed.
"""

from __future__ import annotations

import argparse
import datetime
import fnmatch
import re
import subprocess
import sys
from pathlib import Path

HEADER_WINDOW = 15
STABLE_TAG = re.compile(r"^v(\d+)\.(\d+)\.(\d+)$")
GENERATED_MARKERS = ("Code generated", "DO NOT EDIT")
ALWAYS_EXCLUDE = ("*.golden", "changelog.d/*", "todo.d/*", ".standards/*")
DEFAULT_EXCLUDE_FILE = "scripts/release-headers-exclude.txt"

# A header line: a comment opener, a key, a value, and an optional closer.
# The opener is captured so that `file:` and `version:` must share it.
_OPENERS = r"//|#|<!--|%%|--|;|/\*|\*"
HEADER_LINE = re.compile(
    rf"^(?P<pre>\s*(?:{_OPENERS})\s*)(?P<key>file|version|last-edited):\s*(?P<val>\S+?)(?P<post>\s*(?:-->|\*/)?\s*)$"
)
SEMVER = re.compile(r"^(\d+)\.(\d+)\.(\d+)$")


def git(*args: str, cwd: Path) -> str:
    return subprocess.run(
        ["git", *args], cwd=cwd, check=True, capture_output=True, text=True
    ).stdout


def stable_tags(cwd: Path) -> list[str]:
    tags = [t for t in git("tag", "--list", "v*", cwd=cwd).split() if STABLE_TAG.match(t)]
    return sorted(tags, key=lambda t: tuple(int(x) for x in STABLE_TAG.match(t).groups()))


def resolve_range(cwd: Path, frm: str | None, to: str | None) -> tuple[str, str]:
    tags = stable_tags(cwd)
    if to is None:
        if not tags:
            raise SystemExit("no stable vX.Y.Z tag found; pass --to")
        to = tags[-1]
    if frm is None:
        earlier = [t for t in tags if t != to]
        if to in tags:
            earlier = tags[: tags.index(to)]
        if not earlier:
            raise SystemExit(f"no stable tag before {to}; pass --from")
        frm = earlier[-1]
    return frm, to


def parse_header(lines: list[str]) -> dict[str, tuple[int, re.Match[str]]] | None:
    """Return {key: (line index, match)} for a header in the first lines, or None."""
    found: dict[str, tuple[int, re.Match[str]]] = {}
    for i, line in enumerate(lines[:HEADER_WINDOW]):
        m = HEADER_LINE.match(line.rstrip("\r\n"))
        if m and m.group("key") not in found:
            found[m.group("key")] = (i, m)
    if "file" not in found or "version" not in found:
        return None
    if found["file"][1].group("pre").strip() != found["version"][1].group("pre").strip():
        return None
    if not SEMVER.match(found["version"][1].group("val")):
        return None
    return found


def header_version(text: str) -> str | None:
    hdr = parse_header(text.splitlines(keepends=True))
    return hdr["version"][1].group("val") if hdr else None


def load_excludes(root: Path, path: str | None) -> list[str]:
    pats = list(ALWAYS_EXCLUDE)
    f = root / (path or DEFAULT_EXCLUDE_FILE)
    if f.exists():
        for line in f.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if line and not line.startswith("#"):
                pats.append(line)
    return pats


def bump(text: str, date: str) -> str | None:
    """Return text with the header's patch version bumped and last-edited set, or None."""
    lines = text.splitlines(keepends=True)
    hdr = parse_header(lines)
    if hdr is None:
        return None
    for key in ("version", "last-edited"):
        if key not in hdr:
            continue
        i, m = hdr[key]
        if key == "version":
            major, minor, patch = SEMVER.match(m.group("val")).groups()
            val = f"{major}.{minor}.{int(patch) + 1}"
        else:
            val = date
        eol = lines[i][len(lines[i].rstrip("\r\n")) :]
        lines[i] = f"{m.group('pre')}{key}: {val}{m.group('post')}{eol}"
    return "".join(lines)


def run(
    root: Path, frm: str, to: str, date: str, excludes: list[str], dry_run: bool
) -> dict[str, int]:
    counts = dict(bumped=0, no_header=0, generated=0, new=0, already=0, unreadable=0)
    changed = git(
        "diff", "--name-only", "--no-renames", "--diff-filter=AMT", frm, to, cwd=root
    ).split("\n")
    for rel in filter(None, changed):
        path = root / rel
        if not path.is_file():
            continue
        if any(fnmatch.fnmatch(rel, p) for p in excludes):
            counts["generated"] += 1
            continue
        try:
            text = path.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError):
            counts["unreadable"] += 1
            continue
        head = "".join(text.splitlines(keepends=True)[:HEADER_WINDOW])
        if any(marker in head for marker in GENERATED_MARKERS):
            counts["generated"] += 1
            continue
        current = header_version(text)
        if current is None:
            counts["no_header"] += 1
            continue
        try:
            before = git("show", f"{frm}:{rel}", cwd=root)
        except subprocess.CalledProcessError:
            counts["new"] += 1
            continue
        previous = header_version(before)
        if previous is None:
            counts["new"] += 1
            continue
        if previous != current:
            counts["already"] += 1
            continue
        new = bump(text, date)
        if new is None or new == text:
            counts["no_header"] += 1
            continue
        counts["bumped"] += 1
        if dry_run:
            print(f"would bump {rel}")
        else:
            path.write_text(new, encoding="utf-8")
    return counts


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument(
        "--from", dest="frm", help="previous release ref (default: stable tag before --to)"
    )
    ap.add_argument("--to", help="release ref (default: newest stable tag); HEAD before tagging")
    ap.add_argument("--date", default=datetime.date.today().isoformat(), help="last-edited value")
    ap.add_argument(
        "--exclude-file", help=f"glob list of paths to skip (default {DEFAULT_EXCLUDE_FILE})"
    )
    ap.add_argument("--root", default=".", help="repository root")
    ap.add_argument("--dry-run", action="store_true", help="list files, write nothing")
    args = ap.parse_args(argv)

    root = Path(args.root).resolve()
    frm, to = resolve_range(root, args.frm, args.to)
    counts = run(root, frm, to, args.date, load_excludes(root, args.exclude_file), args.dry_run)
    print(f"release headers {frm}..{to}: " + ", ".join(f"{k}={v}" for k, v in counts.items()))
    return 0


if __name__ == "__main__":
    sys.exit(main())
