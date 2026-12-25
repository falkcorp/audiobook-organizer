# file: scripts/tests/test_short_test_shards.py
# guid: e4a7c1b9-58d2-4f36-a0c3-2d9b6f8e1a74
"""Tests for scripts/ci/short_test_shards.py: plan completeness, determinism, merge.

The shard plan is what decides whether a test gates a PR at all: a name that
falls out of every split group would simply never run, and the PR would stay
green. These pin the guards against that (the completeness check and the
empty-shard failure) with a stubbed `go test -list`, so no Go toolchain or
network is needed.
"""

from __future__ import annotations

import contextlib
import io
import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest
from dataclasses import replace
from unittest import mock

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "ci"))

import short_test_shards as sts  # noqa: E402

MOD = "example.com/m"


def _pkg(key: str, has_tests: bool = True) -> sts.Package:
    return sts.Package(f"{MOD}/{key}", key, has_tests)


# Two heavy packages that get split, a few light ones, one without tests.
PKGS = [
    _pkg("big"),
    _pkg("huge"),
    _pkg("small/a"),
    _pkg("small/b"),
    _pkg("small/c"),
    _pkg("notests", has_tests=False),
]
NAMES = {
    f"{MOD}/big": [f"TestBig{i:02d}" for i in range(20)],
    f"{MOD}/huge": [f"TestHuge{i:02d}" for i in range(30)] + ["FuzzHuge", "ExampleHuge"],
    f"{MOD}/small/a": ["TestA1", "TestA2"],
    f"{MOD}/small/b": ["TestB1"],
    f"{MOD}/small/c": ["TestC1", "TestC2", "TestC3"],
}
# Scaled with _SPLIT_CAP (450 since 2026-11-28, when the weights moved to
# GitHub seconds): big splits into 3 groups, huge into 4, small/a stays whole.
WEIGHTS = {"big": 960, "huge": 1410, "small/a": 120}
TIMINGS = {"huge": {"TestHuge00": 120.0, "TestHuge01": 80.0}}


def stub_lister(paths: list[str], go_args: list[str]) -> dict[str, list[str]]:
    return {p: sorted(NAMES.get(p, [])) for p in paths}


def _memory_file(d: str, data: dict | None = None) -> str:
    """A short_test_memory.json for main(): the repo's real one names real
    packages, which these stub plans do not have (a stale entry fails the plan)."""
    path = os.path.join(d, "memory.json")
    with open(path, "w", encoding="utf-8") as fh:
        json.dump(data or {}, fh)
    return path


def plan(count: int = 4) -> tuple[list[list[sts.Unit]], dict[str, list[str]]]:
    units, listed = sts.build_units(PKGS, WEIGHTS, TIMINGS, ["-short", "-race"], stub_lister)
    return sts.assign(units, count), listed


class PlanTest(unittest.TestCase):
    def test_heavy_packages_are_split_light_ones_are_whole(self) -> None:
        bins, listed = plan()
        units = [u for b in bins for u in b]
        groups = {}
        for u in units:
            groups.setdefault(u.pkg.key, []).append(u.group)
        self.assertEqual(sorted(groups["big"]), [1, 2, 3])  # ceil(960 / 450)
        self.assertEqual(sorted(groups["huge"]), [1, 2, 3, 4])  # ceil(1410 / 450)
        for key in ("small/a", "small/b", "small/c", "notests"):
            self.assertEqual(groups[key], [0])
        # Only split packages are listed; the rest run whole.
        self.assertEqual(sorted(listed), [f"{MOD}/big", f"{MOD}/huge"])

    def test_split_weights_add_up_to_the_package_weight(self) -> None:
        bins, _ = plan()
        units = [u for b in bins for u in b]
        self.assertAlmostEqual(sum(u.weight for u in units if u.pkg.key == "huge"), 1410.0)
        self.assertAlmostEqual(sum(u.weight for u in units if u.pkg.key == "big"), 960.0)

    def test_missing_timings_key_falls_back_to_package_weight(self) -> None:
        # "big" has a weight but no timings key: it is still split, by count.
        bins, _ = plan()
        sizes = sorted(len(u.names) for b in bins for u in b if u.pkg.key == "big")
        self.assertEqual(sizes, [6, 7, 7])

    def test_unknown_package_weights(self) -> None:
        self.assertEqual(sts.package_weight(_pkg("small/b"), WEIGHTS, TIMINGS), sts._DEFAULT_WEIGHT)
        self.assertEqual(
            sts.package_weight(_pkg("notests", False), WEIGHTS, TIMINGS), sts._NO_TESTS_WEIGHT
        )
        # A timings key without a weight weighs the sum of its tests.
        self.assertEqual(
            sts.package_weight(_pkg("t"), {}, {"t": {"TestX": 200.0, "TestY": 1.5}}), 201.5
        )

    def test_plan_is_deterministic(self) -> None:
        first, _ = plan()
        for _ in range(3):
            again, _ = plan()
            self.assertEqual(first, again)
        # Input order does not matter either.
        units, _ = sts.build_units(list(reversed(PKGS)), WEIGHTS, TIMINGS, [], stub_lister)
        self.assertEqual(
            [sorted(u.label for u in b) for b in sts.assign(units, 4)],
            [sorted(u.label for u in b) for b in first],
        )


