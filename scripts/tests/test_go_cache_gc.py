# file: scripts/tests/test_go_cache_gc.py
# guid: 2dff6793-6f38-40bd-8eac-fa13100a534e
"""Tests for scripts/ci/go_cache_gc.py: which cache ids each selection may
delete, the budget verdict, and the shell side of the
closed-PR cleanup run against a fake gh."""

from __future__ import annotations

import json
import os
import re
import stat
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "ci"))

import go_cache_gc as gc  # noqa: E402

REPO = Path(__file__).resolve().parents[2]
SUMS = "ce790195a5290594"
OLD = "0123456789abcdef"
MAIN = "refs/heads/main"
# The pin is read, never spelled (13 §13.2.2 item 4).
TOOLCHAIN = subprocess.run(
    ["make", "-s", "-C", str(REPO / "core"), "print-toolchain"],
    check=True, capture_output=True, text=True,
).stdout.strip()


def build(flavour, sums=SUMS, slot="2026-11-28-3", pr=None, shape="gobuild"):
    tail = f"pr{pr}" if pr is not None else f"main-{slot}"
    return f"Linux-amd64-{shape}-{flavour}-{TOOLCHAIN}-{sums}-{tail}"


def partial(key, run=123456, attempt=1):
    return f"{key}-partial-{run}-{attempt}"


def entry(i, key, ref=MAIN, created="2026-11-28T22:00:00Z", size=1 << 30):
    return {"id": i, "key": key, "ref": ref, "created_at": created, "size_in_bytes": size}


class ParseKey(unittest.TestCase):
    def test_race_short_and_race_short_core_are_two_families(self) -> None:
        self.assertEqual(gc.parse_key(build("race-short"))[0], "build:race-short")
        self.assertEqual(gc.parse_key(build("race-short-core"))[0], "build:race-short-core")

    def test_old_gocache_shape_is_the_same_family(self) -> None:
        self.assertEqual(gc.parse_key(build("darwin", shape="gocache"))[0], "build:darwin")

    def test_pr_and_module_keys(self) -> None:
        self.assertEqual(gc.parse_key(build("plain", pr=5095)), ("build:plain", SUMS, 5095))
        self.assertEqual(gc.parse_key(f"Linux-amd64-gomod-{SUMS}"), ("gomod", SUMS, None))
        self.assertEqual(gc.parse_key(f"Linux-amd64-gomod-{SUMS}-pr7"), ("gomod", SUMS, 7))

    def test_partial_suffix_parses_as_the_same_family(self) -> None:
        full = build("race-short")
        self.assertEqual(gc.parse_key(partial(full)), gc.parse_key(full))
        self.assertTrue(gc.is_partial_key(partial(full)))
        self.assertFalse(gc.is_partial_key(full))
        # the old gocache shape and a pull request key take the suffix too
        self.assertEqual(gc.parse_key(partial(build("darwin", shape="gocache")))[0], "build:darwin")
        self.assertEqual(gc.parse_key(partial(build("plain", pr=9))), ("build:plain", SUMS, 9))

    def test_malformed_partial_is_not_go_cache(self) -> None:
        for suffix in ("-partial-1", "-partial-x-1", "-partial-1-2-3"):
            self.assertIsNone(gc.parse_key(build("darwin") + suffix), suffix)

    def test_other_keys_are_not_go_cache(self) -> None:
        for key in ("node-cache-Linux-x64-npm-abc", f"Linux-go-1.27.3-{SUMS}", "buildkit-blah"):
            self.assertIsNone(gc.parse_key(key), key)


