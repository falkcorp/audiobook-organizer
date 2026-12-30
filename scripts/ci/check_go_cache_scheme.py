#!/usr/bin/env python3
# file: scripts/ci/check_go_cache_scheme.py
# guid: 594e1525-38ec-4482-8348-8b1d5922cff3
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
    ".github/workflows/binary-smoke.yml",
    ".github/workflows/codeql.yml",
    ".github/workflows/e2e.yml",
    ".github/workflows/lint-trial.yml",
    ".github/workflows/ratchet-lower.yml",
    ".github/workflows/security.yml",
    ".github/workflows/split-readiness.yml",
    ".github/workflows/unit-lifecycle.yml",
    ".github/workflows/vulnerability-scan.yml",
)

# Go jobs that set up Go with `cache: false` and restore no build cache, each
# with its reason. Every other setup-go job restores exactly one flavour.
NO_RESTORE_ALLOWED = {
    (
        ".github/workflows/security.yml",
        "dependencies-go",
    ): "go-dependency-submission reads the module graph and compiles nothing",
}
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
SAVE_VALUES = frozenset({"main", "never"})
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
    ): "Minimal CI (github-common reusable-ci-minimal.yml): its Go jobs are off "
    "(REUSABLE_GO_OFF); what is left (super-linter, summary) caches no Go",
    (
        ".github/workflows/nightly.yml",
        "full-ci",
    ): "github-common reusable-ci.yml: GO-CACHE-OUTSIDE-CI",
    (
        ".github/workflows/security.yml",
        "advanced-security",
    ): "github-common reusable-security.yml: its one setup-go sets cache: false "
    "(checked at bd20b4030, line 487) and it has no actions/cache over Go",
}

# Minimal CI's three Go jobs each restored and saved their own Go cache per pull
# request ref (0.7-1.5 GiB each, outside this scheme), so the job that calls it
# must keep every one of them off: go-vet-lint in ci.yml runs vet, build and
# golangci-lint as a reader, and the short shards replace its Go Tests.
REUSABLE_GO_OFF = {
    (".github/workflows/ci.yml", "ci"): ("run-go-tests", "run-go-vet-build", "go-lint"),
}


def _job_text(text: str, job: str) -> str:
    """The lines of one top-level job, from its header to the next job's."""
    lines = text.split("\n")
    start = next(
        (i for i, ln in enumerate(lines) if re.match(rf"^  {re.escape(job)}:\s*(#.*)?$", ln)), None
    )
    if start is None:
        return ""
    end = next((i for i in range(start + 1, len(lines)) if JOB_RE.match(lines[i])), len(lines))
    return "\n".join(lines[start:end])


def _reusable_go_off_errors(path: str, text: str) -> list[str]:
    errs = []
    for (p, job), inputs in REUSABLE_GO_OFF.items():
        if p != path:
            continue
        block = _job_text(text, job)
        for name in inputs:
            if not re.search(rf"^      {re.escape(name)}: false\s*(#.*)?$", block, re.M):
                errs.append(
                    f"{path}: job {job} must pass `{name}: false` to the reusable workflow; "
                    "its Go jobs save their own Go cache per pull request"
                )
    return errs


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
    errs.extend(_reusable_go_off_errors(path, text))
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
        if (path, job.name) in NO_RESTORE_ALLOWED:
            if restores or saves:
                errs.append(
                    f"{path}:{job.line}: job {job.name} is in NO_RESTORE_ALLOWED but restores or saves"
                )
            continue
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
                f"{path}:{r.line}: job {job.name}: save {save!r} is not main or never "
                "(only main saves a build cache)"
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


