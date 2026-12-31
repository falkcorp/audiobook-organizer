#!/usr/bin/env python3
# file: scripts/ci/short_test_shards.py
# guid: 6c2f9a47-3e1b-4d88-9f05-b7a1d4e3c862
"""Run the whole short Go test suite as one of N shards, then merge coverage.

`make test-short` runs `go test ./... -short -race` as one process tree, so
the PR gate takes as long as its slowest package plus everything queued behind
it (19-23 minutes on a GitHub runner). This script splits the same suite into
N shards that run on separate runners (ci.yml's `go-test-short-shards`
matrix):

  * Units. Every package `go list ./...` reports is a unit. A package whose
    weight exceeds _SPLIT_CAP seconds is split into ceil(weight / _SPLIT_CAP)
    groups of top-level test names with go_test_shards.balance(), balanced by
    the per-test seconds in go_test_timings.json; each group is its own unit.
  * Assignment. Longest-processing-time-first over all units into N bins,
    deterministic (sorted by (-weight, name), ties to the lowest bin), the
    same rule fixture_test_packages.shard uses.
  * Run. A shard runs all its whole packages in one `go test` invocation and
    each split group as `go test -run '^(A|B|...)$' pkg`, all at once by
    default (see run_shard for why), each with its own -coverprofile;
    go_test_shards.merge_profiles then folds them into --out.
  * Completeness. Before anything runs, every shard checks that each package
    is assigned exactly once (whole, or as split groups and never both) and
    that the split groups of every split package cover its `go test -list`
    names exactly once (one `go test -list` call for all split packages,
    go_test_shards.list_tests_many: see there for why not one per package). `--check` extends the name-level check to every test
    package. A compile error in a listed package fails the shard
    (go_test_shards.list_tests exits non-zero), and a split group whose
    pattern matched nothing fails it too.

Modules (R1-03, 09 §9.4 R1's CI classification). `go list ./...` from the
root never reaches the nested core/ module, so core's packages are listed with
`go -C core list ./...` and keyed `core/<path>`: a weights entry for core can
never collide with a root package. The root packages fill the N numbered
shards; the core packages fill CORE_SHARDS extra core shards (`--shard
core/K/C`, longest first, like the root shards; `--shard core/N` is the older
single core shard that takes every core package). A core shard runs
`go -C core test` and writes a profile of core packages only (a shard never
mixes modules): ci.yml's coverage job merges the core shards' profiles into
core/coverage.out and runs `make -C core coverage-floor` against
core/.ci/coverage-floor.txt (R1-23), and merges only the root shards' for the
root floor. Until 2026-12-08 core shards wrote none and core-ci.yml's
`make -C core ci` ran core's whole short suite a second time for that floor. A weights entry that names no package of either module
fails the plan ("stale weight"): the entry would otherwise sit unread, and the
balance it was written for would silently stop applying.

Weights (short_test_weights.json, package -> seconds; JSON carries no header,
so its provenance is recorded here). The `core/` entries (re-measured 2026-12-13) are the
`ok` times of every core package that took 30 s or more across the three core
shards of pull_request run 49129463651 (jobs 151129048848, 151129048851 and
151129048925, -short -race, 4-vCPU runners), so they carry those calls'
contention. The 2026-12-08 values came from the single core shard of run
48073631708 and had drifted up to 2x either way. They only balance the core shards against each other, which no
drift guard checks, and core packages are never split, so their scale against
the root entries does not matter. Since 2026-11-28 every value is GitHub
seconds under `go test -short -race`: the package's own `ok <pkg> <N>s` time
(summed over its split groups), the larger of main's push run 46191351878 and
#5067's run 46181238048, rounded up, for every root package that took 30 s or
more. The previous values were Mac `-short` seconds from October (appendix A.7
of docs/proposals/2026-10-holistic/07-design-decisions-and-modularity.md and
later Mac runs) and had gone stale by up to 100x: internal/books/cutover
weighed 250 and took 2480 s, internal/applygate weighed the 10 s default and
took 793 s, so shard 4/4 ran out its 32-minute step on main. One entry is not a
plain measurement: internal/books/cutover is 2600, its measured 2480 scaled up
for the verdict sweep's partition (CUTOVER-FIXTURE-TIME). The old sweep booted
the harness twice (auth on, auth off); the six partition tests boot once each
and the cover test once more, so the package pays five more boots, about 210
of its 5811 u0 seconds at the cover test's 42 s per boot (2026-11-28):
2480 x 5811 / 5601 = 2573, rounded up. `cmd` is the second entry that is not a
plain `ok` time (2026-12-03). It was 159; about 30 test commits later (the CLI
state-directory and restore cells) it takes 410-1018 s, so every pull request
whose shard 1/4 held it failed the drift guard below (#5162, #5164, #5168), at
2.7-3.3x its weight once contention is divided out. The weights are in the unit
of contention 1, but a shard's `ok` times carry that shard's contention, so
`cmd`'s entry is its measured time divided by the contention of the same run,
over the nine shard-1 runs of main's pushes 46892316108, 46990346325,
47015313533, 47142562480, 47194328260 and 47222766187 and the three failed
pull_request jobs 143762595904, 143951823251 and 143939606653: 304, 309, 322,
337, 383, 430, 435, 437, 530, median 383 (the failed jobs are 430, 530 and
435). It is 435, the 7th of the nine, not the largest (530), which is one run
at the quietest contention. Nothing here picks it to stay under `_SPLIT_CAP`:
435 is below it because the data is. `cmd`'s tests have never been split by
name, which needs per-test seconds from a `go test -json` run, as for the
packages in go_test_timings.json; if `cmd` is measured above 450 again, split
it with those timings. `_SPLIT_CAP` is in the same unit. The drift guard in run_shard (`_DRIFT_FACTOR`) now fails a shard
when a root package's measured time leaves its weight far behind, measured
against the shard's own contention (`contention`), so a stale weight is caught
on the run that goes stale, not when a shard times out.
A package with tests that is in
neither file weighs _DEFAULT_WEIGHT (as in fixture_test_packages.py); a package
without test files weighs _NO_TESTS_WEIGHT (it still runs, because `go test`
reports its statements as uncovered and the coverage total depends on that).
A stale weight costs balance, never coverage. Four entries were lowered on 2026-12-30
with the change that made their tests faster (internal/arch 913 to 500,
internal/scanner 243 to 130, core/archtest/tasklint 636 to 300,
core/internal/executor 1110 to 900): the old value times the local before/after
ratio of the package under -short -race, with room for a cold build cache.
Replace them with `ok` times from main's next runs.

Memory (short_test_memory.json, package -> MiB; added 2026-12-04, #5187).
Seconds were the planner's only measure until a plan that was balanced on
paper (3708 s per shard) lost its runner: with `cmd` re-based to 435 s, LPT put
cmd, internal/maintenance/jobs and internal/plugins on shard 3/4 beside a
plugins/maintenance group and a books group, and that shard's runner received
"a shutdown signal" 14-18 minutes into its tests in five runs out of six
(run 47235633990 attempts 1-3; scratch runs 47341386858 and the branch
diag/shard3-memory's last run). It was not a timeout: the step had 10-20 minutes
of its 37 left. A sampler of /proc/meminfo and each test binary's VmRSS every 5
s showed the runner's 16 GB and 3 GB of swap full; the shard that survived
peaked at 18.8 GB of the 19 GB. The table is each package's largest VmRSS seen
in eight sampled shard runs on 2026-12-04 (the four shards of #5187's plan and
the four of main's), rounded up to 10 MiB; a split package's entry is its
largest group's. The largest: internal/maintenance/jobs 8989,
internal/plugins/maintenance 6907, internal/books 5995,
internal/server/handlers 3226, cmd 3002, internal/books/cutover 2606.
memory_score models a shard as every split group (each its own binary, all
running at once) plus the _WHOLE_CALL_PARALLEL largest whole packages, which
the whole-package call runs -p at a time. assign() keeps each shard within
_MEMORY_BUDGET_MIB, and the plan fails, naming the shard and its heaviest
units, when it cannot. A memory entry that names no package fails the plan,
as a stale weight does. Re-measure the table with the same sampler when a
package's tests grow, and say where the numbers came from here.

Usage:
  short_test_shards.py --shard K/N --out FILE [--jobs J] [--weights FILE]
      [--timings FILE] -- -short -race -covermode=atomic -timeout 25m
  short_test_shards.py --shard core/K/C --out FILE -- -short -race -covermode=atomic -timeout 25m
  short_test_shards.py --shard core/N --out FILE -- -short -race -covermode=atomic -timeout 25m
  short_test_shards.py --shard K/N --plan -- -short -race
  short_test_shards.py [--shard K/N] --check -- -short -race
  short_test_shards.py --merge OUT IN [IN ...]

Every argument after `--` goes to each `go test` call; the script adds only
-coverprofile and, for split groups, -run.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import json
import math
import os
import re
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from collections import Counter
from dataclasses import dataclass
from typing import Callable

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import go_test_shards as gts  # noqa: E402

_HERE = os.path.dirname(os.path.abspath(__file__))
# In the same unit as the weights: GitHub seconds under -short -race. A unit
# above this is split. The weights were measured in an earlier layout; in
# this one every call of a shard runs at once, and #5095's first run
# (2026-11-28) measured the busiest shard at about 2.2x its weights. At 2.2x a
# 450 s group takes about 990 s, inside the shards' 25m -timeout with a third
# to spare. A single top-level test cannot be split and can exceed the cap:
# on 2026-11-28 the largest were m4's TestCutover_ResumableCrashMatrix (about
# 538 s) and cutover's TestRegisteredReach_Oracle (about 522 s); Oracle's
# group took 1132 s in that run, which is why the timeout is 25m, not 20m
# (Makefile SHARD_TIMEOUT). Partitioning those tests is F4-08 PR B.
_SPLIT_CAP = 450.0
# Memory, in MiB of peak RSS under -short -race on a GitHub runner (4 vCPU,
# 16 GB RAM, 3 GB swap). A shard's memory_score must stay within the budget;
# the module docstring's short_test_memory.json paragraph has the
# measurements. Calibration (2026-12-04): the eight shards measured scored
# 15.1-31.4k. The four that peaked at 8.8-12.2 GB scored 15.1-25.7k. Main's
# shard 4/4 scored 28.2k and peaked at 18.0 GB, inside 0.9 GB of the runner's
# total, and #5187's shard 3/4 scored 31.4k and lost its runner. 24k sits
# under every composition that stayed clear of the edge.
# Recalibrated 2026-12-08: PR 5283's shard 2/5 scored 23.5k and lost its
# runner twice (avail 331 MiB, swap 2.7 GB, then the runner's shutdown
# signal), so 24k no longer sits under every composition. With five root
# shards there is room for a lower budget: 20k.
# Recalibrated again 2026-12-08 (evening): 20k was still too loose. With six
# root shards, a 19.6k shard (books#4, cutover#2, both m4 groups,
# maintenance/jobs, arch#3) lost its runner four times in a row on PR 5288
# (avail 116 MiB, swap 3.0 GB full, runner shutdown signal), and 19.6k shards
# lost runners on PR 5292, PR 5294 and main run 48141081674. No six-shard plan
# fits under 17k: every split group of internal/books (6000) and
# internal/plugins/maintenance (6910) counts in full. Eight root shards fit
# under 15k (largest 15.0k, estimated 2137 s against 2876 s with six), so
# SHORT_SHARDS is 8 and the budget 15k. 8 to 14 (2026-12-14): Actions minutes
# on standard runners are free under the plan, so CI fans out to ~32 hosted
# jobs (14 root + 6 core + 12 fixture); root shards estimate ~1,212 s each.
# 14 to 20 and core 6 to 8 (2026-12-14, owner: every job under 10 minutes):
# with test names read from source a shard no longer spends 6-9 min listing
# before its first test, and ~850 s estimates measure ~300-400 s of tests.
_MEMORY_BUDGET_MIB = 15000.0
# A package not in the table: about the measured 75th percentile (176 MiB) of
# the 126 packages measured, rounded up; the median was 105.
_DEFAULT_MEMORY_MIB = 200.0
# go test's -p for the whole-package call: GOMAXPROCS, the runner's 4 vCPUs.
_WHOLE_CALL_PARALLEL = 4
_DEFAULT_WEIGHT = 10.0
_NO_TESTS_WEIGHT = 1.0
# The number of root shards (K/N, N = this) every workflow runs, plus the one
# core shard `core/N`. scripts/ci/go_shard_matrix.py builds ci.yml's and
# nightly.yml's matrices from this constant: change it here and both follow.
SHORT_SHARDS = 20
# The number of core shards `core/K/C` (C = this). One core shard ran every
# core package in one `go test` call and was the longest job of a pull
# request: 34 minutes of tests after an 8-minute prelude on 2026-12-08 (run
# 48073631708), against 20-30 minutes for a root shard. The core weights in
# short_test_weights.json balance these bins. 3 to 4 (2026-12-13): the
# core weights were re-measured from run 49129463651, where stale ones
# (kernel 559 s and executor 548 s, measured 1,170 s and 1,110 s) put kernel,
# executor, archtest/guards and examples/hello in one shard: 28.6 minutes.
# Four bins of about 1,400 s give kernel and executor a shard each. 4 to 6
# (2026-12-14): the ~32-runner fan-out above.
CORE_SHARDS = 8
# Linux caps a single argv string at 131072 bytes (MAX_ARG_STRLEN); macOS has
# no such cap, so a local run cannot catch an oversized -run pattern. The
# largest today is ~76 KB (all of internal/plugins/maintenance in one group).
_MAX_PATTERN = 120_000
# The nested Go modules besides the root, as (module directory, key prefix).
# Matches the root Makefile's GO_MODULE_DIRS; the root is always listed first.
CORE_DIR = "core"

# Import paths -> their `go test -list` names, in one go invocation.
Lister = Callable[[list[str], list[str]], dict[str, list[str]]]


@dataclass(frozen=True)
class Package:
    path: str  # import path, as passed to go test
    key: str  # module-relative key used by the weights and timings files
    has_tests: bool
    module: str = "."  # "." (root) or CORE_DIR; core keys carry a "core/" prefix


@dataclass(frozen=True)
class Unit:
    pkg: Package
    group: int  # 0: the whole package; 1..k: split group
    names: tuple[str, ...]  # empty for a whole package
    weight: float

    @property
    def label(self) -> str:
        return self.pkg.key if self.group == 0 else f"{self.pkg.key}#{self.group}"


# How go test's output is captured. Decoded as text for the report, with
# undecodable bytes replaced: a test that prints raw bytes (a gzip body starts
# 0x1f 0x8b) made strict UTF-8 decoding raise UnicodeDecodeError on 2026-11-08
# (#4455 shard 4/4). That crashed the whole shard and threw away every real
# test result in it.
GO_TEST_IO: dict[str, object] = {"capture_output": True, "text": True, "errors": "replace"}


def _load_module(directory: str) -> list[Package]:
    """Every package `go test ./...` would run in one module, in `go list` order."""
    fmt = "{{.ImportPath}} {{len .TestGoFiles}} {{len .XTestGoFiles}}"
    base = ["go"] if directory == "." else ["go", "-C", directory]
    mod = subprocess.run([*base, "list", "-m"], capture_output=True, text=True)
    res = subprocess.run([*base, "list", "-f", fmt, "./..."], capture_output=True, text=True)
    for r in (mod, res):
        if r.returncode != 0:
            sys.stderr.write(r.stdout + r.stderr)
            raise SystemExit(f"::error::go list failed in {directory} (exit {r.returncode})")
    module = mod.stdout.strip()
    prefix = "" if directory == "." else directory + "/"
    pkgs = []
    for line in res.stdout.splitlines():
        path, tests, xtests = line.split()
        rel = "" if path == module else path.removeprefix(module + "/")
        key = (prefix + rel) if rel else (directory if directory != "." else ".")
        pkgs.append(Package(path, key, int(tests) + int(xtests) > 0, directory))
    if not pkgs:
        raise SystemExit(f"::error::go list ./... returned no packages in {directory}")
    return pkgs


def load_packages() -> list[Package]:
    """Every package of every module (root, then core when it exists)."""
    pkgs = _load_module(".")
    if os.path.isfile(os.path.join(CORE_DIR, "go.mod")):
        pkgs += _load_module(CORE_DIR)
    return pkgs


def stale_weights(weights: dict[str, float], pkgs: list[Package]) -> list[str]:
    """Weight keys that name no package of any module, sorted."""
    known = {p.key for p in pkgs}
    return sorted(k for k in weights if k not in known)


def package_weight(
    pkg: Package, weights: dict[str, float], timings: dict[str, dict[str, float]]
) -> float:
    if not pkg.has_tests:
        return _NO_TESTS_WEIGHT
    if pkg.key in weights:
        return float(weights[pkg.key])
    if pkg.key in timings:
        return float(sum(timings[pkg.key].values()))
    return _DEFAULT_WEIGHT


# No test is free. go_test_timings.json records `go test -json` elapsed
# seconds, which round to 0.00 for most tests, so a split group of a thousand
# such tests estimated at nothing. Measured on the first warm run of main's
# gate (37990246364, 2026-10-09): internal/plugins/maintenance's three groups
# were estimated at 114 s each; the two with ~250 tests ran 122-125 s, the one
# with 1,098 "free" tests ran 355 s. Solving both for a per-test cost gives
# 0.27 s on a 4-vCPU runner under -race (process start, fixture setup, Pebble
# open/close), so every test is estimated at no less than this.
_MIN_TEST_SECONDS = 0.25


def _estimate(names: list[str], timings: dict[str, float]) -> dict[str, float]:
    # The same per-name rule balance() uses for unknown names (the median of
    # the known ones), plus the floor above; balance() is then handed this
    # estimate as its timings so both agree.
    known = sorted(timings[n] for n in names if n in timings)
    default = known[len(known) // 2] if known else 1.0
    return {n: max(timings.get(n, default), _MIN_TEST_SECONDS) for n in names}


def _list_all(pkgs: list[Package], go_args: list[str], lister: Lister) -> dict[str, list[str]]:
    if not pkgs:
        return {}
    return lister([p.path for p in pkgs], go_args)


def build_units(
    pkgs: list[Package],
    weights: dict[str, float],
    timings: dict[str, dict[str, float]],
    go_args: list[str],
    lister: Lister,
) -> tuple[list[Unit], dict[str, list[str]]]:
    """Return the units and the `go test -list` names of every split package."""
    split = {}
    for p in pkgs:
        w = package_weight(p, weights, timings)
        # Core packages split too since 2026-12-14: test names are read from
        # source (gts.list_tests_many), so listing a split core package no
        # longer compiles its -race test binary on every shard. Before that,
        # core shards balanced on whole packages and core/kernel (1171 s) and
        # core/internal/executor (1110 s) each set a core shard's floor.
        if p.has_tests and w > _SPLIT_CAP:
            split[p.path] = math.ceil(w / _SPLIT_CAP)
    listed = _list_all([p for p in pkgs if p.path in split], go_args, lister)

    units: list[Unit] = []
    for p in pkgs:
        w = package_weight(p, weights, timings)
        names = listed.get(p.path)
        if not names:
            # Not split, or split but it lists no tests (only benchmarks, say):
            # running it whole is always complete.
            units.append(Unit(p, 0, (), w))
            continue
        pkg_timings = timings.get(p.key, {})
        est = _estimate(names, pkg_timings)
        total = sum(est.values()) or 1.0
        for i, group in enumerate(gts.balance(names, split[p.path], est), start=1):
            units.append(Unit(p, i, tuple(group), w * sum(est[n] for n in group) / total))
    return units, listed


def unit_memory(u: Unit, memory: dict[str, float]) -> float:
    """A unit's peak RSS in MiB (short_test_memory.json, or _DEFAULT_MEMORY_MIB)."""
    return float(memory.get(u.pkg.key, _DEFAULT_MEMORY_MIB))


