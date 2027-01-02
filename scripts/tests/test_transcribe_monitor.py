# file: scripts/tests/test_transcribe_monitor.py
# guid: dfe7a9ce-87f7-43ec-a68b-293743361ffc
"""Tests for scripts/transcribe_monitor.py's relaunch check (PR 05-PR9).

transcribe-book-intros previews unless started in live mode. The monitor's
relaunch asks for it, but the server decides the mode (and an older
build could answer with an already-active preview run), so the monitor reads
the queued op back and raises RELAUNCH_IS_PREVIEW when it is one. HTTP is
stubbed; nothing here talks to a server.
"""

from __future__ import annotations

import contextlib
import importlib.util
import io
import pathlib
import types
import unittest

REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "transcribe_monitor.py"


def load_monitor():
    spec = importlib.util.spec_from_file_location("transcribe_monitor", SCRIPT)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def make_args():
    return types.SimpleNamespace(
        base="https://192.0.2.10:8484",
        insecure=True,
        alerts_log="",
        metrics_log="",
        whisper_url="",
        relaunch=True,
        relaunch_cooldown=0,
        relaunch_verify_wait=0,
        relaunch_verify_max=1800,
        stall_secs=300,
    )


class ClassifyRelaunchTest(unittest.TestCase):
    def test_the_runs_mode_decides(self):
        tm = load_monitor()
        self.assertEqual(tm.classify_relaunch({"mode": "preview"}), "preview")
        self.assertEqual(tm.classify_relaunch({"mode": "live"}), "live")
        for run in ({}, {"mode": ""}, {"mode": "other"}, {"message": "LIVE"}):
            self.assertEqual(tm.classify_relaunch(run), "unknown", run)


class RelaunchCheckTest(unittest.TestCase):
    def poll(self, op_view):
        """One idle poll that relaunches, with the queued op reading back as op_view."""
        tm = load_monitor()

        def post(url, token, insecure, body, timeout=15):
            self.assertTrue(
                url.endswith(
                    "/api/core/v1/tasks/definitions/books.maintenance.transcribe-book-intros/runs"
                ),
                url,
            )
            self.assertEqual(body, {"mode": "live"})
            return {"id": "01OPX", "state": "queued"}

        tm.http_post = post

        def get(url, token, insecure, timeout=15):
            if url.endswith("/api/v1/maintenance/transcribe-stats"):
                return {"data": {"done": True, "attempted": 0, "ok": 0}}
            self.assertTrue(url.endswith("/api/core/v1/tasks/runs/01OPX"), url)
            return op_view

        tm.http_get = get
        state: dict = {}
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            record = tm.run_once(make_args(), "token", state)
        return record, state, out.getvalue(), err.getvalue()

    def test_preview_relaunch_is_loud(self):
        record, state, out, err = self.poll({"state": "running", "mode": "preview"})
        self.assertEqual(record["relaunch_check"], "preview")
        self.assertIn("ALERT[ERROR] RELAUNCH_IS_PREVIEW", out)
        self.assertIn("RELAUNCH CAME BACK AS A PREVIEW", err)
        self.assertNotIn("pending_relaunch", state)

    def test_live_relaunch_is_quiet(self):
        record, state, out, err = self.poll({"state": "running", "mode": "live"})
        self.assertEqual(record["relaunch_check"], "live")
        self.assertIn("RELAUNCH_LIVE", out)
        self.assertNotIn("RELAUNCH_IS_PREVIEW", out)
        self.assertEqual(err, "")
        self.assertNotIn("pending_relaunch", state)

    def test_unreported_relaunch_is_checked_next_poll(self):
        record, state, out, _ = self.poll({"state": "queued"})
        self.assertEqual(record["relaunch_check"], "unknown")
        self.assertEqual(state["pending_relaunch"]["op_id"], "01OPX")
        self.assertNotIn("RELAUNCH_IS_PREVIEW", out)
        self.assertNotIn("RELAUNCH_UNVERIFIED", out)

    def test_settled_without_mode_is_unverified_not_live(self):
        record, state, out, _ = self.poll({"state": "failed", "message": "Selecting work"})
        self.assertEqual(record["relaunch_check"], "unknown")
        self.assertIn("ALERT[WARN] RELAUNCH_UNVERIFIED", out)
        self.assertNotIn("RELAUNCH_LIVE", out)
        self.assertNotIn("pending_relaunch", state)


if __name__ == "__main__":
    unittest.main()
