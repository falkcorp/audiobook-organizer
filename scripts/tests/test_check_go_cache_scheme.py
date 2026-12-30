# file: scripts/tests/test_check_go_cache_scheme.py
# guid: dca5c141-4f96-4e98-9ac6-c7759170145f
"""Tests for scripts/ci/check_go_cache_scheme.py: the repo's own workflows
conform, and each way a Go job can leave the go-build-cache scheme fails."""

from __future__ import annotations

import contextlib
import io
import re
import os
import shutil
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
                    want = 0 if (rel, j.name) in cgc.NO_RESTORE_ALLOWED else 1
                    self.assertEqual(
                        sum(s.uses == cgc.RESTORE for s in j.steps), want, f"{rel}:{j.name}"
                    )
        self.assertGreaterEqual(seen, 27)


class Violations(unittest.TestCase):
    def test_conforming_restore_only_job_passes(self) -> None:
        self.assertEqual(errs(job(SETUP, restore(), BUILD)), [])

    def test_conforming_saver_passes(self) -> None:
        self.assertEqual(errs(job(SETUP, restore("darwin", "main"), BUILD, SAVE_STEP)), [])

    def test_main_and_pr_is_no_longer_a_save_value(self) -> None:
        e = errs(job(SETUP, restore("darwin", "main-and-pr"), BUILD, SAVE_STEP))
        self.assertTrue(any("is not main or never" in x for x in e), e)

    def test_expression_flavour_passes(self) -> None:
        expr = "${{ inputs.race != 'true' && 'plain' || matrix.shard == 'core/4' && 'race-short-core' || 'race-short' }}"
        save = "${{ inputs.race == 'true' && 'main' || 'never' }}"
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
        self.assertTrue(any("is not main or never" in x for x in e), e)

    def test_saver_without_save_step_fails(self) -> None:
        e = errs(job(SETUP, restore("darwin", "main"), BUILD))
        self.assertTrue(any("may save (main) but has 0" in x for x in e), e)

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

    MINIMAL = (
        "  ci:\n    uses: example/repo/.github/workflows/go.yml@0123456789012345678901234567890123456789\n"
        "    with:\n      run-go-tests: false\n      run-go-vet-build: false\n      go-lint: false\n"
    )

    def test_allowlisted_reusable_workflow_job_passes(self) -> None:
        self.assertEqual(cgc.check_workflow(".github/workflows/ci.yml", HEAD + self.MINIMAL), [])

    def test_minimal_ci_with_a_go_job_back_on_fails(self) -> None:
        for name in ("run-go-tests", "run-go-vet-build", "go-lint"):
            text = self.MINIMAL.replace(f"      {name}: false\n", f"      {name}: true\n")
            e = cgc.check_workflow(".github/workflows/ci.yml", HEAD + text)
            self.assertTrue(any(f"`{name}: false`" in x for x in e), (name, e))

    def test_reusable_ci_must_run_without_its_own_go_cache(self) -> None:
        for path, name in (
            (".github/workflows/nightly.yml", "full-ci"),
            (".github/workflows/frontend-ci.yml", "frontend"),
        ):
            text = self.MINIMAL.split("    with:")[0].replace("  ci:", f"  {name}:") + "    with:\n"
            self.assertEqual(cgc.check_workflow(path, HEAD + text + "      go-cache: false\n"), [])
            e = cgc.check_workflow(path, HEAD + text + "      skip-tests: true\n")
            self.assertTrue(any("`go-cache: false`" in x for x in e), (name, e))

    def test_no_restore_allowance_holds_only_without_a_restore(self) -> None:
        path, name = next(iter(cgc.NO_RESTORE_ALLOWED))
        self.assertEqual(cgc.check_workflow(path, HEAD + job(SETUP, BUILD, name=name)), [])
        e = cgc.check_workflow(path, HEAD + job(SETUP, restore(), BUILD, name=name))
        self.assertTrue(any("NO_RESTORE_ALLOWED but restores" in x for x in e), e)
        on = SETUP.replace("          cache: false\n", "")
        e = cgc.check_workflow(path, HEAD + job(on, BUILD, name=name))
        self.assertTrue(any("cache: false" in x for x in e), e)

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


