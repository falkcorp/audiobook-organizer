# file: scripts/tests/test_go_shard_matrix.py
# guid: 346ea804-05a5-468f-b95e-eeee3f3fab1a
"""Guard: ci.yml and nightly.yml run the same Go test shards, from one definition.

The nightly's Go verdict used to come from one unsharded `go test ./...` that
hit its 60-minute cap every night. It now runs the shard jobs ci.yml runs. If
the two workflows each wrote out their own shard list, a shard added to ci.yml
would silently never run at night. These tests fail when:

  * either workflow writes a shard list out (`shard: ['1/4', ...]`) instead of
    reading scripts/ci/go_shard_matrix.py's output through fromJSON;
  * ci.yml gains a job with a shard matrix the nightly lacks, or the nightly
    runs one ci.yml does not (the sets are compared, and each pair must read
    the same output of the same script);
  * a nightly shard job runs a different make command, cap or cache flavour
    than its ci.yml twin;
  * nightly-go-summary does not need every shard job, does not run on
    always(), or lets a skipped or cancelled shard through;
  * a `${{ }}` expression in either workflow compares against a literal shard
    (`core/4`, `3/4`): the count lives in the scripts, so a timeout or cache
    choice must use startsWith(matrix.shard, 'core/');
  * ci.yml's coverage merge names a coverage-K.out profile by hand instead of
    taking the list from `go_shard_matrix.py --coverage-profiles`;
  * the nightly fixture step loses ci.yml's step limit or memory sampler;
  * ci.yml gets a `schedule:` (auto-revert.yml watches its result on main);
  * ci.yml's check names for the two shard jobs change (the merge-queue ruleset
    and the autopilot gate match them by name).

Stdlib only: the workflows are read as text, like test_ci_classifier.py.
"""

from __future__ import annotations

import os
import re
import subprocess
import sys
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts" / "ci"))

import fixture_test_packages as ftp  # noqa: E402
import go_shard_matrix as gsm  # noqa: E402
import require_all_success as ras  # noqa: E402
import short_test_shards as sts  # noqa: E402

CI_YML = ROOT / ".github/workflows/ci.yml"
NIGHTLY_YML = ROOT / ".github/workflows/nightly.yml"

# (ci.yml job, nightly.yml job, output of the matrix script both read).
PAIRS = (
    ("go-test-short-shards", "go-short-shards", "short"),
    ("fixture-tests", "go-fixture-shards", "fixture"),
)


def jobs(path: Path) -> dict[str, str]:
    """Job id -> its text block (two-space-indented keys under `jobs:`)."""
    text = path.read_text()
    body = text.split("\njobs:\n", 1)[1]
    out: dict[str, str] = {}
    cur = None
    for line in body.split("\n"):
        m = re.match(r"^  ([A-Za-z0-9_-]+):\s*(#.*)?$", line)
        if m:
            cur = m.group(1)
            out[cur] = ""
        elif cur is not None:
            out[cur] += line + "\n"
    return out


def shard_matrix_jobs(path: Path) -> set[str]:
    return {j for j, block in jobs(path).items() if re.search(r"^        shard:", block, re.M)}


def matrix_expr(block: str) -> str:
    m = re.search(r"^        shard: (.*)$", block, re.M)
    assert m, "job has no shard matrix"
    return m.group(1).strip()


def make_line(block: str, target: str) -> str:
    lines = [
        ln.strip()
        for ln in block.split("\n")
        if re.search(rf"\bmake {target}\b", ln) and not ln.lstrip().startswith("#")
    ]
    assert len(lines) == 1, (target, lines)
    return re.sub(r"^run:\s*", "", lines[0])


def attr(block: str, key: str) -> str:
    m = re.search(rf"^    {key}: (.*)$", block, re.M)
    assert m, key
    return m.group(1).strip()


def restore_inputs(block: str) -> dict[str, str]:
    m = re.search(
        r"uses: \./\.github/actions/go-build-cache/restore\n        with:\n((?:          .*\n)+)",
        block,
    )
    assert m, "no go-build-cache restore step"
    return {
        k.strip(): v.strip()
        for k, _, v in (ln.partition(":") for ln in m.group(1).strip("\n").split("\n"))
    }


# A quoted literal that names a shard: `core/4`, `3/4`. Counts belong to the
# scripts, so no expression may spell one.
SHARD_LITERAL = re.compile(r"""['"](?:core|\d+)/\d+['"]""")


