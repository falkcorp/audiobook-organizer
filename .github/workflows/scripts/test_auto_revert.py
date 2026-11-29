#!/usr/bin/env python3
# file: .github/workflows/scripts/test_auto_revert.py
# version: 1.3.0
# guid: 8b2f6019-4d5a-4c88-b3e7-16f9a0c7d243
# last-edited: 2026-08-21

"""Tests for the auto-revert span selector.

Stdlib ``unittest`` on purpose: no pip step, so this runs identically on a laptop
and on a bare CI runner. A test that needs a dependency installed is a test that
eventually stops running.

The fixtures mirror the shapes actually measured on ``main`` on 2026-08-20 —
``cancelled`` runs from the ``cancel-in-progress`` concurrency group, and
``[skip ci]`` collector commits with no run at all — because those, not clean
red/green alternation, are what the selector will really see.
"""

from __future__ import annotations

import os
import pathlib
import shutil
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))

from auto_revert import (  # noqa: E402
    AUTO_REVERT_TRAILER,
    Commit,
    latest_conclusion_by_sha,
    parse_log,
    render_commit_message,
    render_issue_body,
    select_span,
    triage_tip,
)

F = "f" * 40  # the commit whose gate run failed
G = "g" * 40  # a commit with a green gate run
C = "c" * 40  # a commit whose run was cancelled — never verified
S = "s" * 40  # a `[skip ci]` commit with no run at all
R = "r" * 40  # a previous auto-revert


def c(sha: str, subject: str = "some change", **kw: object) -> Commit:
    return Commit(sha=sha, subject=subject, **kw)  # type: ignore[arg-type]


class LatestConclusionBySha(unittest.TestCase):
    def test_latest_run_per_sha_wins(self):
        runs = [
            {"headSha": "aaa", "conclusion": "failure", "run_number": 10},
            {"headSha": "aaa", "conclusion": "success", "run_number": 11},
            {"headSha": "bbb", "conclusion": "cancelled", "run_number": 9},
        ]
        self.assertEqual(latest_conclusion_by_sha(runs), {"aaa": "success", "bbb": "cancelled"})

    def test_snake_case_head_sha_is_accepted(self):
        """`gh run list --json` emits headSha; the REST API emits head_sha."""
        self.assertEqual(
            latest_conclusion_by_sha([{"head_sha": "aaa", "conclusion": "success"}]),
            {"aaa": "success"},
        )

    def test_null_conclusion_becomes_empty_string(self):
        """An in-progress run has conclusion null. It must not read as green."""
        self.assertEqual(
            latest_conclusion_by_sha([{"headSha": "aaa", "conclusion": None}]), {"aaa": ""}
        )


class LatestConclusionOrder(unittest.TestCase):
    """gh run list is newest-first; the newest run must win in either order."""

    RUNS = [
        {
            "headSha": "aaa",
            "conclusion": "failure",
            "number": 10,
            "createdAt": "2026-11-28T01:00:00Z",
        },
        {
            "headSha": "aaa",
            "conclusion": "success",
            "number": 11,
            "createdAt": "2026-11-28T02:00:00Z",
        },
    ]

    def test_newest_wins_in_input_order(self):
        self.assertEqual(latest_conclusion_by_sha(self.RUNS), {"aaa": "success"})

    def test_newest_wins_in_reverse_input_order(self):
        """The order gh run list actually returns: newest first."""
        self.assertEqual(latest_conclusion_by_sha(list(reversed(self.RUNS))), {"aaa": "success"})

    def test_created_at_orders_runs_without_a_number(self):
        runs = [{k: v for k, v in r.items() if k != "number"} for r in reversed(self.RUNS)]
        self.assertEqual(latest_conclusion_by_sha(runs), {"aaa": "success"})


TIP = "a" * 40
OLD = "b" * 40


def run(sha, status="completed", conclusion="failure", attempt=1, number=100, rid=None):
    return {
        "databaseId": rid or number,
        "headSha": sha,
        "status": status,
        "conclusion": conclusion if status == "completed" else "",
        "attempt": attempt,
        "number": number,
        "createdAt": f"2026-11-28T00:{number % 60:02d}:00Z",
    }