GC_JOB = "go-cache-gc"
GC_SCRIPT = "scripts/ci/go_cache_gc.py main-gc"
PR_CLEANUP = ".github/workflows/go-cache-pr-cleanup.yml"
CLOSED_SWEEP = ".github/workflows/go-cache-closed-pr-sweep.yml"
# Every ${{ }} expression those two files may contain, each only as the whole
# value of an env line ("NAME: ${{ expr }}"), never inside a run script.
PR_CLEANUP_EXPRS = frozenset(
    {"github.token", "github.repository", "github.event.pull_request.number"}
)
CLOSED_SWEEP_EXPRS = frozenset({"github.token", "github.repository", "inputs.dry-run"})
EXPR_RE = re.compile(r"\$\{\{\s*(.*?)\s*\}\}")
ENV_EXPR_LINE = re.compile(r"^\s+[A-Z_]+: \$\{\{ [a-z_.-]+ \}\}$")


def _top_block(text: str, key: str) -> list[str]:
    """Lines of a top-level ``key:`` block (the key line's value plus its
    indented body), or [] when absent."""
    lines = text.split("\n")
    for i, ln in enumerate(lines):
        if ln.split("#", 1)[0].rstrip().startswith(f"{key}:") and not ln.startswith(" "):
            body = [ln]
            for nxt in lines[i + 1 :]:
                if nxt and not nxt.startswith(" ") and not nxt.startswith("#"):
                    break
                if nxt.strip() and not nxt.lstrip().startswith("#"):
                    body.append(nxt)
            return body
    return []


def _shared_block(gc_source: str) -> str:
    a = gc_source.index("# --- SHARED with")
    b = gc_source.index("# --- SHARED: end ---") + len("# --- SHARED: end ---")
    return gc_source[a:b]


def check_restricted_workflow(
    path: str, text: str, gc_source: str, events: list[str], exprs: frozenset[str], perms: list[str]
) -> list[str]:
    """go-cache-pr-cleanup.yml and go-cache-closed-pr-sweep.yml run with a write
    token and no checkout. Fail when either gains a trigger, a step that uses
    an action (checkout included), an event field or expression beyond its
    allowed set, an expression outside an env line, permissions beyond its own
    job's, or a selection that differs from go_cache_gc.py's SHARED block."""
    errs: list[str] = []
    on = [ln.strip() for ln in _top_block(text, "on")]
    if on[:1] != ["on:"] or on[1:] != events:
        errs.append(f"{path}: triggers must be exactly {events}, got {on[1:]}")
    if [ln.strip() for ln in _top_block(text, "permissions")] != ["permissions: {}"]:
        errs.append(f"{path}: top-level permissions must be `permissions: {{}}`")
    jobs = parse_jobs(text)
    if len(jobs) != 1:
        errs.append(f"{path}: must have exactly one job, has {len(jobs)}")
    lines = text.split("\n")
    for n, ln in enumerate(lines, 1):
        code = ln.split(" #", 1)[0]
        if re.match(r"^\s*(-\s+)?uses:", code):
            errs.append(f"{path}:{n}: no action may run here (no checkout, no third-party action)")
        for expr in EXPR_RE.findall(code):
            if expr not in exprs:
                errs.append(f"{path}:{n}: expression ${{{{ {expr} }}}} is not allowed here")
            elif not ENV_EXPR_LINE.match(code):
                errs.append(f"{path}:{n}: ${{{{ {expr} }}}} may appear only as a whole env value")
        if (
            re.search(r"github\.(event|head_ref)", code)
            and "github.event.pull_request.number" not in code
        ):
            errs.append(f"{path}:{n}: no event field but the pull request number")
    if jobs:
        jl = jobs[0].line
        perm_lines: list[str] = []
        in_perm = False
        for ln in lines[jl:]:
            if ln.startswith("  ") and not ln.startswith("   "):
                break
            if ln.rstrip() == "    permissions:":
                in_perm = True
                continue
            if in_perm:
                if ln.startswith("      ") and ln.strip():
                    perm_lines.append(ln.strip())
                elif ln.strip():
                    in_perm = False
        if sorted(perm_lines) != sorted(perms):
            errs.append(f"{path}: job permissions must be exactly {perms}, got {perm_lines}")
    block = _shared_block(gc_source)
    import textwrap

    if textwrap.indent(block, "          ") not in text:
        errs.append(
            f"{path}: its selection must be scripts/ci/go_cache_gc.py's SHARED block verbatim "
            "(indented ten spaces inside the heredoc)"
        )
    if path == PR_CLEANUP and "*[!0-9]*" not in text:
        errs.append(f"{path}: the PR number must be refused unless it is digits only")
    return errs