def memory_score(units: list[Unit], memory: dict[str, float]) -> float:
    """What a root shard can hold in memory at once, in MiB.

    Every split group is its own `go test` call and all of a shard's calls run
    at once, so each split group counts. The whole-package call runs at most
    _WHOLE_CALL_PARALLEL test binaries at a time (go test's -p), so only its
    largest _WHOLE_CALL_PARALLEL packages count. Core units never share a
    runner with root units and are not scored.
    """
    root = [u for u in units if u.pkg.module == "."]
    split = sum(unit_memory(u, memory) for u in root if u.group)
    whole = sorted((unit_memory(u, memory) for u in root if not u.group), reverse=True)
    return split + sum(whole[:_WHOLE_CALL_PARALLEL])


def assign(
    units: list[Unit],
    count: int,
    memory: dict[str, float] | None = None,
    core_count: int = 1,
) -> list[list[Unit]]:
    """Longest-processing-time-first into `count` bins; deterministic.

    Root units fill the `count` numbered bins. Core units fill `core_count`
    extra bins after them (the core shards) the same way, by seconds alone:
    present only when the plan has core units. A root-only plan is exactly
    `count` bins.

    With `memory` (short_test_memory.json), a unit goes to the least-loaded bin
    whose memory_score stays within _MEMORY_BUDGET_MIB with it; only when no bin
    can take it does it go to the least-loaded bin regardless, and verify()
    then fails the plan. Seconds alone placed internal/maintenance/jobs (7.4 GB
    under -race), cmd, a plugins/maintenance group and a books group on one
    4-vCPU, 16 GB runner, and the runner was lost three times out of three
    (#5187, see _MEMORY_BUDGET_MIB).
    """
    bins: list[list[Unit]] = [[] for _ in range(count)]
    loads = [0.0] * count
    root = [u for u in units if u.pkg.module == "."]
    for u in sorted(root, key=lambda u: (-u.weight, u.label)):
        fits = range(count)
        if memory is not None:
            fits = [
                k for k in range(count) if memory_score(bins[k] + [u], memory) <= _MEMORY_BUDGET_MIB
            ] or range(count)
        b = min(fits, key=lambda k: (loads[k], k))
        bins[b].append(u)
        loads[b] += u.weight
    core = [u for u in units if u.pkg.module != "."]
    if core:
        core_bins: list[list[Unit]] = [[] for _ in range(core_count)]
        core_loads = [0.0] * core_count
        for u in sorted(core, key=lambda u: (-u.weight, u.label)):
            b = min(range(core_count), key=lambda k: (core_loads[k], k))
            core_bins[b].append(u)
            core_loads[b] += u.weight
        bins += core_bins
    return bins