class RepoCopy(unittest.TestCase):
    """cgc.check over a copy of this repo's workflows and go_cache_gc.py with
    one file changed: each change a reviewer must never see land fails."""

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        shutil.copytree(REPO / ".github" / "workflows", self.root / ".github" / "workflows")
        (self.root / "scripts" / "ci").mkdir(parents=True)
        shutil.copy(REPO / "scripts" / "ci" / "go_cache_gc.py", self.root / "scripts" / "ci")

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def edit(self, rel: str, old: str, new: str) -> list[str]:
        p = self.root / rel
        text = p.read_text()
        self.assertIn(old, text, rel)
        p.write_text(text.replace(old, new, 1))
        return cgc.check(self.root)

    def test_unchanged_copy_conforms(self) -> None:
        self.assertEqual(cgc.check(self.root), [])

    def test_sweep_gaining_a_checkout_fails(self) -> None:
        e = self.edit(
            cgc.CLOSED_SWEEP,
            "    steps:\n",
            "    steps:\n      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1\n",
        )
        self.assertTrue(any("no action may run here" in x for x in e), e)

    def test_sweep_reading_an_event_field_fails(self) -> None:
        e = self.edit(
            cgc.CLOSED_SWEEP,
            "          DRY_RUN: ${{ inputs.dry-run }}\n",
            "          DRY_RUN: ${{ inputs.dry-run }}\n"
            "          TITLE: ${{ github.event.pull_request.title }}\n",
        )
        self.assertTrue(any("no event field" in x for x in e), e)

    def test_sweep_gaining_a_trigger_fails(self) -> None:
        e = self.edit(
            cgc.CLOSED_SWEEP, "  workflow_dispatch:\n", "  pull_request:\n  workflow_dispatch:\n"
        )
        self.assertTrue(any("triggers must be exactly" in x for x in e), e)

    def test_expression_inside_run_fails(self) -> None:
        e = self.edit(
            cgc.CLOSED_SWEEP,
            "          set -euo pipefail\n",
            '          set -euo pipefail\n          echo "${{ github.repository }}"\n',
        )
        self.assertTrue(any("only as a whole env value" in x for x in e), e)

    def test_sweep_selection_drifting_from_the_shared_block_fails(self) -> None:
        e = self.edit(cgc.CLOSED_SWEEP, "int(m[1]) in closed", "int(m[1]) not in closed")
        self.assertTrue(any("SHARED block verbatim" in x for x in e), e)

    def test_sweep_gaining_contents_write_fails(self) -> None:
        e = self.edit(
            cgc.CLOSED_SWEEP,
            "      pull-requests: read\n",
            "      pull-requests: read\n      contents: write\n",
        )
        self.assertTrue(any("job permissions must be exactly" in x for x in e), e)

    def test_a_saver_missing_from_the_gc_job_fails(self) -> None:
        e = self.edit(".github/workflows/ci.yml", "--family build:darwin", "--family build:darwinx")
        self.assertTrue(e, "a saved family absent from go-cache-gc passed")

    def test_a_pr_buildkit_export_fails(self) -> None:
        e = self.edit(
            cgc.DOCKER_IMAGE,
            "${{ github.event_name == 'push' && 'type=gha,mode=max,scope=docker-image-deps,ignore-error=true' || '' }}",
            "type=gha,mode=max,scope=docker-image-deps,ignore-error=true",
        )
        self.assertTrue(any("only by main's push" in x for x in e), e)

    def test_a_mode_min_main_export_fails(self) -> None:
        e = self.edit(
            cgc.DOCKER_IMAGE,
            "'type=gha,mode=max,scope=docker-image-deps",
            "'type=gha,mode=min,scope=docker-image-deps",
        )
        self.assertTrue(any("mode=max" in x for x in e), e)

    def test_exporting_a_stage_that_copies_the_source_fails(self) -> None:
        e = self.edit(cgc.DOCKER_IMAGE, "          target: ci-cache\n", "")
        self.assertTrue(any("target: ci-cache" in x for x in e), e)

    def _main(self) -> tuple[int, str]:
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            rc = cgc.main(["--root", str(self.root)])
        return rc, out.getvalue()

    def test_over_budget_exits_zero_with_a_warning(self) -> None:
        p = self.root / "scripts" / "ci" / "go_cache_gc.py"
        text = p.read_text()
        over, n = re.subn(r'Row\("gomod", \d+, 1,', 'Row("gomod", 90000, 1,', text)
        self.assertEqual(n, 1)
        p.write_text(over)
        rc, out = self._main()
        self.assertEqual(rc, 0, out)
        self.assertIn("::warning::Actions cache budget", out)
        self.assertIn(": OVER", out)

    def test_scheme_violation_still_exits_nonzero(self) -> None:
        p = self.root / ".github" / "workflows" / "docker-image.yml"
        p.write_text(p.read_text().replace("mode=max", "mode=min"))
        rc, out = self._main()
        self.assertNotEqual(rc, 0, out)
        self.assertIn("::error::", out)


if __name__ == "__main__":
    unittest.main()
