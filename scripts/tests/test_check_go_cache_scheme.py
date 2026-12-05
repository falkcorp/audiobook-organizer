# file: scripts/tests/test_check_go_cache_scheme.py
# version: 1.0.0
# guid: dca5c141-4f96-4e98-9ac6-c7759170145f
# last-edited: 2026-11-28
"""Tests for scripts/ci/check_go_cache_scheme.py: the repo's own workflows
conform, and each way a Go job can leave the go-build-cache scheme fails."""

from __future__ import annotations

import os
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "ci"))

import check_go_cache_scheme as cgc  # noqa: E402

REPO = Path(__file__).resolve().parents[2]

HEAD = """name: t
on: push
jobs:
"""

SETUP = """      - name: Set up Go
        uses: actions/setup-go@0123456789012345678901234567890123456789 # v7
        with:
          go-version: '1.27.3'
          cache: false
"""


def restore(flavour: str = "plain", save: str = "never") -> str:
    return f"""      - name: Restore Go build cache
        id: gocache
        uses: ./.github/actions/go-build-cache/restore
        with:
          flavour: {flavour}
          save: {save}
"""


SAVE_STEP = """      - name: Save Go build cache
        if: ${{ !cancelled() }}
        uses: ./.github/actions/go-build-cache/save
        with:
          key: ${{ steps.gocache.outputs.key }}
          cache-hit: ${{ steps.gocache.outputs.cache-hit }}
          save-allowed: ${{ steps.gocache.outputs.save-allowed }}
"""

BUILD = """      - name: Build
        run: go build ./...
"""


def job(*steps: str, name: str = "build") -> str:
    return f"  {name}:\n    runs-on: ubuntu-latest\n    steps:\n" + "".join(steps)


def errs(text: str) -> list[str]:
    return cgc.check_workflow("t.yml", HEAD + text)


class RepoWorkflows(unittest.TestCase):
    def test_repo_workflows_conform(self) -> None:
        self.assertEqual(cgc.check(REPO), [])

    def test_repo_go_jobs_are_all_seen(self) -> None:
        # A parser that finds no Go jobs passes everything: pin how many it sees.
        seen = 0
        for rel in cgc.WORKFLOWS:
            for j in cgc.parse_jobs((REPO / rel).read_text()):
                if any(s.uses == "actions/setup-go" for s in j.steps):
                    seen += 1
                    self.assertEqual(
                        sum(s.uses == cgc.RESTORE for s in j.steps), 1, f"{rel}:{j.name}"
                    )
        self.assertGreaterEqual(seen, 19)