def _root_count(bins: list[list[Unit]], has_core: bool, core_count: int) -> int:
    return len(bins) - core_count if has_core else len(bins)


def _core_name(i: int, root_count: int, core_count: int) -> str:
    if core_count == 1:
        return f"core shard (of {root_count})"
    return f"core shard {i - root_count}/{core_count}"


def memory_errors(
    bins: list[list[Unit]], memory: dict[str, float], core_count: int = 1
) -> list[str]:
    """Root shards whose memory_score is over _MEMORY_BUDGET_MIB."""
    errors = []
    has_core = any(u.pkg.module != "." for b in bins for u in b)
    root = bins[: _root_count(bins, has_core, core_count)]
    for i, b in enumerate(root, start=1):
        score = memory_score(b, memory)
        if score > _MEMORY_BUDGET_MIB:
            top = sorted(b, key=lambda u: -unit_memory(u, memory))[:4]
            errors.append(
                f"shard {i}/{len(root)}: peak-memory score {score:.0f} MiB is over the "
                f"{_MEMORY_BUDGET_MIB:.0f} MiB budget ("
                + ", ".join(f"{u.label} {unit_memory(u, memory):.0f}" for u in top)
                + "); a runner was lost to this on #5187: re-measure short_test_memory.json, "
                "split the heaviest package, or add a shard"
            )
    return errors