def expression_shard_literals(text: str) -> list[tuple[int, str]]:
    """(line, literal) for each shard literal inside a `${{ }}` expression.

    Comment lines are dropped first (their text may quote an expression), and
    the line number is the expression's first line.
    """
    kept = "\n".join("" if ln.lstrip().startswith("#") else ln for ln in text.split("\n"))
    out = []
    for m in re.finditer(r"\$\{\{(.*?)\}\}", kept, re.S):
        line = kept.count("\n", 0, m.start()) + 1
        out.extend((line, lit) for lit in SHARD_LITERAL.findall(m.group(1)))
    return out


def step_block(block: str, name_prefix: str) -> str:
    """The text of the step whose `- name:` starts with name_prefix (8-space steps)."""
    parts = re.split(r"(?m)^      - name: ", block)
    hits = [p for p in parts if p.startswith(name_prefix)]
    assert len(hits) == 1, (name_prefix, len(hits))
    return hits[0]


class MatrixScriptTest(unittest.TestCase):
    def test_short_is_every_root_shard_then_the_core_shard(self) -> None:
        n, c = sts.SHORT_SHARDS, sts.CORE_SHARDS
        self.assertEqual(
            gsm.short_shards(),
            [f"{k}/{n}" for k in range(1, n + 1)] + [f"core/{k}/{c}" for k in range(1, c + 1)],
        )

    def test_fixture_matches_the_script_constant(self) -> None:
        n = ftp.SHARDS
        self.assertEqual(gsm.fixture_shards(), [f"{k}/{n}" for k in range(1, n + 1)])

    def test_every_value_is_one_the_runners_accept(self) -> None:
        for spec in gsm.short_shards():
            self.assertEqual(sts._parse_shard(spec)[1], sts.SHORT_SHARDS)
        for spec in gsm.fixture_shards():
            k, n = spec.split("/")
            self.assertEqual(n, str(ftp.SHARDS))
            self.assertIn(int(k), range(1, ftp.SHARDS + 1))
            self.assertEqual(k, str(int(k)))

    def test_coverage_profiles_are_one_per_root_shard_and_none_for_core(self) -> None:
        n = sts.SHORT_SHARDS
        self.assertEqual(
            gsm.coverage_profiles("d"), [f"d/coverage-{k}.out" for k in range(1, n + 1)]
        )

    def test_woodpecker_fixtures_pr_matrix_matches_the_script(self) -> None:
        text = (ROOT / ".woodpecker" / "fixtures-pr.yaml").read_text(encoding="utf-8")
        listed = re.findall(r"^\s+- (\d+/\d+)\s*$", text, re.M)
        self.assertEqual(listed, gsm.fixture_shards())
        self.assertRegex(text, r"(?m)^labels:\n  platform: darwin/arm64$")

    def test_race_nightly_runs_every_shard_and_its_watcher_expects_them(self) -> None:
        text = (ROOT / ".woodpecker" / "race-nightly.yaml").read_text(encoding="utf-8")
        args = re.findall(r"^\s+MAKE_ARGS: (.+)$", text, re.M)
        self.assertEqual(
            [m for a in args for m in re.findall(r" SHARD=(\S+)", a)], gsm.short_shards()
        )
        self.assertEqual(
            [m for a in args for m in re.findall(r" FIXTURE_SHARD=(\S+)", a)],
            gsm.fixture_shards(),
        )
        self.assertEqual(len(args), len(gsm.short_shards()) + len(gsm.fixture_shards()))
        watch = (ROOT / ".github" / "workflows" / "race-nightly-watch.yml").read_text(
            encoding="utf-8"
        )
        self.assertEqual(re.findall(r"^\s+EXPECTED: '(\d+)'$", watch, re.M), [str(len(args))])

    def test_core_coverage_profiles_are_one_per_core_shard(self) -> None:
        self.assertEqual(
            gsm.core_coverage_profiles("d"),
            [f"d/coverage-core-{k}.out" for k in range(1, sts.CORE_SHARDS + 1)],
        )

    def test_cli_prints_the_coverage_profiles(self) -> None:
        r = subprocess.run(
            [
                sys.executable,
                str(ROOT / "scripts/ci/go_shard_matrix.py"),
                "--coverage-profiles",
                "shard-coverage",
            ],
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(r.stdout.split(), gsm.coverage_profiles("shard-coverage"))

    def test_cli_appends_both_outputs_to_the_github_output_file(self) -> None:
        import tempfile

        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "out")
            Path(out).write_text("race=true\n")
            r = subprocess.run(
                [
                    sys.executable,
                    str(ROOT / "scripts/ci/go_shard_matrix.py"),
                    "--github-output",
                    out,
                ],
                capture_output=True,
                text=True,
                check=True,
            )
            lines = Path(out).read_text().splitlines()
        self.assertEqual(lines[0], "race=true")
        self.assertEqual(lines[1:], [f"{k}={v}" for k, v in gsm.render().items()])
        self.assertIn("short=", r.stdout)