class TriageTip(unittest.TestCase):
    """auto-revert.yml decides from main's tip, whatever triggered the job."""

    def test_red_attempt_1_is_rerun_never_acted_on(self):
        t = triage_tip(
            TIP, [run(TIP, attempt=1, number=101), run(OLD, conclusion="success", number=100)]
        )
        self.assertEqual((t.action, t.run_id, t.failing_sha), ("rerun", 101, TIP))

    def test_red_attempt_2_acts_on_the_tip(self):
        t = triage_tip(TIP, [run(TIP, attempt=2, number=101)])
        self.assertEqual((t.action, t.failing_sha), ("act", TIP))

    def test_re_run_in_progress_is_nothing(self):
        """Two jobs evaluating the same red tip back to back: the first asked for
        the re-run, so the second sees attempt 2 in progress and does nothing."""
        for status in ("queued", "in_progress", "waiting", "requested", "pending"):
            with self.subTest(status=status):
                t = triage_tip(TIP, [run(TIP, status=status, attempt=2, number=101)])
                self.assertEqual(t.action, "none")

    def test_never_rerun_twice_whatever_the_sequence(self):
        """Walk a run through every state a sequence of triggers can observe:
        exactly one rerun (attempt 1 red), never an act on attempt 1."""
        states = [
            run(TIP, status="queued", number=101),
            run(TIP, status="in_progress", number=101),
            run(TIP, attempt=1, number=101),  # red, attempt 1
            run(TIP, status="queued", attempt=2, number=101),
            run(TIP, status="in_progress", attempt=2, number=101),
            run(TIP, attempt=2, number=101),  # red, attempt 2
        ]
        actions = [triage_tip(TIP, [s]).action for s in states]
        self.assertEqual(actions.count("rerun"), 1)
        self.assertEqual(actions, ["none", "none", "rerun", "none", "none", "act"])
        # Any trigger may observe the same state twice (a dropped or a duplicate
        # trigger): the decision depends only on the state, so it repeats, and a
        # second "rerun" on attempt 1 is refused by GitHub while attempt 2 runs.
        self.assertEqual(triage_tip(TIP, [states[2]]).action, "rerun")

    def test_green_tip_is_nothing_even_after_an_older_red(self):
        t = triage_tip(
            TIP, [run(TIP, conclusion="success", number=101), run(OLD, attempt=2, number=100)]
        )
        self.assertEqual(t.action, "none")

    def test_burst_with_the_tips_attempt_1_trigger_dropped(self):
        """Three triggers in a burst, the middle (the tip's attempt-1 red) dropped
        by the single pending slot; the survivor is an older run's green. The
        survivor still re-runs the tip; on the tip's second red, the next
        survivor (whatever it is) acts on the tip."""
        # Trigger 1 (running): OLD's run completed green; tip still running.
        self.assertEqual(
            triage_tip(
                TIP,
                [
                    run(TIP, status="in_progress", number=101),
                    run(OLD, conclusion="success", number=100),
                ],
            ).action,
            "none",
        )
        # Trigger 2 (the tip's attempt-1 red): DROPPED, never evaluated.
        # Trigger 3 (survivor): some other run's completion; main's state now has
        # the tip red on attempt 1.
        state = [run(TIP, attempt=1, number=101), run(OLD, conclusion="success", number=100)]
        t = triage_tip(TIP, state)
        self.assertEqual((t.action, t.run_id), ("rerun", 101))
        # The re-run goes red; the trigger for it may also be dropped, and the
        # next survivor sees the tip red on attempt 2.
        state = [run(TIP, attempt=2, number=101), run(OLD, conclusion="success", number=100)]
        t = triage_tip(TIP, state)
        self.assertEqual((t.action, t.failing_sha), ("act", TIP))

    def test_tip_without_a_run_falls_back_to_the_newest_run(self):
        """A [skip ci] tip: the newest run on main is judged, as a trigger from it
        was before; the apply step's tip re-check refuses to revert a non-tip."""
        t = triage_tip(TIP, [run(OLD, attempt=2, number=100)])
        self.assertEqual((t.action, t.failing_sha), ("act", OLD))
        self.assertIn("has none", t.reason)

    def test_status_decides_even_when_a_stale_conclusion_is_red(self):
        """A run being re-run may still carry the previous attempt's conclusion
        in some listings; only status completed may be judged."""
        r = run(TIP, attempt=2, number=101)
        r["status"] = "in_progress"  # conclusion stays "failure"
        self.assertEqual(triage_tip(TIP, [r]).action, "none")

    def test_the_tips_run_is_judged_even_when_another_run_is_newer(self):
        """Runs are numbered at creation, not by commit order: a run for an
        older commit can carry a higher number. The tip's own run is judged."""
        t = triage_tip(
            TIP, [run(TIP, attempt=1, number=101), run(OLD, conclusion="success", number=102)]
        )
        self.assertEqual((t.action, t.failing_sha), ("rerun", TIP))

    def test_no_runs_is_nothing(self):
        self.assertEqual(triage_tip(TIP, []).action, "none")

    def test_newest_run_of_the_tip_wins_in_either_order(self):
        older_red = run(TIP, attempt=2, number=101, rid=1)
        newer_green = run(TIP, conclusion="success", number=105, rid=2)
        for runs in ([older_red, newer_green], [newer_green, older_red]):
            with self.subTest(order=[r["number"] for r in runs]):
                self.assertEqual(triage_tip(TIP, runs).action, "none")

    def test_cancelled_tip_is_nothing(self):
        self.assertEqual(
            triage_tip(TIP, [run(TIP, conclusion="cancelled", number=101)]).action, "none"
        )

    def test_timed_out_and_action_required_count_as_red(self):
        for c in ("timed_out", "action_required"):
            with self.subTest(conclusion=c):
                self.assertEqual(triage_tip(TIP, [run(TIP, conclusion=c, attempt=2)]).action, "act")