def _gc_errors(
    path: str, text: str, saved: set[str], saver_jobs: set[str], mod_saver: bool
) -> list[str]:
    """A workflow that saves a build or module cache needs a go-cache-gc job
    that needs every saver, lists exactly the families saved here, and is the
    only job of the workflow with actions: write."""
    errs: list[str] = []
    jobs = {j.name: j for j in parse_jobs(text)}
    want = {f"build:{f}" for f in saved} | ({"gomod"} if mod_saver else set())
    lines = text.split("\n")
    # Job-level grants only: nightly.yml's workflow-level permissions (for
    # its reusable full-ci call) predate the scheme and are not a job's.
    writers = [
        n
        for n, ln in enumerate(lines, 1)
        if re.match(r"^      actions:\s*write\b", ln.split(" #", 1)[0])
    ]
    if not want:
        if writers:
            errs.append(f"{path}:{writers[0]}: actions: write in a workflow with no Go cache saver")
        return errs
    gc = jobs.get(GC_JOB)
    if gc is None:
        return [f"{path}: saves {sorted(want)} but has no {GC_JOB} job"]
    end = min([j.line for j in jobs.values() if j.line > gc.line] + [len(lines) + 1])
    body = "\n".join(lines[gc.line - 1 : end - 1])
    m = re.search(r"^    needs: \[([^\]]*)\]", body, re.M)
    needs = {x.strip() for x in m[1].split(",")} if m else set()
    if not saver_jobs <= needs:
        errs.append(
            f"{path}:{gc.line}: {GC_JOB} must need every saver {sorted(saver_jobs)}, needs {sorted(needs)}"
        )
    if GC_SCRIPT not in body:
        errs.append(f"{path}:{gc.line}: {GC_JOB} must run {GC_SCRIPT}")
    fams = set(re.findall(r"--family (\S+)", body))
    if fams != want:
        errs.append(
            f"{path}:{gc.line}: {GC_JOB} families {sorted(fams)} != saved here {sorted(want)}"
        )
    for n in writers:
        if not (gc.line <= n < end):
            errs.append(f"{path}:{n}: actions: write outside {GC_JOB}")
    if "refs/heads/main" not in body:
        errs.append(f"{path}:{gc.line}: {GC_JOB} must run only on main")
    return errs


DOCKER_IMAGE = ".github/workflows/docker-image.yml"


def _docker_cache_errors(text: str) -> list[str]:
    """docker-image.yml's buildkit layer cache: every export is main's push
    only, mode=max (mode=min exports only the target's own layers, and ci-cache
    has none worth keeping) and of the ci-cache stage only. Exports from pull
    requests, and later main's exports of the stages that copy the source tree,
    were the largest thing crowding main's Go caches out of the 10 GB cache."""
    errs = []
    lines = [(n, ln) for n, ln in enumerate(text.split("\n"), 1) if re.match(r"^\s+cache-to:", ln)]
    if not lines:
        errs.append(f"{DOCKER_IMAGE}: no cache-to line found; this check cannot see its exports")
    for n, ln in lines:
        if "github.event_name == 'push'" not in ln or "mode=max" not in ln or "mode=min" in ln:
            errs.append(
                f"{DOCKER_IMAGE}:{n}: the layer cache may be exported only by main's push, "
                "with mode=max (`${{ github.event_name == 'push' && 'type=gha,mode=max,...' || '' }}`)"
            )
        above = text.split("\n")[: n - 1]
        step = max((i for i, x in enumerate(above) if re.match(r"^\s+- ", x)), default=0)
        if not any(re.match(r"^\s+target: ci-cache$", x) for x in above[step:]):
            errs.append(
                f"{DOCKER_IMAGE}:{n}: only a step with `target: ci-cache` may export the layer cache; "
                "the other stages' layers change with every commit"
            )
    return errs