class OneDefinitionTest(unittest.TestCase):
    def test_neither_workflow_writes_a_shard_list_out(self) -> None:
        for path in (CI_YML, NIGHTLY_YML):
            for n, line in enumerate(path.read_text().split("\n"), 1):
                if re.match(r"^\s*shard:\s*\[", line):
                    self.fail(
                        f"{path.name}:{n}: literal shard list; read go_shard_matrix.py's output"
                    )

    def test_no_expression_spells_a_literal_shard(self) -> None:
        for path in (CI_YML, NIGHTLY_YML):
            self.assertEqual(
                expression_shard_literals(path.read_text()),
                [],
                f"{path.name}: a ${{{{ }}}} expression names a shard; use "
                "startsWith(matrix.shard, 'core/') so the count stays in the scripts",
            )

    def test_the_literal_shard_check_catches_what_it_should(self) -> None:
        bad = "timeout-minutes: ${{ matrix.shard == 'core/4' && 56 || 43 }}\n"
        self.assertEqual(expression_shard_literals(bad), [(1, "'core/4'")])
        multi = "x: ${{ a &&\n  matrix.shard == '3/4' }}\n"
        self.assertEqual(expression_shard_literals(multi), [(1, "'3/4'")])
        for ok in (
            "timeout-minutes: ${{ startsWith(matrix.shard, 'core/') && 56 || 43 }}\n",
            "# was ${{ matrix.shard == 'core/4' }}\n",
            "run: make test-short-shard SHARD=core/4\n",
        ):
            self.assertEqual(expression_shard_literals(ok), [], ok)

    def test_the_coverage_merge_takes_its_profiles_from_the_matrix_script(self) -> None:
        step = step_block(jobs(CI_YML)["coverage"], "Merge shard profiles into coverage.out")
        self.assertIn("scripts/ci/go_shard_matrix.py --coverage-profiles shard-coverage", step)
        self.assertNotRegex(step, r"coverage-\d", "a profile is named by hand")
        # The upload side names the artifact the list refers to.
        upload = jobs(CI_YML)["go-test-short-shards"]
        self.assertIn('echo "n=${SHARD%%/*}" >> "$GITHUB_OUTPUT"', upload)
        self.assertIn("name: coverage-${{ steps.shard.outputs.n }}", upload)
        self.assertIn("path: coverage-${{ steps.shard.outputs.n }}.out", upload)

    def test_the_same_jobs_are_sharded_in_both_workflows(self) -> None:
        self.assertEqual(shard_matrix_jobs(CI_YML), {p[0] for p in PAIRS})
        self.assertEqual(shard_matrix_jobs(NIGHTLY_YML), {p[1] for p in PAIRS})

    def test_each_pair_reads_the_same_output_of_the_same_script(self) -> None:
        ci_jobs, ng_jobs = jobs(CI_YML), jobs(NIGHTLY_YML)
        for ci_job, ng_job, out in PAIRS:
            self.assertEqual(
                matrix_expr(ci_jobs[ci_job]),
                f"${{{{ fromJSON(needs.changes.outputs.{out}_shards) }}}}",
            )
            self.assertEqual(
                matrix_expr(ng_jobs[ng_job]),
                f"${{{{ fromJSON(needs.shard-matrix.outputs.{out}) }}}}",
            )
        for path, job in ((CI_YML, "changes"), (NIGHTLY_YML, "shard-matrix")):
            block = jobs(path)[job]
            self.assertIn(
                'run: python3 scripts/ci/go_shard_matrix.py --github-output "$GITHUB_OUTPUT"', block
            )
            for _, _, out in PAIRS:
                self.assertRegex(block, rf"{out}\S*: \$\{{\{{ steps\.shards\.outputs\.{out} \}}\}}")

    def test_the_nightly_runs_the_same_make_commands_cap_and_race(self) -> None:
        ci_jobs, ng_jobs = jobs(CI_YML), jobs(NIGHTLY_YML)
        for (ci_job, ng_job, _), target in zip(PAIRS, ("test-short-shard", "test-fixtures")):
            self.assertEqual(make_line(ci_jobs[ci_job], target), make_line(ng_jobs[ng_job], target))
            self.assertEqual(
                attr(ci_jobs[ci_job], "timeout-minutes"), attr(ng_jobs[ng_job], "timeout-minutes")
            )
        # The fixture shards' concurrency cap is part of the job limit's premise.
        self.assertEqual(
            re.findall(r"FIXTURE_JOBS: '(\d+)'", ci_jobs["fixture-tests"]),
            re.findall(r"FIXTURE_JOBS: '(\d+)'", ng_jobs["go-fixture-shards"]),
        )
        self.assertRegex(ng_jobs["go-short-shards"], r"SHARD_RACE: -race\n")
        # ci.yml's race expression must still yield -race on a normal run.
        self.assertIn("&& '-race' || ''", ci_jobs["go-test-short-shards"])

    def test_the_nightly_short_step_has_ci_step_limit_outside_the_merge_queue(self) -> None:
        # ci.yml's short-shard step limit is `merge_group && (queue limit) ||
        # (normal limit)`; the nightly never runs in the merge queue, so its step
        # must carry exactly ci.yml's normal branch. A step without a limit would
        # let a stuck whole-package call run to the job's cap without a dump.
        step_limit = re.compile(r"^        timeout-minutes: (.*)$", re.M)
        ci_step = step_limit.findall(jobs(CI_YML)["go-test-short-shards"])
        ng_step = step_limit.findall(jobs(NIGHTLY_YML)["go-short-shards"])
        self.assertEqual(len(ci_step), 1, ci_step)
        self.assertEqual(len(ng_step), 1, ng_step)
        m = re.fullmatch(
            r"\$\{\{ github\.event_name == 'merge_group' && \((.*)\) \|\| \((.*)\) \}\}", ci_step[0]
        )
        self.assertIsNotNone(m, ci_step[0])
        self.assertEqual(ng_step[0], "${{ " + m.group(2) + " }}")

    def test_the_nightly_fixture_step_has_ci_step_limit_and_memory_sampler(self) -> None:
        name = "Run fixture tests without -short"
        ci_step = step_block(jobs(CI_YML)["fixture-tests"], name)
        ng_step = step_block(jobs(NIGHTLY_YML)["go-fixture-shards"], name)
        # ci.yml: `merge_group && (queue limit) || (normal limit)`; the nightly
        # never runs in the merge queue, so it carries the normal one.
        ci_limit = re.search(r"(?m)^        timeout-minutes: (.*)$", ci_step)
        ng_limit = re.search(r"(?m)^        timeout-minutes: (.*)$", ng_step)
        self.assertIsNotNone(ci_limit)
        self.assertIsNotNone(ng_limit, "nightly fixture step has no step limit")
        m = re.fullmatch(
            r"\$\{\{ github\.event_name == 'merge_group' && \d+ \|\| (\d+) \}\}", ci_limit.group(1)
        )
        self.assertIsNotNone(m, ci_limit.group(1))
        self.assertEqual(ng_limit.group(1), m.group(1))
        # And it stays inside the job's limit, with room for what follows.
        job_limit = int(attr(jobs(NIGHTLY_YML)["go-fixture-shards"], "timeout-minutes"))
        self.assertLess(int(ng_limit.group(1)), job_limit)
        # The sampler is the same text, from its loop to the make line.
        sampler = re.compile(r"( while sleep 30; do\n.*?make test-fixtures[^\n]*)", re.S)
        ci_s, ng_s = sampler.search(ci_step), sampler.search(ng_step)
        self.assertIsNotNone(ci_s)
        self.assertIsNotNone(ng_s, "nightly fixture step has no fixture-mem sampler")
        self.assertIn("fixture-mem:", ng_s.group(1))
        self.assertEqual(ng_s.group(1), ci_s.group(1))

    def test_the_nightly_restores_the_flavours_ci_saves_and_never_saves(self) -> None:
        ci_jobs, ng_jobs = jobs(CI_YML), jobs(NIGHTLY_YML)
        short, fixture = (
            restore_inputs(ng_jobs["go-short-shards"]),
            restore_inputs(ng_jobs["go-fixture-shards"]),
        )
        self.assertEqual((short["save"], fixture["save"]), ("never", "never"))
        self.assertEqual(fixture["flavour"], "race-fixture")
        self.assertIn("race-fixture", restore_inputs(ci_jobs["fixture-tests"])["flavour"])
        ci_short = restore_inputs(ci_jobs["go-test-short-shards"])
        for flavour in ("race-short", "race-short-core"):
            self.assertIn(f"'{flavour}'", short["flavour"])
            self.assertIn(f"'{flavour}'", ci_short["flavour"])
        # The core leg is picked by prefix, so a different count cannot flip it.
        self.assertIn("startsWith(matrix.shard, 'core/')", short["flavour"])
        self.assertIn("startsWith(matrix.shard, 'core/')", ci_short["flavour"])

    def test_ci_has_no_schedule_and_the_nightly_does(self) -> None:
        on_ci = CI_YML.read_text().split("\njobs:\n", 1)[0]
        self.assertNotRegex(
            on_ci,
            r"(?m)^\s*schedule:",
            "auto-revert.yml watches ci.yml; the schedule lives in nightly.yml",
        )
        self.assertRegex(NIGHTLY_YML.read_text(), r"(?m)^  schedule:")

    def test_the_nightly_carries_no_event_branches_it_cannot_reach(self) -> None:
        # Only schedule and workflow_dispatch start it, so the merge-queue and
        # pull-request base lookups copied from ci.yml's tasklint step are dead.
        text = NIGHTLY_YML.read_text()
        on = text.split("\njobs:\n", 1)[0]
        self.assertNotRegex(on, r"(?m)^  (merge_group|pull_request)")
        code = "\n".join(ln for ln in text.split("\n") if not ln.lstrip().startswith("#"))
        for dead in ("merge_group", "= pull_request"):
            self.assertNotIn(dead, code)

    def test_the_reusable_ci_call_does_not_run_its_own_go_tests(self) -> None:
        self.assertRegex(jobs(NIGHTLY_YML)["full-ci"], r"(?m)^      skip-tests: true$")


