# file: scripts/tests/test_gen_r2_shaped_store.py
# version: 0.2.1
# guid: b3e60d92-7a4f-4c18-8d25-9f1c0e7a3b64
# last-edited: 2026-12-07
"""Tests for the R2-shaped scale gate: the driver, the job's script and its triggers.

Covers scripts/r2corpus/gen_r2_shaped_store.py (the fixture check, the skipped-family
summary, the refusal of a non-empty --out), scripts/ci/run_production_shaped_store_r2.sh
(the order of its steps, the PASS lines it requires, that nothing it runs is
loosened) and the `production-shaped-store-r2` job in extraction-gates.yml and
nightly.yml (bounded, gated, uploads its artifact, required by the terminal job,
and triggered by the classifier the R0 job's test pins). The Go side runs in
internal/books (TestShapedR2Generator_Cell and friends); this file checks that the
script names tests that exist.

Run: python3 -m pytest scripts/tests/test_gen_r2_shaped_store.py -q
"""

from __future__ import annotations

import contextlib
import importlib.util
import io
import json
import pathlib
import re
import shutil
import sys
import tempfile
import unittest

REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "r2corpus" / "gen_r2_shaped_store.py"
JOB_SCRIPT = REPO_ROOT / "scripts" / "ci" / "run_production_shaped_store_r2.sh"
BOOKS = REPO_ROOT / "internal" / "books"
WORKFLOWS = REPO_ROOT / ".github" / "workflows"
JOB = "production-shaped-store-r2"


def load_generator():
    name = "gen_r2_shaped_store"
    if name in sys.modules:
        return sys.modules[name]
    spec = importlib.util.spec_from_file_location(name, SCRIPT)
    mod = importlib.util.module_from_spec(spec)
    sys.modules[name] = mod  # before exec_module: dataclasses look the module up
    spec.loader.exec_module(mod)
    return mod


gen = load_generator()


class FixtureCheck(unittest.TestCase):
    """The driver grows a store only from the fixture r2store.json describes."""

    def setUp(self):
        self.tmp = pathlib.Path(tempfile.mkdtemp(prefix="gen-r2-shaped-test-"))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)
        self.fixture = self.tmp / "r2store"
        shutil.copytree(gen.FIXTURE_DIR, self.fixture)
        self.manifest = json.loads(gen.FIXTURE_MANIFEST.read_text(encoding="utf-8"))

    def test_the_committed_fixture_matches_its_manifest(self):
        self.assertEqual(gen.check_fixture(gen.FIXTURE_DIR, self.manifest), [])

    def test_a_missing_file(self):
        victim = next((self.fixture / "db" / "audiobooks.pebble").glob("*.sst"))
        victim.unlink()
        problems = gen.check_fixture(self.fixture, self.manifest)
        self.assertIn(
            f"db/audiobooks.pebble/{victim.name}: in the manifest but not on disk", problems
        )

    def test_a_changed_file(self):
        victim = self.fixture / "state" / ".encryption_key"
        data = bytearray(victim.read_bytes())
        data[0] ^= 1
        victim.write_bytes(bytes(data))
        self.assertIn(
            "state/.encryption_key: sha256 differs from the manifest",
            gen.check_fixture(self.fixture, self.manifest),
        )

    def test_an_extra_file(self):
        (self.fixture / "db" / "stray.txt").write_text("x", encoding="utf-8")
        self.assertIn(
            "db/stray.txt: on disk but not in the manifest",
            gen.check_fixture(self.fixture, self.manifest),
        )

    def test_main_refuses_a_bad_fixture_before_writing_anything(self):
        (self.fixture / "db" / "stray.txt").write_text("x", encoding="utf-8")
        out = self.tmp / "out"
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            rc = gen.main(["--out", str(out), "--fixture", str(self.fixture)])
        self.assertEqual(rc, 1)
        self.assertIn("db/stray.txt: on disk but not in the manifest", err.getvalue())
        self.assertFalse(out.exists() and any(out.iterdir()), "wrote a store from a bad fixture")

    def test_main_refuses_a_non_empty_out(self):
        out = self.tmp / "out"
        out.mkdir()
        (out / "keep").write_text("x", encoding="utf-8")
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            rc = gen.main(["--out", str(out), "--fixture", str(self.fixture)])
        self.assertEqual(rc, 1)
        self.assertIn("is not empty", err.getvalue())


