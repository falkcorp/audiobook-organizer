#!/usr/bin/env python3
# file: scripts/deploy_rollback.py
# version: 1.3.0
# guid: 0d519d12-853d-4902-8896-8d5744a32cbd
# last-edited: 2026-11-18

"""`make rollback` and `make rollback-restore` (R1-27).

05-storage §5S.3.7 "The binary-swap guard", §5S.3.12 row `make
rollback-restore`, 09 §9.2.1 "Rollback", 09 §9.2.2.

Usage (the Makefile passes every value):
    deploy_rollback.py rollback --guard G --host H --bin B --db D --url U --unit N --timeout S
    deploy_rollback.py restore  --guard G --host H --bin B --db D --url U --unit N --timeout S [--archive NAME] [--release TAG]
    deploy_rollback.py deploy   --guard G --host H --bin B --db D --url U --unit N --timeout S --release TAG [--local-conf FILE]

The decisions are scripts/storage_format_guard.py's, loaded from --guard so
the recipe tests can run a mutated copy; every remote command is in its
`commands()`. Both flows first read the rollback helpers' config on the host
and refuse unless it names DEPLOY_BIN, DEPLOY_DB and DEPLOY_UNIT.

rollback:
  1. `<bin>.prev` exists; the guard passes (the in-flight probe, the store's
     levels against `.prev`'s).
  2. Match the unit type to `.prev` (unit-type helper), read the unit's
     InvocationID, install `.prev` with its unit and local.conf (install-staged rollback), restart.
  3. Wait (scripts/deploy_wait_ready.py) with that InvocationID, so the old
     process still serving after a restart that never ran is never called
     ready. A restart refused by sudo fails at once.

restore (make rollback-restore):
  1. `<bin>.prev` exists; the guard's read-only checks pass while the service
     still runs, so a refusal leaves it running: the probe, the source (the
     latest restorable checkpoint, or ROLLBACK_ARCHIVE, a file name in the
     helpers' archive_dir), `.prev`'s levels EQUAL to the source's.
     With RELEASE=<tag> (--release) there need be no `.prev`: after the
     source is read, the CURRENT binary's `updater fetch-release` downloads
     that release to the helpers' stage_bin, as the deploy user, with a
     scratch state directory (it reads no store); its levels must EQUAL the
     source's, and only then does the install-staged helper install it as
     `<bin>.prev` (replacing any `.prev`, which is the point of the flag).
     The fetch runs under a time limit (DEPLOY_FETCH_TIMEOUT, 1200 s). Any
     refusal before the install deletes the fetched file and leaves `.prev` as
     it was; after the install `.prev`'s levels are read again and held to the
     source's before anything is stopped.
  2. Match the unit type to `.prev` and read the InvocationID, still before
     the stop.
  3. Stop the unit; check it stays stopped; probe again.
  4. The CURRENT binary's `storage restore-offline` through the
     restore-offline helper (as the service user, in a transient unit that
     outlives a dropped connection). Its swap lock refuses while a service is
     running or starting; nothing retries it.
  5. Check the unit stayed stopped; install `.prev` and its environment (install-staged rollback);
     start; wait as above.

Every failure after the first change says what state the host is in (the
store, the binary, the unit, the unit type) and prints the exact commands
that finish or undo the rollback. Host text is printed with control
characters removed.

Exit status: 0 done; 1 refused or failed; 2 bad arguments; 78 the binary
refused the store or its configuration (from the wait). Standard library only. Tests:
scripts/tests/test_make_rollback.py.
"""

from __future__ import annotations

import argparse
import importlib.util
import json
import os
import re
import subprocess
import sys
from pathlib import Path
from types import ModuleType

sys.path.insert(0, str(Path(__file__).resolve().parent))
import deploy_generation_args  # noqa: E402
import deploy_wait_ready  # noqa: E402

# How long `updater fetch-release` may run on the host before the recipe gives
# up on it (DEPLOY_FETCH_TIMEOUT overrides, in seconds). The command bounds its
# own download (30 s without data, 15 min in all), so this is the ceiling for
# the ssh session around it: connection, download, self-test.
DEFAULT_FETCH_TIMEOUT = 1200.0


def fetch_timeout() -> float:
    raw = os.environ.get("DEPLOY_FETCH_TIMEOUT", "").strip()
    try:
        value = float(raw) if raw else DEFAULT_FETCH_TIMEOUT
    except ValueError:
        raise SystemExit(
            f"deploy_rollback: DEPLOY_FETCH_TIMEOUT {raw!r} is not a number of seconds"
        )
    if value <= 0:
        raise SystemExit("deploy_rollback: DEPLOY_FETCH_TIMEOUT must be above zero")
    return value


def check_facts(out: str) -> tuple[str | None, str, str]:
    """(levels, enforced, binary_enforced) from the helper's `check` line.

    Each key is anchored: `enforced=` must not be read out of
    `binary_enforced=`, whichever of the two the line prints first.
    levels is None when the line carries none; enforced is `unrecorded` and
    binary_enforced is `none` when theirs is absent."""
    gl = re.search(r"(?<![\w-])levels=(\S+)", out)
    ge = re.search(r"(?<![\w-])enforced=(\S+)", out)
    ob = re.search(r"(?<![\w-])binary_enforced=(\S+)", out)
    return (
        gl.group(1) if gl else None,
        ge.group(1) if ge else "unrecorded",
        ob.group(1) if ob else "none",
    )