class MainSuperseded(unittest.TestCase):
    def test_same_flavour_other_go_sum_on_main_is_deleted(self) -> None:
        entries = [
            entry(1, build("darwin", OLD, "2026-11-27-2"), created="2026-11-27T13:00:00Z"),
            entry(2, build("darwin"), created="2026-11-28T22:00:00Z"),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["build:darwin"], SUMS), [1])

    def test_older_slot_for_the_same_go_sum_is_deleted(self) -> None:
        entries = [
            entry(1, build("darwin", slot="2026-11-28-1"), created="2026-11-28T08:00:00Z"),
            entry(2, build("darwin", slot="2026-11-28-3"), created="2026-11-28T22:00:00Z"),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["build:darwin"], SUMS), [1])

    def test_same_key_on_a_pull_request_ref_is_kept(self) -> None:
        entries = [
            entry(
                1, build("darwin", OLD), ref="refs/pull/5095/merge", created="2026-11-27T13:00:00Z"
            ),
            entry(
                2,
                build("darwin", pr=5095),
                ref="refs/pull/5095/merge",
                created="2026-11-27T13:00:00Z",
            ),
            entry(3, build("darwin"), created="2026-11-28T22:00:00Z"),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["build:darwin"], SUMS), [])

    def test_other_flavour_is_kept(self) -> None:
        entries = [
            entry(1, build("race-short-core", OLD), created="2026-11-27T13:00:00Z"),
            entry(2, build("race-short"), created="2026-11-28T22:00:00Z"),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["build:race-short"], SUMS), [])

    def test_partial_older_than_the_newest_full_entry_is_deleted(self) -> None:
        entries = [
            entry(1, partial(build("darwin")), created="2026-11-28T10:00:00Z"),
            entry(2, partial(build("darwin", OLD)), created="2026-11-27T10:00:00Z"),
            entry(3, build("darwin"), created="2026-11-28T22:00:00Z"),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["build:darwin"], SUMS), [1, 2])

    def test_partial_newer_than_the_newest_full_entry_is_kept(self) -> None:
        entries = [
            entry(1, build("darwin"), created="2026-11-28T10:00:00Z"),
            entry(2, partial(build("darwin", slot="2026-11-29-0")), created="2026-11-29T01:00:00Z"),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["build:darwin"], SUMS), [])

    def test_a_partial_alone_is_not_a_current_entry(self) -> None:
        # Only a partial for the current go.sum exists: the old full entry is
        # all a resume has to fall back on, so nothing is deleted.
        entries = [
            entry(1, build("darwin", OLD), created="2026-11-27T13:00:00Z"),
            entry(2, partial(build("darwin")), created="2026-11-28T22:00:00Z"),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["build:darwin"], SUMS), [])

    def test_family_not_passed_is_kept(self) -> None:
        entries = [
            entry(1, build("integration", OLD), created="2026-11-27T13:00:00Z"),
            entry(2, build("integration"), created="2026-11-28T22:00:00Z"),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["build:darwin"], SUMS), [])

    def test_nothing_is_deleted_until_the_new_entry_is_present(self) -> None:
        # The save was cut short or evicted: the old entry is all main has.
        entries = [entry(1, build("darwin", OLD), created="2026-11-27T13:00:00Z")]
        self.assertEqual(gc.select_main_superseded(entries, ["build:darwin"], SUMS), [])

    def test_module_entries_follow_the_same_rule(self) -> None:
        entries = [
            entry(1, f"Linux-amd64-gomod-{OLD}", created="2026-11-27T13:00:00Z"),
            entry(2, f"Linux-amd64-gomod-{SUMS}", created="2026-11-28T22:00:00Z"),
            entry(
                3,
                f"Linux-amd64-gomod-{OLD}-pr7",
                ref="refs/pull/7/merge",
                created="2026-11-26T13:00:00Z",
            ),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["gomod"], SUMS), [1])

    def test_unrelated_cache_on_main_is_kept(self) -> None:
        entries = [
            entry(1, "node-cache-Linux-x64-npm-abc", created="2026-11-27T13:00:00Z"),
            entry(2, build("plain"), created="2026-11-28T22:00:00Z"),
        ]
        self.assertEqual(gc.select_main_superseded(entries, ["build:plain"], SUMS), [])

    def test_sums_must_be_a_digest(self) -> None:
        for bad in ("", "xyz", SUMS + "0"):
            with self.assertRaises(ValueError):
                gc.select_main_superseded([], ["build:plain"], bad)


