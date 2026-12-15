# file: scripts/tests/test_gen_production_shaped.py
# guid: 6f5d38ad-dc4d-42f5-b83c-f79c1e1d4f7c
"""Tests for the production-shaped store's inputs (F2-14): the owner's P1 counts
file, the counts loader the R2-shaped generator (scripts/r2corpus/gen_r2_shaped_store.py)
reads it with, and the shaped-store job's path triggers.

The R0 generator (gen_production_shaped.py and its Go row writer) is gone: the R3
upgrade floor refuses the store it grew. Its successor's own tests are
scripts/tests/test_gen_r2_shaped_store.py.

Run: python3 -m pytest scripts/tests/test_gen_production_shaped.py -q
"""

from __future__ import annotations

import importlib.util
import json
import pathlib
import sys
import tempfile
import unittest

REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "r2corpus" / "gen_r2_shaped_store.py"
CORPUS = REPO_ROOT / "internal" / "books" / "testdata" / "r2corpus"
COUNTS = CORPUS / "p1_counts.json"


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

# OWNER-04's recorded P1 line (2026-11-10, issue #4382): counts and prefix names
# only. p1_counts.json must hold exactly these rows.
P1_LINE = (
    "act:change:=191853/11127474/67098504; act:debug:=28/1596/15388; act:digest:=154/8932/24267453; "
    "act:info:=7/392/2476; act:lvl:=192043/12866892/10370280; act:op:=20314/1645434/1096918; "
    "act:src:=192043/13263229/10370280; act:typ:=192043/13340477/10370280; apikey:=584/19272/269439; "
    "idx:=4839/301695/19836; invite:=1/71/288; oauthid:=1/34/231; opv2:act:=1/35/0; "
    "opv2:def:=277/10122/189736; opv2:done:=23304/1328328/0; opv2:err:=54878/3073168/12493222; "
    "opv2:log:=43745789/2930967930/11934321749; opv2:op:=23305/792370/131302081; opv2:open:=1/36/0; "
    "opv2:row:=141002/9090200/146669252; opv2:rowix:=141002/9372204/3999922; "
    "opv2:state:=791/29267/4687105; opv2:strike:=3622/328917/933467; opv3:ckpt:=503/18108/5949566; "
    "opv3:evt:=39942/2516346/4890275; opv3:ix:def:=23305/1863950/0; opv3:ix:done:=23304/1398240/0; "
    "opv3:ix:state:=23305/1163469/0; opv3:meta:=1/16/5449; opv3:prog:=23305/838980/9118613; "
    "opv3:run:=23305/815675/114846881; role:=4/46/1419; setting:=153/5325/29705; "
    "setting:repairs_last_apply_op:=16/930/2098; setting:repairs_last_completed_plan_op:=1/73/146; "
    "setting:repairs_last_plan_op:=23/1298/2977; u:=4/112/1380"
)


class P1CountsFile(unittest.TestCase):
    """p1_counts.json is the owner's P1 rows verbatim."""

    def test_rows_are_the_recorded_p1_line(self):
        doc = json.loads(COUNTS.read_text(encoding="utf-8"))
        want = []
        for item in P1_LINE.split("; "):
            prefix, nums = item.rsplit("=", 1)
            k, kb, vb = (int(n) for n in nums.split("/"))
            want.append({"prefix": prefix, "keys": k, "raw_key_bytes": kb, "raw_value_bytes": vb})
        self.assertEqual(len(want), 37)
        self.assertEqual(doc["families"], want)

    def test_header_and_provenance(self):
        doc = json.loads(COUNTS.read_text(encoding="utf-8"))
        self.assertEqual(doc["_header"]["file"], "internal/books/testdata/r2corpus/p1_counts.json")
        self.assertEqual(set(doc["_header"]), {"file", "guid"})
        self.assertEqual(doc["source"], "OWNER-04 P1")
        self.assertEqual(doc["recorded"], "2026-11-10")
        # P1 branch A: every key is in a registered family.
        self.assertEqual(doc["unregistered_keys"], 0)
        self.assertEqual(
            set(doc), {"_header", "source", "recorded", "unregistered_keys", "families"}
        )

    def test_load_counts_accepts_the_file_and_rejects_bad_shapes(self):
        self.assertEqual(len(gen.load_counts(COUNTS)), 37)
        with tempfile.TemporaryDirectory() as tmp:
            for name, fams in {
                "empty": [],
                "extra field": [
                    {
                        "prefix": "a:",
                        "keys": 1,
                        "raw_key_bytes": 2,
                        "raw_value_bytes": 3,
                        "value": "x",
                    }
                ],
                "negative": [
                    {"prefix": "a:", "keys": -1, "raw_key_bytes": 2, "raw_value_bytes": 3}
                ],
                "duplicate": [{"prefix": "a:", "keys": 1, "raw_key_bytes": 2, "raw_value_bytes": 3}]
                * 2,
            }.items():
                p = pathlib.Path(tmp) / f"{name}.json"
                p.write_text(json.dumps({"families": fams}), encoding="utf-8")
                with self.assertRaises(gen.GenerateError, msg=name):
                    gen.load_counts(p)


WORKFLOWS = REPO_ROOT / ".github" / "workflows"


def run_true_patterns(text: str, start_marker: str) -> list[list[str]]:
    """The `a|b|c) run=true ;;` pattern lists after start_marker, one list per case line."""
    body = text[text.index(start_marker) :]
    return [
        ln.strip()[: -len(") run=true ;;")].split("|")
        for ln in body.splitlines()
        if ln.strip().endswith(") run=true ;;") and "|" in ln
    ][:2]


class ShapedStoreJobTrigger(unittest.TestCase):
    """The job runs on unit-lifecycle's triggers (09 §9.2.1), not on a second list of its own."""

    @classmethod
    def setUpClass(cls):
        cls.lifecycle = (WORKFLOWS / "unit-lifecycle.yml").read_text(encoding="utf-8")
        cls.gates = (WORKFLOWS / "extraction-gates.yml").read_text(encoding="utf-8")
        cls.nightly = (WORKFLOWS / "nightly.yml").read_text(encoding="utf-8")

    def test_path_triggers_are_unit_lifecycles(self):
        theirs, _ = run_true_patterns(self.lifecycle, "name: Classify changed paths")
        ours, own = run_true_patterns(self.gates, "name: Classify shaped-store paths")
        self.assertGreaterEqual(len(theirs), 8)
        self.assertEqual(
            ours,
            theirs,
            "extraction-gates.yml's shaped-store paths drifted from unit-lifecycle.yml's",
        )
        # What the job adds is its own files only: the workflows that run it,
        # the generators, the corpus and the shared-family golden, and the
        # R2-shaped job's script, test and fixture. (The R0 job and its script
        # are gone: the R3 upgrade floor refuses the store it grew.)
        self.assertIn(".github/workflows/extraction-gates.yml", own)
        self.assertIn(".github/workflows/nightly.yml", own)
        for path in own:
            self.assertTrue(
                path.startswith(
                    (
                        ".github/workflows/",
                        "scripts/r2corpus/",
                        "internal/books/testdata/r2corpus/",
                        "internal/books/testdata/shared_families.golden",
                        # The R2-shaped sibling job (production-shaped-store-r2).
                        "scripts/ci/run_production_shaped_store_r2.sh",
                        "scripts/tests/test_gen_r2_shaped_store.py",
                        "internal/books/production_shaped_r2_test.go",
                        "internal/books/shaped_r2_",
                        "internal/books/r2store_fixture_test.go",
                        "internal/books/testdata/r2store",
                    )
                ),
                f"{path} is not one of the job's own files",
            )
