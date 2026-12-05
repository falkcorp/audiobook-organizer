#!/usr/bin/env python3
# file: scripts/test_added_at_backfill.py
# version: 1.0.0
# guid: 7d3b1e92-5a40-4c68-9f17-e2a8b6d04c35
# last-edited: 2026-12-03
"""Unit tests for scripts/added_at_backfill.py row selection (stdlib unittest)."""

import importlib.util
import sys
import unittest
from pathlib import Path
from unittest import mock

_spec = importlib.util.spec_from_file_location(
    "added_at_backfill_unit", Path(__file__).with_name("added_at_backfill.py")
)
ab = importlib.util.module_from_spec(_spec)
sys.modules["added_at_backfill_unit"] = ab
_spec.loader.exec_module(ab)


def make_rows(n: int, group_every: int) -> list[dict]:
    """n applicable rows; every group_every-th one is a group_fallback row."""
    rows = []
    for i in range(n):
        flagged = i % group_every == 0
        rows.append(
            {
                "row_id": f"row-{i:03d}",
                "title": f"Batman Year {i}",
                "flags": ["group_fallback"] if flagged else [],
            }
        )
    return rows


def pager(rows: list[dict]):
    """A fetch(offset, limit) over rows, like the rows endpoint."""

    def fetch(offset: int, limit: int) -> dict:
        return {"rows": rows[offset : offset + limit], "total": len(rows)}

    return fetch


def is_group(row: dict) -> bool:
    return "group_fallback" in row["flags"]


class SelectRowsTest(unittest.TestCase):
    def test_sample_never_includes_group_fallback_by_default(self):
        rows = make_rows(90, 2)  # half of them, and the very first row, are fallback rows
        got, skipped = ab.select_rows(pager(rows), False, ab.SAMPLE)
        self.assertEqual(len(got), ab.SAMPLE, "the sample still fills past dropped rows")
        self.assertFalse(any(is_group(r) for r in got))
        self.assertGreater(skipped, 0)

    def test_sample_fills_across_page_boundaries(self):
        rows = make_rows(40, 3)
        with mock.patch.object(ab, "PAGE", 4):
            got, _ = ab.select_rows(pager(rows), False, ab.SAMPLE)
        self.assertEqual(len(got), ab.SAMPLE)
        self.assertFalse(any(is_group(r) for r in got))

    def test_sample_is_a_prefix_of_what_apply_rest_selects(self):
        rows = make_rows(70, 4)
        sample, _ = ab.select_rows(pager(rows), False, ab.SAMPLE)
        rest, skipped = ab.select_rows(pager(rows), False)
        self.assertEqual([r["row_id"] for r in sample], [r["row_id"] for r in rest][: ab.SAMPLE])
        self.assertEqual(skipped, sum(1 for r in rows if is_group(r)))

    def test_include_flag_keeps_group_fallback_rows(self):
        rows = make_rows(30, 2)
        got, skipped = ab.select_rows(pager(rows), True)
        self.assertEqual(len(got), 30)
        self.assertEqual(skipped, 0)

    def test_short_plan_returns_what_there_is(self):
        rows = make_rows(5, 2)
        got, _ = ab.select_rows(pager(rows), False, ab.SAMPLE)
        self.assertEqual([r["row_id"] for r in got], ["row-001", "row-003"])


class ApplySampleTest(unittest.TestCase):
    def run_sample(self, rows: list[dict], include_group: bool) -> list[str]:
        applied: list[str] = []
        fake_page = mock.patch.object(ab, "rows_page", lambda api, op, off, n: pager(rows)(off, n))
        fake_apply = mock.patch.object(ab, "apply_rows", lambda api, op, ids: applied.extend(ids))
        with fake_page, fake_apply:
            ab.cmd_apply_sample(object(), "plan-1", include_group)
        return applied

    def test_apply_sample_writes_no_group_fallback_row_by_default(self):
        rows = make_rows(60, 2)
        ids = self.run_sample(rows, False)
        flagged = {r["row_id"] for r in rows if is_group(r)}
        self.assertEqual(len(ids), ab.SAMPLE)
        self.assertFalse(flagged & set(ids))

    def test_apply_sample_with_flag_may_include_them(self):
        rows = make_rows(60, 2)
        ids = self.run_sample(rows, True)
        self.assertEqual(ids, [r["row_id"] for r in rows][: ab.SAMPLE])
        self.assertIn("row-000", ids)

    def test_apply_sample_of_only_group_rows_refuses(self):
        rows = make_rows(6, 1)
        with self.assertRaises(SystemExit):
            self.run_sample(rows, False)


if __name__ == "__main__":
    unittest.main()
