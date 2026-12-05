# file: scripts/tests/test_deluge_stranded_preview.py
# version: 1.0.0
# guid: 4a2f8c63-1e9d-4b75-8d06-3c7a5e2b9f18
# last-edited: 2026-12-01
"""Tests for scripts/deluge_stranded_preview.py (read-only stranded report)."""

from __future__ import annotations

import unittest
from unittest import mock

from scripts import deluge_stranded_preview as preview


class DiscoverURLTest(unittest.TestCase):
    def test_always_asks_for_stranded_only(self):
        url = preview.discover_url("https://192.0.2.10:8484/", None)
        self.assertEqual(url, "https://192.0.2.10:8484/api/v1/deluge/discover?stranded=true")

    def test_label_is_encoded(self):
        url = preview.discover_url("https://192.0.2.10:8484", "gotham audio")
        self.assertIn("label=gotham+audio", url)
        self.assertIn("stranded=true", url)


class GroupRowsTest(unittest.TestCase):
    def test_orders_by_status_then_name(self):
        rows = preview.group_rows(
            [
                {"status": "not_on_disk", "name": "The Killing Joke"},
                {"status": "finished", "name": "Hush"},
                {"status": "metadata_lost", "name": "Year One"},
                {"status": "finished", "name": "Arkham Asylum"},
            ]
        )
        self.assertEqual(
            [(r["status"], r["name"]) for r in rows],
            [
                ("finished", "Arkham Asylum"),
                ("finished", "Hush"),
                ("metadata_lost", "Year One"),
                ("not_on_disk", "The Killing Joke"),
            ],
        )

    def test_summary_counts(self):
        rows = preview.group_rows(
            [{"status": "finished", "name": "Hush"}, {"status": "finished", "name": "Year One"}]
        )
        self.assertEqual(preview.summary(rows), "2 stranded: finished=2")
        self.assertEqual(preview.summary([]), "0 stranded: none")


class ReadOnlyTest(unittest.TestCase):
    def test_fetch_issues_a_get_only(self):
        seen = []

        class FakeResp:
            def __enter__(self):
                return self

            def __exit__(self, *a):
                return False

            def read(self):
                return b'{"data": {"candidates": [{"status": "finished", "name": "Hush"}]}}'

        def fake_urlopen(req, timeout=None, context=None):
            seen.append(req.get_method())
            return FakeResp()

        with mock.patch.object(preview.urllib.request, "urlopen", fake_urlopen):
            got = preview.fetch_stranded(
                "https://192.0.2.10/api/v1/deluge/discover?stranded=true", "abk_x", False
            )
        self.assertEqual(seen, ["GET"])
        self.assertEqual(got, [{"status": "finished", "name": "Hush"}])


if __name__ == "__main__":
    unittest.main()