class PrClosed(unittest.TestCase):
    ENTRIES = [
        entry(1, build("plain", pr=12), ref="refs/pull/12/merge"),
        entry(2, f"Linux-amd64-gomod-{SUMS}-pr12", ref="refs/pull/12/merge"),
        entry(3, "Linux-go-1.27.3-abc", ref="refs/pull/12/merge"),  # Minimal CI's own
        entry(4, build("plain"), ref=MAIN),
        entry(5, build("plain", pr=120), ref="refs/pull/120/merge"),
        entry(6, build("plain", pr=1), ref="refs/pull/1/merge"),
        entry(7, build("plain"), ref="refs/heads/agent/some-branch"),
    ]

    def test_every_cache_on_the_closed_prs_merge_ref_goes(self) -> None:
        self.assertEqual(gc.select_pr_closed(self.ENTRIES, 12), [1, 2, 3])

    def test_main_and_other_prs_survive(self) -> None:
        self.assertNotIn(4, gc.select_pr_closed(self.ENTRIES, 12))
        self.assertEqual(gc.select_pr_closed(self.ENTRIES, 120), [5])
        self.assertEqual(gc.select_pr_closed(self.ENTRIES, 1), [6])

    def test_pr_number_must_be_a_positive_int(self) -> None:
        for bad in (0, -1, "12", True, None, 1.5):
            with self.assertRaises(ValueError):
                gc.select_pr_closed(self.ENTRIES, bad)


class ClosedSweep(unittest.TestCase):
    def test_only_closed_prs_merge_refs(self) -> None:
        entries = PrClosed.ENTRIES
        self.assertEqual(gc.pr_numbers(entries), [1, 12, 120])
        self.assertEqual(gc.select_closed_sweep(entries, {12, 1}), [1, 2, 3, 6])
        self.assertEqual(gc.select_closed_sweep(entries, set()), [])

    def test_a_branch_ref_is_never_a_pr(self) -> None:
        entries = [entry(1, build("plain"), ref="refs/heads/pull/12/merge")]
        self.assertEqual(gc.pr_numbers(entries), [])
        self.assertEqual(gc.select_closed_sweep(entries, {12}), [])


class Budget(unittest.TestCase):
    def test_over_budget_is_reported_not_failed(self) -> None:
        within, msg = gc.budget_verdict([gc.Row("x", 9000, 1, "t")])
        self.assertFalse(within, msg)
        self.assertTrue(msg.endswith(": OVER"), msg)

    def test_under_budget_is_within(self) -> None:
        within, _ = gc.budget_verdict([gc.Row("x", 100, 2, "t")])
        self.assertTrue(within)

    def test_per_pr_module_allowance_is_count_times_size(self) -> None:
        rows = {r.family: r for r in gc.BUDGET_ROWS}
        self.assertEqual(rows["gomod-pr"].count, gc.GOSUM_PRS_TOLERATED)
        self.assertEqual(rows["gomod-pr"].mib, rows["gomod"].mib)

    def test_every_family_ci_passes_to_the_gc_has_a_budget_row(self) -> None:
        ci = (REPO / ".github/workflows/ci.yml").read_text()
        families = set(re.findall(r"--family ([a-z:0-9-]+)", ci))
        self.assertIn("build:linux-vet-build", families)
        for family in families:
            self.assertIsNotNone(gc.budget_mib(family), family)

    def test_report_ignores_partial_entries(self) -> None:
        lines, warnings = gc.report([entry(1, partial(build("darwin")))], ["build:darwin"])
        self.assertEqual(lines, [])
        self.assertTrue(any("no build:darwin entry on main" in w for w in warnings), warnings)

    def test_report_warns_on_growth_and_on_a_missing_family(self) -> None:
        want = gc.budget_mib("build:darwin")
        big = entry(1, build("darwin"), size=int(want * 1.3) * 1024 * 1024)
        lines, warnings = gc.report([big], ["build:darwin", "build:integration"])
        self.assertEqual(len(lines), 1)
        self.assertTrue(any("more than 25% over" in w for w in warnings), warnings)
        self.assertTrue(any("no build:integration entry on main" in w for w in warnings), warnings)

    def test_usage_by_kind_counts_every_ref_and_unknown_keys(self) -> None:
        lines = gc.usage_by_kind(
            [
                entry(1, build("darwin"), size=300 << 20),
                entry(2, "buildkit-blob-1-sha256:aa", size=400 << 20),
                entry(3, "buildkit-blob-1-sha256:bb", size=400 << 20),
                entry(4, build("plain", pr=7), ref="refs/pull/7/merge", size=100 << 20),
            ]
        )
        self.assertEqual(
            [ln.split(maxsplit=1) for ln in lines],
            [
                ["800", "MiB    2 entries buildkit-blob (main)"],
                ["300", "MiB    1 entries build:darwin (main)"],
                ["100", "MiB    1 entries build:plain (other refs)"],
                ["1200", f"MiB total of {gc.CAP_BYTES >> 20} MiB"],
            ],
        )