def load_guard(path: str) -> ModuleType:
    spec = importlib.util.spec_from_file_location("storage_format_guard", path)
    if spec is None or spec.loader is None:
        raise SystemExit(f"deploy_rollback: cannot load the guard {path}")
    mod = importlib.util.module_from_spec(spec)
    # Registered before exec_module (the importlib recipe): the guard's
    # dataclasses, under `from __future__ import annotations`, look their
    # module up in sys.modules while it loads, and Python 3.12 fails with
    # AttributeError when it is absent. Removed again if the load fails.
    sys.modules[spec.name] = mod
    try:
        spec.loader.exec_module(mod)
    except BaseException:
        sys.modules.pop(spec.name, None)
        raise
    return mod


class Run:
    """One recipe run: the guard, the options, the host reads."""

    def __init__(self, guard: ModuleType, a: argparse.Namespace):
        self.g = guard
        self.a = a
        self.o = guard.Opts(
            host=a.host,
            db=a.db,
            bin=a.bin,
            unit=a.unit,
            archive=getattr(a, "archive", "") or "",
            release=getattr(a, "release", "") or "",
            env_gen=getattr(a, "env", "") or "",
        )
        self.get = guard.SSH(self.o)
        # RELEASE's file in stage_bin: fetched and not yet installed as .prev,
        # so every refusal in between deletes it.
        self.fetched = False
        # The source decide_restore read, kept when RELEASE fetches so that
        # .prev's levels can be held to it again after the install.
        self.src = None
        # True once install-staged prev has replaced <bin>.prev.
        self.installed = False

    def say(self, *lines: str, err: bool = False) -> None:
        for line in lines:
            print(self.g.clean(line), file=sys.stderr if err else sys.stdout, flush=True)

    def refuse(self, *lines: str) -> int:
        self.discard_fetched()
        self.say(*lines, err=True)
        return 1

    def discard_fetched(self) -> None:
        """Delete RELEASE's fetched file after a refusal (best effort: it is
        only a staged copy, and the next fetch replaces it)."""
        if not self.fetched:
            return
        self.fetched = False
        self.o.prev_path = ""
        self.g.run_remote(self.o.host, self.cmd("discard_fetched"), timeout=60)

    def cmd(self, key: str, name: str = "") -> str:
        return self.g.commands(self.o, name)[key]

    def ssh_line(self, key: str, name: str = "") -> str:
        """The command an operator types to run key by hand."""
        return f"ssh {self.o.host} '{self.cmd(key, name)}'"

    def act(self, key: str, stream: bool = False, timeout: float | None = 120):
        """Run a changing command (never cached)."""
        r = self.g.run_remote(self.o.host, self.cmd(key), timeout=timeout, stream=stream)
        if not stream:
            out = self.g.clean(r.stdout).rstrip()
            if out:
                self.say(*("   " + ln for ln in out.splitlines()))
        return r

    def start_current_lines(self) -> list[str]:
        """How to bring the service back on the CURRENT binary after the unit
        type was matched to .prev."""
        return [
            f"To start the service again on the current binary {self.o.bin}: "
            f"bash scripts/deploy-match-unit-type.sh {self.o.host} {self.o.bin} && {self.ssh_line('start')}"
        ]

    # --- steps shared by both flows

    def preflight(self) -> int:
        refusal = self.g.load_host_config(self.o, self.get)
        if refusal:
            return self.refuse(*refusal)
        if self.o.release and not self.o.stage_bin:
            return self.refuse(
                f"REFUSING: RELEASE={self.o.release} fetches the release to stage_bin, which {self.g.HOST_CONFIG} "
                f"on {self.o.host} does not set. Nothing was changed.",
                f"Set stage_bin there (the file make deploy uploads the binary to; {self.g.DOCS}).",
            )
        if not self.o.release and self.get("prev_exists").rc != 0:
            return self.refuse(
                f"REFUSING: no {self.o.bin}.prev on {self.o.host}: install the release to roll back to as "
                f"{self.o.bin}.prev first (make rollback-restore RELEASE=<tag> fetches and installs a "
                "release). Nothing was changed."
            )
        return 0

    def fetch_release(self, src) -> list[str]:
        """RELEASE: download the named release with the current binary into
        stage_bin and make it the binary whose levels are compared. Returns
        refusal lines, or none. The guard calls it once the source is read."""
        o = self.o
        self.say(
            f"→ Fetching release {o.release} with {o.bin} updater fetch-release (to {o.stage_bin}; "
            f"{o.bin}.prev is not touched until its levels are checked)..."
        )
        # A file left in stage_bin is the caller's from now on: a refusal
        # deletes it, whatever state the fetch left it in.
        self.fetched = True
        limit = fetch_timeout()
        r = self.act("fetch_release", stream=True, timeout=limit)
        if r.rc == 255:
            return [
                f"REFUSING: `{o.bin} updater fetch-release --version {o.release}` did not finish: the ssh "
                f"connection failed or the fetch ran past {limit:g}s (the command's own download "
                "bounds are 30 s without data and 15 min in all). Nothing was changed; "
                f"{o.bin}.prev is as it was.",
                f"Run it by hand to see why: {self.ssh_line('fetch_release')}",
            ]
        if r.rc != 0:
            return [
                f"REFUSING: `{o.bin} updater fetch-release --version {o.release}` failed (exit {r.rc}; its "
                f"message is above). Nothing was changed; {o.bin}.prev is as it was.",
                f"The release must exist in the app's release source with this platform's binary; "
                f"{o.bin} must be a build that has `updater fetch-release`.",
            ]
        o.prev_path = o.stage_bin
        self.src = src
        return []

    def prev_note(self) -> str:
        """RELEASE: after the install the old .prev is gone; every refusal
        from then on says so."""
        if not (self.o.release and self.installed):
            return ""
        return (
            f" {self.o.bin}.prev is now release {self.o.release}'s binary: the .prev that was there before is "
            "replaced."
        )

    def install_fetched(self) -> int:
        """RELEASE: install the fetched file, whose levels equal the source's,
        as <bin>.prev."""
        o = self.o
        self.say(f"→ Installing release {o.release} as {o.bin}.prev (install-staged prev)...")
        r = self.act("install_prev")
        if r.rc != 0:
            return self.refuse(
                f"REFUSING: installing release {o.release} as {o.bin}.prev failed ({self.g._cause(r)}). Nothing "
                f"was stopped or restored; {o.bin}.prev is unchanged.",
                f"The install-staged helper must be the one that has `prev` (deploy/rollback-helpers, {self.g.DOCS}): "
                "reinstall the helpers as root if it reports a usage error.",
            )
        # Installed: the staged copy has done its job (a deploy uploads a
        # fresh one), and the levels read from it are now read from .prev.
        self.discard_fetched()
        self.installed = True
        for key in ("prev_levels", "prev_format", "prev_caps"):
            self.get.cache.pop(key, None)
        # The levels were measured on stage_bin, and root copied whatever
        # stage_bin held when it ran (a make deploy upload can land in
        # between): measure .prev itself and hold it to the source again,
        # still before anything is stopped.
        prev, how = self.g.prev_vector(o, self.get)
        src = self.src
        if prev is None or (src is not None and self.g.differs(src.levels, prev)):
            seen = f"serves {self.g.fmt(prev)}" if prev is not None else f"cannot be read ({how})"
            want = f", the {src.describe} is at {self.g.fmt(src.levels)}" if src is not None else ""
            return self.refuse(
                f"REFUSING: after the install, {o.bin}.prev {seen}{want}. The file in stage_bin changed between "
                f"the check and the install (a make deploy upload?). Nothing was stopped or restored; "
                f"{o.bin}.prev is now that file and the .prev that was there before is replaced.",
                f"Run make rollback-restore RELEASE={o.release} again (it fetches and checks again), or install "
                f"the release you want as {o.bin}.prev by hand.",
            )
        return 0

    def check_env(self, staged: bool = False) -> int:
        """Before anything is stopped or changed: the environment (unit and
        local.conf) kept for the binary that is, or is about to be, <bin>.prev
        must exist, be valid and belong to it, found by that binary's sha256.
        staged: RELEASE= asks about the fetched file in stage_bin BEFORE it
        replaces .prev, so a refusal leaves .prev as it was. Asked again after
        the install, the helper's answer carries the hash of .prev that the
        swap then holds it to, so a deploy landing in between is refused."""
        o = self.o
        key = "env_check_staged" if staged else "env_check"
        self.say(
            f"→ Checking the unit and local.conf kept for {o.stage_bin if staged else o.bin + '.prev'}"
            f" (install-staged rollback check)..."
        )
        r = self.g.run_remote(o.host, self.cmd(key), timeout=120)
        out = self.g.clean(r.stdout)
        m = self.g.re.search(r"current_prev_sha256=([0-9a-f]{64})", out)
        if r.rc != 0 or not m:
            # The helper's own refusal names the kept generations and the
            # override: print all of it (it prints no file content), not the
            # 200-character cut the other steps use.
            lines = [ln.strip()[:1500] for ln in self.g.clean(r.stderr).splitlines() if ln.strip()]
            why = (
                f"exit {r.rc}; " + " | ".join(lines[-6:])
                if r.rc != 0 and lines
                else self.g._cause(r)
                if r.rc != 0
                else "the helper's answer carried no hash"
            )
            what = f"the release fetched to {o.stage_bin}" if staged else f"{o.bin}.prev"
            return self.refuse(
                f"REFUSING: the environment kept for {what} cannot be restored with it ({why}). "
                f"Nothing was stopped, restored or swapped; {o.unit} still runs the current binary and its "
                f"current unit and local.conf.{self.prev_note()}",
                "A rollback that put back the binary alone would start the previous build under the NEW "
                "environment (dropped settings, an open peer allowlist). The kept environment is written by "
                f"`make deploy` through the helpers, one per binary; a {o.bin}.prev installed any other way "
                f"has none. `make rollback-check` lists what is kept ({self.g.DOCS}).",
                *(
                    []
                    if o.env_gen
                    else [
                        "If the helper says no environment is kept for this binary, and an earlier "
                        "release's kept environment is the one it needs (a RELEASE= binary built elsewhere "
                        "never has the hash of the build that was deployed): ROLLBACK_ENV=<that "
                        "generation's sha256>."
                    ]
                ),
            )
        if o.env_gen:
            levels, ge_v, own_e = check_facts(out)
            kept = None if levels is None or levels == "unrecorded" else self.kept_levels(levels)
            # The enforced flag is compared on its own: it needs no store levels,
            # so a generation kept without them is still refused when it
            # certainly does not fit the binary.
            if own_e in ("0", "1") and ge_v in ("0", "1") and own_e != ge_v:
                names = (
                    "the new names, which a binary that predates the config flip does not read"
                    if ge_v == "1"
                    else "the old names, which a binary that enforces the retired-name list ignores"
                )
                return self.refuse(
                    f"REFUSING: ROLLBACK_ENV names the environment of a build that "
                    f"{'enforces' if ge_v == '1' else 'does not enforce'} the retired-name "
                    f"list, but {o.prev} {'enforces it' if own_e == '1' else 'does not'}: that "
                    f"environment sets {names}. Nothing was stopped or changed.{self.prev_note()}",
                    "`make rollback-check` lists the kept generations with their enforced flag.",
                )
            if kept is None or ge_v == "unrecorded":
                # Nothing to compare: the named generation was kept without the
                # facts a deploy measures (the build it belonged to went in by
                # hand, or the recipe passed none). The operator named it, so
                # this does not stop the rollback, but it is said loudly, here
                # and not only in the helper's output.
                self.say(
                    f"   WARNING: ROLLBACK_ENV {o.env_gen[:12]}... was kept with no recorded "
                    f"{'store levels' if kept is None else 'enforced flag'}"
                    f"{' and no enforced flag' if kept is None and ge_v == 'unrecorded' else ''}"
                    f": nothing checks that {o.prev} fits that environment. Confirm it by hand "
                    "(the version it reads its settings from, and the names in the kept local.conf) "
                    "before you rely on this rollback."
                )
            elif ge_v == "1" and own_e != "1":
                self.say(
                    f"   NOTE: ROLLBACK_ENV {o.env_gen[:12]}... is the environment of a build that "
                    "enforces the retired-name list: it sets the NEW names. The recipe cannot tell "
                    f"whether {o.prev} reads them (it has no recorded enforced flag of its own); "
                    "restoring it under a binary that predates them starts that binary without its settings."
                )
            prev, how = self.g.prev_vector(o, self.get)
            if prev is None:
                return self.refuse(
                    f"REFUSING: cannot tell which store levels {o.prev} serves ({how}), so ROLLBACK_ENV "
                    f"{o.env_gen[:12]}... cannot be checked against them. Nothing was stopped or "
                    f"changed.{self.prev_note()}"
                )
            if kept is not None and self.g.differs(kept, prev):
                return self.refuse(
                    f"REFUSING: ROLLBACK_ENV names the environment of a binary that served "
                    f"{self.g.fmt(kept)}, but {o.prev} serves {self.g.fmt(prev)}: it is not the "
                    f"environment this binary needs. Nothing was stopped or changed.{self.prev_note()}",
                    "`make rollback-check` lists the kept generations with the levels each served.",
                )
        o.prev_sha256 = m.group(1)
        self.say("   " + out.strip().splitlines()[-1] if out.strip() else "")
        return 0

    @staticmethod
    def kept_levels(text: str) -> dict[str, int]:
        """The helper's `owner=level,owner=level` (or `.`, every owner at 0)."""
        if text == ".":
            return {}
        return {k: int(v) for k, _, v in (part.partition("=") for part in text.split(","))}

    def match_unit_type(self, subject: str = "") -> int:
        """subject: what the type is matched to, "" for .prev (the fetched
        file of a deploy-release is not .prev yet)."""
        caps = self.get("prev_caps")
        notify = caps.rc == 0 and "sd_notify" in self.g.clean(caps.stdout).split()
        kind = "notify" if notify else "simple"
        self.say(
            f"→ Matching the service type to {subject or self.o.bin + '.prev'} ("
            + (
                "it reports sd_notify: Type=notify"
                if notify
                else "no sd_notify: Type=simple drop-in"
            )
            + ")..."
        )
        r = self.act(f"unit_type_{kind}")
        if r.rc != 0:
            return self.refuse(
                f"REFUSING: matching the unit type failed ({self.g._cause(r)}). Nothing was stopped, restored "
                f"or swapped.{self.prev_note()}",
                f"It runs `{self.cmd('unit_type_' + kind)}`: check the unit-type helper and its sudoers line "
                f"({self.g.DOCS}).",
            )
        return 0

    def invocation(self) -> tuple[str | None, str]:
        r = self.get("invocation")
        if r.rc != 0:
            return None, self.g._cause(r)
        return self.g.clean(r.stdout).strip(), ""

    def wait(self, previous: str) -> int:
        return deploy_wait_ready.wait(
            self.a.url, self.a.timeout, self.o.host, self.o.unit, previous
        )


