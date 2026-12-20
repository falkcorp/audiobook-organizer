#!/usr/bin/env python3
# file: .github/workflows/scripts/test_auto_revert.py
# guid: 8b2f6019-4d5a-4c88-b3e7-16f9a0c7d243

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
    Triage,
    latest_conclusion_by_sha,
    main,
    parse_log,
    plan_job,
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


#: The failing job at the tip and an anchor run that really ran and passed it.
JOBS = ["Interface Width Ratchet"]
PASSED = {"Interface Width Ratchet": "success", "Minimal CI": "success"}


def proven(commits, conclusions, **kw):
    """select_span with the evidence a real red main supplies."""
    kw.setdefault("failed_jobs", JOBS)
    kw.setdefault("anchor_jobs", PASSED)
    return select_span(commits, conclusions, **kw)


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


class PlanJob(unittest.TestCase):
    """auto_revert.plan_job writes every output auto-revert.yml branches on."""

    def tri(self, action, run_id=101, failing=TIP):
        return Triage(action, "because", run_id, failing)

    def test_only_act_acts_and_only_rerun_reruns_on_a_trigger(self):
        """Invariant 2: attempt 1 red ("rerun") never acts; only "act" does."""
        for action, act, rerun in (
            ("none", False, False),
            ("rerun", False, True),
            ("act", True, False),
        ):
            with self.subTest(action=action):
                p = plan_job("workflow_run", TIP, self.tri(action))
                self.assertEqual((p.act, p.rerun), (act, rerun))

    def test_a_dispatch_never_reruns_and_decides_as_before(self):
        for action in ("none", "rerun", "act"):
            with self.subTest(action=action):
                p = plan_job("workflow_dispatch", TIP, self.tri(action, failing=OLD))
                self.assertEqual((p.act, p.rerun, p.failing), (True, False, TIP))
                self.assertIn(f"triage says '{action}'", p.notice)

    def test_act_and_rerun_require_a_run_id_and_a_failing_sha(self):
        for action in ("act", "rerun"):
            for run_id, failing in ((None, TIP), (101, "")):
                tri = self.tri(action, run_id=run_id, failing=failing)
                with self.subTest(action=action, run_id=run_id, failing=failing), self.assertRaises(
                    ValueError
                ):
                    plan_job("workflow_run", TIP, tri)

    def test_a_dispatch_links_only_the_tips_own_run(self):
        """A dispatch decides on the tip; a run triage judged for another
        commit (the fallback) must not lend the tip its link or job names."""
        self.assertEqual(
            plan_job("workflow_dispatch", TIP, self.tri("act", failing=TIP)).run_id, "101"
        )
        self.assertEqual(
            plan_job("workflow_dispatch", TIP, self.tri("act", failing=OLD)).run_id, ""
        )

    def test_malformed_values_never_reach_the_shell(self):
        bad = [
            ("tip", lambda: plan_job("workflow_run", "abc; rm -rf /", self.tri("none"))),
            ("tip upper", lambda: plan_job("workflow_run", TIP.upper(), self.tri("none"))),
            ("failing", lambda: plan_job("workflow_run", TIP, self.tri("act", failing="$(id)"))),
            ("run id", lambda: plan_job("workflow_run", TIP, self.tri("rerun", run_id="1;id"))),
            ("action", lambda: plan_job("workflow_run", TIP, self.tri("revert"))),
        ]
        for name, call in bad:
            with self.subTest(name=name), self.assertRaises(ValueError):
                call()

    def test_cli_writes_the_outputs(self):
        import json
        import tempfile

        with tempfile.TemporaryDirectory() as d:
            runs = Path(d) / "runs.json"
            out = Path(d) / "out"
            runs.write_text(json.dumps([run(TIP, attempt=1, number=101)]), encoding="utf-8")
            env = {
                "GITHUB_OUTPUT": str(out),
                "GITHUB_SERVER_URL": "https://github.com",
                "GITHUB_REPOSITORY": "wayne/cave",
            }
            old = {k: os.environ.get(k) for k in env}
            os.environ.update(env)
            try:
                self.assertEqual(
                    main(["triage", "--tip", TIP, "--runs", str(runs), "--event", "workflow_run"]),
                    0,
                )
            finally:
                for k, v in old.items():
                    if v is None:
                        os.environ.pop(k, None)
                    else:
                        os.environ[k] = v
            got = dict(line.split("=", 1) for line in out.read_text(encoding="utf-8").splitlines())
        self.assertEqual(
            got,
            {
                "tip": TIP,
                "action": "rerun",
                "act": "false",
                "rerun": "true",
                "run_id": "101",
                "failing": TIP,
                "run_url": "https://github.com/wayne/cave/actions/runs/101",
            },
        )