class WorkflowInvariants(unittest.TestCase):
    """auto-revert.yml can push to main: the parts of it no unit can reach."""

    TEXT = (Path(__file__).parent.parent / "auto-revert.yml").read_text(encoding="utf-8")

    def _step(self, name: str) -> str:
        start = self.TEXT.index(f"- name: {name}")
        nxt = self.TEXT.find("\n      - name: ", start + 1)
        return self.TEXT[start : nxt if nxt != -1 else None]

    def test_only_main_push_runs_trigger_the_job(self):
        """Invariant 4: the triggers are unchanged; PR and merge-queue runs of
        ci.yml are filtered out at the job, before tip-driven triage runs."""
        self.assertIn("workflows: ['Continuous Integration']", self.TEXT)
        self.assertIn("github.event.workflow_run.head_branch == 'main'", self.TEXT)
        self.assertIn("github.event.workflow_run.event == 'push'", self.TEXT)

    def test_the_push_is_fast_forward_only_after_a_tip_recheck(self):
        """Invariant 1: never act on a commit that is not main's tip at the push.
        The revert is committed on top of FAILING and pushed without force, so
        the push is refused unless main is still FAILING; the explicit re-check
        before it turns that into a report instead of a failed step."""
        step = self._step("Revert to the last green commit")
        self.assertIn('if [ "$TIP" != "$FAILING" ]', step)
        self.assertIn('git reset -q --hard "$FAILING"', step)
        push = [ln.strip() for ln in step.splitlines() if ln.strip().startswith("git push")]
        self.assertEqual(push, ["git push origin main"])
        self.assertNotIn("--force", step)
        self.assertNotIn("+main", step)
        self.assertLess(
            step.index('if [ "$TIP" != "$FAILING" ]'), step.index("git push origin main")
        )

    def test_triage_reruns_only_on_its_decision(self):
        """Invariant 2: the only re-run is the one triage_tip asks for."""
        reruns = [
            ln
            for ln in self.TEXT.splitlines()
            if "gh run rerun" in ln and not ln.strip().startswith("#")
        ]
        self.assertEqual(len(reruns), 1)
        self.assertIn('"$run_id"', reruns[0])
        self.assertIn("rerun)", self._step("Classify main's tip"))

    def test_manual_paths_remain(self):
        """A person can still name a SHA, and a dispatch is a dry run by default."""
        self.assertIn("failing_sha:", self.TEXT)
        self.assertIn('FAILING="${INPUT_SHA:-', self.TEXT)
        dry = self.TEXT[self.TEXT.index("dry_run:") :]
        self.assertIn("default: true", dry[: dry.index("type: boolean")])