def rollback(run: Run) -> int:
    o = run.o
    run.say(f"→ Rolling back {o.bin} on {o.host}...")
    if run.preflight():
        return 1
    ignore = os.environ.get("ROLLBACK_IGNORE_FORMAT", "").strip() == "1"
    code, lines = run.g.decide_rollback(o, run.get, ignore)
    run.say(*lines, err=code != 0)
    if code:
        return 1
    if run.check_env():
        return 1
    if run.match_unit_type():
        return 1
    previous, err = run.invocation()
    if previous is None:
        return run.refuse(
            f"REFUSING: cannot read {o.unit}'s InvocationID ({err}), which the wait needs to tell the restarted "
            f"process from the old one. Nothing was swapped; the unit type now matches {o.bin}.prev.",
            *run.start_current_lines(),
        )
    swap = run.act("swap_env")
    if swap.rc != 0:
        return run.refuse(
            f"ERROR: installing {o.bin}.prev with its unit and local.conf failed ({run.g._cause(swap)}); "
            f"if that says the rollback was interrupted, run make rollback again, which finishes it. {o.bin} is "
            f"as the helper left it and "
            f"{o.unit} was not restarted; the unit type now matches {o.bin}.prev, so match it back before the "
            f"next restart: bash scripts/deploy-match-unit-type.sh {o.host} {o.bin}"
        )
    restart = run.act("restart")
    if restart.rc != 0:
        if restart.sudo_refused:
            return run.refuse(
                f"ERROR: {o.bin} is now the previous binary, but {o.unit} was not restarted: sudo refused "
                f"`{run.cmd('restart')}` ({run.g._cause(restart)}). The OLD process is still the one serving.",
                f"Restart it by hand: {run.ssh_line('restart')} (and add its sudoers line, {run.g.DOCS}).",
            )
        run.say(
            f"   systemctl restart reported a failure ({run.g._cause(restart)}); the wait reads the unit and "
            "names the cause."
        )
    run.say(
        f"→ Restarted on the previous binary; waiting for /health to report ready ({run.a.timeout:g}s after "
        "the unit leaves activating)..."
    )
    rc = run.wait(previous)
    if rc != 0:
        run.refuse(
            f"ERROR: the swap is done ({o.bin} is the previous binary; the replaced one is {o.bin}.rolled-back), "
            "but the server did not report ready (the reason is above). A previous binary older than readiness "
            "reporting has no ready field; check it by hand."
        )
        return rc
    run.say(f"✅ Rolled back {o.bin} to the previous version and restarted.")
    return 0


