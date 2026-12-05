#!/usr/bin/env python3
# file: scripts/ci/check_go_cache_scheme.py
# version: 1.0.1
# guid: 594e1525-38ec-4482-8348-8b1d5922cff3
# last-edited: 2026-11-29
"""Fail when a Go job in the main workflows leaves the go-build-cache scheme.

The scheme and its flavour table are in .github/workflows/ci.yml's header. The
failure it guards against happened in 2026-11: one Go cache key shared by
seventeen jobs was first saved by a job that compiled almost nothing (about
7 KB), every later job hit that key exactly and never saved, and every job
compiled cold until three of them ran out of time. This check fails when any
Go job in WORKFLOWS (a job with an actions/setup-go step):

  * leaves setup-go's own cache on (``cache: false`` must be explicit);
  * runs actions/cache, actions/cache/restore or actions/cache/save over the
    Go build or module cache directly, or names the old shared key;
  * does not restore exactly one flavour through RESTORE with a ``flavour``
    and a ``save`` input (``save: never`` is the explicit restore-only marker);
  * names a flavour that is not in FLAVOURS (the table's rows);
  * may save (``save`` other than ``never``) but has no SAVE step after its
    restore, or is restore-only and has one anyway, or saves under a key that
    is not its restore step's;
  * shares a literal flavour with another saving job (one saver per flavour;
    a matrix is one job);
  * is a job-level ``uses:`` (a reusable workflow, whose Go jobs this check
    cannot see) that is not in REUSABLE_ALLOWED with its reason;
  * hides a setup-go step from the parser (the raw ``actions/setup-go@`` count
    must equal the parsed setup-go steps, so an indentation this parser does
    not read fails instead of passing silently).

Stdlib only, on purpose (the repo-guards job runs stdlib unittest): workflows
here are parsed by indentation, which every workflow in WORKFLOWS follows
(jobs at two spaces, steps at six, step keys at eight, ``with`` inputs at ten).
"""

from __future__ import annotations

import argparse
import re
import sys
from dataclasses import dataclass, field
from pathlib import Path

WORKFLOWS = (
    ".github/workflows/ci.yml",
    ".github/workflows/core-ci.yml",
    ".github/workflows/extraction-gates.yml",
    ".github/workflows/nightly.yml",
)
RESTORE = "./.github/actions/go-build-cache/restore"
SAVE = "./.github/actions/go-build-cache/save"
FLAVOURS = frozenset(
    {
        "plain",
        "darwin",
        "linux-vet-build",
        "integration",
        "race-short",
        "race-short-core",
        "race-fixture",
        "core-ci",
    }
)
SAVE_VALUES = frozenset({"main", "main-and-pr", "never"})
OLD_SHARED_KEY = re.compile(r"-go-1\.27-\$\{\{\s*hashFiles")
GO_CACHE_PATH = re.compile(r"go-build|pkg/mod|GOCACHE|GOMODCACHE")
SETUP_GO_LINE = re.compile(r"^\s*(-\s+)?uses:\s*actions/setup-go@")
JOB_USES_RE = re.compile(r"^    uses:\s*(\S+)")
# Reusable workflows called as whole jobs. Their Go jobs live in another repo,
# out of this check's sight; each entry says where its cache is tracked.
REUSABLE_ALLOWED = {
    (
        ".github/workflows/ci.yml",
        "ci",
    ): "Minimal CI (github-common reusable-ci-minimal.yml; only its Go Lint job is on): GO-CACHE-OUTSIDE-CI",
    (
        ".github/workflows/nightly.yml",
        "full-ci",
    ): "github-common reusable-ci.yml: GO-CACHE-OUTSIDE-CI",
}

JOB_RE = re.compile(r"^  ([A-Za-z0-9_-]+):\s*(#.*)?$")
STEP_RE = re.compile(r"^      - ")


@dataclass
class Step:
    line: int  # 1-based line of the step's "- "
    uses: str = ""
    id: str = ""
    name: str = ""
    with_: dict[str, str] = field(default_factory=dict)
    raw: str = ""


@dataclass
class Job:
    name: str
    line: int
    steps: list[Step] = field(default_factory=list)
    uses: str = ""  # job-level reusable workflow