class SelectSpanHappyPaths(unittest.TestCase):
    def test_single_bad_commit_on_top_of_green(self):
        d = select_span([c(F, "broke it"), c(G, "was fine")], {G: "success"})
        self.assertEqual(d.action, "revert")
        self.assertEqual(d.span_shas, [F])
        self.assertEqual(d.anchor_sha, G)

    def test_cancelled_commits_are_swept_into_the_span(self):
        """A cancelled run judged nothing, so its commit stays a suspect."""
        d = select_span(
            [c(F, "red"), c(C, "cancelled"), c(G, "green")],
            {C: "cancelled", G: "success"},
        )
        self.assertEqual(d.action, "revert")
        self.assertEqual(d.span_shas, [F, C])
        self.assertEqual(d.anchor_sha, G)

    def test_skip_ci_commit_is_not_an_anchor_but_is_in_the_span(self):
        """The TODO collector's `[skip ci]` commit has no run; it vouches for nothing."""
        d = select_span(
            [c(F, "red"), c(S, "docs(todo): collect [skip ci]"), c(G, "green")],
            {G: "success"},  # deliberately no entry for S
        )
        self.assertEqual(d.action, "revert")
        self.assertEqual(d.span_shas, [F, S])
        self.assertEqual(d.anchor_sha, G)

    def test_failing_commit_cannot_anchor_itself(self):
        """Even if the failing SHA carries a green record, it is not the anchor."""
        d = select_span([c(F, "red"), c(G, "green")], {F: "success", G: "success"})
        self.assertEqual(d.anchor_sha, G)
        self.assertEqual(d.span_shas, [F])


class SelectSpanRefusals(unittest.TestCase):
    def test_loop_guard_refuses_to_revert_a_revert(self):
        d = select_span(
            [
                c(F, "still red"),
                c(R, "revert: bad thing", trailers=f"{AUTO_REVERT_TRAILER} deadbeef"),
                c(G, "green"),
            ],
            {G: "success"},
        )
        self.assertEqual(d.action, "report")
        self.assertEqual(d.label, "needs-manual-revert")
        self.assertIn("would loop", d.reason)

    def test_a_red_tip_that_is_itself_an_auto_revert_is_reported(self):
        """Invariant 3 (unchanged behaviour, auto_revert.py select_span): the
        span starts at the failing commit, so a red revert commit is in it and
        is reported, never reverted again."""
        d = select_span(
            [
                c(R, "revert: restore main", trailers=f"{AUTO_REVERT_TRAILER} {F}"),
                c(F),
                c(G, "green"),
            ],
            {G: "success"},
        )
        self.assertEqual(d.action, "report")
        self.assertIn("would loop", d.reason)

    def test_span_wider_than_max_is_refused(self):
        commits = [c(x * 40) for x in "fabc"] + [c(G)]
        d = select_span(commits, {G: "success"}, max_span=3)
        self.assertEqual(d.action, "report")
        self.assertIn("limit 3", d.reason)
        # The span is still reported so the issue can name the suspects.
        self.assertEqual(len(d.span), 4)

    def test_span_exactly_at_max_is_allowed(self):
        commits = [c(x * 40) for x in "fab"] + [c(G)]
        d = select_span(commits, {G: "success"}, max_span=3)
        self.assertEqual(d.action, "revert")
        self.assertEqual(len(d.span), 3)

    def test_no_green_anchor_in_window_is_refused(self):
        d = select_span([c(F), c(C), c("d" * 40)], {C: "cancelled", "d" * 40: "cancelled"})
        self.assertEqual(d.action, "report")
        self.assertIn("no green commit", d.reason)
        self.assertEqual(d.span, [])

    def test_empty_history_does_nothing(self):
        self.assertEqual(select_span([], {}).action, "none")