class WorkflowInvariants(unittest.TestCase):
    """auto-revert.yml can push to main: the parts of it no unit can reach."""

    TEXT = (Path(__file__).parent.parent / "auto-revert.yml").read_text(encoding="utf-8")

    def _step(self, name: str) -> str:
        start = self.TEXT.index(f"- name: {name}")
        nxt = self.TEXT.find("\n      - name: ", start + 1)
        return self.TEXT[start : nxt if nxt != -1 else None]

    def _steps(self) -> list[str]:
        body = self.TEXT[self.TEXT.index("    steps:\n") :]
        return ["- name: " + p for p in body.split("\n      - name: ")[1:]]

    def _if(self, step: str) -> str:
        """A step's `if:` condition with whitespace collapsed ("" if none)."""
        lines = step.splitlines()
        for i, ln in enumerate(lines):
            if ln.strip().startswith("if:"):
                cond = ln.strip()[3:].strip()
                if cond in (">-", "|", ">"):
                    j, parts = i + 1, []
                    indent = len(ln) - len(ln.lstrip())
                    while j < len(lines) and len(lines[j]) - len(lines[j].lstrip()) > indent:
                        parts.append(lines[j].strip())
                        j += 1
                    cond = " ".join(parts)
                return " ".join(cond.split())
        return ""

    def test_only_main_push_runs_reach_the_job(self):
        """Invariant 4: the job's condition is exactly today's."""
        job = self.TEXT[
            self.TEXT.index("    name: Restore last green") : self.TEXT.index("    steps:\n")
        ]
        self.assertEqual(
            self._if(job),
            "github.event_name == 'workflow_dispatch' || (github.event.workflow_run.head_branch == 'main' && github.event.workflow_run.event == 'push')",
        )

    def test_merge_queue_and_pr_runs_do_not_enter_the_group(self):
        """The workflow-level concurrency group is entered before the job's
        `if:` is evaluated, so the trigger itself is limited to main."""
        trig = self.TEXT[self.TEXT.index("on:\n") : self.TEXT.index("  workflow_dispatch:")]
        self.assertIn("workflows: ['Continuous Integration']", trig)
        self.assertIn("types: [completed]", trig)
        self.assertEqual(
            [ln.strip() for ln in trig.splitlines() if ln.strip().startswith("branches:")],
            ["branches: [main]"],
        )

    def test_triage_reads_main_push_runs_and_passes_the_event(self):
        step = self._step("Classify main's tip")
        self.assertIn("--workflow ci.yml --branch main --event push", step)
        self.assertIn('--event "$EVENT_NAME"', step)
        self.assertIn("EVENT_NAME: ${{ github.event_name }}", step)
        # No output a later step branches on is written by shell.
        for out in ("act=", "rerun=", "failing=", "run_id=", "tip="):
            self.assertNotIn(f'echo "{out}', step)

    def test_the_only_rerun_is_gated_on_triage(self):
        """Invariant 2: exactly one `gh run rerun`, in a step that runs only on
        plan_job's rerun output; a refusal is accepted only if the run is no
        longer a completed attempt 1."""
        steps = [st for st in self._steps() if "gh run rerun" in st]
        self.assertEqual(len(steps), 1)
        self.assertEqual(self._if(steps[0]), "steps.triage.outputs.rerun == 'true'")
        self.assertIn('if [ "$state" = "completed 1" ]', steps[0])
        self.assertIn("exit 1", steps[0])

    def test_every_acting_step_is_gated_on_act(self):
        steps = self._steps()
        names = [st.splitlines()[0] for st in steps]
        after = names.index("- name: Re-run the tip's failed jobs once") + 1
        self.assertGreater(len(steps) - after, 4)
        for st in steps[after:]:
            with self.subTest(step=st.splitlines()[0]):
                self.assertIn("steps.triage.outputs.act == 'true'", self._if(st))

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

    def test_a_named_sha_gets_no_run_link_or_gate_run(self):
        self.assertEqual(
            self.TEXT.count(
                "RUN_URL: ${{ inputs.failing_sha == '' && steps.triage.outputs.run_url || '' }}"
            ),
            2,
        )
        self.assertNotIn("RUN_URL: ${{ steps.triage.outputs.run_url }}", self.TEXT)
        self.assertIn(
            "GATE_RUN_ID: ${{ inputs.failing_sha == '' && steps.triage.outputs.run_id || '' }}",
            self.TEXT,
        )

    def test_failing_is_the_input_then_triage_then_the_tip(self):
        self.assertIn('FAILING="${INPUT_SHA:-${TRIAGE_SHA:-$TRIAGE_TIP}}"', self.TEXT)
        self.assertIn("TRIAGE_SHA: ${{ steps.triage.outputs.failing }}", self.TEXT)

    def test_manual_paths_remain(self):
        """A person can still name a SHA, and a dispatch is a dry run by default."""
        self.assertIn("failing_sha:", self.TEXT)
        dry = self.TEXT[self.TEXT.index("dry_run:") :]
        self.assertIn("default: true", dry[: dry.index("type: boolean")])


