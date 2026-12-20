#!/usr/bin/env python3
# file: .github/workflows/scripts/auto_revert.py
# guid: 5c1d8a34-9e02-4b77-8f61-3a4c7d90b2e5

"""Pick which commits to revert when the CI gate goes red on the default branch.

This repository deliberately does **not** gate merges on CI, so `main` is verified
*after* the fact. When the gate run fails, this module decides what to restore
`main` to, and refuses to decide whenever the evidence is thin.

Two properties of this repository drive the rules:

* ``ci.yml`` sets ``cancel-in-progress: true``, so back-to-back merges cancel the
  earlier run. Measured on 2026-08-20, the last 100 pushes to ``main`` were 51
  success / 48 cancelled / 0 failure — roughly half of all commits carry a
  ``cancelled`` conclusion, meaning *never verified*, neither green nor red.
* Some commits have no run at all. Skip markers are one cause (the TODO and
  changelog collectors use them), but not the only one: GitHub starts workflows
  only for the *tip* of a push, so every interior commit of a rebase-merged PR
  also lands with zero runs. Treat "no run" as unverified without inferring why.

Both are skipped when looking for the last-green anchor and both stay inside the
span: an unverified commit is a suspect, not an alibi.

The automation reverts only when it can name **one** culprit PR (owner rule,
2026-12-20: admin-merge, then fix forward; a revert of an innocent PR fights
that). Two conditions must both hold, or it files a report and reverts nothing:

* every commit between the red tip and the anchor belongs to the same PR; and
* the anchor's run actually ran and passed every job that failed at the tip.
  A "green" run that skipped the failing job (path filters) proves nothing.
  On 2026-12-20 the Interface Width Ratchet went red; the anchor b2557ce was
  green only because the ratchet skipped it (no Go changes), and the span held
  two PRs that never touched the interface. Both were reverted (#5477), and
  re-landed by hand in 4fa7573.

Everything here is a pure function over already-fetched data so it can be tested
without touching the network. :func:`main` is the only part that talks to GitHub
Actions, and only through ``GITHUB_OUTPUT``.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from dataclasses import dataclass, field
from pathlib import Path

#: Trailer stamped on every commit this automation creates. Seeing one inside a
#: candidate span means a previous auto-revert did not fix the build, so the
#: automation stops rather than reverting its own revert.
AUTO_REVERT_TRAILER = "Auto-Revert-Of:"

#: Field and record separators for the ``git log`` format below. ASCII unit and
#: record separators, because a commit subject can contain anything else.
_FIELD = "\x1f"
_RECORD = "\x1e"

#: The exact ``git log --format`` string the workflow uses to gather history.
#:
#: This lives here, next to :func:`parse_log` and :func:`render_commit_message`,
#: because those three form one contract: the commit message this module writes
#: must still parse back into a populated ``trailers`` field, or
#: :attr:`Commit.is_auto_revert` silently returns False and the loop guard stops
#: guarding. ``test_auto_revert.py`` round-trips it through real ``git`` rather
#: than asserting the two halves look compatible.
LOG_FORMAT = f"%H{_FIELD}%s{_FIELD}%(trailers:only=true,unfold=true){_RECORD}"

#: Run conclusions that make a commit a usable "last known good" anchor.
GREEN = frozenset({"success"})

#: Conclusions that prove nothing. A cancelled run was killed by the concurrency
#: group before it could judge anything; an empty string means no run was found
#: at all, which has several possible causes and is never evidence of any one
#: of them (see ``_commit_line``).
UNVERIFIED = frozenset({"cancelled", "skipped", "stale", "neutral", ""})

#: Conclusions that count as the gate having actually failed.
RED = frozenset({"failure", "timed_out", "action_required"})


@dataclass(frozen=True)
class Commit:
    """One commit on the default branch. Every list here is newest-first."""

    sha: str
    subject: str = ""
    trailers: str = ""
    pr: int | None = None

    @property
    def short(self) -> str:
        return self.sha[:8]

    @property
    def is_auto_revert(self) -> bool:
        return AUTO_REVERT_TRAILER in self.trailers


def parse_log(raw: str) -> list[Commit]:
    """Parse ``git log --format=LOG_FORMAT`` output into commits, newest first.

    Missing trailing fields are tolerated: a commit with no trailers at all still
    yields two fields rather than three on some git versions.
    """
    commits: list[Commit] = []
    for record in raw.split(_RECORD):
        record = record.strip("\n")
        if not record:
            continue
        sha, subject, trailers = (record.split(_FIELD) + ["", ""])[:3]
        commits.append(Commit(sha=sha, subject=subject, trailers=trailers))
    return commits


def render_commit_message(
    anchor_sha: str,
    failing_sha: str,
    span_shas: list[str],
    run_url: str = "",
) -> str:
    """Build the revert commit message, stamped with one trailer per commit.

    The ``Auto-Revert-Of:`` block **must** be the final paragraph. Git only reads
    trailers from the last paragraph of a message, so moving this block — or
    appending anything after it — makes :attr:`Commit.is_auto_revert` return False
    for every future run and quietly disables the loop guard. Note that
    ``Failing run:`` above is itself trailer-shaped and is correctly ignored
    precisely because it is not in the last paragraph.
    """
    lines = [
        f"revert: restore main to {anchor_sha[:8]} after CI went red",
        "",
        f"The CI gate failed at {failing_sha[:8]}. Reverting {len(span_shas)} commit(s)",
        "to put main back on its last commit with a green gate run.",
    ]
    if run_url:
        lines += ["", f"Failing run: {run_url}"]
    lines.append("")
    lines += [f"{AUTO_REVERT_TRAILER} {sha}" for sha in span_shas]
    return "\n".join(lines) + "\n"


@dataclass
class Decision:
    """What the automation should do, and why."""

    action: str  # "revert" | "report" | "none"
    reason: str
    failing_sha: str = ""
    anchor_sha: str = ""
    span: list[Commit] = field(default_factory=list)
    label: str = ""

    @property
    def span_shas(self) -> list[str]:
        return [c.sha for c in self.span]


def _run_order(run: dict) -> tuple[int, str]:
    """Sort key putting a SHA's runs oldest first.

    ``gh run list --json`` emits ``number`` (the REST API ``run_number``) and
    ``createdAt`` (``created_at``); either orders runs of one workflow. A run with
    neither sorts first, so it never wins over a run that has them.
    """
    number = run.get("number") or run.get("run_number") or 0
    created = run.get("createdAt") or run.get("created_at") or ""
    return (int(number), str(created))


def latest_conclusion_by_sha(runs: list[dict]) -> dict[str, str]:
    """Collapse a run list to one conclusion per head SHA, newest run winning.

    A re-run bumps ``run_attempt`` on the same run rather than creating a new one,
    but a SHA can still carry several runs (a ``workflow_dispatch`` alongside the
    ``push``, for instance). Runs are ordered by run number, then creation time
    (:func:`_run_order`), never by input order: ``gh run list`` is newest-first,
    so input order would make the OLDEST run win. The workflow must request
    ``number`` and ``createdAt`` in its ``--json`` list for this to hold.
    """
    return {sha: run.get("conclusion") or "" for sha, run in latest_run_by_sha(runs).items()}


def latest_run_by_sha(runs: list[dict]) -> dict[str, dict]:
    """Collapse a run list to the newest run per head SHA (:func:`_run_order`)."""
    latest: dict[str, dict] = {}
    for run in sorted(runs, key=_run_order):
        sha = run.get("headSha") or run.get("head_sha") or ""
        if sha:
            latest[sha] = run
    return latest


def find_anchor(commits: list[Commit], conclusions: dict[str, str]) -> int | None:
    """Index of the newest commit behind ``commits[0]`` with a green gate run.

    The failing commit cannot anchor itself even if some earlier attempt of its
    own run happened to be recorded green.
    """
    for index, commit in enumerate(commits[1:], start=1):
        if conclusions.get(commit.sha, "") in GREEN:
            return index
    return None


@dataclass(frozen=True)
class Triage:
    """What one auto-revert job does about main, whatever triggered it.

    action: "none" (nothing to do yet), "rerun" (re-run the failed jobs of
    ``run_id`` once: attempt 1 red), or "act" (attempt 2 or later red: decide
    and, if safe, revert, with ``failing_sha`` as the failure).
    """

    action: str
    reason: str
    run_id: int | None = None
    failing_sha: str = ""


_FULL_SHA = re.compile(r"[0-9a-f]{40}")


@dataclass(frozen=True)
class JobPlan:
    """What auto-revert.yml's steps do with a triage, as its step outputs.

    Every output the workflow branches on is produced here, by tested code: the
    YAML only executes it. ``act`` gates every step after triage (decide, mint,
    revert, issue); ``rerun`` gates the one re-run step.
    """

    act: bool
    rerun: bool
    run_id: str
    failing: str
    notice: str


def plan_job(event_name: str, tip_sha: str, triage: Triage) -> JobPlan:
    """Turn a triage into the job's outputs.

    - A workflow_dispatch acts on main's tip (decides, a dry run by default,
      as it always has) and never re-runs: it prints the triage so a person can read the
      decision on main's real state without anything being touched.
    - Otherwise "act" acts, "rerun" re-runs and nothing else does either.
    Malformed values never reach the shell: a run id that is not digits or a
    SHA that is not 40 lowercase hex raises, and so does "act" or "rerun"
    without a run id and a failing SHA.
    """
    if not _FULL_SHA.fullmatch(tip_sha):
        raise ValueError(f"tip is not a full SHA: {tip_sha!r}")
    if triage.failing_sha and not _FULL_SHA.fullmatch(triage.failing_sha):
        raise ValueError(f"failing is not a full SHA: {triage.failing_sha!r}")
    run_id = "" if triage.run_id is None else str(triage.run_id)
    if run_id and not run_id.isdigit():
        raise ValueError(f"run id is not a number: {run_id!r}")
    if triage.action not in ("none", "rerun", "act"):
        raise ValueError(f"unknown triage action {triage.action!r}")
    if event_name == "workflow_dispatch":
        # The failing_sha input's description promises main's tip when it is
        # empty, so a dispatch decides on the tip even when triage fell back to
        # the newest run on main. The run triage judged is the tip's only when
        # its SHA is the tip; otherwise its id (and the run link and failed-job
        # names the later steps derive from it) would describe another commit,
        # so it is left out.
        return JobPlan(
            True,
            False,
            run_id if triage.failing_sha == tip_sha else "",
            tip_sha,
            f"::notice::Manual dispatch: tip-driven triage says '{triage.action}' ({triage.reason}); "
            "deciding as dispatched (dry_run defaults to true), re-running nothing.",
        )
    if triage.action in ("act", "rerun") and not (run_id and triage.failing_sha):
        # triage_tip always names the run and its SHA for these; a run list
        # without databaseId or headSha must not become a re-run of "" or a
        # revert of nothing.
        raise ValueError(f"triage {triage.action!r} without a run id and a failing SHA")
    if triage.action == "act":
        return JobPlan(
            True,
            False,
            run_id,
            triage.failing_sha,
            f"::warning::Gate red on main at {triage.failing_sha[:8]} on a second attempt: this is not a flake.",
        )
    if triage.action == "rerun":
        return JobPlan(
            False,
            True,
            run_id,
            triage.failing_sha,
            f"::notice::Gate red on attempt 1 at {triage.failing_sha[:8]}: re-running the failed jobs of run {run_id} once.",
        )
    return JobPlan(False, False, run_id, triage.failing_sha, f"Nothing to do: {triage.reason}")


def triage_tip(tip_sha: str, runs: list[dict]) -> Triage:
    """Decide from main's tip, not from the run that triggered this job.

    auto-revert.yml runs in one concurrency group that keeps a single pending
    job, and a newer trigger replaces an older pending one. So any trigger can be
    dropped, including the attempt-1 red of the tip's own run, which is the one
    that asks for the flake re-run. Deciding from the trigger would then leave a
    red tip with no re-run and no revert. Deciding from the tip means the last
    surviving trigger of any burst sees the final state and handles it.

    ``runs`` is ci.yml's push runs on main (``gh run list --event push``), with
    databaseId, headSha, status, conclusion, attempt, number and createdAt. The
    target is the tip's newest run; if the tip has none (a ``[skip ci]`` commit,
    or GitHub has not created it yet), the newest run on main stands in, which is
    what a trigger from that run decided before. The apply step's tip re-check
    then refuses to revert anything that is not the tip, and the issue is filed.

    Invariants, each pinned by a test:
    - a run in progress or queued (including a re-run attempt) gets "none", so a
      second job evaluating the same red tip right after the first one asked for
      the re-run does nothing;
    - attempt 1 red gets "rerun", never "act";
    - only a completed red run on attempt 2 or later gets "act".
    """
    pushed = [r for r in runs if (r.get("headSha") or r.get("head_sha"))]
    if not pushed:
        return Triage("none", "no ci.yml push run on main in the list")
    on_tip = [r for r in pushed if (r.get("headSha") or r.get("head_sha")) == tip_sha]
    target = max(on_tip or pushed, key=_run_order)
    sha = target.get("headSha") or target.get("head_sha") or ""
    where = (
        "main's tip"
        if on_tip
        else f"the newest run on main ({sha[:8]}; the tip {tip_sha[:8]} has none)"
    )
    status = target.get("status") or ""
    conclusion = target.get("conclusion") or ""
    attempt = int(target.get("attempt") or target.get("run_attempt") or 1)
    run_id = target.get("databaseId") or target.get("id")
    if status != "completed":
        return Triage(
            "none",
            f"{where}: run {run_id} is {status or 'not completed'} (attempt {attempt}); its completion triggers this job again",
        )
    if conclusion not in RED:
        return Triage(
            "none",
            f"{where}: run {run_id} concluded {conclusion or 'nothing'} on attempt {attempt}",
        )
    if attempt == 1:
        return Triage(
            "rerun",
            f"{where}: run {run_id} red on attempt 1; re-running its failed jobs before blaming anyone",
            run_id=run_id,
            failing_sha=sha,
        )
    return Triage(
        "act",
        f"{where}: run {run_id} red on attempt {attempt}; this is not a flake",
        run_id=run_id,
        failing_sha=sha,
    )


def select_span(
    commits: list[Commit],
    conclusions: dict[str, str],
    max_span: int = 3,
    failed_jobs: list[str] | None = None,
    anchor_jobs: dict[str, str] | None = None,
) -> Decision:
    """Choose the commits to revert, given history newest-first from the failure.

    ``commits[0]`` must be the commit whose gate run failed. The returned span is
    every commit from there back to — but not including — the newest commit with a
    green gate run.

    Returns ``action == "report"`` rather than guessing whenever the span would be
    unsafe: no green anchor in the window, a span wider than ``max_span``, a
    previous auto-revert sitting inside the span, a span that is not exactly one
    PR, or an anchor whose run did not pass every job in ``failed_jobs``
    (``anchor_jobs`` maps the anchor run's job names to conclusions). Missing
    evidence counts as unclear: no failing job names or no anchor jobs is a
    report, never a revert.
    """
    if not commits:
        return Decision(action="none", reason="no commits supplied")

    failing = commits[0]

    anchor_index = find_anchor(commits, conclusions)

    if anchor_index is None:
        return Decision(
            action="report",
            reason=(
                f"no green commit in the {len(commits)} behind {failing.short} — "
                "cannot establish a last-known-good state to restore to"
            ),
            failing_sha=failing.sha,
            label="needs-manual-revert",
        )

    span = commits[:anchor_index]
    anchor = commits[anchor_index]

    already = [c for c in span if c.is_auto_revert]
    if already:
        shas = ", ".join(c.short for c in already)
        return Decision(
            action="report",
            reason=(
                f"span already contains an auto-revert ({shas}) — reverting a revert "
                "would loop, so a human needs to look at this"
            ),
            failing_sha=failing.sha,
            anchor_sha=anchor.sha,
            span=span,
            label="needs-manual-revert",
        )

    if len(span) > max_span:
        return Decision(
            action="report",
            reason=(
                f"span is {len(span)} commits (limit {max_span}) — too wide to revert "
                "unattended; the gate has probably been unverified for a while"
            ),
            failing_sha=failing.sha,
            anchor_sha=anchor.sha,
            span=span,
            label="needs-manual-revert",
        )

    prs = {c.pr for c in span}
    if None in prs or len(prs) != 1:
        named = sorted(f"#{p}" for p in prs if p is not None)
        unknown = sum(1 for c in span if c.pr is None)
        parts = named + ([f"{unknown} commit(s) with no PR"] if unknown else [])
        return Decision(
            action="report",
            reason=(
                f"span is not one PR ({', '.join(parts)}) — the culprit is unclear, "
                "so nothing was reverted; fix forward"
            ),
            failing_sha=failing.sha,
            anchor_sha=anchor.sha,
            span=span,
            label="needs-fix-forward",
        )

    jobs = [j for j in (failed_jobs or []) if j.strip()]
    if not jobs:
        return Decision(
            action="report",
            reason=(
                "the failing jobs are unknown, so the anchor cannot be shown to have "
                "passed them — the culprit is unclear; fix forward"
            ),
            failing_sha=failing.sha,
            anchor_sha=anchor.sha,
            span=span,
            label="needs-fix-forward",
        )
    proven = anchor_jobs or {}
    unproven = [j for j in jobs if proven.get(j) not in GREEN]
    if unproven:
        detail = ", ".join(f"`{j}` ({proven.get(j) or 'not run'})" for j in unproven)
        return Decision(
            action="report",
            reason=(
                f"the anchor {anchor.short} did not pass {detail}, so its green run "
                "does not clear the commits before the span — the culprit is unclear; "
                "fix forward"
            ),
            failing_sha=failing.sha,
            anchor_sha=anchor.sha,
            span=span,
            label="needs-fix-forward",
        )

    return Decision(
        action="revert",
        reason=(
            f"#{span[0].pr} is the only PR since {anchor.short}, whose gate run passed "
            f"every failing job; reverting just that PR"
        ),
        failing_sha=failing.sha,
        anchor_sha=anchor.sha,
        span=span,
    )


def _commit_line(commit: Commit, conclusions: dict[str, str]) -> str:
    verdict = conclusions.get(commit.sha, "")
    if verdict in GREEN:
        note = "gate green"
    elif verdict in RED:
        note = "**gate red**"
    elif not verdict:
        # Deliberately does NOT name a cause. A commit can have no run because
        # it carries a skip marker, because it was an interior commit of a
        # pushed range (GitHub only starts workflows for the tip), or because
        # CI simply has not started yet. Measured on 2026-08-21: issue #2652
        # blamed a skip marker on three commits that had none — all three were
        # interior commits of one rebase-merged PR. A bug report read at 3am
        # must not assert a cause it cannot know.
        note = "no gate run — never verified"
    else:
        note = f"gate `{verdict}` — never verified"
    pr = f" (#{commit.pr})" if commit.pr else ""
    return f"- `{commit.short}` {commit.subject}{pr} — {note}"


def render_issue_body(
    decision: Decision,
    conclusions: dict[str, str],
    run_url: str = "",
    failed_jobs: list[str] | None = None,
    revert_sha: str = "",
) -> str:
    """Render the Markdown body of the bug filed for a red default branch."""
    failed_jobs = failed_jobs or []
    lines: list[str] = []

    if decision.action == "revert":
        lines.append(
            f"The CI gate failed on `main` at `{decision.failing_sha[:8]}`. "
            f"{len(decision.span)} commit(s) were reverted automatically to restore "
            f"the branch to `{decision.anchor_sha[:8]}`."
        )
    else:
        lines.append(
            f"The CI gate failed on `main` at `{decision.failing_sha[:8]}`, and the "
            "branch was **not** reverted automatically."
        )
    lines += ["", f"**Why:** {decision.reason}", ""]

    if run_url:
        lines.append(f"**Failing run:** {run_url}")
    if failed_jobs:
        lines += ["", "**Failing jobs:**"] + [f"- `{job}`" for job in failed_jobs]
    if revert_sha:
        lines += ["", f"**Revert commit:** `{revert_sha[:8]}`"]
    lines.append("")

    if decision.span:
        heading = "Reverted commits" if decision.action == "revert" else "Suspect commits"
        lines += [f"### {heading}", ""]
        lines += [_commit_line(c, conclusions) for c in decision.span]
        lines.append("")

    if decision.action == "revert":
        lines.append(
            "To re-land: open a new PR with the original changes plus a fix. The "
            "revert is an ordinary commit — `git revert` it to recover the code."
        )
    else:
        lines.append(
            "Nothing was reverted. Fix forward on `main`, or revert the culprit by "
            "hand once it is known."
        )

    return "\n".join(lines)


def _load_commits(path: Path) -> list[Commit]:
    raw = json.loads(path.read_text(encoding="utf-8"))
    return [
        Commit(
            sha=item["sha"],
            subject=item.get("subject", ""),
            trailers=item.get("trailers", ""),
            pr=item.get("pr"),
        )
        for item in raw
    ]


def load_anchor_jobs(path: Path | None) -> dict[str, str]:
    """Read the anchor run's jobs as ``{name: conclusion}``; unreadable is empty.

    A matrix shard that ran more than once keeps its worst result, so a job name
    only counts as passed when every job of that name passed.
    """
    if path is None or not path.exists():
        return {}
    try:
        raw = json.loads(path.read_text(encoding="utf-8") or "[]")
    except ValueError:
        return {}
    jobs: dict[str, str] = {}
    for job in raw if isinstance(raw, list) else []:
        if not isinstance(job, dict) or not job.get("name"):
            continue
        name, verdict = str(job["name"]), job.get("conclusion") or ""
        if jobs.get(name, "success") in GREEN:
            jobs[name] = verdict
    return jobs


#: Heredoc delimiter for multi-line ``GITHUB_OUTPUT`` values.
_DELIM = "__AUTOREVERT_EOF__"


def _write_output(name: str, value: str) -> None:
    """Append one value to ``GITHUB_OUTPUT``, safely for multi-line content.

    Commit subjects reach this function unmodified, and a subject is attacker-
    controlled by anyone who can open a PR. A line equal to the heredoc delimiter
    would end the value early and let the rest be parsed as further outputs, so
    any such line is neutralised rather than trusted.
    """
    target = os.environ.get("GITHUB_OUTPUT")
    if not target:
        return
    if "\n" in value:
        safe = "\n".join(
            f"{line} " if line.strip() == _DELIM else line for line in value.split("\n")
        )
        payload = f"{name}<<{_DELIM}\n{safe}\n{_DELIM}\n"
    else:
        payload = f"{name}={value}\n"
    with Path(target).open("a", encoding="utf-8") as handle:
        handle.write(payload)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Auto-revert helper.")
    sub = parser.add_subparsers(dest="mode", required=True)

    decide = sub.add_parser("decide", help="select an auto-revert span")
    decide.add_argument("--commits", type=Path, required=True, help="JSON, newest first")
    decide.add_argument("--runs", type=Path, required=True, help="JSON gate run list")
    decide.add_argument("--max-span", type=int, default=3)
    decide.add_argument("--run-url", default="")
    decide.add_argument("--failed-jobs", default="", help="newline-separated job names")
    decide.add_argument(
        "--anchor-jobs",
        type=Path,
        default=None,
        help="JSON list of {name, conclusion} for the anchor run's jobs",
    )

    anc = sub.add_parser("anchor", help="print the anchor's gate run id, if any")
    anc.add_argument("--commits", type=Path, required=True, help="JSON, newest first")
    anc.add_argument("--runs", type=Path, required=True, help="JSON gate run list")

    # The revert commit message is generated here rather than in the workflow so
    # that the trailer the loop guard reads is produced by tested code.
    msg = sub.add_parser("commit-message", help="render the revert commit message")
    msg.add_argument("--anchor", required=True)
    msg.add_argument("--failing", required=True)
    msg.add_argument("--span", required=True, help="space-separated SHAs")
    msg.add_argument("--run-url", default="")

    tri = sub.add_parser("triage", help="decide from main's tip what this job does")
    tri.add_argument("--tip", required=True, help="main's tip SHA")
    tri.add_argument("--runs", type=Path, required=True, help="JSON ci.yml push runs on main")
    tri.add_argument("--event", required=True, help="github.event_name of this job")

    args = parser.parse_args(argv)

    if args.mode == "triage":
        t = triage_tip(args.tip, json.loads(args.runs.read_text(encoding="utf-8")))
        plan = plan_job(args.event, args.tip, t)
        _write_output("tip", args.tip)
        _write_output("action", t.action)
        _write_output("act", "true" if plan.act else "false")
        _write_output("rerun", "true" if plan.rerun else "false")
        _write_output("run_id", plan.run_id)
        _write_output("failing", plan.failing)
        server, repo = (
            os.environ.get("GITHUB_SERVER_URL", ""),
            os.environ.get("GITHUB_REPOSITORY", ""),
        )
        if plan.run_id and server and repo:
            _write_output("run_url", f"{server}/{repo}/actions/runs/{plan.run_id}")
        print(f"triage={t.action}")
        print(f"reason={t.reason}")
        print(plan.notice)
        return 0

    if args.mode == "commit-message":
        sys.stdout.write(
            render_commit_message(
                args.anchor, args.failing, args.span.split(), run_url=args.run_url
            )
        )
        return 0

    commits = _load_commits(args.commits)
    runs = json.loads(args.runs.read_text(encoding="utf-8"))
    conclusions = latest_conclusion_by_sha(runs)

    if args.mode == "anchor":
        index = find_anchor(commits, conclusions)
        run = latest_run_by_sha(runs).get(commits[index].sha, {}) if index else {}
        run_id = str(run.get("databaseId") or run.get("id") or "")
        print(run_id if run_id.isdigit() else "")
        return 0

    failed_jobs = [j for j in args.failed_jobs.splitlines() if j.strip()]
    decision = select_span(
        commits,
        conclusions,
        max_span=args.max_span,
        failed_jobs=failed_jobs,
        anchor_jobs=load_anchor_jobs(args.anchor_jobs),
    )

    body = render_issue_body(
        decision,
        conclusions,
        run_url=args.run_url,
        failed_jobs=failed_jobs,
    )

    _write_output("action", decision.action)
    _write_output("reason", decision.reason)
    _write_output("anchor", decision.anchor_sha)
    _write_output("failing", decision.failing_sha)
    _write_output("span", " ".join(decision.span_shas))
    _write_output("span_count", str(len(decision.span)))
    _write_output("label", decision.label)
    _write_output("issue_body", body)

    print(f"action={decision.action}")
    print(f"reason={decision.reason}")
    print(f"anchor={decision.anchor_sha or '(none)'}")
    print(f"span={' '.join(c.short for c in decision.span) or '(empty)'}")
    print()
    print(body)
    return 0


if __name__ == "__main__":
    sys.exit(main())