def restore(run: Run) -> int:
    o = run.o
    run.say(
        f"→ Rollback-restore of {o.db} on {o.host}{' from ' + o.archive if o.archive else ''}"
        f"{' with release ' + o.release if o.release else ''}..."
    )
    if run.preflight():
        return 1
    code, lines, restore_cmd = run.g.decide_restore(
        o, run.get, fetch=run.fetch_release if o.release else None
    )
    if code:
        run.refuse(*lines)
        return 1
    run.say(*lines)
    # A restore from an earlier run (lost to an ssh drop) may still be
    # running: refuse before anything here stops or changes the service.
    r = run.get("restore_unit")
    earlier = run.g.clean(r.stdout).strip()
    if r.rc != 0 or earlier not in ("inactive", "failed"):
        if r.rc != 0 or not earlier:
            return run.refuse(
                f"REFUSING: cannot read {run.g.TRANSIENT_UNIT}.service's state ({run.g._cause(r)}), so whether an "
                "earlier restore is still running is unknown. Nothing was stopped or changed."
            )
        return run.refuse(
            f"REFUSING: an earlier restore is still running on the host as {run.g.TRANSIENT_UNIT}.service "
            f"(ActiveState={earlier}): do NOT start {o.unit} until it has finished. Nothing was stopped or changed.",
            *run.g.restore_check_lines(o),
            f"If it succeeded, finish with: {run.ssh_line('swap_env')} && {run.ssh_line('start')}",
            "If it failed, run make rollback-restore again once it has ended.",
        )
    if o.release:
        # Before .prev is replaced: a refusal here leaves it, and its
        # environment, exactly as they were.
        if run.check_env(staged=True):
            return 1
        if run.install_fetched():
            return 1
    if run.check_env():
        return 1
    if run.match_unit_type():
        return 1
    previous, err = run.invocation()
    if previous is None:
        return run.refuse(
            f"REFUSING: cannot read {o.unit}'s InvocationID ({err}). Nothing was stopped or restored; the unit "
            f"type now matches {o.bin}.prev.{run.prev_note()}",
            *run.start_current_lines(),
        )
    unit_type_note = f"the unit type matches {o.bin}.prev" + run.prev_note()
    run.say(f"→ Stopping {o.unit}...")
    stop = run.act("stop")
    if stop.rc != 0:
        state, seen = run.g.unit_state(o, run.g.SSH(o))
        return run.refuse(
            f"ERROR: could not stop {o.unit} ({run.g._cause(stop)}); it now reads {seen}. Nothing was restored "
            f"and {o.bin} is still the current binary; {unit_type_note}.",
            *run.start_current_lines(),
        )
    stopped = run.g.check_stopped(o, run.g.SSH(o))
    if stopped:
        return run.refuse(
            *stopped,
            f"Nothing was restored and {o.bin} is still the current binary; {unit_type_note}. Find what started "
            f"it (systemctl status {o.unit}), stop it, and run make rollback-restore again.",
            *run.start_current_lines(),
        )
    probe = run.g.check_inflight(o, run.g.SSH(o))
    if probe:
        return run.refuse(
            *probe,
            f"{o.unit} is stopped and nothing was restored; {unit_type_note}.",
            *run.start_current_lines(),
        )
    run.say(f"→ Restoring with the current binary: {restore_cmd}")
    r = run.g.run_remote(o.host, restore_cmd, timeout=None, stream=True)
    if r.rc == 255:
        return run.refuse(
            f"ERROR: the connection to {o.host} dropped during the restore. The restore keeps running on the host "
            f"as {run.g.TRANSIENT_UNIT}.service: do NOT start {o.unit} until it has finished.",
            *run.g.restore_check_lines(o),
            f"If it succeeded, finish with: {run.ssh_line('swap_env')} && {run.ssh_line('start')}",
            f"If it failed, {o.bin} is still the current binary and {unit_type_note}.",
            *run.start_current_lines(),
        )
    if r.rc != 0:
        return run.refuse(
            f"ERROR: storage restore-offline failed (exit {r.rc}; its message is above) and was not retried. "
            f"{o.unit} is stopped, {o.bin} is still the current binary, and {unit_type_note}. A swap the restore "
            "had begun is finished or undone by its journal at the next start.",
            f"If it says the service is running or starting, something started {o.unit} during the rollback: "
            f"find it (systemctl status {o.unit}), stop it, and run make rollback-restore again.",
            *run.start_current_lines(),
        )
    after = run.g.check_stopped(o, run.g.SSH(o))
    if after:
        return run.refuse(
            *after,
            f"The store is already restored from the {'archive' if o.archive else 'checkpoint'}, but {o.bin} is "
            f"still the current binary: if it is running, it opens the restored store and migrates it again.",
            f"Stop it ({run.ssh_line('stop')}) and run make rollback: it swaps {o.bin}.prev in while the store is "
            "still at .prev's levels, and refuses if the current binary already migrated it (then run make "
            "rollback-restore again).",
        )
    swap = run.act("swap_env")
    if swap.rc != 0:
        return run.refuse(
            f"ERROR: the store is restored, but installing {o.bin}.prev and its unit and local.conf failed "
            f"({run.g._cause(swap)}). {o.unit} is "
            f"stopped and {o.bin} is still the current binary: do not start {o.unit} now, the current binary "
            "would migrate the restored store again.",
            f"Fix the cause, then finish with: {run.ssh_line('swap_env')} && {run.ssh_line('start')}",
        )
    start = run.act("start")
    if start.rc != 0:
        if start.sudo_refused:
            return run.refuse(
                f"ERROR: the store is restored and {o.bin} is the previous binary, but sudo refused the start "
                f"({run.g._cause(start)}); {o.unit} is stopped.",
                f"Start it: {run.ssh_line('start')} (and add its sudoers line, {run.g.DOCS}).",
            )
        run.say(
            f"   systemctl start reported a failure ({run.g._cause(start)}); the wait reads the unit and names "
            "the cause."
        )
    run.say(
        f"→ Started the previous binary on the restored store; waiting for /health to report ready "
        f"({run.a.timeout:g}s after the unit leaves activating)..."
    )
    rc = run.wait(previous)
    if rc != 0:
        run.refuse(
            f"ERROR: the restore and the swap are done ({o.bin} is the previous binary; the replaced one is "
            f"{o.bin}.rolled-back), but the server did not report ready (the reason is above)."
        )
        return rc
    run.say(
        f"✅ Restored {o.db} and rolled {o.bin} back to the previous binary. Repeat any credential revocations "
        "made since the restored point."
    )
    return 0


