#!/usr/bin/env python3
# file: scripts/tests/test_ci_concurrency.py
# version: 1.0.0
# guid: 4971b345-feea-4f48-ab71-e0d0b32f9b37
# last-edited: 2026-11-28

"""ci.yml's concurrency rule, evaluated per event.

A push to main must never be cancelled and never wait behind another push: a
cancelled main run verifies nothing (auto-revert cannot anchor on it) and saves
no build cache, and a concurrency group keeps at most one pending run, so a
shared group drops the middle run of a burst of three even without
cancel-in-progress. Merge-queue runs are never cancelled (#4394). Pull request
runs cancel the older run on the same ref.

The two expressions are evaluated here by a small evaluator for the subset of
GitHub's expression language they use (==, !=, &&, ||, format, string literals and
github.* lookups), so a reworded expression that changes the outcome fails, and
one that keeps it passes.
"""

from __future__ import annotations

import re
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
CI = ROOT / ".github" / "workflows" / "ci.yml"


def concurrency_block(text: str) -> dict[str, str]:
    m = re.search(r"^concurrency:\n((?:  \S.*\n)+)", text, re.M)
    if not m:
        raise AssertionError("ci.yml has no top-level concurrency: block")
    out = {}
    for line in m.group(1).splitlines():
        k, _, v = line.strip().partition(": ")
        out[k] = v
    return out


_TOKEN = re.compile(r"\s*(\$\{\{|\}\}|==|!=|&&|\|\||\(|\)|,|'[^']*'|[A-Za-z_][\w.\-]*)")


def evaluate(template: str, ctx: dict[str, str]) -> str:
    """Render a value that may hold ${{ }} expressions."""

    def render(expr: str) -> str:
        # Every character must belong to a token: a `!`, a double-quoted
        # string or any other syntax this evaluator does not model fails here
        # instead of being skipped.
        toks, at = [], 0
        while expr[at:].strip():
            m = _TOKEN.match(expr, at)
            if not m:
                raise AssertionError(f"unsupported syntax at {expr[at:]!r} in {expr!r}")
            toks.append(m.group(1))
            at = m.end()
        pos = 0

        def peek():
            return toks[pos] if pos < len(toks) else None

        def take(want=None):
            nonlocal pos
            tok = toks[pos]
            if want is not None and tok != want:
                raise AssertionError(f"expected {want!r}, got {tok!r} in {expr!r}")
            pos += 1
            return tok

        def primary():
            tok = take()
            if tok == "(":
                v = or_()
                take(")")
                return v
            if tok.startswith("'"):
                return tok[1:-1]
            if tok == "format":
                take("(")
                fmt = or_()
                args = []
                while peek() == ",":
                    take(",")
                    args.append(or_())
                take(")")
                if "{{" in fmt or "}}" in fmt:
                    raise AssertionError(f"format() brace escapes are not modelled: {fmt!r}")
                return re.sub(r"\{(\d+)\}", lambda m: str(args[int(m.group(1))]), fmt)
            if tok in ("true", "false"):
                return tok == "true"
            if tok.startswith("github."):
                return ctx[tok]
            raise AssertionError(f"unsupported token {tok!r} in {expr!r}")

        def eq():
            v = primary()
            while peek() in ("==", "!="):
                op = take()
                w = primary()
                v = (str(v).lower() == str(w).lower()) == (op == "==")
            return v

        def and_():
            v = eq()
            while peek() == "&&":
                take("&&")
                w = eq()
                v = w if v else v
            return v

        def or_():
            v = and_()
            while peek() == "||":
                take("||")
                w = and_()
                v = v if v else w
            return v

        v = or_()
        if pos != len(toks):
            raise AssertionError(f"trailing tokens in {expr!r}: {toks[pos:]}")
        return "true" if v is True else "false" if v is False else str(v)

    return re.sub(r"\$\{\{(.*?)\}\}", lambda m: render(m.group(1)), template)


def run(
    event: str, *, sha: str = "a" * 40, ref: str = "refs/heads/main", run_id: str = "1"
) -> tuple[str, str]:
    block = concurrency_block(CI.read_text())
    ctx = {
        "github.workflow": "Continuous Integration",
        "github.event_name": event,
        "github.sha": sha,
        "github.ref": ref,
        "github.run_id": run_id,
    }
    return evaluate(block["group"], ctx), evaluate(block["cancel-in-progress"], ctx)


class CiConcurrency(unittest.TestCase):
    def test_no_queue_key(self) -> None:
        # queue: max cannot be combined with cancel-in-progress: true (GitHub
        # docs); the per-SHA push group is what keeps every push run.
        self.assertNotIn("queue", concurrency_block(CI.read_text()))

    def test_push_runs_never_cancel_and_never_share_a_group(self) -> None:
        g1, c1 = run("push", sha="1" * 40)
        g2, c2 = run("push", sha="2" * 40)
        self.assertEqual((c1, c2), ("false", "false"))
        self.assertNotEqual(
            g1,
            g2,
            "two pushes to main share a group: the middle run of a burst of three is dropped",
        )
        self.assertIn("1" * 40, g1)

    def test_merge_group_runs_never_cancel_and_never_share_a_group(self) -> None:
        g1, c1 = run("merge_group", ref="refs/heads/gh-readonly-queue/main/pr-1-x", run_id="10")
        g2, _ = run("merge_group", ref="refs/heads/gh-readonly-queue/main/pr-1-x", run_id="11")
        self.assertEqual(c1, "false")
        self.assertNotEqual(g1, g2)

    def test_pull_request_runs_cancel_per_ref(self) -> None:
        g1, c1 = run("pull_request", sha="1" * 40, ref="refs/pull/7/merge")
        g2, _ = run("pull_request", sha="2" * 40, ref="refs/pull/7/merge")
        g3, _ = run("pull_request", ref="refs/pull/8/merge")
        self.assertEqual(c1, "true")
        self.assertEqual(g1, g2, "a new push to a PR must cancel the PR's older run")
        self.assertNotEqual(g1, g3)

    def test_dispatch_does_not_cancel(self) -> None:
        _, c = run("workflow_dispatch")
        self.assertEqual(c, "false")

    def test_the_evaluator_refuses_syntax_it_does_not_model(self) -> None:
        for expr in (
            "${{ !github.event_name == 'push' }}",
            '${{ github.event_name == "push" }}',
            "${{ format('a{{0}}', github.sha) }}",
        ):
            with self.subTest(expr=expr), self.assertRaises(AssertionError):
                evaluate(expr, {"github.event_name": "push", "github.sha": "x"})

    def test_push_group_is_not_a_pull_request_group(self) -> None:
        gp, _ = run("push", sha="3" * 40)
        gr, _ = run("pull_request", sha="3" * 40, ref="refs/heads/main")
        self.assertNotEqual(gp, gr)


if __name__ == "__main__":
    unittest.main()