def _run_block(workflow: str) -> str:
    """The `run: |` body of the one step of a restricted workflow, dedented."""
    text = (REPO / workflow).read_text()
    m = re.search(r"^        run: \|\n((?:          .*\n|\n)+)", text, re.M)
    assert m, workflow
    return textwrap.dedent(m.group(1))


class CleanupScript(unittest.TestCase):
    """Runs go-cache-pr-cleanup.yml's script with a fake gh on PATH: the list
    gh returns holds caches on main, on this PR's ref and on another PR's ref;
    only this PR's are deleted, by id."""

    def _run(self, pr: str, caches: list[dict]) -> tuple[int, str, list[str]]:
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            log = root / "calls.log"
            data = root / "caches.json"
            data.write_text(json.dumps(caches))
            fake = root / "bin" / "gh"
            fake.parent.mkdir()
            fake.write_text(
                textwrap.dedent(
                    f"""\
                    #!/usr/bin/env python3
                    import json, re, sys
                    args = sys.argv[1:]
                    open({str(log)!r}, "a").write(" ".join(args) + "\\n")
                    if args[:2] == ["api", "--paginate"]:
                        url = args[2]
                        ref = re.search(r"ref=([^&]+)", url)
                        for c in json.load(open({str(data)!r})):
                            if ref is None or c["ref"] == ref[1]:
                                print(json.dumps(c))
                    """
                )
            )
            fake.chmod(fake.stat().st_mode | stat.S_IEXEC)
            env = {
                **os.environ,
                "PATH": f"{fake.parent}:{os.environ['PATH']}",
                "GH_TOKEN": "x",
                "REPO": "falkcorp/example",
                "PR_NUMBER": pr,
                "RUNNER_TEMP": str(root),
            }
            script = _run_block(".github/workflows/go-cache-pr-cleanup.yml")
            p = subprocess.run(
                ["bash", "-eo", "pipefail", "-c", script], env=env, capture_output=True, text=True
            )
            calls = log.read_text().splitlines() if log.exists() else []
            return p.returncode, p.stdout + p.stderr, calls

    CACHES = [
        {"id": 11, "key": build("plain", pr=12), "ref": "refs/pull/12/merge"},
        {"id": 12, "key": "Linux-go-1.27.3-abc", "ref": "refs/pull/12/merge"},
        {"id": 21, "key": build("plain"), "ref": MAIN},
        {"id": 31, "key": build("plain", pr=120), "ref": "refs/pull/120/merge"},
    ]

    def test_deletes_only_this_prs_caches_by_id(self) -> None:
        rc, out, calls = self._run("12", self.CACHES)
        self.assertEqual(rc, 0, out)
        deletes = [c for c in calls if "DELETE" in c or "-X DELETE" in c]
        self.assertEqual(len(deletes), 2, calls)
        self.assertTrue(any(c.endswith("/actions/caches/11") for c in deletes), deletes)
        self.assertTrue(any(c.endswith("/actions/caches/12") for c in deletes), deletes)

    def test_a_non_digit_pr_number_is_refused_before_any_call(self) -> None:
        for bad in ("", "12 ", "12;rm", "-1", "1e3"):
            rc, out, calls = self._run(bad, self.CACHES)
            self.assertNotEqual(rc, 0, (bad, out))
            self.assertEqual(calls, [], (bad, calls))


if __name__ == "__main__":
    unittest.main()