class CompletenessTest(unittest.TestCase):
    def test_full_plan_passes(self) -> None:
        bins, listed = plan()
        self.assertEqual(sts.verify(bins, PKGS, listed), [])
        total = sum(len(v) for v in NAMES.values())
        self.assertEqual(sts.full_check(bins, PKGS, listed, [], stub_lister), (total, 0, 0))

    def _drop_one_name(self, bins: list[list[sts.Unit]]) -> list[list[sts.Unit]]:
        out = [list(b) for b in bins]
        for b in out:
            for i, u in enumerate(b):
                if u.pkg.key == "huge" and len(u.names) > 1:
                    b[i] = replace(u, names=u.names[1:])
                    return out
        raise AssertionError("no split group to shrink")

    def test_removing_one_name_fails(self) -> None:
        bins, listed = plan()
        broken = self._drop_one_name(bins)
        errors = sts.verify(broken, PKGS, listed)
        self.assertEqual(len(errors), 1)
        self.assertIn("huge: 1 tests in no group", errors[0])
        total, dup, missing = sts.full_check(broken, PKGS, listed, [], stub_lister)
        self.assertEqual((dup, missing), (0, 1))

    def test_duplicated_name_fails(self) -> None:
        bins, listed = plan()
        broken = [list(b) for b in bins]
        u = next(u for b in broken for u in b if u.pkg.key == "big")
        other = next(
            (i, j)
            for i, b in enumerate(broken)
            for j, v in enumerate(b)
            if v.pkg.key == "big" and v != u
        )
        v = broken[other[0]][other[1]]
        broken[other[0]][other[1]] = replace(v, names=v.names + (u.names[0],))
        self.assertTrue(
            any("in more than one group" in e for e in sts.verify(broken, PKGS, listed))
        )
        self.assertEqual(sts.full_check(broken, PKGS, listed, [], stub_lister)[1], 1)

    def test_dropped_whole_package_fails(self) -> None:
        bins, listed = plan()
        broken = [[u for u in b if u.pkg.key != "small/c"] for b in bins]
        self.assertIn("small/c: not assigned to any shard", sts.verify(broken, PKGS, listed))
        self.assertEqual(sts.full_check(broken, PKGS, listed, [], stub_lister)[2], 3)

    def test_package_without_tests_must_still_be_assigned(self) -> None:
        # It contributes uncovered statements to the coverage total.
        bins, listed = plan()
        broken = [[u for u in b if u.pkg.key != "notests"] for b in bins]
        self.assertIn("notests: not assigned to any shard", sts.verify(broken, PKGS, listed))

    def test_empty_shard_fails(self) -> None:
        # More shards than units: LPT leaves the extra bins empty.
        pkgs = [_pkg("small/a"), _pkg("small/b")]
        units, listed = sts.build_units(pkgs, {}, {}, [], stub_lister)
        bins = sts.assign(units, 4)
        errors = sts.verify(bins, pkgs, listed)
        self.assertEqual(errors, ["shard 3/4 has no units", "shard 4/4 has no units"])

    def test_main_refuses_a_plan_with_an_empty_shard(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            w = os.path.join(d, "w.json")
            with open(w, "w", encoding="utf-8") as fh:
                json.dump({}, fh)
            buf = io.StringIO()
            with contextlib.redirect_stdout(buf):
                rc = sts.main(
                    [
                        "--shard",
                        "1/4",
                        "--plan",
                        "--weights",
                        w,
                        "--timings",
                        os.path.join(d, "none.json"),
                        "--memory",
                        _memory_file(d),
                        "--",
                        "-short",
                    ],
                    lister=stub_lister,
                    loader=lambda: [_pkg("small/a")],
                )
            self.assertEqual(rc, 1)
            self.assertIn("shard 2/4 has no units", buf.getvalue())

    def test_lister_failure_propagates(self) -> None:
        # A compile error makes go_test_shards.list_tests raise SystemExit;
        # it must surface, not be swallowed into an unsplit package.
        def failing(paths: list[str], go_args: list[str]) -> dict[str, list[str]]:
            raise SystemExit("::error::go test -list failed")

        with self.assertRaises(SystemExit):
            sts.build_units(PKGS, WEIGHTS, TIMINGS, [], failing)

    def test_check_prints_ok_line(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            w = os.path.join(d, "w.json")
            with open(w, "w", encoding="utf-8") as fh:
                json.dump(WEIGHTS, fh)
            buf = io.StringIO()
            # Three packages split into a handful of units: fewer root shards
            # than the production count, or some shard would hold nothing.
            with contextlib.redirect_stdout(buf), mock.patch.object(sts, "SHORT_SHARDS", 4):
                rc = sts.main(
                    ["--check", "--weights", w, "--memory", _memory_file(d), "--", "-short"],
                    lister=stub_lister,
                    loader=lambda: PKGS,
                )
            self.assertEqual(rc, 0)
            total = sum(len(v) for v in NAMES.values())
            self.assertEqual(
                buf.getvalue().strip(),
                f"OK: {total} tests across 4 shards, 0 duplicates, 0 missing",
            )


CORE_MOD = "example.com/core"


def _core_pkg(key: str, has_tests: bool = True) -> sts.Package:
    # Core packages carry the module and a `core/`-prefixed key, so a weights
    # entry for core can never collide with a root package of the same path.
    return sts.Package(f"{CORE_MOD}/{key}", f"core/{key}", has_tests, module="core")


CORE_PKGS = [_core_pkg("auth"), _core_pkg("storage/keys"), _core_pkg("buildid", has_tests=False)]
BOTH = PKGS + CORE_PKGS


def both_plan(count: int = 4) -> tuple[list[list[sts.Unit]], dict[str, list[str]]]:
    units, listed = sts.build_units(BOTH, WEIGHTS, TIMINGS, ["-short", "-race"], stub_lister)
    return sts.assign(units, count), listed


class CoreShardTest(unittest.TestCase):
    """R1-03: root packages fill N shards, every core package lands in the one core shard."""

    def test_core_packages_are_assigned_to_exactly_one_core_shard(self) -> None:
        bins, listed = both_plan()
        self.assertEqual(len(bins), 5)  # four root shards plus the core shard
        core_bin = bins[4]
        self.assertEqual(sorted(u.pkg.key for u in core_bin), sorted(p.key for p in CORE_PKGS))
        self.assertTrue(all(u.pkg.module == "core" for u in core_bin))
        # Never in a root shard, and each exactly once (verify checks the count).
        self.assertFalse(any(u.pkg.module == "core" for b in bins[:4] for u in b))
        self.assertEqual(sts.verify(bins, BOTH, listed), [])

    def test_a_core_package_in_a_root_shard_fails(self) -> None:
        bins, listed = both_plan()
        moved = bins[4][0]
        broken = [list(b) for b in bins]
        broken[4] = broken[4][1:]
        broken[0].append(moved)
        errors = sts.verify(broken, BOTH, listed)
        self.assertTrue(
            any(f"{moved.pkg.key}: core package in root shard 1/4" in e for e in errors)
        )

    def test_a_root_package_in_the_core_shard_fails(self) -> None:
        bins, listed = both_plan()
        moved = bins[0][0]
        broken = [list(b) for b in bins]
        broken[0] = broken[0][1:]
        broken[4].append(moved)
        errors = sts.verify(broken, BOTH, listed)
        self.assertTrue(
            any(f"{moved.pkg.key}: root package in the core shard" in e for e in errors)
        )

    def test_a_dropped_core_package_fails(self) -> None:
        bins, listed = both_plan()
        broken = [[u for u in b if u.pkg.key != "core/auth"] for b in bins]
        self.assertIn("core/auth: not assigned to any shard", sts.verify(broken, BOTH, listed))

    def test_an_empty_core_shard_fails(self) -> None:
        # The module is present (a core package is listed) yet nothing was assigned to it.
        bins, listed = both_plan()
        errors = sts.verify(bins[:4] + [[]], BOTH, listed)
        self.assertIn("core shard has no units", errors)

    def test_core_packages_spread_over_core_count_bins_longest_first(self) -> None:
        units = [sts.Unit(p, 0, (), w) for p, w in zip(CORE_PKGS, (300.0, 200.0, 1.0))]
        bins = sts.assign(units, 4, core_count=2)
        self.assertEqual(len(bins), 6)
        self.assertEqual([u.pkg.key for u in bins[4]], ["core/auth"])
        self.assertEqual(sorted(u.pkg.key for u in bins[5]), ["core/buildid", "core/storage/keys"])
        errors = sts.verify(bins, CORE_PKGS, {}, core_count=2)
        self.assertEqual([e for e in errors if "core" in e], [])  # root bins are empty here

    def test_an_empty_one_of_several_core_shards_fails(self) -> None:
        units = [sts.Unit(p, 0, (), 10.0) for p in CORE_PKGS]
        bins = sts.assign(units, 4, core_count=4)
        self.assertIn("core shard 4/4 has no units", sts.verify(bins, CORE_PKGS, {}, core_count=4))

    def test_a_heavy_core_package_is_split_like_a_root_one(self) -> None:
        # Since 2026-12-14 test names come from source, so a split core package
        # costs the other shards nothing to list.
        heavy = {"core/auth": sts._SPLIT_CAP * 3}

        def lister(paths: list[str], go_args: list[str]) -> dict[str, list[str]]:
            return {p: [f"TestAuth{i}" for i in range(9)] for p in paths}

        units, listed = sts.build_units(CORE_PKGS, heavy, {}, ["-short"], lister)
        self.assertEqual(len(listed), 1)
        groups = [u.group for u in units if u.pkg.key == "core/auth"]
        self.assertGreater(len(groups), 1)
        self.assertNotIn(0, groups)

    def test_a_root_only_plan_has_no_core_shard(self) -> None:
        bins, _ = plan()
        self.assertEqual(len(bins), 4)

    def test_core_shard_spec(self) -> None:
        self.assertEqual(sts._parse_shard("core/4"), (5, 4, 1))
        n = sts.SHORT_SHARDS
        self.assertEqual(sts._parse_shard("core/1/3"), (n + 1, n, 3))
        self.assertEqual(sts._parse_shard("core/3/3"), (n + 3, n, 3))
        for spec in ("core", "core/0", "core/x", "1/core", "core/0/3", "core/4/3", "core/1/x"):
            with self.assertRaises(SystemExit):
                sts._parse_shard(spec)

    def test_core_calls_run_in_the_core_module_with_coverage(self) -> None:
        bins, _ = both_plan()
        calls = sts.plan_calls(bins[4], ["-short", "-race", "-covermode=atomic", "-timeout", "25m"])
        self.assertTrue(calls)
        for c in calls:
            self.assertEqual(c.module, "core")
            self.assertIn("-covermode=atomic", c.go_args)
            self.assertIn("-race", c.go_args)
            self.assertIn("25m", c.go_args)
        # Root units keep their coverage flags.
        root_calls = sts.plan_calls(bins[0], ["-short", "-covermode=atomic"])
        self.assertTrue(
            all(c.module == "." and "-covermode=atomic" in c.go_args for c in root_calls)
        )

    def test_core_shard_run_invokes_go_in_core_and_writes_a_profile(self) -> None:
        bins, _ = both_plan()
        seen: list[list[str]] = []

        def fake_run(cmd: list[str], **kwargs: object) -> mock.Mock:
            seen.append(cmd)
            prof = next(a.split("=", 1)[1] for a in cmd if a.startswith("-coverprofile="))
            self.assertTrue(os.path.isabs(prof))  # go -C must not move it
            with open(prof, "w", encoding="utf-8") as fh:
                fh.write(f"mode: atomic\n{CORE_MOD}/auth/a.go:1.1,2.2 1 1\n")
            return mock.Mock(returncode=0, stdout="ok\n", stderr="")

        with contextlib.ExitStack() as stack:
            d = stack.enter_context(tempfile.TemporaryDirectory())
            stack.enter_context(mock.patch.object(sts.subprocess, "run", fake_run))
            stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            out = os.path.join(d, "c.out")
            rc = sts.run_shard(bins[4], ["-short", "-race", "-covermode=atomic"], out)
            with open(out, encoding="utf-8") as fh:
                self.assertIn(f"{CORE_MOD}/auth/a.go", fh.read())
        self.assertEqual(rc, 0)
        self.assertEqual(len(seen), 1)  # every whole core package in one go test call
        self.assertEqual(seen[0][:4], ["go", "-C", "core", "test"])
        self.assertIn("-covermode=atomic", seen[0])
        self.assertIn(f"{CORE_MOD}/auth", seen[0])

    def test_go_test_output_with_raw_bytes_is_decoded_not_raised(self) -> None:
        child = [
            sys.executable,
            "-c",
            "import sys; sys.stdout.buffer.write(b'ok\\x1f\\x8b\\xff end')",
        ]
        res = subprocess.run(child, **sts.GO_TEST_IO)
        self.assertIn("ok", res.stdout)
        self.assertIn("end", res.stdout)
        self.assertIn("\ufffd", res.stdout)

    def test_shard_run_captures_go_test_with_the_replacing_decoder(self) -> None:
        bins, _ = both_plan()
        seen: list[dict[str, object]] = []

        def fake_run(cmd: list[str], **kwargs: object) -> mock.Mock:
            seen.append(kwargs)
            return mock.Mock(returncode=0, stdout="ok\n", stderr="")

        with contextlib.ExitStack() as stack:
            d = stack.enter_context(tempfile.TemporaryDirectory())
            stack.enter_context(mock.patch.object(sts.subprocess, "run", fake_run))
            stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            sts.run_shard(bins[4], ["-short"], os.path.join(d, "c.out"))
        self.assertTrue(seen)
        self.assertTrue(all(k.get("errors") == "replace" for k in seen), seen)

    def test_core_packages_are_listed_from_the_core_directory(self) -> None:
        # `go test -list` of a core package from the root fails on the root's
        # go.sum, so the default lister runs once per module, in its directory.
        cwds: list[tuple[str, list[str]]] = []

        def fake_list(paths: list[str], go_args: list[str]) -> dict[str, list[str]]:
            cwds.append((os.path.basename(os.getcwd()), sorted(paths)))
            return {p: [] for p in paths}

        here = os.getcwd()
        with tempfile.TemporaryDirectory() as d:
            core = os.path.join(d, "corehome")
            os.mkdir(core)
            os.chdir(d)
            try:
                with contextlib.ExitStack() as stack:
                    stack.enter_context(mock.patch.object(sts.gts, "list_tests_many", fake_list))
                    stack.enter_context(mock.patch.object(sts, "CORE_DIR", "corehome"))
                    wrapped = sts.module_lister(sts.gts.list_tests_many, BOTH)
                    wrapped([p.path for p in BOTH], [])
                    self.assertEqual(os.getcwd(), os.path.realpath(d))
            finally:
                os.chdir(here)
        self.assertEqual(len(cwds), 2)
        self.assertEqual(cwds[0][0], os.path.basename(d))
        self.assertEqual(cwds[1], ("corehome", sorted(p.path for p in CORE_PKGS)))
        # A stub lister is called once, untouched.
        self.assertIs(sts.module_lister(stub_lister, BOTH), stub_lister)

    def test_core_shard_check_covers_core_tests(self) -> None:
        names = dict(NAMES)
        names[f"{CORE_MOD}/auth"] = ["TestAuth1", "TestAuth2"]
        names[f"{CORE_MOD}/storage/keys"] = ["TestKeys1"]

        def lister(paths: list[str], go_args: list[str]) -> dict[str, list[str]]:
            return {p: sorted(names.get(p, [])) for p in paths}

        units, listed = sts.build_units(BOTH, WEIGHTS, TIMINGS, [], lister)
        bins = sts.assign(units, 4)
        total = sum(len(v) for v in names.values())
        self.assertEqual(sts.full_check(bins, BOTH, listed, [], lister), (total, 0, 0))


class StaleWeightsTest(unittest.TestCase):
    """A weight for a package in neither module's `go list ./...` is an error (R1-03)."""

    def test_unknown_key_is_reported(self) -> None:
        self.assertEqual(sts.stale_weights({"gone/pkg": 200}, BOTH), ["gone/pkg"])

    def test_known_root_and_core_keys_pass(self) -> None:
        self.assertEqual(sts.stale_weights({"big": 1, "core/auth": 1}, BOTH), [])

    def test_a_core_package_needs_the_core_prefix(self) -> None:
        # "auth" alone names no package: core keys are namespaced.
        self.assertEqual(sts.stale_weights({"auth": 1}, BOTH), ["auth"])

    def test_main_fails_on_a_stale_weight_entry(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            w = os.path.join(d, "w.json")
            with open(w, "w", encoding="utf-8") as fh:
                json.dump({**WEIGHTS, "internal/moved/away": 300}, fh)
            buf = io.StringIO()
            with contextlib.redirect_stdout(buf):
                rc = sts.main(
                    ["--check", "--weights", w, "--memory", _memory_file(d), "--", "-short"],
                    lister=stub_lister,
                    loader=lambda: PKGS,
                )
            self.assertEqual(rc, 1)
            self.assertIn("internal/moved/away", buf.getvalue())
            self.assertIn("not in go list ./...", buf.getvalue())

    def test_main_passes_with_core_packages_and_no_stale_weight(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            w = os.path.join(d, "w.json")
            with open(w, "w", encoding="utf-8") as fh:
                json.dump({**WEIGHTS, "core/auth": 5}, fh)
            buf = io.StringIO()
            # BOTH has two core packages with tests: one per core shard, so
            # no core shard is empty whatever CORE_SHARDS is.
            with contextlib.redirect_stdout(buf), mock.patch.object(
                sts, "CORE_SHARDS", 2
            ), mock.patch.object(sts, "SHORT_SHARDS", 4):
                rc = sts.main(
                    ["--check", "--weights", w, "--memory", _memory_file(d), "--", "-short"],
                    lister=stub_lister,
                    loader=lambda: BOTH,
                )
            self.assertEqual(rc, 0)
            self.assertIn(
                "across 4 shards and 2 core shards",
                buf.getvalue(),
            )


def _unit(key: str, weight: float, group: int = 0) -> sts.Unit:
    names = (f"Test{key.title()}{group}",) if group else ()
    return sts.Unit(_pkg(key), group, names, weight)


class MemoryPlanTest(unittest.TestCase):
    """The memory budget (#5187): seconds alone put four multi-GB race binaries
    on one 16 GB runner, and the runner was lost three times out of three."""

    def test_score_counts_every_split_group_and_the_largest_whole_packages(self) -> None:
        mem = {"a": 1000, "b": 900, "c": 800, "d": 700, "e": 600, "s": 2000}
        units = [_unit(k, 10) for k in "abcde"] + [_unit("s", 100, 1), _unit("s", 100, 2)]
        # Both split groups (2 x 2000) plus the -p largest whole packages
        # (1000 + 900 + 800 + 700); the fifth whole package waits its turn.
        self.assertEqual(sts.memory_score(units, mem), 4000 + 3400)

    def test_unmeasured_packages_weigh_the_default(self) -> None:
        self.assertEqual(sts.unit_memory(_unit("new/pkg", 10), {}), sts._DEFAULT_MEMORY_MIB)

    def test_core_units_are_not_scored(self) -> None:
        core = sts.Unit(sts.Package("example.com/core/x", "core/x", True, "core"), 0, (), 10)
        self.assertEqual(sts.memory_score([core], {"core/x": 99999}), 0)

    def test_heavy_units_are_kept_apart_even_against_the_seconds(self) -> None:
        # Seconds alone put both hogs on bin 2: long goes to bin 1, hog1 to
        # the empty bin 2, and hog2 to bin 2 again, the lighter one in seconds.
        big = sts._MEMORY_BUDGET_MIB * 0.6
        mem = {"hog1": big, "hog2": big}
        units = [_unit("long", 1000), _unit("hog1", 600), _unit("hog2", 400)]
        plain = sts.assign(units, 2)
        self.assertTrue(
            any({"hog1", "hog2"} <= {u.label for u in b} for b in plain),
            "precondition: seconds alone co-locate the two hogs",
        )
        bins = sts.assign(units, 2, mem)
        for b in bins:
            self.assertFalse({"hog1", "hog2"} <= {u.label for u in b}, [u.label for u in b])
        self.assertEqual(sts.memory_errors(bins, mem), [])

    def test_a_shard_over_the_budget_fails_the_plan_naming_its_units(self) -> None:
        big = sts._MEMORY_BUDGET_MIB * 0.6
        mem = {"hog1": big, "hog2": big, "hog3": big}
        units = [_unit("hog1", 10), _unit("hog2", 10), _unit("hog3", 10)]
        bins = sts.assign(units, 2, mem)  # three hogs, two bins: one bin must take two
        errors = sts.memory_errors(bins, mem)
        self.assertEqual(len(errors), 1, errors)
        self.assertIn("over the", errors[0])
        self.assertIn("hog", errors[0])

    def test_main_fails_on_a_stale_memory_entry(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            w = os.path.join(d, "w.json")
            with open(w, "w", encoding="utf-8") as fh:
                json.dump(WEIGHTS, fh)
            m = _memory_file(d, {"internal/moved/away": 3000})
            buf = io.StringIO()
            with contextlib.redirect_stdout(buf):
                rc = sts.main(
                    ["--check", "--weights", w, "--memory", m, "--", "-short"],
                    lister=stub_lister,
                    loader=lambda: PKGS,
                )
            self.assertEqual(rc, 1)
            self.assertIn("internal/moved/away: memory entry", buf.getvalue())

    def test_the_memory_table_is_well_formed(self) -> None:
        # Every entry is a positive MiB figure, and no single package needs a
        # runner to itself (no plan could place it). Whether the real plan fits
        # is checked on every shard run, where `go list` is available.
        ci = os.path.join(os.path.dirname(__file__), "..", "ci")
        with open(os.path.join(ci, "short_test_memory.json"), encoding="utf-8") as fh:
            mem = json.load(fh)
        self.assertTrue(all(isinstance(v, (int, float)) and v > 0 for v in mem.values()))
        self.assertLess(max(mem.values()), sts._MEMORY_BUDGET_MIB)


class RunShardTest(unittest.TestCase):
    def test_default_runs_every_call_at_once(self) -> None:
        # ci.yml's timeout invariant (job cap 35 > go test -timeout 25m) only
        # holds if no call waits for a slot, so by default they all start
        # together. All eight calls meet at a barrier; a pool smaller than eight
        # would never fill it and the barrier would break.
        # One shard holding everything: 1 whole-package call + 7 split groups,
        # more calls than a 4-core runner has cores.
        (mine,), _ = plan(1)
        calls = 1 + sum(1 for u in mine if u.group)
        self.assertEqual(calls, 8)
        barrier = threading.Barrier(calls, timeout=5)
        seen = []

        def fake_run(cmd: list[str], **kwargs: object) -> mock.Mock:
            barrier.wait()
            prof = next(a for a in cmd if a.startswith("-coverprofile="))
            with open(prof.split("=", 1)[1], "w", encoding="utf-8") as fh:
                fh.write("mode: atomic\n")
            seen.append(cmd)
            return mock.Mock(returncode=0, stdout="ok\n", stderr="")

        with contextlib.ExitStack() as stack:
            d = stack.enter_context(tempfile.TemporaryDirectory())
            stack.enter_context(mock.patch.object(sts.subprocess, "run", fake_run))
            stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            rc = sts.run_shard(mine, ["-short"], os.path.join(d, "c.out"))
        self.assertEqual(rc, 0)
        self.assertEqual(len(seen), calls)

    def test_split_group_that_runs_nothing_fails(self) -> None:
        bins, _ = plan()
        mine = next(b for b in bins if any(u.group for u in b))

        def fake_run(cmd: list[str], **kwargs: object) -> mock.Mock:
            out = "ok  pkg 0.1s [no tests to run]\n" if "-run" in cmd else "ok\n"
            return mock.Mock(returncode=0, stdout=out, stderr="")

        with contextlib.ExitStack() as stack:
            d = stack.enter_context(tempfile.TemporaryDirectory())
            stack.enter_context(mock.patch.object(sts.subprocess, "run", fake_run))
            stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            self.assertEqual(sts.run_shard(mine, [], os.path.join(d, "c.out")), 1)

    def test_oversized_run_pattern_fails_the_plan(self) -> None:
        bins, listed = plan()
        with mock.patch.object(sts, "_MAX_PATTERN", 50):
            errors = sts.verify(bins, PKGS, listed)
        self.assertTrue(errors)
        self.assertTrue(all("-run pattern is" in e for e in errors))


class MergeTest(unittest.TestCase):
    def _write(self, d: str, name: str, body: str) -> str:
        p = os.path.join(d, name)
        with open(p, "w", encoding="utf-8") as fh:
            fh.write(body)
        return p

    def test_merged_shards_equal_the_single_run(self) -> None:
        # One run over two packages vs. the same blocks split across shards
        # (pkg y split in two groups): the merged profile has the same blocks
        # and the same covered set, so the same total.
        single = (
            "mode: atomic\nx.go:1.1,2.1 3 2\nx.go:3.1,4.1 2 0\ny.go:1.1,2.1 4 1\ny.go:3.1,4.1 1 1\n"
        )
        with tempfile.TemporaryDirectory() as d:
            s1 = self._write(
                d, "coverage-1.out", "mode: atomic\nx.go:1.1,2.1 3 2\nx.go:3.1,4.1 2 0\n"
            )
            s2 = self._write(
                d, "coverage-2.out", "mode: atomic\ny.go:1.1,2.1 4 1\ny.go:3.1,4.1 1 0\n"
            )
            s3 = self._write(
                d, "coverage-3.out", "mode: atomic\ny.go:1.1,2.1 4 0\ny.go:3.1,4.1 1 1\n"
            )
            out = os.path.join(d, "coverage.out")
            self.assertEqual(sts.main(["--merge", out, s1, s2, s3]), 0)
            with open(out, encoding="utf-8") as fh:
                self.assertEqual(fh.read(), single)

    def test_missing_shard_artifact_fails_the_merge(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            s1 = self._write(d, "coverage-1.out", "mode: atomic\nx.go:1.1,2.1 3 2\n")
            out = os.path.join(d, "coverage.out")
            with contextlib.redirect_stdout(io.StringIO()):
                rc = sts.main(["--merge", out, s1, os.path.join(d, "coverage-2.out")])
            self.assertEqual(rc, 1)
            self.assertFalse(os.path.exists(out))


class ShardSpecTest(unittest.TestCase):
    def test_bad_shard_specs_are_refused(self) -> None:
        for spec in ("0/4", "5/4", "1-4", "x"):
            with self.assertRaises(SystemExit):
                sts._parse_shard(spec)
        self.assertEqual(sts._parse_shard("2/4"), (2, 4, sts.CORE_SHARDS))


class DriftGuardTest(unittest.TestCase):
    """The weights went stale by up to 100x before anything noticed (main red
    at ebc1d6834, 2026-11-28). These pin the guard that fails a shard when a
    package's measured time leaves its weight behind."""

    A = sts.Package(f"{MOD}/a", "a", True)
    B = sts.Package(f"{MOD}/b", "b", True)
    CORE = sts.Package("example.com/core/k", "core/k", True, module=sts.CORE_DIR)
    event = "pull_request"
    woodpecker_event = ""

    def run_with(self, units: list[sts.Unit], stdout: str) -> tuple[int, str, str]:
        def fake_run(cmd: list[str], **kwargs: object) -> mock.Mock:
            prof = next((a for a in cmd if a.startswith("-coverprofile=")), None)
            if prof:
                with open(prof.split("=", 1)[1], "w", encoding="utf-8") as fh:
                    fh.write("mode: atomic\n")
            return mock.Mock(returncode=0, stdout=stdout, stderr="")

        with contextlib.ExitStack() as stack:
            d = stack.enter_context(tempfile.TemporaryDirectory())
            summary = os.path.join(d, "summary.md")
            stack.enter_context(
                mock.patch.dict(
                    os.environ,
                    {
                        "GITHUB_STEP_SUMMARY": summary,
                        "GITHUB_EVENT_NAME": self.event,
                        "CI_PIPELINE_EVENT": self.woodpecker_event,
                    },
                )
            )
            stack.enter_context(mock.patch.object(sts.subprocess, "run", fake_run))
            buf = stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            rc = sts.run_shard(units, ["-short"], os.path.join(d, "c.out"))
            text = ""
            if os.path.exists(summary):
                with open(summary, encoding="utf-8") as fh:
                    text = fh.read()
        return rc, buf.getvalue(), text

    def test_a_package_far_over_its_weight_fails_the_shard(self) -> None:
        units = [sts.Unit(self.A, 0, (), 100.0), sts.Unit(self.B, 0, (), 100.0)]
        rc, out, summary = self.run_with(
            units, f"ok  \t{MOD}/a\t251.0s\tcoverage: 50%\nok  \t{MOD}/b\t120.0s\n"
        )
        self.assertEqual(rc, 1)
        self.assertIn("::error::a took 251s against an estimate of 100s", out)
        self.assertNotIn("::error::b ", out)
        self.assertIn("| `a` | 100 | 251 | 2.5x **drift** |", summary)

    def test_within_the_factor_passes(self) -> None:
        rc, out, _ = self.run_with([sts.Unit(self.A, 0, (), 100.0)], f"ok  \t{MOD}/a\t249.0s\n")
        self.assertEqual(rc, 0, out)

    def test_the_floor_is_on_the_measured_time(self) -> None:
        # 59 s against a 10 s default is under the floor; 61 s is caught even
        # though the estimate is tiny, which is the drift that went unseen.
        rc, _, _ = self.run_with([sts.Unit(self.A, 0, (), 10.0)], f"ok  \t{MOD}/a\t59.0s\n")
        self.assertEqual(rc, 0)
        rc, out, _ = self.run_with([sts.Unit(self.A, 0, (), 10.0)], f"ok  \t{MOD}/a\t61.0s\n")
        self.assertEqual(rc, 1, out)

    def test_a_split_group_is_checked_against_its_share(self) -> None:
        group = sts.Unit(self.A, 2, ("TestX", "TestY"), 100.0)
        rc, out, _ = self.run_with([group], f"ok  \t{MOD}/a\t300.0s\n")
        self.assertEqual(rc, 1)
        self.assertIn("::error::a took 300s", out)

    def test_cached_results_and_core_calls_are_not_checked(self) -> None:
        rc, _, _ = self.run_with([sts.Unit(self.A, 0, (), 10.0)], f"ok  \t{MOD}/a\t(cached)\n")
        self.assertEqual(rc, 0)
        core = sts.Unit(self.CORE, 0, (), 10.0)
        rc, out, _ = self.run_with([core], "ok  \texample.com/core/k\t900.0s\n")
        self.assertEqual(rc, 0, out)

    def test_a_busy_shard_does_not_flag_its_co_tenants(self) -> None:
        # #5095's first run, shard 4/4 (run 46203471723): pkg/ops/opstest,
        # weight 80, took 232 s (2.9x) beside the heaviest whole call, whose
        # other heavy packages took 1.7-2.05x. Contention, not a stale weight.
        pk = [sts.Package(f"{MOD}/p{i}", f"p{i}", True) for i in range(7)]
        est = [369.0, 284.0, 229.0, 109.0, 89.0, 80.0, 60.0]
        took = [721.0, 575.0, 468.0, 121.0, 88.0, 232.0, 102.0]
        units = [sts.Unit(p, 0, (), e) for p, e in zip(pk, est)]
        out = "".join(f"ok  \t{MOD}/p{i}\t{m}s\n" for i, m in enumerate(took))
        rc, log, summary = self.run_with(units, out)
        self.assertEqual(rc, 0, log)
        self.assertIn("contention (1.95", summary)

    def test_a_stale_weight_still_fails_in_a_busy_shard(self) -> None:
        pk = [sts.Package(f"{MOD}/p{i}", f"p{i}", True) for i in range(6)]
        est = [369.0, 284.0, 229.0, 109.0, 89.0, 30.0]
        took = [721.0, 575.0, 468.0, 121.0, 88.0, 300.0]  # the last is 10x
        units = [sts.Unit(p, 0, (), e) for p, e in zip(pk, est)]
        out = "".join(f"ok  \t{MOD}/p{i}\t{m}s\n" for i, m in enumerate(took))
        rc, log, _ = self.run_with(units, out)
        self.assertEqual(rc, 1, log)
        self.assertIn("::error::p5 took 300s against an estimate of 30s", log)
        self.assertIn("contention of 1.99", log)  # median of six: (1.95 + 2.02) / 2
        self.assertNotIn("::error::p0 ", log)

    def test_only_a_pull_request_run_fails_on_drift(self) -> None:
        # A busy runner on main must not hand auto-revert a red run for a
        # timing estimate: push, merge queue, schedule and dispatch warn.
        units = [sts.Unit(self.A, 0, (), 100.0)]
        stale = f"ok  \t{MOD}/a\t300.0s\n"
        for event, want_rc, level in (
            ("pull_request", 1, "error"),
            ("", 1, "error"),
            ("push", 0, "warning"),
            ("merge_group", 0, "warning"),
            ("schedule", 0, "warning"),
            ("workflow_dispatch", 0, "warning"),
        ):
            with self.subTest(event=event):
                self.event = event
                rc, out, summary = self.run_with(units, stale)
                self.assertEqual(rc, want_rc, out)
                self.assertIn(f"::{level}::a took 300s", out)
                self.assertIn("**drift**", summary)

    def test_the_woodpecker_race_run_warns_on_drift(self) -> None:
        # Its Macs took 737 s for a 243 s weight (2026-12-25) and failed the run.
        self.event = ""
        self.woodpecker_event = "cron"
        rc, out, _ = self.run_with([sts.Unit(self.A, 0, (), 100.0)], f"ok  \t{MOD}/a\t300.0s\n")
        self.assertEqual(rc, 0, out)
        self.assertIn("::warning::a took 300s", out)

    def test_contention_needs_enough_packages_and_never_tightens(self) -> None:
        self.assertEqual(sts.contention([("a", 100.0, 251.0), ("b", 100.0, 120.0)]), 1.0)
        fast = [(f"k{i}", 100.0, 70.0) for i in range(6)]
        self.assertEqual(sts.contention(fast), 1.0)

    def test_every_root_package_measured_over_30s_has_a_weight(self) -> None:
        # The floor hides nothing only while every package that could cross
        # it on a slow runner (30 s x 1.76) carries a measured weight; the
        # weights file holds exactly those, so none may sit under 30.
        with open(os.path.join(os.path.dirname(sts.__file__), "short_test_weights.json")) as fh:
            weights = json.load(fh)
        self.assertTrue(weights)
        self.assertEqual([k for k, v in weights.items() if v < 30], [])


if __name__ == "__main__":
    unittest.main()


class EstimateFloorTest(unittest.TestCase):
    def test_zero_second_tests_are_not_free(self) -> None:
        # Recorded 0.00 s tests cost the floor, so a split spreads them by
        # count instead of piling every "free" test into one group.
        names = [f"TestZ{i:03d}" for i in range(300)] + ["TestBig"]
        timings = dict.fromkeys(names, 0.0)
        timings["TestBig"] = 60.0
        est = sts._estimate(names, timings)
        self.assertEqual(est["TestZ000"], sts._MIN_TEST_SECONDS)
        self.assertEqual(est["TestBig"], 60.0)
        groups = sts.gts.balance(names, 3, est)
        sizes = sorted(len(g) for g in groups)
        # TestBig alone outweighs 240 floor tests, so its group is small and
        # the other two share the rest nearly evenly.
        self.assertLess(sizes[0], 100)
        self.assertLess(sizes[2] - sizes[1], 5)