class SkippedSummary(unittest.TestCase):
    """The report says what the shaped store lacks of production, in counts."""

    def test_counts_and_share_of_p1_bytes(self):
        report = {
            "families": [
                {
                    "prefix": "a:",
                    "disposition": "grow",
                    "p1_keys": 10,
                    "p1_raw_key_bytes": 100,
                    "p1_raw_value_bytes": 700,
                    "keys": 10,
                    "reason": "",
                },
                {
                    "prefix": "b:",
                    "disposition": "absent",
                    "p1_keys": 4,
                    "p1_raw_key_bytes": 40,
                    "p1_raw_value_bytes": 60,
                    "keys": 0,
                    "reason": "no R2 writer",
                },
            ]
        }
        got = gen.skipped_summary(report)
        self.assertEqual(len(got), 1)
        self.assertEqual(got[0]["prefix"], "b:")
        self.assertEqual(got[0]["p1_keys"], 4)
        self.assertEqual(got[0]["keys_in_store"], 0)
        self.assertAlmostEqual(got[0]["p1_byte_share"], 100 / 900, places=6)
        self.assertEqual(got[0]["reason"], "no R2 writer")

    def test_a_report_with_no_skipped_family(self):
        report = {
            "families": [
                {
                    "prefix": "a:",
                    "disposition": "grow",
                    "p1_keys": 1,
                    "p1_raw_key_bytes": 1,
                    "p1_raw_value_bytes": 1,
                    "keys": 1,
                    "reason": "",
                }
            ]
        }
        self.assertEqual(gen.skipped_summary(report), [])


class StripLine(unittest.TestCase):
    """The summary says what the gap-fill strip did, and a strip that did not run
    in so many words."""

    def test_not_exercised_is_named(self) -> None:
        ident = {
            "upgrade_boot": {
                "gap_fill_strip": {
                    "exercised": False,
                    "result": "not exercised: refused",
                    "fixture_lacks": "a checkpoint",
                }
            }
        }
        line = gen.strip_line(ident)
        self.assertIn("strip not exercised", line)
        self.assertIn("a checkpoint", line)

    def test_a_run_is_reported(self) -> None:
        ident = {
            "upgrade_boot": {
                "gap_fill_strip": {"exercised": True, "result": "ran: config.yaml stripped"}
            }
        }
        self.assertEqual(gen.strip_line(ident), "gap-fill strip: ran: config.yaml stripped")

    def test_a_missing_record_is_refused(self) -> None:
        for ident in ({}, {"upgrade_boot": {}}, {"upgrade_boot": {"gap_fill_strip": None}}):
            with self.assertRaises(gen.GenerateError):
                gen.strip_line(ident)


