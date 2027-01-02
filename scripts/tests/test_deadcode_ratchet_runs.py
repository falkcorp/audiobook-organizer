# file: scripts/tests/test_deadcode_ratchet_runs.py
# guid: 6fe9f117-94bd-4108-86b2-efeb0a64cc75
"""Tests for the deadcode ratchet's one run: its filter, its parsing and its lower-only baseline."""

from __future__ import annotations

import contextlib
import importlib.util
import io
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
_spec = importlib.util.spec_from_file_location(
    "deadcode_ratchet_runs", ROOT / "scripts/deadcode-ratchet.py"
)
dr = importlib.util.module_from_spec(_spec)
sys.modules["deadcode_ratchet_runs"] = dr
_spec.loader.exec_module(dr)

ROOT_MOD = "example.com/app"


def _tree() -> Path:
    d = Path(tempfile.mkdtemp())
    (d / "go.mod").write_text(f"// header\nmodule {ROOT_MOD}\n\ngo 1.27.0\n")
    return d


class ArgsTests(unittest.TestCase):
    def setUp(self) -> None:
        self.args = dr.deadcode_args(_tree())
        self.filter = re.compile(self.args[self.args.index("-filter") + 1])

    def test_filter_keeps_every_package_of_this_module(self) -> None:
        for pkg in (ROOT_MOD, f"{ROOT_MOD}/internal/server", f"{ROOT_MOD}/pkg/ops"):
            self.assertTrue(self.filter.search(pkg), pkg)

    def test_filter_is_anchored_and_leaves_core_out(self) -> None:
        for pkg in (
            f"vendor/{ROOT_MOD}/x",
            f"{ROOT_MOD}-other/x",
            "github.com/falkcorp/mediacore/kernel",
        ):
            self.assertFalse(self.filter.search(pkg), pkg)

    def test_loads_every_main_and_no_tests(self) -> None:
        self.assertEqual(self.args[-1], "./...")
        self.assertNotIn("-test", self.args)

    def test_real_module_is_read_from_go_mod(self) -> None:
        want = re.search(r"^module (\S+)", (ROOT / "go.mod").read_text(), re.M).group(1)
        self.assertEqual(dr.root_module(ROOT), want)


class ParseTests(unittest.TestCase):
    def test_identifiers_and_exclusions(self) -> None:
        out = (
            "internal/a/a.go:1:1: unreachable func: T.F\n"
            "main.go:2:1: unreachable func: G\n"
            "internal/testutil/t.go:1:1: unreachable func: H\n"
            "internal/a/x_test.go:1:1: unreachable func: I\n"
        )
        self.assertEqual(dr.parse(out), {"internal/a.T.F", "..G"})

    def test_unknown_line_is_an_error(self) -> None:
        with self.assertRaises(dr.ToolError):
            dr.parse("something else\n")


class RunTests(unittest.TestCase):
    def _run(self, res: subprocess.CompletedProcess) -> tuple[set[str], mock.Mock]:
        with contextlib.ExitStack() as stack:
            stack.enter_context(mock.patch.object(dr, "find_binary", return_value="/x/deadcode"))
            stack.enter_context(mock.patch.object(dr, "check_binary_version"))
            run = stack.enter_context(mock.patch.object(dr.subprocess, "run", return_value=res))
            return dr.run_deadcode(_tree()), run

    def test_platform_is_pinned(self) -> None:
        out = "internal/a/a.go:1:1: unreachable func: F\n"
        got, run = self._run(subprocess.CompletedProcess([], 0, out, ""))
        self.assertEqual(got, {"internal/a.F"})
        env = run.call_args.kwargs["env"]
        self.assertEqual((env["GOOS"], env["GOARCH"], env["CGO_ENABLED"]), ("linux", "amd64", "0"))

    def test_failed_run_is_an_error_not_an_empty_set(self) -> None:
        with self.assertRaises(dr.ToolError):
            self._run(subprocess.CompletedProcess([], 1, "", "boom"))


class PruneTests(unittest.TestCase):
    def test_prune_never_adds(self) -> None:
        tree = _tree()
        (tree / "base.txt").write_text("internal/a.F\ninternal/a.Gone\n")
        (tree / "out.txt").write_text(
            "internal/a/a.go:1:1: unreachable func: F\ninternal/a/a.go:2:1: unreachable func: New\n"
        )
        with contextlib.ExitStack() as stack:
            stack.enter_context(mock.patch.object(dr, "repo_root", return_value=tree))
            stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            argv = ["--prune", "--baseline", "base.txt", "--input", str(tree / "out.txt")]
            self.assertEqual(dr.main(argv), 0)
        self.assertEqual((tree / "base.txt").read_text(), "internal/a.F\n")


if __name__ == "__main__":
    unittest.main()