def verify(
    bins: list[list[Unit]],
    pkgs: list[Package],
    listed: dict[str, list[str]],
    core_count: int = 1,
) -> list[str]:
    """Problems with the plan: empty shards, packages or split names not assigned exactly once."""
    has_core = any(p.module != "." for p in pkgs)
    root_count = _root_count(bins, has_core, core_count)
    errors = []
    for i, b in enumerate(bins, start=1):
        if not b:
            errors.append(
                (
                    "core shard has no units"
                    if core_count == 1
                    else f"{_core_name(i, root_count, core_count)} has no units"
                )
                if i > root_count
                else f"shard {i}/{root_count} has no units"
            )
        for u in b:
            if i > root_count and u.pkg.module == ".":
                errors.append(f"{u.pkg.key}: root package in the core shard")
            elif i <= root_count and u.pkg.module != ".":
                errors.append(f"{u.pkg.key}: core package in root shard {i}/{root_count}")
    units = [u for b in bins for u in b]
    whole = Counter(u.pkg.path for u in units if u.group == 0)
    split_names: dict[str, list[str]] = {}
    for u in units:
        if u.group:
            split_names.setdefault(u.pkg.path, []).extend(u.names)
    for p in pkgs:
        n_whole = whole.pop(p.path, 0)
        names = split_names.pop(p.path, None)
        if n_whole > 1:
            errors.append(f"{p.key}: assigned whole {n_whole} times")
        if n_whole and names is not None:
            errors.append(f"{p.key}: assigned whole and as split groups")
        if not n_whole and names is None:
            errors.append(f"{p.key}: not assigned to any shard")
        if names is not None:
            want = set(listed.get(p.path, []))
            dup = sorted(n for n, c in Counter(names).items() if c > 1)
            missing = sorted(want - set(names))
            extra = sorted(set(names) - want)
            if dup:
                errors.append(
                    f"{p.key}: {len(dup)} tests in more than one group: {', '.join(dup[:5])}"
                )
            if missing:
                errors.append(
                    f"{p.key}: {len(missing)} tests in no group: {', '.join(missing[:5])}"
                )
            if extra:
                errors.append(
                    f"{p.key}: {len(extra)} grouped tests not in go test -list: {', '.join(extra[:5])}"
                )
    for u in units:
        if u.group and len(run_pattern(u.names)) > _MAX_PATTERN:
            errors.append(
                f"{u.label}: -run pattern is {len(run_pattern(u.names))} bytes, over "
                f"{_MAX_PATTERN}; raise its weight so the package splits into more groups"
            )
    for path in sorted(set(whole) | set(split_names)):
        errors.append(f"{path}: assigned but not in go list ./...")
    return errors