class RecordInvalidJSON(unittest.TestCase):
    @staticmethod
    def scan(entry, run):
        return {
            "families": [{"prefix": "act:change:", "keys": 9, "invalid_json": entry}],
            "tasks": [{"prefix": "c/tasks/run", "keys": 9, "invalid_json": run}],
        }

    def test_a_torn_row_the_fixture_holds_is_no_problem(self):
        rep = {}
        self.assertEqual(gen.record_invalid_json(rep, self.scan(0, 1), self.scan(0, 1)), [])
        self.assertEqual(
            rep["invalid_json"],
            {
                "fixture": 1,
                "store": 1,
                "families": [{"prefix": "c/tasks/run", "fixture": 1, "store": 1}],
            },
        )

    def test_a_cloned_torn_row_is_a_problem(self):
        rep = {}
        problems = gen.record_invalid_json(rep, self.scan(0, 1), self.scan(1, 5))
        self.assertEqual(
            problems,
            [
                "act:change: holds 1 torn values, the fixture 0",
                "c/tasks/run holds 5 torn values, the fixture 1",
            ],
        )
        self.assertEqual((rep["invalid_json"]["fixture"], rep["invalid_json"]["store"]), (1, 6))

    def test_the_driver_scans_the_fixture_before_the_row_writer(self):
        src = (REPO_ROOT / "scripts" / "r2corpus" / "gen_r2_shaped_store.py").read_text(
            encoding="utf-8"
        )
        # ruff format may wrap an argv list, so compare on collapsed whitespace.
        body = " ".join(src[src.index("def generate(") :].split())
        self.assertLess(body.index("fixture_scan.json"), body.index('"-mode", "generate"'))
        self.assertIn("record_invalid_json(report, fixture_scan, store_scan)", body)


class FoldStageCounts(unittest.TestCase):
    def report(self):
        return {
            "families": [
                {"prefix": "act:debug:", "keys": 23, "target_keys": 23, "deviation": 0},
                {"prefix": "opv2:op:", "keys": 0, "target_keys": 5, "deviation": 5},
            ],
            "tasks_stage": {
                "families": [
                    {
                        "family": "c/tasks/run",
                        "p1": ["opv2:op:"],
                        "target_keys": 5,
                        "keys": 5,
                        "deviation": 0,
                    },
                    {"family": "c/tasks/ckpt", "keys": 7},
                ]
            },
        }

    def scan(self, debug, runs, ckpts=7, op=0):
        return {
            "families": [
                {"prefix": "act:debug:", "keys": debug},
                {"prefix": "opv2:op:", "keys": op},
            ],
            "tasks": [
                {"prefix": "c/tasks/run", "keys": runs},
                {"prefix": "c/tasks/ckpt", "keys": ckpts},
            ],
        }

    def test_a_stage_that_adds_an_activity_entry_is_folded_in(self):
        rep = self.report()
        self.assertEqual(gen.fold_stage_counts(rep, self.scan(24, 5)), [])
        self.assertEqual(rep["families"][0]["keys"], 24)
        self.assertEqual(rep["families"][0]["keys_generated"], 23)
        self.assertEqual(rep["families"][0]["stage_added_keys"], 1)
        self.assertEqual(rep["families"][1]["stage_added_keys"], 0)

    def test_the_deviation_is_recomputed_after_the_stage(self):
        rep = self.report()
        self.assertEqual(gen.fold_stage_counts(rep, self.scan(24, 5)), [])
        self.assertEqual(
            rep["families"][0]["deviation"], -1, "one over the target after the stage's entry"
        )
        self.assertEqual(
            rep["families"][1]["deviation"], 5, "a family core holds: its whole target"
        )

    def test_a_stage_that_loses_keys_is_a_problem(self):
        self.assertEqual(len(gen.fold_stage_counts(self.report(), self.scan(22, 5))), 1)

    def test_a_stage_that_adds_a_run_is_a_problem(self):
        problems = gen.fold_stage_counts(self.report(), self.scan(23, 6))
        self.assertEqual(len(problems), 1)
        self.assertIn("c/tasks/run", problems[0])

    def test_a_stage_that_writes_a_raw_operation_row_is_a_problem(self):
        problems = gen.fold_stage_counts(self.report(), self.scan(23, 5, op=1))
        self.assertEqual(len(problems), 1)
        self.assertIn("opv2:op:", problems[0])

    def test_a_stage_that_loses_a_run_record_is_a_problem(self):
        problems = gen.fold_stage_counts(self.report(), self.scan(23, 5, ckpts=6))
        self.assertEqual(problems, ["c/tasks/ckpt lost 1 keys in the identity stage"])

    def test_the_tasks_counts_are_folded_in(self):
        rep = self.report()
        self.assertEqual(gen.fold_stage_counts(rep, self.scan(23, 5)), [])
        run = rep["tasks_stage"]["families"][0]
        self.assertEqual(
            (run["keys"], run["keys_generated"], run["stage_added_keys"], run["deviation"]),
            (5, 5, 0, 0),
        )
        self.assertNotIn(
            "deviation", rep["tasks_stage"]["families"][1], "an unplanned family has no deviation"
        )

    def test_a_stage_that_adds_many_activity_entries_is_a_problem(self):
        self.assertEqual(len(gen.fold_stage_counts(self.report(), self.scan(23 + 101, 5))), 1)