def installed_version(run: Run, key: str) -> tuple[str | None, str]:
    """(version, why not) from `<binary> --version-json` on the host."""
    r = run.g.run_remote(run.o.host, run.cmd(key), timeout=60)
    if r.rc != 0:
        return None, run.g._cause(r)
    try:
        doc = json.loads(run.g.clean(r.stdout))
    except ValueError:
        return None, "its answer is not JSON"
    v = doc.get("version") if isinstance(doc, dict) else None
    if not isinstance(v, str) or not v:
        return None, "its answer has no version"
    return v, ""


def same_version(got: str, tag: str) -> bool:
    """A tag and a reported version are the same release with or without the
    leading v (as `make deploy`'s own check reads them)."""
    return got.removeprefix("v") == tag.removeprefix("v")


def upload_local_conf(run: Run, path: str) -> int:
    """Upload the local file to stage_local_conf and install it through the
    helper. Returns 0, or 1 after printing what state the host is in."""
    o = run.o
    run.say(
        f"→ Uploading {path} to {o.stage_local_conf} and rendering it as the local.conf drop-in..."
    )
    try:
        r = subprocess.run(  # noqa: S603 (argv, no shell on this side)
            ["scp", *run.g.SSH_OPTS, path, f"{o.host}:{o.stage_local_conf}"],
            capture_output=True,
            text=True,
            timeout=120,
            check=False,
        )
        failed = "" if r.returncode == 0 else f"scp exit {r.returncode}: {r.stderr.strip()[:200]}"
    except (OSError, subprocess.TimeoutExpired) as e:
        failed = f"scp did not run ({type(e).__name__})"
    if failed:
        return run.refuse(
            f"ERROR: uploading {path} to {o.host} failed ({failed}). The unit was installed from the helper "
            f"bundle; the binary and local.conf were not replaced and {o.unit} was not restarted."
        )
    r2 = run.act("install_local_conf")
    if r2.rc != 0:
        return run.refuse(
            f"ERROR: installing local.conf through the helper failed ({run.g._cause(r2)}). The unit was "
            f"installed; local.conf and the binary were not replaced and {o.unit} was not restarted."
        )
    return 0


