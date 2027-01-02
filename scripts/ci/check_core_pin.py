#!/usr/bin/env python3
# file: scripts/ci/check_core_pin.py
# guid: b86330c6-f291-4dd5-9581-ab60c0ec3299
"""The platform core comes from one published version (12 §12.6).

Core is the Go module github.com/falkcorp/mediacore plus the npm packages
@mediacore/*, released together from one tag. This check fails when:

  - go.mod does not require exactly one vX.Y.Z release of it, or replaces it
    (a `replace` is for a local, uncommitted build against a checkout);
  - a @mediacore/* dependency in web/package.json is not that exact version;
  - web/package-lock.json resolves a @mediacore/* package, at any depth, to
    another version or to anything but the npm registry;
  - a core/ directory with tracked files, or a go.work, is back in this repository.

Stdlib only. Exit codes: 0 ok, 1 problems, 2 a file could not be read.
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from pathlib import Path

MODULE = "github.com/falkcorp/mediacore"
SCOPE = "@mediacore/"
REGISTRY = "https://registry.npmjs.org/"
RELEASE = re.compile(r"v\d+\.\d+\.\d+")


def go_problems(go_mod: str) -> tuple[str | None, list[str]]:
    """The required core version and what is wrong with go.mod's core lines."""
    lines = [ln.split("//")[0].strip() for ln in go_mod.splitlines()]
    pins = [
        m.group(1)
        for ln in lines
        if (m := re.fullmatch(rf"(?:require\s+)?{re.escape(MODULE)}\s+(v\S+)", ln))
    ]
    problems = [
        f"go.mod: replaces {MODULE} ({ln!r}); keep a replace local and uncommitted"
        for ln in lines
        if re.match(rf"(?:replace\s+)?{re.escape(MODULE)}\b[^=]*=>", ln)
    ]
    if len(pins) != 1:
        return None, [*problems, f"go.mod: want one {MODULE} requirement, found {pins}"]
    if not RELEASE.fullmatch(pins[0]):
        problems.append(f"go.mod: {MODULE} {pins[0]} is not a vX.Y.Z release")
    return pins[0], problems


def npm_problems(package: dict, lock: dict, want: str) -> list[str]:
    """What differs from the Go version `want` (without its v) in web/'s manifests."""
    problems: list[str] = []
    declared = {
        name: spec
        for key in ("dependencies", "devDependencies", "optionalDependencies")
        for name, spec in package.get(key, {}).items()
        if name.startswith(SCOPE)
    }
    if not declared:
        problems.append(f"web/package.json: no {SCOPE}* dependency")
    for name, spec in sorted(declared.items()):
        if spec != want:
            problems.append(f"web/package.json: {name} is {spec!r}, go.mod has {want}")
    locked: set[str] = set()
    for path, entry in sorted(lock.get("packages", {}).items()):
        name = path.rpartition("node_modules/")[2]
        if not name.startswith(SCOPE):
            continue
        locked.add(name)
        if entry.get("link") or not str(entry.get("resolved", "")).startswith(REGISTRY):
            problems.append(f"web/package-lock.json: {path} does not come from {REGISTRY}")
        if entry.get("version") != want:
            problems.append(
                f"web/package-lock.json: {path} is {entry.get('version')}, go.mod has {want}"
            )
    for name in sorted(set(declared) - locked):
        problems.append(f"web/package-lock.json: no entry for {name}")
    return problems


def tree_problems(tracked: list[str]) -> list[str]:
    problems = []
    core = [f for f in tracked if f.startswith("core/")]
    if core:
        problems.append(
            f"core/ is back with {len(core)} tracked file(s) (first: {core[0]}); "
            f"change the platform core in its own repository, {MODULE}"
        )
    problems += [f"{f}: keep a go.work local" for f in tracked if f in ("go.work", "go.work.sum")]
    return problems


def check(root: Path, tracked: list[str]) -> list[str]:
    version, problems = go_problems((root / "go.mod").read_text())
    problems += tree_problems(tracked)
    if version:
        package = json.loads((root / "web/package.json").read_text())
        lock = json.loads((root / "web/package-lock.json").read_text())
        problems += npm_problems(package, lock, version.removeprefix("v"))
    return problems


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=(__doc__ or "").splitlines()[0])
    ap.add_argument("--root", type=Path, default=Path(__file__).resolve().parents[2])
    root = ap.parse_args(argv).root
    try:
        ls = ["git", "-C", str(root), "ls-files", "--", "core", "go.work", "go.work.sum"]
        out = subprocess.run(ls, check=True, capture_output=True, text=True).stdout
        problems = check(root, out.splitlines())
    except (OSError, ValueError, subprocess.SubprocessError) as e:
        print(f"check_core_pin: {e}", file=sys.stderr)
        return 2
    for p in problems:
        print(f"::error::{p}", file=sys.stderr)
    if not problems:
        print("OK: go.mod and web/ take one published platform core version")
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main())