def full_check(
    bins: list[list[Unit]],
    pkgs: list[Package],
    listed: dict[str, list[str]],
    go_args: list[str],
    lister: Lister,
) -> tuple[int, int, int]:
    """Name-level union over every test package: (total, duplicates, missing)."""
    need = [p for p in pkgs if p.has_tests and p.path not in listed]
    every = dict(listed)
    every.update(_list_all(need, go_args, lister))
    assigned: Counter[tuple[str, str]] = Counter()
    for b in bins:
        for u in b:
            for n in u.names if u.group else every.get(u.pkg.path, []):
                assigned[(u.pkg.path, n)] += 1
    full = {(path, n) for path, names in every.items() for n in names}
    dup = sum(1 for k, c in assigned.items() if c > 1)
    missing = len(full - set(assigned))
    return len(full), dup, missing


def _load_json(path: str, required: bool) -> dict:
    try:
        with open(path, encoding="utf-8") as fh:
            return json.load(fh)
    except FileNotFoundError:
        if required:
            raise SystemExit(f"::error::{path} not found")
        return {}


def _print_plan(
    bins: list[list[Unit]],
    index: int,
    memory: dict[str, float] | None = None,
    core_count: int = 1,
) -> None:
    has_core = any(u.pkg.module != "." for b in bins for u in b)
    root_count = _root_count(bins, has_core, core_count)
    for i, b in enumerate(bins, start=1):
        mark = " <- this shard" if i == index else ""
        name = (
            f"shard {i}/{root_count}" if i <= root_count else _core_name(i, root_count, core_count)
        )
        mem = (
            f", memory score {memory_score(b, memory):.0f} MiB"
            if memory is not None and i <= root_count
            else ""
        )
        print(f"{name}: est. {sum(u.weight for u in b):.0f}s, {len(b)} units{mem}{mark}")
        for u in sorted(b, key=lambda u: (-u.weight, u.label)):
            what = f"{len(u.names)} tests" if u.group else "whole package"
            if u.weight > _DEFAULT_WEIGHT:
                print(f"    {u.weight:7.1f}s  {u.label}  ({what})")
        small = [u for u in b if u.weight <= _DEFAULT_WEIGHT]
        if small:
            print(
                f"    {sum(u.weight for u in small):7.1f}s  {len(small)} whole packages of <= {_DEFAULT_WEIGHT:.0f}s each"
            )