class SelectSpanHappyPaths(unittest.TestCase):
    def test_single_bad_commit_on_top_of_green(self):
        d = proven([c(F, "broke it", pr=7), c(G, "was fine")], {G: "success"})
        self.assertEqual(d.action, "revert")
        self.assertEqual(d.span_shas, [F])
        self.assertEqual(d.anchor_sha, G)
        self.assertIn("#7", d.reason)

    def test_interior_commits_of_one_pr_are_reverted_together(self):
        """A rebase-merged PR lands as several commits; only the tip has a run."""
        d = proven(
            [c(F, "tip", pr=7), c(S, "interior", pr=7), c(G, "green", pr=6)],
            {G: "success"},
        )
        self.assertEqual(d.action, "revert")
        self.assertEqual(d.span_shas, [F, S])

    def test_cancelled_commits_of_the_same_pr_are_swept_into_the_span(self):
        """A cancelled run judged nothing, so its commit stays a suspect."""
        d = proven(
            [c(F, "red", pr=7), c(C, "cancelled", pr=7), c(G, "green")],
            {C: "cancelled", G: "success"},
        )
        self.assertEqual(d.action, "revert")
        self.assertEqual(d.span_shas, [F, C])
        self.assertEqual(d.anchor_sha, G)

    def test_failing_commit_cannot_anchor_itself(self):
        """Even if the failing SHA carries a green record, it is not the anchor."""
        d = proven([c(F, "red", pr=7), c(G, "green")], {F: "success", G: "success"})
        self.assertEqual(d.anchor_sha, G)
        self.assertEqual(d.span_shas, [F])
        self.assertEqual(d.action, "revert")