def _strip(value: str) -> str:
    value = value.split(" #", 1)[0].strip()
    if len(value) >= 2 and value[0] == value[-1] and value[0] in "'\"":
        value = value[1:-1]
    return value


def parse_step(lines: list[str], start: int) -> Step:
    step = Step(line=start + 1, raw="\n".join(lines))
    in_with = False
    for i, text in enumerate(lines):
        # "      - key: v" (the step's first line) and "        key: v" both put
        # the key at column 8.
        body = text[8:]
        if not body.strip() or body.lstrip().startswith("#"):
            continue
        indent = len(text) - len(text.lstrip())
        if i == 0 or indent == 8:
            in_with = False
            key, _, value = body.strip().partition(":")
            if key == "uses":
                step.uses = _strip(value).split("@", 1)[0]
            elif key == "name":
                step.name = _strip(value)
            elif key == "id":
                step.id = _strip(value)
            elif key == "with":
                in_with = True
        elif in_with and indent == 10:
            key, _, value = text.strip().partition(":")
            step.with_[key] = _strip(value)
        elif in_with and indent > 10 and step.with_:
            # continuation of a block scalar (path: |): append to the last input
            last = list(step.with_)[-1]
            step.with_[last] = (step.with_[last] + "\n" + text.strip()).strip()
    return step


def parse_jobs(text: str) -> list[Job]:
    lines = text.split("\n")
    try:
        top = next(i for i, ln in enumerate(lines) if ln.rstrip() == "jobs:")
    except StopIteration:
        return []
    jobs: list[Job] = []
    cur: Job | None = None
    step_start: int | None = None

    def close_step(end: int) -> None:
        nonlocal step_start
        if cur is not None and step_start is not None:
            cur.steps.append(parse_step(lines[step_start:end], step_start))
        step_start = None

    for i in range(top + 1, len(lines)):
        ln = lines[i]
        if ln and not ln.startswith(" ") and not ln.startswith("#"):
            close_step(i)
            break
        m = JOB_RE.match(ln)
        if m:
            close_step(i)
            cur = Job(m[1], i + 1)
            jobs.append(cur)
            continue
        if cur is None:
            continue
        mu = JOB_USES_RE.match(ln)
        if mu:
            close_step(i)
            cur.uses = _strip(mu[1])
            continue
        if STEP_RE.match(ln):
            close_step(i)
            step_start = i
        elif (
            step_start is not None
            and ln.strip()
            and not ln.startswith("      ")
            and not ln.lstrip().startswith("#")
        ):
            # a job-level key after the steps list (rare): ends the step
            close_step(i)
    close_step(len(lines))
    return jobs


def _flavour_literals(value: str) -> list[str]:
    """Flavour names a ``${{ }}`` expression can yield: its quoted literals that
    look like a flavour (lowercase-dash words, not true/false or a matrix value)."""
    return [
        lit
        for lit in re.findall(r"'([^']*)'", value)
        if re.fullmatch(r"[a-z][a-z0-9-]*", lit) and lit not in {"true", "false"}
    ]