def run_pattern(names: tuple[str, ...]) -> str:
    return "^(" + "|".join(names) + ")$"


@dataclass(frozen=True)
class Call:
    label: str
    module: str  # "." or CORE_DIR: where `go test` runs
    go_args: tuple[str, ...]  # flags for this call
    args: tuple[str, ...]  # -run pattern and import paths
    is_split: bool
    # (import path, weights key, estimated seconds) of every package the call
    # runs, for the drift guard: one entry per whole package, or the one split
    # package with its group's share of the weight.
    estimates: tuple[tuple[str, str, float], ...] = ()


def plan_calls(units: list[Unit], go_args: list[str]) -> list[Call]:
    """The `go test` calls of one shard: per module, one for all whole packages
    and one per split group."""
    calls: list[Call] = []
    for module in dict.fromkeys(u.pkg.module for u in units):
        mine = [u for u in units if u.pkg.module == module]
        args = tuple(go_args)
        whole = [u for u in mine if u.group == 0]
        if whole:
            label = f"{len(whole)} whole packages" + ("" if module == "." else f" of {module}")
            calls.append(
                Call(
                    label,
                    module,
                    args,
                    tuple(u.pkg.path for u in whole),
                    False,
                    tuple((u.pkg.path, u.pkg.key, u.weight) for u in whole),
                )
            )
        for u in sorted((u for u in mine if u.group), key=lambda u: -u.weight):
            calls.append(
                Call(
                    u.label,
                    module,
                    args,
                    ("-run", run_pattern(u.names), u.pkg.path),
                    True,
                    ((u.pkg.path, u.pkg.key, u.weight),),
                )
            )
    return calls


# Weight drift guard. The weights went stale by up to 100x before anything
# noticed (2026-11-28: internal/books/cutover weighed 250 and took 2480 s, so
# shard 4/4 ran out its step limit on main), because nothing compared them with
# the durations every shard run already prints. So each root call's `ok <pkg>
# <N>s` lines are checked against that package's estimate, and a package that
# took at least _DRIFT_FLOOR seconds and more than _DRIFT_FACTOR times its
# estimate fails the shard, naming the weights entry to re-base.
#
# Why 2.5: the weights are the larger of two measured GitHub runs, and the
# widest run-to-run spread of one unit in those runs was 1.76x (internal/server
# group 2: 277 s and 487 s). 2.5 leaves about 40% headroom over that spread and
# still sits below the smallest drift that broke a shard (internal/books/store,
# 4.0x). Revisit the factor once four more runs' spread is known.
#
# Why the floor is on the measured time, not the estimate: a package on the
# 10 s default that grows to 300 s is exactly the drift to catch. Every package
# measured at 30 s or more is re-based, so a slow runner (1.76x) cannot lift an
# unmeasured one over the floor: 30 x 1.76 is 53 s.
#
# The ratio is taken against the shard's own contention, not against 1. Every
# call of a shard runs at once on a 4-vCPU runner, so a package's elapsed time
# depends on what it shares the runner with, and the weights were measured in
# the layout before this one. #5095's first run (2026-11-28, run 46203471723)
# put pkg/ops/opstest (weight 80, 77-81 s in three earlier runs) in shard 4/4
# with the heaviest whole-package call and both large cutover groups: it took
# 232 s, 2.9x, and every other heavy package of that call took 1.7-2.05x its
# weight. No weight was wrong; the shard was busier. So the guard divides by
# the shard's median measured/estimate ratio over packages that took at least
# _DRIFT_FLOOR (there, about 1.8) and flags a package more than _DRIFT_FACTOR
# times past that: opstest is 1.6x of it and passes, a 10x stale weight still
# fails. The median needs _CONTENTION_MIN_ROWS such packages to mean anything,
# and is never taken below 1, so a quiet or fast shard does not tighten it.
#
# Core calls are not checked yet: core has no weights, so every core package
# estimates the 10 s default, and core's own split lands with the two core
# shards (F4-08 PR B, 2026-11-28).
#
# Where it fails: only on a pull_request run (and locally, with no CI event).
# Woodpecker names its event in CI_PIPELINE_EVENT: the nightly race run (cron)
# runs on Macs, whose times these GitHub weights do not describe. A weight goes stale because of a pull request's code, so
# that run is where it must bite; on a push to main, in the merge queue or on a
# schedule a timing estimate must never turn the run red by itself, because
# auto-revert acts on a red push run. There it is a warning annotation.
_DRIFT_FACTOR = 2.5
_DRIFT_FLOOR = 60.0
_CONTENTION_MIN_ROWS = 5
_DRIFT_FAILS_ON = frozenset({"pull_request", ""})


def drift_fails() -> bool:
    """True when the drift guard fails the shard: a pull_request run, or a
    local run with no CI event."""
    event = os.environ.get("GITHUB_EVENT_NAME") or os.environ.get("CI_PIPELINE_EVENT", "")
    return event in _DRIFT_FAILS_ON


_OK_LINE = re.compile(r"^ok\s+(\S+)\s+([0-9.]+)s\b")


def drift(call: Call, output: str) -> list[tuple[str, float, float]]:
    """(weights key, estimate, measured) for every package of a root call that
    go reports `ok` with a duration; cached results carry none and are skipped."""
    if call.module != ".":
        return []
    est = {path: (key, e) for path, key, e in call.estimates}
    rows = []
    for ln in output.splitlines():
        m = _OK_LINE.match(ln)
        if m and m.group(1) in est:
            key, e = est[m.group(1)]
            rows.append((key, e, float(m.group(2))))
    return rows


def contention(rows: list[tuple[str, float, float]]) -> float:
    """The shard's median measured/estimate ratio over packages that took at
    least _DRIFT_FLOOR, or 1.0 with fewer than _CONTENTION_MIN_ROWS of them;
    never below 1.0."""
    ratios = [m / e for _, e, m in rows if m >= _DRIFT_FLOOR and e > 0]
    if len(ratios) < _CONTENTION_MIN_ROWS:
        return 1.0
    return max(1.0, statistics.median(ratios))