class SelectSpanOnlyTheCulprit(unittest.TestCase):
    """Owner rule 2026-12-20: revert only the one PR that turned main red."""

    def test_two_prs_in_the_span_are_reported_not_reverted(self):
        """The 2026-12-20 incident: #5476 and #5475 both reverted for a ratchet
        failure neither caused (#5477)."""
        d = proven(
            [c(F, "scan fix", pr=5476), c(C, "apply fix", pr=5475), c(G, "green", pr=5474)],
            {F: "failure", C: "failure", G: "success"},
        )
        self.assertEqual(d.action, "report")
        self.assertEqual(d.label, "needs-fix-forward")
        self.assertIn("#5475, #5476", d.reason)
        self.assertEqual(d.span_shas, [F, C])

    def test_a_commit_with_no_pr_makes_the_culprit_unclear(self):
        d = proven(
            [c(F, "red", pr=7), c(S, "docs: direct push"), c(G, "green")],
            {G: "success"},
        )
        self.assertEqual(d.action, "report")
        self.assertIn("1 commit(s) with no PR", d.reason)

    def test_a_tip_with_no_pr_is_reported(self):
        d = proven([c(F, "red"), c(G, "green")], {G: "success"})
        self.assertEqual(d.action, "report")

    def test_an_anchor_that_skipped_the_failing_job_clears_nothing(self):
        """b2557ce was green only because the ratchet skipped it (no Go changes)."""
        d = proven(
            [c(F, "red", pr=7), c(G, "green")],
            {G: "success"},
            anchor_jobs={"Interface Width Ratchet": "skipped", "Minimal CI": "success"},
        )
        self.assertEqual(d.action, "report")
        self.assertEqual(d.label, "needs-fix-forward")
        self.assertIn("`Interface Width Ratchet` (skipped)", d.reason)

    def test_an_anchor_without_the_failing_job_clears_nothing(self):
        d = proven(
            [c(F, "red", pr=7), c(G, "green")],
            {G: "success"},
            failed_jobs=["Go Tests (short, race) shard 7/20"],
        )
        self.assertEqual(d.action, "report")
        self.assertIn("(not run)", d.reason)

    def test_every_failing_job_must_have_passed_on_the_anchor(self):
        d = proven(
            [c(F, "red", pr=7), c(G, "green")],
            {G: "success"},
            failed_jobs=["Minimal CI", "Coverage Floor (PR gate)"],
        )
        self.assertEqual(d.action, "report")
        self.assertIn("Coverage Floor", d.reason)
        self.assertNotIn("`Minimal CI`", d.reason)

    def test_unknown_failing_jobs_never_revert(self):
        d = proven([c(F, "red", pr=7), c(G, "green")], {G: "success"}, failed_jobs=[])
        self.assertEqual(d.action, "report")
        self.assertIn("failing jobs are unknown", d.reason)

    def test_missing_anchor_jobs_never_revert(self):
        d = proven([c(F, "red", pr=7), c(G, "green")], {G: "success"}, anchor_jobs=None)
        self.assertEqual(d.action, "report")

    def test_defaults_are_fail_closed(self):
        """Called with no job evidence at all, the selector never reverts."""
        d = select_span([c(F, "red", pr=7), c(G, "green")], {G: "success"})
        self.assertEqual(d.action, "report")

    def test_a_shard_that_failed_once_on_the_anchor_is_not_proven(self):
        import json
        import tempfile

        from auto_revert import load_anchor_jobs

        with tempfile.TemporaryDirectory() as d:
            path = Path(d) / "jobs.json"
            path.write_text(
                json.dumps(
                    [
                        {"name": "A", "conclusion": "failure"},
                        {"name": "A", "conclusion": "success"},
                        {"name": "B", "conclusion": "success"},
                    ]
                ),
                encoding="utf-8",
            )
            self.assertEqual(load_anchor_jobs(path), {"A": "failure", "B": "success"})
            path.write_text("not json", encoding="utf-8")
            self.assertEqual(load_anchor_jobs(path), {})
        self.assertEqual(load_anchor_jobs(None), {})

    def test_anchor_cli_prints_the_anchor_run_id(self):
        import contextlib
        import io
        import json
        import tempfile

        with tempfile.TemporaryDirectory() as d:
            commits = Path(d) / "commits.json"
            runs = Path(d) / "runs.json"
            commits.write_text(
                json.dumps([{"sha": F, "pr": 7}, {"sha": C}, {"sha": G}]), encoding="utf-8"
            )
            runs.write_text(
                json.dumps(
                    [
                        {"databaseId": 11, "headSha": G, "conclusion": "success", "number": 1},
                        {"databaseId": 12, "headSha": C, "conclusion": "cancelled", "number": 2},
                        {"databaseId": 13, "headSha": F, "conclusion": "failure", "number": 3},
                    ]
                ),
                encoding="utf-8",
            )
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                main(["anchor", "--commits", str(commits), "--runs", str(runs)])
            self.assertEqual(out.getvalue().strip(), "11")
            runs.write_text(json.dumps([]), encoding="utf-8")
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                main(["anchor", "--commits", str(commits), "--runs", str(runs)])
            self.assertEqual(out.getvalue().strip(), "")


class SelectSpanRefusals(unittest.TestCase):
    def test_loop_guard_refuses_to_revert_a_revert(self):
        d = select_span(
            [
                c(F, "still red", pr=7),
                c(R, "revert: bad thing", trailers=f"{AUTO_REVERT_TRAILER} deadbeef", pr=7),
                c(G, "green"),
            ],
            {G: "success"},
            failed_jobs=JOBS,
            anchor_jobs=PASSED,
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
        commits = [c(x * 40, pr=7) for x in "fabc"] + [c(G)]
        d = proven(commits, {G: "success"}, max_span=3)
        self.assertEqual(d.action, "report")
        self.assertIn("limit 3", d.reason)
        # The span is still reported so the issue can name the suspects.
        self.assertEqual(len(d.span), 4)

    def test_span_exactly_at_max_is_allowed(self):
        commits = [c(x * 40, pr=7) for x in "fab"] + [c(G)]
        d = proven(commits, {G: "success"}, max_span=3)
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
        commits = [c(F, "broke it", pr=99), c(C, "unverified", pr=99), c(G, "green")]
        conclusions = {F: "failure", C: "cancelled", G: "success"}
        body = render_issue_body(
            proven(commits, conclusions),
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
        self.assertIn("Fix forward", body)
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