def deploy(run: Run) -> int:
    o = run.o
    local_conf = run.a.local_conf
    run.say(f"→ Deploying release {o.release} to {o.bin} on {o.host} (no local build)...")
    if local_conf and not os.path.isfile(local_conf):
        return run.refuse(
            f"REFUSING: --local-conf {local_conf} is not a file. Nothing was changed."
        )
    if run.preflight():
        return 1
    if local_conf and not o.stage_local_conf:
        return run.refuse(
            f"REFUSING: {local_conf} would be uploaded, but {run.g.HOST_CONFIG} on {o.host} does not set "
            f"stage_local_conf. Nothing was changed.",
            f"Set stage_local_conf there (the file make deploy uploads local.conf to; {run.g.DOCS}).",
        )
    probe = run.g.check_inflight(o, run.get)
    if probe:
        return run.refuse(*probe)
    refusal = run.fetch_release(None)
    if refusal:
        return run.refuse(*refusal)
    got, why = installed_version(run, "stage_version")
    if got is None:
        return run.refuse(
            f"REFUSING: cannot read the version of the file fetched to {o.stage_bin} ({why}), so it cannot be "
            f"told from another release. It is deleted; nothing was changed."
        )
    if not same_version(got, o.release):
        return run.refuse(
            f"REFUSING: RELEASE={o.release} fetched a binary that reports version {got}. It is deleted; "
            "nothing was changed."
        )
    sha = run.g.clean(run.get("stage_sha256").stdout).strip()
    if not re.fullmatch(r"[0-9a-f]{64}", sha):
        return run.refuse(
            f"REFUSING: cannot hash the file fetched to {o.stage_bin}. It is deleted; nothing was changed."
        )
    words = deploy_generation_args.assemble(o.host, o.stage_bin, sha, "-", 30.0)
    run.say(f"→ Fetched {o.release}: sha256 {sha[:12]}..., version {got}.")
    unit = run.act("install_unit")
    if unit.rc != 0:
        return run.refuse(
            f"ERROR: installing the unit from the helper bundle failed ({run.g._cause(unit)}). The binary "
            f"was not replaced and {o.unit} was not restarted. The fetched file is deleted."
        )
    if local_conf and upload_local_conf(run, local_conf):
        return 1
    if run.match_unit_type(f"the fetched {o.release}"):
        return 1
    previous, err = run.invocation()
    if previous is None:
        return run.refuse(
            f"REFUSING: cannot read {o.unit}'s InvocationID ({err}), which the wait needs to tell the "
            f"restarted process from the old one. The binary was not replaced; the unit and its type now "
            f"match {o.release}.",
            *run.start_current_lines(),
        )
    install = run.g.run_remote(
        o.host, run.cmd("install_binary") + " " + " ".join(words), timeout=120
    )
    if install.rc != 0:
        return run.refuse(
            f"ERROR: installing {o.release} as {o.bin} failed ({run.g._cause(install)}). {o.unit} was not "
            f"restarted and still runs what it ran; the unit and its type now match {o.release}, so match "
            f"them back before the next restart: bash scripts/deploy-match-unit-type.sh {o.host} {o.bin}"
        )
    run.discard_fetched()
    restart = run.act("restart")
    if restart.rc != 0:
        if restart.sudo_refused:
            return run.refuse(
                f"ERROR: {o.bin} is now release {o.release} (the replaced binary is {o.bin}.prev), but "
                f"{o.unit} was not restarted: sudo refused `{run.cmd('restart')}` ({run.g._cause(restart)}). "
                "The OLD process is still the one serving.",
                f"Restart it by hand: {run.ssh_line('restart')} (and add its sudoers line, {run.g.DOCS}).",
            )
        run.say(
            f"   systemctl restart reported a failure ({run.g._cause(restart)}); the wait reads the unit and "
            "names the cause."
        )
    run.say(
        f"→ Restarted on {o.release}; waiting for /health to report ready ({run.a.timeout:g}s after the "
        "unit leaves activating)..."
    )
    rc = run.wait(previous)
    if rc != 0:
        run.refuse(
            f"ERROR: {o.release} is installed ({o.bin}.prev is the binary it replaced), but the server did "
            "not report ready (the reason is above). `make rollback` goes back to .prev with its unit and "
            "local.conf unless the store was already migrated (it then names make rollback-restore)."
        )
        return rc
    now, why = installed_version(run, "bin_version")
    if now is None or not same_version(now, o.release):
        return run.refuse(
            f"ERROR: {o.unit} is ready, but {o.bin} reports "
            f"{'no version (' + why + ')' if now is None else 'version ' + now}, not {o.release}."
        )
    run.say(
        f"✅ Deployed {o.release} to {o.bin} on {o.host} and restarted. The replaced binary is "
        f"{o.bin}.prev: `make rollback` puts it back with its unit and local.conf."
    )
    return 0