def drifted(rows: list[tuple[str, float, float]]) -> list[tuple[str, float, float]]:
    c = contention(rows)
    return [r for r in rows if r[2] >= _DRIFT_FLOOR and r[2] > _DRIFT_FACTOR * c * r[1]]


def _write_drift_summary(rows: list[tuple[str, float, float]]) -> None:
    """Append the shard's measured-vs-estimate table to the job summary."""
    path = os.environ.get("GITHUB_STEP_SUMMARY")
    if not path or not rows:
        return
    lines = [
        "### Short-shard weights: measured vs estimate",
        "",
        f"Fails above {_DRIFT_FACTOR}x the shard's contention ({contention(rows):.2f}, the median "
        f"ratio of packages that took {_DRIFT_FLOOR:.0f} s or more) for those packages.",
        "",
        "| package (unit) | estimate s | measured s | ratio |",
        "|---|---:|---:|---:|",
    ]
    flagged = set(drifted(rows))
    for key, e, m in sorted(rows, key=lambda r: -(r[2] / max(r[1], 0.001))):
        flag = " **drift**" if (key, e, m) in flagged else ""
        lines.append(f"| `{key}` | {e:.0f} | {m:.0f} | {m / max(e, 0.001):.1f}x{flag} |")
    try:
        with open(path, "a", encoding="utf-8") as fh:
            fh.write("\n".join(lines) + "\n")
    except OSError as exc:
        print(f"::warning::could not write the drift summary: {exc}", flush=True)


def run_shard(units: list[Unit], go_args: list[str], out: str, jobs: int = 0) -> int:
    """Run a shard's go test calls; jobs <= 0 runs every call at once.

    The default matters for the timeout invariant in ci.yml: each call has its
    own -timeout (25m), and a call
    queued behind another for a free slot could start late enough that the
    step's 37-minute limit kills it before Go's own timeout prints the
    goroutine dump. go_test_shards.py defaults the same way. The -timeout
    bounds one test binary from its own start: it covers a split group, not
    the whole-package call, whose packages go itself queues behind -p. That
    call is bounded only by the step limit (ci.yml's INVARIANT says how much
    room it has; a shard deadline here that SIGQUITs it first is PR B's).

    After the calls, the drift guard (see _DRIFT_FACTOR) fails the shard when a
    root package took far longer than its weight says (on a pull_request run;
    elsewhere it warns, see _DRIFT_FAILS_ON).

    Every call writes a coverage profile and they merge into `out`; core calls
    run `go -C core test` (the profile path is absolute, so -C does not move it).
    """
    calls = plan_calls(units, go_args)
    workers = jobs if jobs > 0 else len(calls)

    tmp = tempfile.mkdtemp(prefix="short-shard-")

    def run(i: int) -> tuple[str, int, float, str, bool, str | None, Call]:
        call = calls[i]
        base = ["go"] if call.module == "." else ["go", "-C", call.module]
        prof = os.path.join(tmp, f"{i}.out")
        cover = [f"-coverprofile={prof}"]
        start = time.monotonic()
        res = subprocess.run([*base, "test", *call.go_args, *cover, *call.args], **GO_TEST_IO)
        return (
            call.label,
            res.returncode,
            time.monotonic() - start,
            res.stdout + res.stderr,
            call.is_split,
            prof,
            call,
        )

    failed, profiles, rows = 0, [], []
    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, workers)) as ex:
            for fut in concurrent.futures.as_completed(
                [ex.submit(run, i) for i in range(len(calls))]
            ):
                label, rc, secs, output, is_split, prof, call = fut.result()
                rows += drift(call, output)
                if prof:
                    profiles.append(prof)
                # A split group whose names matched nothing means -list saw a
                # different test set than the run compiled: those tests would
                # silently not run, so that is a failure.
                empty = is_split and "[no tests to run]" in output
                status = "ok" if rc == 0 and not empty else "FAIL"
                print(f"--- {label} {status} in {secs:.0f}s", flush=True)
                if status == "FAIL":
                    failed += 1
                    print(output, flush=True)
                    if empty:
                        print(
                            f"::error::{label} ran no tests; -list and the run disagree", flush=True
                        )
                else:
                    for ln in output.splitlines():
                        if ln.startswith(("ok", "---", "FAIL")):
                            print("    " + ln, flush=True)
        _write_drift_summary(rows)
        c = contention(rows)
        strict = drift_fails()
        for key, e, m in drifted(rows):
            if strict:
                failed += 1
            print(
                f"::{'error' if strict else 'warning'}::{key} took {m:.0f}s against an estimate of {e:.0f}s "
                f"(over {_DRIFT_FACTOR}x the shard's contention of {c:.2f}): re-base its entry "
                "in short_test_weights.json "
                "(and its go_test_timings.json tests if it is split) from this run",
                flush=True,
            )
        if profiles:
            gts.merge_profiles(sorted(profiles), out)
        else:
            print("no coverage profile written", flush=True)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)
    return 1 if failed else 0


def merge(out: str, inputs: list[str]) -> int:
    # Unlike a shard's own profiles, every input here must exist: a missing
    # shard artifact would silently lower the merged total.
    missing = [p for p in inputs if not os.path.isfile(p)]
    if missing:
        print(f"::error::coverage profiles missing: {', '.join(missing)}", flush=True)
        return 1
    gts.merge_profiles(inputs, out)
    return 0