class Violations(unittest.TestCase):
    def test_conforming_restore_only_job_passes(self) -> None:
        self.assertEqual(errs(job(SETUP, restore(), BUILD)), [])

    def test_conforming_saver_passes(self) -> None:
        self.assertEqual(errs(job(SETUP, restore("darwin", "main-and-pr"), BUILD, SAVE_STEP)), [])

    def test_expression_flavour_passes(self) -> None:
        expr = "${{ inputs.race != 'true' && 'plain' || matrix.shard == 'core/4' && 'race-short-core' || 'race-short' }}"
        save = "${{ inputs.race == 'true' && 'main-and-pr' || 'never' }}"
        self.assertEqual(errs(job(SETUP, restore(expr, save), BUILD, SAVE_STEP)), [])

    def test_setup_go_cache_on_fails(self) -> None:
        on = SETUP.replace("          cache: false\n", "")
        e = errs(job(on, restore(), BUILD))
        self.assertTrue(any("cache: false" in x for x in e), e)

    def test_direct_actions_cache_over_go_build_fails(self) -> None:
        direct = """      - name: Restore Go cache (manual)
        uses: actions/cache@0123456789012345678901234567890123456789 # v6
        with:
          path: |
            ~/.cache/go-build
            ~/go/pkg/mod
          key: some-key
"""
        e = errs(job(SETUP, direct, restore(), BUILD))
        self.assertTrue(any("over the Go cache" in x for x in e), e)

    def test_old_shared_key_fails(self) -> None:
        old = "          # key: ${{ runner.os }}-go-1.27-${{ hashFiles('**/go.sum') }}\n"
        e = errs(job(SETUP, restore(), old, BUILD))
        self.assertTrue(any("old shared Go cache key" in x for x in e), e)

    def test_go_job_without_flavour_restore_fails(self) -> None:
        e = errs(job(SETUP, BUILD))
        self.assertTrue(any("needs exactly 1" in x for x in e), e)

    def test_job_without_setup_go_is_not_a_go_job(self) -> None:
        self.assertEqual(errs(job("      - name: Lint\n        run: npm run lint\n")), [])

    def test_restore_without_save_marker_fails(self) -> None:
        r = restore().replace("          save: never\n", "")
        e = errs(job(SETUP, r, BUILD))
        self.assertTrue(any("restore-only" in x for x in e), e)

    def test_unknown_flavour_fails(self) -> None:
        e = errs(job(SETUP, restore("vet-linux"), BUILD))
        self.assertTrue(any("unknown flavour 'vet-linux'" in x for x in e), e)

    def test_unknown_flavour_in_expression_fails(self) -> None:
        expr = "${{ matrix.shard == 'core/4' && 'race-short-kore' || 'race-short' }}"
        e = errs(job(SETUP, restore(expr, "never"), BUILD))
        self.assertTrue(any("unknown flavour 'race-short-kore'" in x for x in e), e)

    def test_bad_save_value_fails(self) -> None:
        e = errs(job(SETUP, restore("plain", "always"), BUILD, SAVE_STEP))
        self.assertTrue(any("is not main, main-and-pr or never" in x for x in e), e)

    def test_saver_without_save_step_fails(self) -> None:
        e = errs(job(SETUP, restore("darwin", "main-and-pr"), BUILD))
        self.assertTrue(any("may save (main-and-pr) but has 0" in x for x in e), e)

    def test_restore_only_with_save_step_fails(self) -> None:
        e = errs(job(SETUP, restore("plain", "never"), BUILD, SAVE_STEP))
        self.assertTrue(any("restore-only (`save: never`) but has a save step" in x for x in e), e)

    def test_save_before_restore_fails(self) -> None:
        e = errs(job(SETUP, SAVE_STEP, restore("darwin", "main"), BUILD))
        self.assertTrue(any("save step before the restore" in x for x in e), e)

    def test_two_restores_fail(self) -> None:
        e = errs(job(SETUP, restore(), restore(), BUILD))
        self.assertTrue(any("has 2" in x for x in e), e)

    def test_second_job_is_checked_too(self) -> None:
        text = job(SETUP, restore(), BUILD, name="first") + job(SETUP, BUILD, name="second")
        e = errs(text)
        self.assertEqual(len(e), 1, e)
        self.assertIn("second", e[0])

    def test_unlisted_reusable_workflow_job_fails(self) -> None:
        text = "  lint:\n    uses: example/repo/.github/workflows/go.yml@0123456789012345678901234567890123456789\n"
        e = errs(text)
        self.assertTrue(any("calls reusable workflow" in x for x in e), e)

    def test_allowlisted_reusable_workflow_job_passes(self) -> None:
        text = "  ci:\n    uses: example/repo/.github/workflows/go.yml@0123456789012345678901234567890123456789\n"
        self.assertEqual(cgc.check_workflow(".github/workflows/ci.yml", HEAD + text), [])

    def test_setup_go_the_parser_cannot_read_fails(self) -> None:
        # Steps at four spaces: the parser sees no steps, so the raw count must catch it.
        hidden = "  build:\n    steps:\n    - uses: actions/setup-go@0123456789012345678901234567890123456789\n"
        e = errs(hidden)
        self.assertTrue(any("parsed setup-go steps" in x for x in e), e)

    def test_save_with_its_own_key_fails(self) -> None:
        own = SAVE_STEP.replace("${{ steps.gocache.outputs.key }}", "hand-written-key")
        e = errs(job(SETUP, restore("darwin", "main"), BUILD, own))
        self.assertTrue(any("save input key must be" in x for x in e), e)

    def test_go_cache_env_path_fails(self) -> None:
        direct = """      - name: Restore
        uses: actions/cache@0123456789012345678901234567890123456789 # v6
        with:
          path: ${{ env.GOCACHE }}
          key: some-key
"""
        e = errs(job(SETUP, direct, restore(), BUILD))
        self.assertTrue(any("over the Go cache" in x for x in e), e)

    def test_two_jobs_saving_one_flavour_fail(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            for i, rel in enumerate(cgc.WORKFLOWS):
                (root / rel).parent.mkdir(parents=True, exist_ok=True)
                body = HEAD
                if i < 2:
                    body += job(SETUP, restore("darwin", "main"), BUILD, SAVE_STEP, name=f"vet{i}")
                (root / rel).write_text(body)
            e = cgc.check(root)
        self.assertTrue(any("flavour 'darwin' has 2 saving jobs" in x for x in e), e)


if __name__ == "__main__":
    unittest.main()