def check(run: Run) -> int:
    """`make rollback-check`: read-only. What environment generations the host
    keeps (one per binary, by sha256, with the version and store levels the
    deploy recorded) and which one the current <bin>.prev matches. Changes
    nothing, stops nothing, fetches nothing."""
    o = run.o
    refusal = run.g.load_host_config(o, run.get)
    if refusal:
        return run.refuse(*refusal)
    run.say(f"→ Kept environments on {o.host} (install-staged rollback list; read-only)...")
    r = run.get("env_list")
    if r.rc != 0:
        return run.refuse(
            f"REFUSING: reading the kept environments failed ({run.g._cause(r)}). Nothing was changed.",
            f"It runs `{run.cmd('env_list')}`: check the install-staged helper and its sudoers line "
            f"({run.g.DOCS}).",
        )
    run.say(*("   " + ln for ln in run.g.clean(r.stdout).strip().splitlines()))
    run.say(
        "A rollback restores the generation whose sha256 is the binary's own. When .prev has none "
        "(`generation=none` above), name the one it needs: ROLLBACK_ENV=<sha256> make rollback."
    )
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="mode", required=True)
    for mode in ("rollback", "restore", "deploy"):
        p = sub.add_parser(mode)
        p.add_argument("--guard", required=True)
        p.add_argument("--host", required=True)
        p.add_argument("--bin", required=True)
        p.add_argument("--db", required=True)
        p.add_argument("--url", required=True)
        p.add_argument("--unit", default="audiobook-organizer.service")
        p.add_argument("--timeout", type=float, default=300.0)
        if mode == "restore":
            p.add_argument("--archive", default="")
        if mode in ("restore", "deploy"):
            p.add_argument("--release", default="", required=mode == "deploy")
        if mode == "deploy":
            p.add_argument(
                "--local-conf", default="", help="upload this file as the local.conf drop-in"
            )
        p.add_argument(
            "--env",
            default="",
            help="'' or the sha256 of a kept environment generation (ROLLBACK_ENV)",
        )
    p = sub.add_parser("check")
    for flag in ("--guard", "--host", "--bin", "--db"):
        p.add_argument(flag, required=True)
    p.add_argument("--unit", default="audiobook-organizer.service")
    p.add_argument("--url", default="")
    p.add_argument("--timeout", type=float, default=300.0)
    p.add_argument("--env", default="")
    a = parser.parse_args(argv)
    guard = load_guard(a.guard)
    for k in ("host", "bin", "db", "unit", "url"):
        setattr(a, k, getattr(a, k).strip())
    if a.mode == "restore":
        a.archive = a.archive.strip()
    if a.mode in ("restore", "deploy"):
        a.release = a.release.strip()
    if a.mode == "deploy":
        a.local_conf = a.local_conf.strip()
    if a.mode == "deploy" and not a.release:
        print("deploy_rollback: deploy needs RELEASE=<tag>", file=sys.stderr)
        return 2
    a.env = a.env.strip()
    if a.env == "snapshot":
        print(
            "deploy_rollback: ROLLBACK_ENV=snapshot is gone: it paired whatever environment was kept "
            "with whatever binary was .prev. Name the generation instead, ROLLBACK_ENV=<sha256> "
            "(make rollback-check lists them)",
            file=sys.stderr,
        )
        return 2
    if a.env and not re.fullmatch(r"[0-9a-f]{64}", a.env):
        print(
            "deploy_rollback: ROLLBACK_ENV must be empty or the 64-digit sha256 of a kept generation",
            file=sys.stderr,
        )
        return 2
    run = Run(guard, a)
    bad = guard._validate(run.o)
    if bad or a.timeout < 0:
        print(f"deploy_rollback: {bad or 'timeout must not be negative'}", file=sys.stderr)
        return 2
    if a.mode == "check":
        return check(run)
    return {"rollback": rollback, "restore": restore, "deploy": deploy}[a.mode](run)


if __name__ == "__main__":
    sys.exit(main())
