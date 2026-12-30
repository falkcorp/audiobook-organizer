#!/usr/bin/env python3
# file: scripts/ci/go_cache_gc.py
# guid: 2c0f8a51-7d3e-4b6a-9e15-4f8d2b7c6a90
"""Delete superseded Go cache entries on main, report main's entry sizes, and
hold the cache budget table.

The repository's Actions cache is capped at 10 GB and evicts least recently
used entries past it. In 2026-11 the Go build cache crowded itself out: every
pull request saved a multi-GiB entry per flavour, main's own entries were
evicted within about two hours of being saved, and every run compiled cold.
The scheme that replaced it (ci.yml's header comment has the flavour table):

  * only pushes and schedules on main save a build cache, one entry per
    flavour per 6-hour slot;
  * the module cache is one entry per go.sum digest (``gomod-<sums>``), saved
    by ci.yml's go-mod-cache job; a pull request whose go.sum differs from its
    base saves ``gomod-<sums>-pr<N>``, and nothing else;
  * after main's savers finish, ``main-gc`` deletes main's older entries of
    each flavour this workflow saves, once an entry of that flavour for the
    current go.sum is present, and then prints every main entry's size
    against BUDGET (a size 25% over its row is a warning annotation, and a
    flavour with no main entry is reported as evicted);
  * ``main-gc`` then deletes every entry on the merge ref of a pull request
    that is closed. (A workflow on the ``closed`` event did this until
    2026-12-30, on paper: GitHub refused to start each of its 751 runs.)
    go-cache-closed-pr-sweep.yml does the same by hand. It runs with no
    checkout, so the selection it uses is the block between the SHARED markers
    below, copied verbatim into it; check_go_cache_scheme.py fails when the two
    copies differ.

Selection is always by ref AND key, and deletion by cache id: the same key can
exist on refs/heads/main and on a pull request's ref, and a delete by key
alone would remove both.

Stdlib only (the repo-guards job runs stdlib unittest). The GitHub API is
reached through the ``gh`` CLI, which reads GH_TOKEN.
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from dataclasses import dataclass

MAIN_REF = "refs/heads/main"

# <os>-<arch>-gobuild2-<flavour>-<go version>-<go.sum digest>-main-<date>-<slot>
# <os>-<arch>-gomod-<go.sum digest>[-pr<N>]
# and two older shapes: gobuild (before 2026-12-30, objects compiled with DWARF
# data, which no job can reuse now), and the scheme before 2026-11-28, whose entries held the module cache too:
# <os>-<arch>-gocache-<flavour>-<go version>-<go.sum digest>-main-<date>-<slot>
# <os>-<arch>-gocache-<flavour>-<go version>-<go.sum digest>-pr<N>
# All build shapes are one family, "build:<flavour>", so main-gc deletes an
# old-shape entry once a gobuild2 entry for the current go.sum exists. A
# build entry saved by a job whose build did not finish carries the save
# action's suffix, <key>-partial-<run id>-<attempt>; it parses as the same
# family (see is_partial_key), so main-gc can delete it. The
# flavour is lazy and must be followed by "-go<digit>", so "race-short" never
# matches an entry of "race-short-core".
BUILD_KEY = re.compile(
    r"^(?P<os>[A-Za-z]+)-(?P<arch>[a-z0-9]+)-(?P<shape>gobuild2?|gocache)-(?P<flavour>[a-z0-9]+(?:-[a-z0-9]+)*?)"
    r"-(?P<ver>go[0-9][0-9a-z.]*)-(?P<sums>[0-9a-f]{16})"
    r"-(?:main-(?P<slot>[0-9]{4}-[0-9]{2}-[0-9]{2}-[0-3])|pr(?P<pr>[0-9]+))"
    r"(?P<partial>-partial-[0-9]+-[0-9]+)?$"
)
GOMOD_KEY = re.compile(
    r"^(?P<os>[A-Za-z]+)-(?P<arch>[a-z0-9]+)-gomod-(?P<sums>[0-9a-f]{16})(?:-pr(?P<pr>[0-9]+))?$"
)


def is_partial_key(key):
    """True for a build-cache key with the save action's -partial-<run>-<attempt>
    suffix (a job whose build timed out or failed saved it)."""
    m = BUILD_KEY.match(key)
    return bool(m and m["partial"])


def is_retired_key(key):
    """True for a build-cache key of a shape before gobuild2. A run queued before
    the change can still save one after the first gobuild2 entry."""
    m = BUILD_KEY.match(key)
    return bool(m and m["shape"] != "gobuild2")


def parse_key(key):
    """(family, sums, pr) for a Go cache key, or None for any other key.
    family is "build:<flavour>" or "gomod"; pr is an int or None. A -partial-
    suffix is accepted and ignored here; is_partial_key reports it."""
    m = BUILD_KEY.match(key)
    if m:
        family = "build:" + m["flavour"]
    else:
        m = GOMOD_KEY.match(key)
        if not m:
            return None
        family = "gomod"
    return family, m["sums"], (int(m["pr"]) if m["pr"] is not None else None)


# --- SHARED with .github/workflows/go-cache-closed-pr-sweep.yml: begin ---
PR_REF = re.compile(r"^refs/pull/([0-9]+)/merge$")


def pr_numbers(entries):
    """The pull request numbers that own a merge-ref cache in ``entries``."""
    return sorted({int(m[1]) for e in entries if (m := PR_REF.match(e["ref"]))})


def select_closed_sweep(entries, closed):
    """Ids of every cache on the merge ref of a pull request in ``closed`` (a
    set of numbers the API reported closed). Cache scope is the ref, so
    nothing can restore them again."""
    ids = []
    for e in entries:
        m = PR_REF.match(e["ref"])
        if m and int(m[1]) in closed:
            ids.append(int(e["id"]))
    return sorted(ids)


# --- SHARED: end ---


def _ts(value: str) -> str:
    """Seconds-resolution sort key for the API's created_at (fraction length
    varies between responses)."""
    return value[:19]


def select_main_superseded(entries, families, sums, ref=MAIN_REF):
    """Ids of main's entries replaced by a newer one for the current go.sum.

    For each family: when an entry of that family on ``ref`` exists for
    ``sums`` (confirmed present by key), every entry of the family on ``ref``
    created before the newest such entry is superseded: an older 6-hour slot
    for the same go.sum, any older go.sum, any older Go version. A -partial-
    entry (a failed or timed-out run's save) is deletable by the same rule, but
    never counts as the current entry: only a complete entry proves the family
    was saved, and a partial newer than the newest complete one is kept, since
    the next run resumes from it. An entry of a retired key shape is never
    current, and is superseded whatever its age. A family with no complete current entry (its
    save was cut short, or evicted) deletes nothing.
    Entries on any other ref, pull request keys and other families are never
    selected."""
    if not re.fullmatch(r"[0-9a-f]{16}", sums or ""):
        raise ValueError(f"sums must be the 16-hex go.sum digest, got {sums!r}")
    ids = []
    for family in families:
        mine = []
        for e in entries:
            parsed = parse_key(e["key"])
            if e["ref"] == ref and parsed is not None and parsed[0] == family and parsed[2] is None:
                mine.append((e, parsed))
        current = [
            e
            for e, p in mine
            if p[1] == sums and not is_partial_key(e["key"]) and not is_retired_key(e["key"])
        ]
        if not current:
            continue
        newest = max(_ts(e["created_at"]) for e in current)
        ids += [
            int(e["id"])
            for e, _ in mine
            if _ts(e["created_at"]) < newest or is_retired_key(e["key"])
        ]
    return sorted(set(ids))


# ---------------------------------------------------------------------------
# Budget. Sizes are compressed entry sizes as the cache list reports them.
# They drift: main-gc prints each main entry's current size beside its row
# and warns at 25% over. Update a row (and BUDGET_MEASURED) from that output.


@dataclass(frozen=True)
class Row:
    family: str
    mib: int
    count: int  # entries of this size the budget allows at once
    source: str


BUDGET_MEASURED = "2026-11-28"  # linux-vet-build row added 2026-12-03, an estimate
CAP_BYTES = 10 * 10**9  # GitHub's per-repository cache limit
BUDGET_BYTES = 8 * 10**9  # the scheme must fit in 80% of it
# Open go.sum-changing pull requests the budget tolerates at once (each saves
# one gomod-<sums>-pr<N> entry). Measured 2026-11-28: 2 open (#5063, #4870);
# main took 21 go.sum-changing commits in the 30 days before.
GOSUM_PRS_TOLERATED = 2
BUDGET_ROWS: tuple[Row, ...] = (
    # Build cache, one entry per flavour on main. "measured" rows include the
    # module cache (they were saved before the module split), so they
    # overstate the post-split entry by up to the gomod row.
    Row("build:race-short", 2020, 1, "measured: main entry, 1638c8f9b push, 2026-11-28 00:11Z"),
    Row("build:race-fixture", 1511, 1, "measured: main entry, slot 2026-11-29-0"),
    Row("build:integration", 2346, 1, "measured: pr5073 entry, 2026-11-28"),
    Row("build:darwin", 1779, 1, "measured: pr5084 entry, 2026-11-28"),
    Row(
        "build:core-ci",
        3555,
        1,
        "ESTIMATE: raw 11741+954 MiB x 0.28, the highest measured raw-to-entry ratio "
        "(main's entry was evicted before it could be listed)",
    ),
    Row("build:race-short-core", 2706, 1, "ESTIMATE: raw 8712+954 MiB x 0.28 (evicted)"),
    Row("build:plain", 938, 1, "ESTIMATE: raw 2394+954 MiB x 0.28 (evicted)"),
    Row(
        "build:linux-vet-build",
        1947,
        1,
        "ESTIMATE: build:integration's measured 2346 MiB x 0.83, dropping core/'s 17% share "
        "of the vet's tool time (this flavour is root only, vet plus go build, same linux/amd64 "
        "cgo shape, no tags; not yet listed from main)",
    ),
    Row("gomod", 509, 1, "measured: root+core go mod download, 954 MiB on disk, zstd -3"),
    Row("gomod-pr", 509, GOSUM_PRS_TOLERATED, "per open go.sum-changing PR (GOSUM_PRS_TOLERATED)"),
    # Everything else in the cache, so the total is the repository's, not
    # only the Go scheme's.
    Row(
        "other:buildkit",
        1540,
        1,
        "UPPER BOUND, to measure after the merge: main's push exports the ci-cache stage "
        "only (docker-image.yml, scope docker-image-deps); 1540 MiB was one full export",
    ),
    # Fixed-key caches (setup-node's npm cache, the r0 release and prefreeze
    # downloads): a PR saves only when main's entry is missing, so with main's
    # entries no longer evicted they are one main entry each, plus an
    # allowance for PRs that miss it in the hours after a key changes.
    Row("other:node-cache", 77, 3, "measured: setup-node npm cache; main plus 2 PR misses"),
    Row(
        "other:r0-release", 40, 3, "measured: extraction-gates/ci r0 release download; main plus 2"
    ),
    Row("other:prefreeze", 40, 3, "measured: extraction-gates prefreeze download; main plus 2"),
    Row("other:apt-debs", 63, 2, "measured: fixture and repo-guards system debs, main"),
)
# Over BUDGET_BYTES is a warning, never a failure (owner ruling 2026-12-03):
# the rows are partly estimates, and the budget is a target to re-measure
# against, not a gate.


def budget_total_bytes(rows=BUDGET_ROWS) -> int:
    return sum(r.mib * r.count for r in rows) * 1024 * 1024


def budget_verdict(rows=BUDGET_ROWS) -> tuple[bool, str]:
    """(within_budget, message). Callers print the message and, when over,
    emit it as a ::warning:: annotation; nothing fails on it."""
    total = budget_total_bytes(rows)
    msg = (
        f"Actions cache budget (measured {BUDGET_MEASURED}): {total / 1e9:.2f} GB of "
        f"{BUDGET_BYTES / 1e9:.0f} GB ({CAP_BYTES / 1e9:.0f} GB cap)"
    )
    if total <= BUDGET_BYTES:
        return True, msg
    return False, f"{msg}: OVER"


def budget_mib(family: str) -> int | None:
    for r in BUDGET_ROWS:
        if r.family == family:
            return r.mib
    return None


def report(entries, families, ref=MAIN_REF) -> tuple[list[str], list[str]]:
    """(lines, warnings) for main's entries of ``families``: each entry's size
    beside its budget row, a warning when one is more than 25% over it, and a
    warning for a family with no entry on main (evicted, or never saved)."""
    lines: list[str] = []
    warnings: list[str] = []
    for family in families:
        mine = []
        for e in entries:
            parsed = parse_key(e["key"])
            if (
                e["ref"] == ref
                and parsed is not None
                and parsed[0] == family
                and parsed[2] is None
                and not is_partial_key(e["key"])
            ):
                mine.append(e)
        want = budget_mib(family)
        if not mine:
            warnings.append(f"go cache: no {family} entry on main (evicted, or not saved yet)")
            continue
        for e in sorted(mine, key=lambda x: _ts(x["created_at"])):
            mib = int(e.get("size_in_bytes", 0)) // (1024 * 1024)
            lines.append(
                f"{family}: {mib} MiB (budget row {want} MiB, measured {BUDGET_MEASURED}) {e['key']}"
            )
            if want and mib > want * 1.25:
                warnings.append(
                    f"go cache: {family} is {mib} MiB, more than 25% over its budget row ({want} MiB, "
                    f"measured {BUDGET_MEASURED}); update scripts/ci/go_cache_gc.py BUDGET_ROWS"
                )
    return lines, warnings


def usage_by_kind(entries) -> list[str]:
    """One line per kind of entry on any ref, largest first, then the total
    against the cap. The budget rows cover the entries this scheme owns; what
    evicts them is usually an entry it does not."""
    kinds: dict[tuple[str, str], list[int]] = {}
    for e in entries:
        parsed = parse_key(e["key"])
        # An unknown key up to its first digit: hashes and dates vary per entry.
        kind = (
            parsed[0] if parsed else re.split(r"[0-9]", e["key"], maxsplit=1)[0][:40].rstrip("-_.")
        )
        where = "main" if e["ref"] == MAIN_REF else "other refs"
        kinds.setdefault((kind or "(numeric)", where), []).append(int(e.get("size_in_bytes", 0)))
    mib = 1024 * 1024
    lines = [
        f"{sum(v) // mib:6} MiB {len(v):4} entries {kind} ({where})"
        for (kind, where), v in sorted(kinds.items(), key=lambda kv: -sum(kv[1]))
    ]
    total = sum(sum(v) for v in kinds.values())
    lines.append(f"{total // mib:6} MiB total of {CAP_BYTES // mib} MiB")
    return lines


# ---------------------------------------------------------------------------
# GitHub API through gh.


def _gh(*args: str) -> str:
    return subprocess.run(["gh", *args], check=True, capture_output=True, text=True).stdout


def list_caches(repo: str, ref: str | None) -> list[dict]:
    """The repository's cache entries on ``ref``, or on every ref for None."""
    query = f"ref={ref}&per_page=100" if ref else "per_page=100"
    out = _gh(
        "api",
        "--paginate",
        f"repos/{repo}/actions/caches?{query}",
        "--jq",
        ".actions_caches[] | {id, key, ref, created_at, size_in_bytes}",
    )
    return [json.loads(line) for line in out.splitlines() if line.strip()]


def delete_cache(repo: str, cache_id: int) -> None:
    _gh("api", "-X", "DELETE", f"repos/{repo}/actions/caches/{int(cache_id)}")


def pr_is_closed(repo: str, pr: int) -> bool:
    """True only when the API answers "closed": on any other answer or an error
    the PR keeps its caches."""
    try:
        return _gh("api", f"repos/{repo}/pulls/{pr}", "--jq", ".state").strip() == "closed"
    except subprocess.CalledProcessError:
        return False


def sweep_closed_prs(repo: str, dry_run: bool) -> list[dict]:
    """Delete the caches of closed pull requests; return the entries left."""
    entries = list_caches(repo, None)
    closed = {pr for pr in pr_numbers(entries) if pr_is_closed(repo, pr)}
    doomed = set(select_closed_sweep(entries, closed))
    for e in entries:
        if int(e["id"]) in doomed:
            print(
                f"go cache gc: deleting {e['key']} (id {e['id']}) of a closed pull request ({e['ref']})"
            )
            if not dry_run:
                delete_cache(repo, int(e["id"]))
    print(f"go cache gc: {len(doomed)} cache(s) of {len(closed)} closed pull request(s)")
    return [e for e in entries if int(e["id"]) not in doomed]


def cmd_main_gc(args: argparse.Namespace) -> int:
    sums = {s for s in args.sums if s}
    if len(sums) != 1:
        # A saver that was skipped or failed early passes an empty value; two
        # different digests would mean the jobs saw different commits.
        print(
            f"::notice::go cache gc: no single go.sum digest from the savers ({sorted(sums)}); deleting nothing"
        )
        entries = list_caches(args.repo, MAIN_REF)
    else:
        (digest,) = sums
        entries = list_caches(args.repo, MAIN_REF)
        doomed = select_main_superseded(entries, args.family, digest)
        by_id = {int(e["id"]): e for e in entries}
        for cache_id in doomed:
            e = by_id[cache_id]
            print(
                f"go cache gc: deleting superseded {e['key']} (id {cache_id}, {e['ref']}, {e['created_at']})"
            )
            if not args.dry_run:
                delete_cache(args.repo, cache_id)
        if not doomed:
            print("go cache gc: nothing superseded")
        if not args.dry_run:
            entries = list_caches(args.repo, MAIN_REF)
    lines, warnings = report(entries, args.family)
    for line in lines:
        print(f"go cache size: {line}")
    for w in warnings:
        print(f"::warning::{w}")
    left = sweep_closed_prs(args.repo, args.dry_run)
    print("::group::Actions cache use by kind, every ref")
    for line in usage_by_kind(left):
        print(line)
    print("::endgroup::")
    return 0


def cmd_budget(_: argparse.Namespace) -> int:
    for r in BUDGET_ROWS:
        print(f"{r.family:28} {r.mib:6} MiB x {r.count:3} = {r.mib * r.count:7} MiB  {r.source}")
    within, msg = budget_verdict()
    print(msg if within else f"::warning::{msg}")
    return 0


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n", 1)[0])
    sub = ap.add_subparsers(dest="cmd", required=True)
    gc = sub.add_parser("main-gc", help="delete main's superseded entries, then report sizes")
    gc.add_argument("--repo", required=True)
    gc.add_argument(
        "--sums", action="append", default=[], help="go.sum digest from a saver (repeatable)"
    )
    gc.add_argument("--family", action="append", required=True, help="build:<flavour> or gomod")
    gc.add_argument("--dry-run", action="store_true")
    gc.set_defaults(func=cmd_main_gc)
    b = sub.add_parser("budget", help="print the budget table and verdict")
    b.set_defaults(func=cmd_budget)
    args = ap.parse_args(argv)
    for f in getattr(args, "family", None) or []:
        if f != "gomod" and not re.fullmatch(r"build:[a-z0-9]+(?:-[a-z0-9]+)*", f):
            ap.error(f"bad --family {f!r}")
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