class CheckNamesTest(unittest.TestCase):
    def test_ci_shard_check_names_are_unchanged(self) -> None:
        ci_jobs = jobs(CI_YML)
        self.assertEqual(
            attr(ci_jobs["go-test-short-shards"], "name"),
            "Go Tests (short, race) shard ${{ matrix.shard }}",
        )
        self.assertEqual(
            attr(ci_jobs["fixture-tests"], "name"),
            "Fixture Tests (no -short, race) ${{ matrix.shard }}",
        )


class SummaryTest(unittest.TestCase):
    def setUp(self) -> None:
        self.block = jobs(NIGHTLY_YML)["nightly-go-summary"]
        self.shard_jobs = {p[1] for p in PAIRS}

    def test_needs_the_matrix_job_and_every_shard_job(self) -> None:
        m = re.search(r"^    needs: \[(.*)\]$", self.block, re.M)
        self.assertIsNotNone(m)
        needs = {x.strip() for x in m.group(1).split(",")}
        self.assertEqual(needs, {"shard-matrix"} | self.shard_jobs)
        # Any nightly job that reads the shard matrix is a shard job.
        readers = {j for j, b in jobs(NIGHTLY_YML).items() if "needs.shard-matrix.outputs" in b}
        self.assertTrue(readers <= needs, readers - needs)

    def test_runs_even_when_a_shard_failed(self) -> None:
        self.assertEqual(attr(self.block, "if"), "${{ always() }}")

    def test_passes_every_needed_result_to_the_checker(self) -> None:
        self.assertIn("python3 scripts/ci/require_all_success.py", self.block)
        for job in {"shard-matrix"} | self.shard_jobs:
            self.assertIn(f'"{job}=$', self.block)
            self.assertIn(f"needs.{job}.result", self.block)


class RequireAllSuccessTest(unittest.TestCase):
    def test_success_passes(self) -> None:
        self.assertEqual(ras.check(["a=success", "b=success"]), [])

    def test_failure_skipped_and_cancelled_each_fail(self) -> None:
        for result in ("failure", "skipped", "cancelled"):
            with self.subTest(result=result):
                self.assertEqual(ras.check(["a=success", f"b={result}"]), [f"b: {result}"])

    def test_an_empty_or_unknown_result_fails(self) -> None:
        self.assertEqual(ras.check(["a="]), ["a: no result"])
        self.assertEqual(ras.check(["a=succeeded"]), ["a: succeeded"])

    def test_nothing_to_check_and_malformed_input_fail(self) -> None:
        self.assertTrue(ras.check([]))
        self.assertTrue(ras.check(["nosep"]))

    def test_exit_code(self) -> None:
        self.assertEqual(ras.main(["a=success"]), 0)
        self.assertEqual(ras.main(["a=skipped"]), 1)
        self.assertEqual(ras.main(["a=cancelled"]), 1)


if __name__ == "__main__":
    unittest.main()