class JobScript(unittest.TestCase):
    """The script runs the cell, the generator, the boot and the invariants, in that
    order, and nothing it runs is loosened."""

    @classmethod
    def setUpClass(cls):
        text = JOB_SCRIPT.read_text(encoding="utf-8")
        # The header comment names every step and test; the checks below are about
        # what the script runs, so they read its code lines.
        cls.script = "".join(
            ln + "\n" for ln in text.splitlines() if not ln.lstrip().startswith("#")
        )
        cls.go = "".join(
            p.read_text(encoding="utf-8")
            for p in sorted(BOOKS.glob("*_test.go"))
            + sorted((REPO_ROOT / "scripts" / "r2corpus" / "shapedr2").glob("*_test.go"))
        )

    def test_step_order(self):
        s = self.script
        order = [
            "TestPad_OnlyTheNamedFieldGrows",
            "TestShapedR2Generator_Cell",
            "gen_r2_shaped_store.py",
            "TestProductionShapedStoreR2_BootTime",
            "TestShapedR2Store_ScaleInvariants",
        ]
        idx = [s.index(o) for o in order]
        self.assertEqual(idx, sorted(idx), "the steps are out of order")

    def test_ci_runs_at_scale_one(self):
        self.assertNotIn("--scale", self.script)

    def test_the_job_never_skips_the_final_compaction(self):
        # --no-settle reproduces the stop-time finding; the job measures a settled store.
        self.assertNotIn("no-settle", self.script)
        self.assertNotIn("settle=false", self.script)

    def test_the_generator_is_not_the_r0_one(self):
        self.assertNotIn("gen_production_shaped.py", self.script)
        self.assertNotIn("R2_SHAPED_STORE", self.script.replace("R2STORE_SHAPED_STORE", ""))

    def test_env_names_and_artifacts(self):
        for env in ("R2STORE_SHAPED_STORE", "R2STORE_SHAPED_OUT", "R2STORE_SHAPED_GENERATOR_CELL"):
            self.assertIn(env, self.script)
        self.assertIn('test -s "${R2STORE_SHAPED_OUT}/boot_time.json"', self.script)
        self.assertIn('test -s "${R2STORE_SHAPED_OUT}/generator_report.json"', self.script)

    def test_every_go_test_must_print_its_pass_line(self):
        self.assertIn("--- PASS: ${name} ", self.script)
        self.assertIn("did not run and pass (skipped, renamed or removed?)", self.script)
        # Nothing hides a failing exit status: no pipe into go test's output, no `|| true`
        # on a go test (the one `|| true` is the display grep).
        self.assertNotRegex(self.script, r"go test[^\n]*[^|]\|[^|]")
        for line in self.script.splitlines():
            if "go test" in line:
                self.assertNotIn("|| true", line)

    def test_every_named_test_exists_in_the_go_sources(self):
        names = set(re.findall(r"\b(Test[A-Z]\w+)(?:/\w+)?", self.script))
        self.assertTrue(names, "the script names no test")
        for name in names:
            self.assertIn(
                f"func {name}(", self.go, f"{name} is named by the script but not defined"
            )

    def test_every_named_subtest_exists_in_the_go_sources(self):
        subs = re.findall(r"\bTestShapedR2Generator_Cell/(\w+)", self.script)
        self.assertGreaterEqual(len(subs), 6)
        for sub in set(subs):
            label = sub.replace("_", " ")
            self.assertIn(
                f't.Run("{label}"',
                self.go,
                f"subtest {sub} is required by the script but not defined",
            )

    def test_the_cell_is_required_to_run_the_mutants(self):
        for sub in (
            "mutant_corrupt_reference_is_caught",
            "mutant_drop_family_is_caught",
            "mutant_drop_api_key_index_is_caught",
            "unpinned_family_without_template_is_refused",
        ):
            self.assertIn(f"TestShapedR2Generator_Cell/{sub}", self.script)