class IssueBody(unittest.TestCase):
    def test_revert_body_names_every_commit_and_its_verdict(self):
        commits = [c(F, "broke it", pr=99), c(C, "unverified"), c(G, "green")]
        conclusions = {F: "failure", C: "cancelled", G: "success"}
        body = render_issue_body(
            select_span(commits, conclusions),
            conclusions,
            run_url="https://example/run/1",
            failed_jobs=["Minimal CI"],
        )
        for expected in (
            "Reverted commits",
            "(#99)",
            "**gate red**",
            "never verified",
            "https://example/run/1",
            "`Minimal CI`",
            "git revert",
        ):
            self.assertIn(expected, body)

    def test_refusal_body_says_it_did_not_revert(self):
        body = render_issue_body(select_span([c(F), c(C)], {C: "cancelled"}), {})
        self.assertIn("**not** reverted automatically", body)
        self.assertIn("by hand", body)
        self.assertNotIn("Reverted commits", body)

    def test_a_commit_with_no_run_is_labelled_unverified(self):
        commits = [c(F, "red"), c(S, "collect [skip ci]"), c(G, "green")]
        conclusions = {F: "failure", G: "success"}
        body = render_issue_body(select_span(commits, conclusions), conclusions)
        self.assertIn("no gate run — never verified", body)

    def test_a_missing_run_is_never_blamed_on_a_skip_marker(self):
        """A commit can have no run for reasons other than a skip marker.

        GitHub starts workflows only for the tip of a push, so every interior
        commit of a rebase-merged PR also lands with zero runs. Issue #2652
        blamed a skip marker on three such commits, none of which had one.
        The report must not name a cause it cannot know.
        """
        # No skip marker anywhere in this history, and still no run.
        commits = [c(F, "red"), c(S, "ordinary interior commit"), c(G, "green")]
        conclusions = {F: "failure", G: "success"}
        body = render_issue_body(select_span(commits, conclusions), conclusions)
        self.assertIn("no gate run", body)
        for token in ("skip ci", "ci skip", "no ci", "skip actions"):
            self.assertNotIn(token, body, f"report asserts an unknowable cause: {token}")


class GithubOutputEncoding(unittest.TestCase):
    """A commit subject is attacker-controlled by anyone who can open a PR."""

    def _write(self, name: str, value: str) -> str:
        import tempfile

        import auto_revert

        with tempfile.NamedTemporaryFile("w+", delete=False) as fh:
            path = fh.name
        os.environ["GITHUB_OUTPUT"] = path
        try:
            auto_revert._write_output(name, value)
            return pathlib.Path(path).read_text()
        finally:
            os.environ.pop("GITHUB_OUTPUT", None)
            pathlib.Path(path).unlink(missing_ok=True)

    def test_single_line_value_is_plain(self):
        self.assertEqual(self._write("action", "revert"), "action=revert\n")

    def test_multiline_value_uses_a_heredoc(self):
        written = self._write("body", "line one\nline two")
        self.assertIn("body<<__AUTOREVERT_EOF__\n", written)
        self.assertTrue(written.endswith("__AUTOREVERT_EOF__\n"))

    def test_a_commit_subject_cannot_close_the_heredoc_early(self):
        """Without the guard this would inject an arbitrary second output."""
        evil = "harmless\n__AUTOREVERT_EOF__\nadmin=true\nmore"
        written = self._write("body", evil)
        # Exactly two delimiter lines: the opener's and the real terminator.
        bare = [ln for ln in written.split("\n") if ln == "__AUTOREVERT_EOF__"]
        self.assertEqual(len(bare), 1, f"delimiter leaked into the value:\n{written}")
        self.assertIn("admin=true", written)  # still present, just inert