def check(root: Path) -> list[str]:
    errs: list[str] = []
    savers: dict[str, list[str]] = {}
    mod_savers: list[str] = []
    texts: dict[str, str] = {}
    for rel in WORKFLOWS:
        p = root / rel
        if not p.is_file():
            errs.append(f"{rel}: missing")
            continue
        texts[rel] = p.read_text()
        errs.extend(check_workflow(rel, texts[rel], savers))
    for rel, text in texts.items():
        saved: set[str] = set()
        saver_jobs: set[str] = set()
        has_mod = False
        for job in parse_jobs(text):
            for s in job.steps:
                if s.uses != RESTORE:
                    continue
                save = s.with_.get("save", "")
                if s.with_.get("modules", "restore") == "save":
                    mod_savers.append(f"{rel}:{job.name}")
                    has_mod = True
                    saver_jobs.add(job.name)
                if save and save != "never":
                    saver_jobs.add(job.name)
                    fl = s.with_.get("flavour", "")
                    saved |= set(_flavour_literals(fl)) if "${{" in fl else {fl}
        # A flavour expression can name a flavour another job saves (the
        # short shards read `plain` in the merge queue): only this workflow's
        # literal savers and expression flavours nobody else saves count.
        literal_elsewhere = {
            f for f, js in savers.items() for j in js if not j.startswith(rel + ":")
        }
        saved = {
            f
            for f in saved
            if f not in literal_elsewhere or any(j.startswith(rel + ":") for j in savers.get(f, []))
        }
        errs.extend(_gc_errors(rel, text, saved, saver_jobs, has_mod))
    for flavour, jobs in sorted(savers.items()):
        if len(jobs) > 1:
            errs.append(
                f"flavour {flavour!r} has {len(jobs)} saving jobs ({', '.join(jobs)}); one saver per flavour, "
                "every other job `save: never`"
            )
    if len(mod_savers) != 1:
        errs.append(
            f"exactly one job may restore with `modules: save`, found {mod_savers or 'none'}"
        )
    gc_path = root / "scripts/ci/go_cache_gc.py"
    gc_source = gc_path.read_text() if gc_path.is_file() else ""
    for rel, events, exprs, perms in (
        (
            PR_CLEANUP,
            ["pull_request_target:", "types: [closed]"],
            PR_CLEANUP_EXPRS,
            ["actions: write"],
        ),
        (
            CLOSED_SWEEP,
            [
                "workflow_dispatch:",
                "inputs:",
                "dry-run:",
                "description: List what would be deleted, delete nothing",
                "type: boolean",
                "default: true",
            ],
            CLOSED_SWEEP_EXPRS,
            ["actions: write", "pull-requests: read"],
        ),
    ):
        p = root / rel
        if not p.is_file():
            errs.append(f"{rel}: missing")
        elif not gc_source:
            errs.append("scripts/ci/go_cache_gc.py: missing")
        else:
            errs.extend(
                check_restricted_workflow(rel, p.read_text(), gc_source, events, exprs, perms)
            )
    dk = root / DOCKER_IMAGE
    if dk.is_file():
        errs.extend(_docker_cache_errors(dk.read_text()))
    return errs


def _budget_verdict(root: Path) -> tuple[bool, str]:
    sys.path.insert(0, str(root / "scripts" / "ci"))
    try:
        import go_cache_gc
    finally:
        sys.path.pop(0)
    return go_cache_gc.budget_verdict()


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
    within, msg = _budget_verdict(args.root)
    print(msg if within else f"::warning::{msg}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