def run_true_patterns(text: str, start_marker: str) -> list[list[str]]:
    """The `a|b|c) run=true ;;` pattern lists after start_marker, one list per case line."""
    body = text[text.index(start_marker) :]
    return [
        ln.strip()[: -len(") run=true ;;")].split("|")
        for ln in body.splitlines()
        if ln.strip().endswith(") run=true ;;") and "|" in ln
    ][:2]


class JobWorkflows(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.gates = (WORKFLOWS / "extraction-gates.yml").read_text(encoding="utf-8")
        cls.nightly = (WORKFLOWS / "nightly.yml").read_text(encoding="utf-8")

    def job(self, text: str, name: str = JOB) -> str:
        start = text.index(f"  {name}:\n")
        nxt = text.find("\n  # ", start)
        return text[start:] if nxt < 0 else text[start:nxt]

    def test_jobs_are_bounded_pinned_and_upload_the_measurement(self):
        for name, text in (("extraction-gates", self.gates), ("nightly", self.nightly)):
            job = self.job(text)
            self.assertIn("timeout-minutes: 30", job, name)
            self.assertIn("scripts/ci/run_production_shaped_store_r2.sh", job, name)
            self.assertIn("R2STORE_SHAPED_OUT", job, name)
            self.assertIn("actions/upload-artifact@", job, name)
            self.assertRegex(job, r"uses: [\w./-]+@[0-9a-f]{40} ", name)
            self.assertNotRegex(job, r"uses: [\w./-]+@v\d", name)

    def test_the_r0_job_is_unchanged(self):
        # The R0 job stays R2's scale gate until R3-02e-1: same script. The PR
        # gate keeps the 30-minute bound; nightly holds the flip's one-time M4
        # migration budget (owner, 2026-12-08).
        for name, text, minutes in (
            ("extraction-gates", self.gates, 30),
            ("nightly", self.nightly, 240),
        ):
            job = self.job(text, "production-shaped-store")
            self.assertIn(f"timeout-minutes: {minutes}", job, name)
            self.assertIn("scripts/ci/run_production_shaped_store.sh", job, name)
            self.assertNotIn("_r2.sh", job, name)

    def test_the_gates_job_is_gated_and_required(self):
        job = self.job(self.gates)
        self.assertIn("needs.changes.outputs.shaped == 'true'", job)
        terminal = self.gates[self.gates.index("  extraction-gates:\n") :]
        self.assertIn(JOB, terminal.split("if:")[0])

    def test_the_classifier_triggers_on_the_jobs_own_files(self):
        _, own = run_true_patterns(self.gates, "name: Classify shaped-store paths")
        for path in (
            "scripts/r2corpus/gen_r2_shaped_store.py",
            "scripts/r2corpus/shapedr2/*",
            "scripts/ci/run_production_shaped_store_r2.sh",
            "scripts/tests/test_gen_r2_shaped_store.py",
            "internal/books/production_shaped_r2_test.go",
            "internal/books/shaped_r2_support_test.go",
            "internal/books/shaped_r2_scale_test.go",
            "internal/books/shaped_r2_identity_test.go",
            "internal/books/r2store_fixture_test.go",
            "internal/books/testdata/r2store/*",
            "internal/books/testdata/r2store.json",
        ):
            self.assertIn(path, own)


if __name__ == "__main__":
    unittest.main()