def _parse_shard(spec: str) -> tuple[int, int, int]:
    """(bin index, root shard count, core shard count) of a --shard spec.

    `K/N` is root shard K of N; `core/N` is the one core shard after the N root
    shards; `core/K/C` is core shard K of C, after the SHORT_SHARDS root shards
    (the root plan does not depend on how core is split).
    """
    split = re.fullmatch(r"core/(\d+)/(\d+)", spec or "")
    if split and 1 <= int(split.group(1)) <= int(split.group(2)):
        return SHORT_SHARDS + int(split.group(1)), SHORT_SHARDS, int(split.group(2))
    m = re.fullmatch(r"(\d+|core)/(\d+)", spec or "")
    if m and m.group(1) == "core" and int(m.group(2)) >= 1:
        return int(m.group(2)) + 1, int(m.group(2)), 1
    if not m or m.group(1) == "core" or not 1 <= int(m.group(1)) <= int(m.group(2)):
        raise SystemExit(
            f"short_test_shards: bad --shard {spec!r}; want K/N with 1 <= K <= N, core/N, "
            "or core/K/C with 1 <= K <= C"
        )
    return int(m.group(1)), int(m.group(2)), CORE_SHARDS


def module_lister(lister: Lister, pkgs: list[Package]) -> Lister:
    """Run `lister` for each module from that module's own directory.

    `go test -list` of a core package from the root fails ("missing go.sum
    entry": the root's go.sum holds only what the root imports), so core's
    packages are listed with core as the working directory. A lister that is
    not gts.list_tests_many (a test stub) takes no working directory and is
    called once, as before.
    """
    core_paths = {p.path for p in pkgs if p.module != "."}
    if not core_paths or lister is not gts.list_tests_many:
        return lister

    def run(paths: list[str], go_args: list[str]) -> dict[str, list[str]]:
        out: dict[str, list[str]] = {}
        root = [p for p in paths if p not in core_paths]
        core = [p for p in paths if p in core_paths]
        if root:
            out.update(lister(root, go_args))
        if core:
            here = os.getcwd()
            os.chdir(CORE_DIR)
            try:
                out.update(lister(core, go_args))
            finally:
                os.chdir(here)
        return out

    return run


def main(
    argv: list[str] | None = None,
    lister: Lister = gts.list_tests_many,
    loader: Callable[[], list[Package]] = load_packages,
) -> int:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("--shard", help="K/N, 1-based")
    ap.add_argument("--out", help="merged coverage profile for this shard")
    ap.add_argument(
        "--jobs",
        type=int,
        default=0,
        help="concurrent go test calls in a shard (default 0: all at once)",
    )
    ap.add_argument("--weights", default=os.path.join(_HERE, "short_test_weights.json"))
    ap.add_argument("--timings", default=os.path.join(_HERE, "go_test_timings.json"))
    ap.add_argument("--memory", default=os.path.join(_HERE, "short_test_memory.json"))
    ap.add_argument(
        "--plan", action="store_true", help="print the units and per-shard estimates; run nothing"
    )
    ap.add_argument(
        "--check",
        action="store_true",
        help="assert every listed test is in exactly one shard; run nothing",
    )
    ap.add_argument(
        "--merge",
        nargs="+",
        metavar=("OUT", "IN"),
        help="merge coverage profiles IN... into OUT and exit",
    )
    ap.add_argument("go_args", nargs=argparse.REMAINDER)
    a = ap.parse_args(argv)
    go_args = a.go_args[1:] if a.go_args[:1] == ["--"] else a.go_args

    if a.merge:
        if len(a.merge) < 2:
            ap.error("--merge needs OUT and at least one IN")
        return merge(a.merge[0], a.merge[1:])

    if a.shard:
        index, count, core_count = _parse_shard(a.shard)
    elif a.check:
        index, count, core_count = 0, SHORT_SHARDS, CORE_SHARDS
    else:
        ap.error("--shard K/N is required (except with --check or --merge)")
    if not (a.plan or a.check or a.out):
        ap.error("--out is required to run a shard")

    weights = _load_json(a.weights, required=True)
    timings = _load_json(a.timings, required=False)
    memory = _load_json(a.memory, required=True)
    pkgs = loader()
    lister = module_lister(lister, pkgs)
    # A weight for a package no module lists is never read; say so, because the
    # balance it was written for silently stops applying (a package was moved
    # or renamed without its entry).
    errors = [
        f"{k}: weight entry in {os.path.basename(a.weights)} but not in go list ./... of any module"
        for k in stale_weights(weights, pkgs)
    ]
    errors += [
        f"{k}: memory entry in {os.path.basename(a.memory)} but not in go list ./... of any module"
        for k in stale_weights(memory, pkgs)
    ]
    units, listed = build_units(pkgs, weights, timings, go_args, lister)
    bins = assign(units, count, memory, core_count)
    errors += verify(bins, pkgs, listed, core_count)
    errors += memory_errors(bins, memory, core_count)
    for e in errors:
        print(f"::error::{e}", flush=True)
    if errors:
        return 1

    if a.plan:
        _print_plan(bins, index, memory, core_count)
    if a.check:
        total, dup, missing = full_check(bins, pkgs, listed, go_args, lister)
        print(
            f"{'OK' if not dup and not missing else 'FAIL'}: {total} tests across {count} shards"
            f"{(' and the core shard' if core_count == 1 else f' and {core_count} core shards') if len(bins) > count else ''}, {dup} duplicates, {missing} missing",
            flush=True,
        )
        if dup or missing:
            return 1
    if a.plan or a.check:
        return 0

    if index > len(bins):
        raise SystemExit(f"::error::--shard {a.shard}: the plan has no core shard (no core module)")
    mine = bins[index - 1]
    name = f"shard {index}/{count}" if index <= count else _core_name(index, count, core_count)
    mem = f", memory score {memory_score(mine, memory):.0f} MiB" if index <= count else ""
    print(f"{name}: {len(mine)} units, est. {sum(u.weight for u in mine):.0f}s{mem}", flush=True)
    return run_shard(mine, go_args, a.out, a.jobs)


if __name__ == "__main__":
    sys.exit(main())