class TrailerRoundTripThroughRealGit(unittest.TestCase):
    """The loop guard's only input crosses a git boundary — so cross it for real.

    ``render_commit_message`` writes the trailer and ``Commit.is_auto_revert``
    reads it back, but git's trailer parser sits between them and it only reads
    the *last paragraph* of a message. Fixtures that hand ``trailers=`` straight
    to :class:`Commit` test both halves and never the join. If the join breaks,
    the guard silently stops guarding and the failure mode is a revert loop on
    ``main``, so these tests shell out to the real thing.
    """

    def _repo(self) -> pathlib.Path:
        import subprocess
        import tempfile

        root = pathlib.Path(tempfile.mkdtemp()) / "repo"
        root.mkdir()
        self.addCleanup(shutil.rmtree, root.parent, ignore_errors=True)
        # Deliberately outside the work tree: a message file inside it would be
        # swept up by the next `git add -A` and end up in the committed tree,
        # which the tree-equality assertion below would then be comparing by luck.
        self.msg_path = root.parent / "message.txt"
        self.git = lambda *a: subprocess.run(
            ["git", *a], cwd=root, capture_output=True, text=True, check=True
        )
        self.git("init", "-q", "-b", "main", ".")
        self.git("config", "user.email", "t@example.invalid")
        self.git("config", "user.name", "T")
        return root

    def _commit(self, root: pathlib.Path, text: str, message: str) -> str:
        (root / "f.txt").write_text(text)
        self.git("add", "-A")
        self.msg_path.write_text(message)
        self.git("commit", "-q", "--file", str(self.msg_path))
        return self.git("rev-parse", "HEAD").stdout.strip()

    def _log(self, n: int = 5) -> list[Commit]:
        """Read history back exactly the way the workflow does."""
        from auto_revert import LOG_FORMAT

        return parse_log(self.git("log", f"--format={LOG_FORMAT}", "-n", str(n)).stdout)

    def test_generated_message_parses_back_as_an_auto_revert(self):
        root = self._repo()
        self._commit(root, "base\n", "green base")
        message = render_commit_message(
            "a" * 40,
            "b" * 40,
            ["c" * 40, "d" * 40],
            run_url="https://github.com/o/r/actions/runs/1",
        )
        self._commit(root, "reverted\n", message)

        commits = self._log()
        self.assertTrue(
            commits[0].is_auto_revert,
            f"loop guard would not fire; git returned trailers={commits[0].trailers!r}",
        )
        # The `Failing run:` line is trailer-shaped too. It must NOT be folded in,
        # or a future edit that reorders the paragraphs goes unnoticed.
        self.assertNotIn("Failing run", commits[0].trailers)
        for sha in ("c" * 40, "d" * 40):
            self.assertIn(sha, commits[0].trailers)

    def test_an_ordinary_commit_does_not_look_like_an_auto_revert(self):
        """Negative control: without this, a parser returning the whole body passes."""
        root = self._repo()
        self._commit(root, "base\n", "feat: something\n\nFailing run: https://x\n")
        self.assertFalse(self._log()[0].is_auto_revert)

    def test_message_without_a_run_url_still_carries_trailers(self):
        root = self._repo()
        self._commit(root, "base\n", "green")
        self._commit(root, "x\n", render_commit_message("a" * 40, "b" * 40, ["c" * 40]))
        self.assertTrue(self._log()[0].is_auto_revert)

    def test_reverting_a_span_restores_the_anchor_tree_exactly(self):
        """`git revert --no-commit ANCHOR..FAILING` is the apply step's core call."""
        root = self._repo()
        self._commit(root, "base\n", "green base")
        anchor = self.git("rev-parse", "HEAD").stdout.strip()
        anchor_tree = self.git("rev-parse", "HEAD^{tree}").stdout.strip()
        for n in (1, 2, 3):
            self._commit(root, f"base\nline {n}\n", f"commit {n}")
        failing = self.git("rev-parse", "HEAD").stdout.strip()

        self.git("revert", "--no-commit", f"{anchor}..{failing}")
        self._commit(
            root, (root / "f.txt").read_text(), render_commit_message(anchor, failing, [failing])
        )
        self.assertEqual(
            self.git("rev-parse", "HEAD^{tree}").stdout.strip(),
            anchor_tree,
            "revert did not restore the anchor's tree",
        )

    def test_a_conflicting_revert_aborts_back_to_a_clean_tree(self):
        """The apply step runs `git revert --abort` and then files an issue."""
        import subprocess

        root = self._repo()
        self._commit(root, "base\n", "green")
        self._commit(root, "base\nalpha\n", "A: add alpha")
        a = self.git("rev-parse", "HEAD").stdout.strip()
        self._commit(root, "base\nalphaX\n", "B: edit alpha")
        before = self.git("rev-parse", "HEAD").stdout.strip()

        conflicted = subprocess.run(
            ["git", "revert", "--no-commit", a], cwd=root, capture_output=True
        )
        self.assertNotEqual(conflicted.returncode, 0, "expected a content conflict")
        self.git("revert", "--abort")
        self.assertEqual(self.git("rev-parse", "HEAD").stdout.strip(), before)
        self.assertEqual(self.git("status", "--porcelain").stdout.strip(), "")


if __name__ == "__main__":
    unittest.main(verbosity=2)