def check_workflow(path: str, text: str, savers: dict[str, list[str]] | None = None) -> list[str]:
    """Violations in one workflow. When ``savers`` is given, each job that saves
    a literal flavour is recorded in it as "path:job" (check() compares them
    across workflows)."""
    errs: list[str] = []
    raw_setup = 0
    for n, line in enumerate(text.split("\n"), 1):
        if OLD_SHARED_KEY.search(line):
            errs.append(
                f"{path}:{n}: the old shared Go cache key; restore a flavour through {RESTORE}"
            )
        if SETUP_GO_LINE.match(line):
            raw_setup += 1
    jobs = parse_jobs(text)
    parsed_setup = sum(s.uses == "actions/setup-go" for j in jobs for s in j.steps)
    if parsed_setup != raw_setup:
        errs.append(
            f"{path}: {raw_setup} actions/setup-go lines but {parsed_setup} parsed setup-go steps; "
            "a job this check cannot read (indentation) would pass unchecked"
        )
    for job in jobs:
        if job.uses and (path, job.name) not in REUSABLE_ALLOWED:
            errs.append(
                f"{path}:{job.line}: job {job.name} calls reusable workflow {job.uses}, whose Go jobs this "
                "check cannot see; add it to REUSABLE_ALLOWED with where its cache is tracked"
            )
        setup = [s for s in job.steps if s.uses == "actions/setup-go"]
        for s in job.steps:
            if s.uses.startswith("actions/cache") and GO_CACHE_PATH.search(s.with_.get("path", "")):
                errs.append(
                    f"{path}:{s.line}: job {job.name}: {s.uses} over the Go cache; use {RESTORE} and {SAVE}"
                )
        if not setup:
            continue
        for s in setup:
            if s.with_.get("cache", "").lower() != "false":
                errs.append(f"{path}:{s.line}: job {job.name}: setup-go without `cache: false`")
        restores = [s for s in job.steps if s.uses == RESTORE]
        saves = [s for s in job.steps if s.uses == SAVE]
        if len(restores) != 1:
            errs.append(
                f"{path}:{job.line}: Go job {job.name} has {len(restores)} {RESTORE} steps, needs exactly 1"
            )
            continue
        r = restores[0]
        flavour, save = r.with_.get("flavour", ""), r.with_.get("save", "")
        if not flavour:
            errs.append(f"{path}:{r.line}: job {job.name}: restore without a flavour")
        elif "${{" in flavour:
            lits = _flavour_literals(flavour)
            if not lits:
                errs.append(
                    f"{path}:{r.line}: job {job.name}: flavour expression yields no flavour name"
                )
            for lit in lits:
                if lit not in FLAVOURS:
                    errs.append(f"{path}:{r.line}: job {job.name}: unknown flavour {lit!r}")
        elif flavour not in FLAVOURS:
            errs.append(f"{path}:{r.line}: job {job.name}: unknown flavour {flavour!r}")
        if not save:
            errs.append(
                f"{path}:{r.line}: job {job.name}: restore without `save` (`save: never` marks restore-only)"
            )
        elif "${{" not in save and save not in SAVE_VALUES:
            errs.append(
                f"{path}:{r.line}: job {job.name}: save {save!r} is not main, main-and-pr or never"
            )
        if save == "never":
            if saves:
                errs.append(
                    f"{path}:{saves[0].line}: job {job.name}: restore-only (`save: never`) but has a save step"
                )
        elif save:
            if len(saves) != 1:
                errs.append(
                    f"{path}:{job.line}: job {job.name} may save ({save}) but has {len(saves)} {SAVE} steps"
                )
            elif saves[0].line < r.line:
                errs.append(f"{path}:{saves[0].line}: job {job.name}: save step before the restore")
            else:
                for inp, out in (
                    ("key", "key"),
                    ("cache-hit", "cache-hit"),
                    ("save-allowed", "save-allowed"),
                ):
                    want = f"${{{{ steps.{r.id}.outputs.{out} }}}}"
                    if not r.id or saves[0].with_.get(inp, "") != want:
                        errs.append(
                            f"{path}:{saves[0].line}: job {job.name}: save input {inp} must be {want!r} "
                            "(the restore step's own output; give the restore step an id)"
                        )
            if savers is not None and flavour and "${{" not in flavour:
                savers.setdefault(flavour, []).append(f"{path}:{job.name}")
    return errs


def check(root: Path) -> list[str]:
    errs: list[str] = []
    savers: dict[str, list[str]] = {}
    for rel in WORKFLOWS:
        p = root / rel
        if not p.is_file():
            errs.append(f"{rel}: missing")
            continue
        errs.extend(check_workflow(rel, p.read_text(), savers))
    for flavour, jobs in sorted(savers.items()):
        if len(jobs) > 1:
            errs.append(
                f"flavour {flavour!r} has {len(jobs)} saving jobs ({', '.join(jobs)}); one saver per flavour, "
                "every other job `save: never`"
            )
    return errs


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n", 1)[0])
    ap.add_argument("--root", default=Path(__file__).resolve().parents[2], type=Path)
    args = ap.parse_args(argv)
    errs = check(args.root)
    for e in errs:
        print(f"::error::{e}")
    if errs:
        print(f"go cache scheme: {len(errs)} violation(s)")
        return 1
    print(f"go cache scheme: {len(WORKFLOWS)} workflows conform")
    return 0


if __name__ == "__main__":
    sys.exit(main())
