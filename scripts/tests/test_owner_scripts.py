# file: scripts/tests/test_owner_scripts.py
# version: 0.1.0
# guid: 4f8b2d17-6a93-4c50-b1e8-d07a5c39e6f2
# last-edited: 2026-11-22

"""Tests for the owner's scripts in deploy/owner/ (R2 runbook: P6 and Step 0).

Each script runs for real, as bash, in a sandbox: the host's rollback.conf, the
rollback helpers (the real ones, laid out by test_make_rollback.FakeHost), a
home directory, and a PATH whose first entries are small shims for the tools a
Linux host has and this machine may not (`stat -c`, `sudo`, `systemctl`). The
scripts hold fixed paths (/etc/..., /usr/local/libexec/...), so a test runs a
copy with those constants rewritten to the sandbox; every rewrite is asserted to
have matched exactly once, so a script that renames a constant fails here
instead of being tested against the wrong path. Nothing touches a real host.
Fixtures use Batman names only.

Run with:
    python3 -m unittest scripts.tests.test_owner_scripts -v
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from test_make_rollback import REPO_ROOT, FakeHost  # noqa: E402

OWNER = REPO_ROOT / "deploy" / "owner"
CONF_REAL = "/etc/audiobook-organizer/rollback.conf"
LIBDIR_REAL = "/usr/local/libexec/audiobook-organizer/rollback"
ROBIN = b"robin".hex()
BATGIRL = b"batgirl".hex()
SECRET = b"alfred-pennyworth-credential-hash"
SECRET_B64 = base64.b64encode(SECRET).decode()
REQUEST = "aorg-cutover-blockers-request.json"
LIST_TEXT = f"users step=books reason=bad-hash keyhex={ROBIN}\n1 blocking row(s)."
ROWS = json.dumps([{"key": ROBIN, "value": SECRET_B64}])
SHA = "b" * 64
STAMP = "20261122T010203Z"
STUBS = (
    "export-keyring",
    "export-install-secrets",
    "cutover-blockers-list",
    "cutover-blockers-apply",
)
# Unrelated sudoers lines after the grants: enough bytes (~1 MB) to outrun any pipe buffer.
LONG_LISTING = 20000

_PY = sys.executable
_STAT = f"""#!{_PY}
import os, sys
a = [x for x in sys.argv[1:] if x not in ("--", "-L")]
st = os.stat(a[-1])
uid = str(st.st_uid)
if os.environ.get("SHIM_FAKE_UID_FOR") and os.environ["SHIM_FAKE_UID_FOR"] in a[-1]:
    uid = "4242"
print(a[1].replace("%a", oct(st.st_mode & 0o7777)[2:]).replace("%s", str(st.st_size)).replace("%u", uid).replace("%i", str(st.st_ino)))
"""

# install(1) that, when SHIM_RACE_FILE is set, makes that file right after installing:
# a stand-in for another process creating the fixed request name mid-run.
_INSTALL = f"""#!{_PY}
import os, subprocess, sys
r = subprocess.run(["/usr/bin/install", *sys.argv[1:]]).returncode
corrupt = os.environ.get("SHIM_INSTALL_CORRUPT")
if corrupt and r == 0 and corrupt in sys.argv[-1]:
    # Same size, different bytes: only a hash check can notice.
    data = bytearray(open(sys.argv[-1], "rb").read())
    data[0] ^= 1
    with open(sys.argv[-1], "wb") as f:
        f.write(data)
race = os.environ.get("SHIM_RACE_FILE")
if race and r == 0:
    with open(race, "w") as f:
        f.write("RACE")
    os.chmod(race, 0o600)
sys.exit(r)
"""
_SUDO = f"""#!{_PY}
import os, sys
a = sys.argv[1:]
with open(os.environ["SHIM_LOG"], "a") as f:
    f.write("sudo " + " ".join(a) + "\\n")
if a[:1] == ["-n"]:
    a = a[1:]
if a == ["-v"]:
    sys.exit(1 if os.path.exists(os.path.join(os.environ["SHIM_DIR"], "sudo-v.fail")) else 0)
if a == ["-l"]:
    p = os.path.join(os.environ["SHIM_DIR"], "sudo-l")
    sys.stdout.write(open(p).read() if os.path.exists(p) else "")
    sys.exit(0)
os.environ["SUDO_UID"], os.environ["SUDO_GID"] = str(os.getuid()), str(os.getgid())
os.execv(a[0], a)
"""
_SYSTEMCTL = f"""#!{_PY}
import os, sys
a = sys.argv[1:]
d = os.environ["SHIM_DIR"]
if "ActiveState" in a:
    p = os.path.join(d, "state")
    if os.path.exists(p + ".fail"):
        sys.exit(1)
    print(open(p).read().strip() if os.path.exists(p) else "inactive")
elif "TimeoutStartUSec" in a or "TimeoutStopUSec" in a:
    kind = "start" if "TimeoutStartUSec" in a else "stop"
    if os.path.exists(os.path.join(d, "timeout.fail")):
        sys.exit(1)
    p = os.path.join(d, "timeout." + kind)
    print(open(p).read().strip() if os.path.exists(p) else ("5min" if kind == "start" else "1min"))
elif "DropInPaths" in a:
    print("DropInPaths=/etc/systemd/system/audiobook-organizer.service.d/host.conf")
elif a[:1] in (["stop"], ["start"]):
    # What `sudo -n systemctl stop|start UNIT` does: log it, fail on request, and
    # leave the unit where change.result says (else in the state the verb means).
    with open(os.environ["SHIM_LOG"], "a") as f:
        f.write("systemctl " + " ".join(a) + "\\n")
    if os.path.exists(os.path.join(d, "change.fail")):
        sys.exit(1)
    res = os.path.join(d, "change.result")
    with open(os.path.join(d, "state"), "w") as f:
        f.write((open(res).read().strip() if os.path.exists(res) else ("inactive" if a[0] == "stop" else "active")) + "\\n")
sys.exit(0)
"""


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def script_copy(dest: Path, name: str, **sub: str) -> Path:
    """deploy/owner/<name> with fixed values rewritten for the sandbox; every
    one must match exactly one line."""
    text = (OWNER / name).read_text()
    for key, value in sub.items():
        pattern = re.compile(rf"^{key}=.*$", re.M)
        found = pattern.findall(text)
        if len(found) != 1:
            raise AssertionError(f"{name}: {key}= appears {len(found)} times, not once")
        text = pattern.sub(lambda _m, k=key, v=value: f'{k}="{v}"', text)
    out = dest / name
    out.write_text(text)
    out.chmod(0o755)
    return out


def holds_open_probe(path: Path, marker: Path) -> str:
    """Shell text for a fake helper: write `marker` if a process above it (the owner
    script that ran it) has `path` open. The inode of a file that is held open
    cannot be reused, which is what the owner script relies on."""
    return (
        f'want="{path}"\npid=$PPID\nn=0\n'
        'while [ "$pid" -gt 1 ] && [ "$n" -lt 3 ]; do\n'
        '  if [ -d "/proc/$pid/fd" ]; then\n'
        '    names=$(for f in /proc/$pid/fd/*; do readlink "$f"; done 2>/dev/null)\n'
        "  else\n"
        "    names=$(lsof -p \"$pid\" -Fn 2>/dev/null | sed -n 's/^n//p')\n"
        "  fi\n"
        '  for f in $names; do [ "$f" -ef "$want" ] && echo held > "' + str(marker) + '"; done\n'
        '  pid=$(ps -o ppid= -p "$pid" | tr -d " ")\n'
        "  n=$((n+1))\ndone\n"
    )


class Sandbox:
    """A home, a shim PATH and a copy of one script."""

    def __init__(self, tc: unittest.TestCase) -> None:
        self.tc = tc
        self._tmp = tempfile.TemporaryDirectory()
        tc.addCleanup(self._tmp.cleanup)
        self.root = Path(self._tmp.name).resolve()
        self.home = self.root / "home"
        (self.home / "aorg-owner").mkdir(parents=True)
        self.shims = self.root / "shims"
        self.shims.mkdir()
        self.log = self.root / "shim.log"
        for name, body in (
            ("stat", _STAT),
            ("sudo", _SUDO),
            ("systemctl", _SYSTEMCTL),
            ("install", _INSTALL),
        ):
            p = self.shims / name
            p.write_text(body)
            p.chmod(0o755)
        self.scripts = self.root / "scripts"
        self.scripts.mkdir()

    def set_state(self, state: str | None) -> None:
        p = self.shims / "state"
        Path(f"{p}.fail").unlink(missing_ok=True)
        if state is None:
            p.write_text("x")
            Path(f"{p}.fail").write_text("")
        else:
            p.write_text(state + "\n")

    def run(
        self, script: Path, *args: str, extra: dict | None = None, timeout: int = 120
    ) -> subprocess.CompletedProcess:
        env = {
            **(extra or {}),
            "PATH": f"{self.shims}{os.pathsep}{os.environ['PATH']}",
            "HOME": str(self.home),
            "SHIM_DIR": str(self.shims),
            "SHIM_LOG": str(self.log),
            "LC_ALL": "C",
            "GIT_CONFIG_GLOBAL": str(self.root / "gitconfig"),
            "GIT_CONFIG_NOSYSTEM": "1",
        }
        return subprocess.run(
            ["bash", str(script), *args], env=env, capture_output=True, text=True, timeout=timeout
        )

    def sudo_calls(self) -> list[str]:
        if not self.log.exists():
            return []
        return [ln for ln in self.log.read_text().splitlines() if ln.startswith("sudo")]


def text(p: subprocess.CompletedProcess) -> str:
    return f"exit {p.returncode}\n--- stdout\n{p.stdout}\n--- stderr\n{p.stderr}"


class BlockersBase(unittest.TestCase):
    """The real helpers on a FakeHost, driven through the owner scripts."""

    SCRIPT = ""

    def setUp(self) -> None:
        self.box = Sandbox(self)

    def host(self, config=None, **blockers) -> FakeHost:
        current = {"blockers_list": LIST_TEXT, "blockers_rows": ROWS, **blockers}
        host = FakeHost(self, current=current, config=config)
        self.fh = host
        self.script = script_copy(
            self.box.scripts, self.SCRIPT, CONF=str(host.config), LIBDIR=str(host.libexec)
        )
        self.blocks = self.box.home / "aorg-owner" / "blockers"
        return host

    def run_script(self, *args: str, extra: dict | None = None) -> subprocess.CompletedProcess:
        return self.box.run(self.script, *args, extra=extra)

    def exported(self) -> list[str]:
        return sorted(p.name for p in self.fh.export.iterdir())

    def delivered(self) -> list[Path]:
        return sorted(self.blocks.glob("*/*")) if self.blocks.exists() else []

    def app_calls(self) -> list[dict]:
        return [
            e
            for e in self.fh.calls()
            if e["kind"] == "app" and e["args"][:2] == ["storage", "cutover-blockers"]
        ]

    def printed(self, name: str, data: bytes = b"batman\n") -> str:
        """Make the file in export_dir and return the EXPORTED line that is true of it."""
        path = self.fh.export / name
        path.write_bytes(data)
        path.chmod(0o600)
        return f"EXPORTED {name} {len(data)} {sha(data)}"

    def stub_prints(self, name: str, *lines: str) -> None:
        self.fake_stub(name, "cat <<'EOF'\n" + "\n".join(lines) + "\nEOF")

    def fake_stub(self, name: str, body: str) -> None:
        """Replace one helper stub with a script that prints/does body."""
        p = self.fh.libexec / name
        p.write_text(f"#!/bin/sh\n{body}\n")
        p.chmod(0o755)


class ListScript(BlockersBase):
    SCRIPT = "cutover-blockers-list.sh"

    def test_moves_both_files_checks_them_and_prints_the_list(self) -> None:
        host = self.host()
        p = self.run_script()
        self.assertEqual(p.returncode, 0, text(p))
        files = self.delivered()
        self.assertEqual(sorted(f.suffix for f in files), [".json", ".txt"])
        for f in files:
            self.assertEqual(stat.S_IMODE(f.stat().st_mode), 0o600, f.name)
        self.assertEqual(stat.S_IMODE(files[0].parent.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(self.blocks.stat().st_mode), 0o700)
        by = {f.suffix: f for f in files}
        self.assertTrue(by[".txt"].read_text().startswith(LIST_TEXT))
        self.assertEqual(by[".json"].read_text(), ROWS)
        self.assertEqual(self.exported(), [], "the copies in export_dir are deleted")
        self.assertIn(LIST_TEXT, p.stdout)
        self.assertNotIn(SECRET_B64, p.stdout, "a value is never printed")
        self.assertEqual(self.box.sudo_calls(), [f"sudo -n {host.libexec}/cutover-blockers-list"])
        self.assertEqual([c["args"][2] for c in self.app_calls()], ["list"])

    def test_nothing_blocking_leaves_only_the_text(self) -> None:
        self.host(blockers_rows="")
        p = self.run_script()
        self.assertEqual(p.returncode, 0, text(p))
        self.assertEqual([f.suffix for f in self.delivered()], [".txt"])
        self.assertIn("No blocking rows", p.stdout)

    def test_dry_run_runs_nothing_as_root(self) -> None:
        self.host()
        p = self.run_script("--dry-run")
        self.assertEqual(p.returncode, 0, text(p))
        self.assertEqual(self.box.sudo_calls(), [])
        self.assertEqual(self.app_calls(), [])
        self.assertEqual(self.delivered(), [])
        self.assertIn("dry run only", p.stdout)

    def test_refuses_unless_the_service_is_stopped(self) -> None:
        self.host()
        for state in ("active", "activating", "deactivating", "reloading", None):
            self.box.set_state(state)
            p = self.run_script()
            self.assertNotEqual(p.returncode, 0, f"{state}\n{text(p)}")
            self.assertIn("never stops or starts it", p.stderr, str(state))
            self.assertEqual(self.box.sudo_calls(), [], str(state))
        for state in ("inactive", "failed"):
            self.box.set_state(state)
            again = self.run_script()
            self.assertEqual(again.returncode, 0, f"{state}\n{text(again)}")
            self.assertIn(f"is {state}: stopped", again.stdout, state)

    def test_export_directory_problems_refuse_before_sudo(self) -> None:
        host = self.host()
        host.export.chmod(0o755)
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("not mode 0700", p.stderr)
        host.export.chmod(0o700)
        real = host.export.with_name("real-export")
        host.export.rename(real)
        os.symlink(real, host.export)
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("symlink", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_a_host_without_export_dir_or_stub_points_at_p6(self) -> None:
        host = self.host(config={"export_dir": None})
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("r2-p6-reinstall.sh", p.stderr)
        host = self.host()
        (host.libexec / "cutover-blockers-list").unlink()
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is not installed", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_a_helper_refusal_delivers_nothing(self) -> None:
        self.host(blockers_exit=3)
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("Nothing was delivered", p.stderr)
        self.assertEqual(self.delivered(), [])

    def test_names_and_lines_the_helper_prints_are_held_to_a_grammar(self) -> None:
        self.host()
        bad = {
            "traversal": f"EXPORTED ../../etc/passwd 5 {SHA}",
            "a result name": f"EXPORTED aorg-cutover-blockers-result-{STAMP}.txt 5 {SHA}",
            "metacharacters": f"EXPORTED aorg-cutover-blockers-{STAMP}.txt;id 5 {SHA}",
            "nothing": "true",
            "noise": f"hi\nEXPORTED aorg-cutover-blockers-{STAMP}.txt 5 {SHA}\nABSENT rows",
            "rows neither": f"EXPORTED aorg-cutover-blockers-{STAMP}.txt 5 {SHA}",
            "rows both": (
                f"EXPORTED aorg-cutover-blockers-{STAMP}.txt 5 {SHA}\n"
                f"EXPORTED aorg-cutover-blockers-{STAMP}.json 5 {SHA}\nABSENT rows"
            ),
            "the same list twice": (
                f"EXPORTED aorg-cutover-blockers-{STAMP}.txt 5 {SHA}\n"
                f"EXPORTED aorg-cutover-blockers-{STAMP}.txt 5 {SHA}\nABSENT rows"
            ),
        }
        for label, out in bad.items():
            body = "true" if out == "true" else f"cat <<'EOF'\n{out}\nEOF"
            self.fake_stub("cutover-blockers-list", body)
            p = self.run_script()
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertEqual(self.delivered(), [], label)

    def test_a_lie_about_files_that_do_exist_is_refused_for_its_own_reason(self) -> None:
        # Every file named below exists with the size and hash printed for it, so
        # only the script's reading of the helper's lines can refuse them.
        self.host()
        txt = f"aorg-cutover-blockers-{STAMP}.txt"
        js = f"aorg-cutover-blockers-{STAMP}.json"
        res = f"aorg-cutover-blockers-result-{STAMP}.txt"
        for label, lines, why in (
            ("a result name as the list", lambda: [self.printed(res), "ABSENT rows"], "accept"),
            (
                "a list name with a suffix",
                lambda: [self.printed(txt + ".bak"), "ABSENT rows"],
                "accept",
            ),
            (
                "a rows name with a suffix",
                lambda: [self.printed(txt), self.printed(js + ".bak")],
                "accept",
            ),
            ("a result name as the rows", lambda: [self.printed(txt), self.printed(res)], "accept"),
            (
                "the list twice",
                lambda: [self.printed(txt), self.printed(txt), "ABSENT rows"],
                "accept",
            ),
            (
                "a line it does not know",
                lambda: [self.printed(txt), "ABSENT rows", "hello"],
                "does not recognise",
            ),
            (
                "ABSENT twice",
                lambda: [self.printed(txt), "ABSENT rows", "ABSENT rows"],
                "does not recognise",
            ),
            ("rows with no list", lambda: [self.printed(js)], "did not report the list"),
            ("nothing at all", lambda: [], "did not report the list"),
            (
                "rows both present and absent",
                lambda: [self.printed(txt), self.printed(js), "ABSENT rows"],
                "both present and absent",
            ),
            ("rows neither present nor absent", lambda: [self.printed(txt)], "neither present"),
        ):
            self.stub_prints("cutover-blockers-list", *lines())
            p = self.run_script()
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertIn(why, p.stderr, label)
            self.assertEqual(self.delivered(), [], label)
        self.assertIn(txt, self.exported(), "the files stay where they were")

    def test_a_helper_that_exits_non_zero_after_printing_a_good_list_delivers_nothing(
        self,
    ) -> None:
        host = self.host()
        real = host.libexec / "cutover-blockers-list"
        shutil.copy2(real, real.with_name("cutover-blockers-list.real"))
        self.fake_stub(
            "cutover-blockers-list", '"$(dirname "$0")/cutover-blockers-list.real"; exit 3'
        )
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("the helper exited 3", p.stderr)
        self.assertEqual(self.delivered(), [])
        self.assertEqual(len(self.exported()), 2, "the helper's files stay")

    def test_a_copy_that_is_not_the_file_is_refused_and_the_sources_stay(self) -> None:
        self.host()
        p = self.run_script(extra={"SHIM_INSTALL_CORRUPT": "aorg-cutover-blockers-"})
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("does not match", p.stderr)
        self.assertEqual(len(self.exported()), 2, "the sources stay in export_dir")

    def test_a_file_that_is_not_what_the_helper_reported_stays_put(self) -> None:
        host = self.host()
        name = f"aorg-cutover-blockers-{STAMP}.txt"
        for label, data, reported in (
            ("wrong size", b"abc", f"EXPORTED {name} 99 {sha(b'abc')}"),
            ("wrong hash", b"abc", f"EXPORTED {name} 3 {SHA}"),
        ):
            (host.export / name).write_bytes(data)
            self.fake_stub("cutover-blockers-list", f"cat <<'EOF'\n{reported}\nABSENT rows\nEOF")
            p = self.run_script()
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertIn("stay in", p.stderr, label)
            self.assertEqual(self.exported(), [name], label)
            self.assertEqual(self.delivered(), [], label)

    def test_a_symlink_in_place_of_the_file_is_refused(self) -> None:
        host = self.host()
        name = f"aorg-cutover-blockers-{STAMP}.txt"
        target = host.root / "elsewhere"
        target.write_bytes(b"abc")
        os.symlink(target, host.export / name)
        self.fake_stub(
            "cutover-blockers-list",
            f"cat <<'EOF'\nEXPORTED {name} 3 {sha(b'abc')}\nABSENT rows\nEOF",
        )
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertEqual(self.delivered(), [])
        self.assertTrue(target.exists())

    def test_a_directory_that_is_not_yours_is_refused(self) -> None:
        host = self.host()
        p = self.run_script(extra={"SHIM_FAKE_UID_FOR": str(host.export)})
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is not owned by", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_a_reported_file_that_is_not_yours_stays_put(self) -> None:
        host = self.host()
        p = self.run_script(extra={"SHIM_FAKE_UID_FOR": "aorg-cutover-blockers-2"})
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is not owned by", p.stderr)
        self.assertEqual(self.delivered(), [])
        self.assertEqual(len(self.exported()), 2, "both files stay in export_dir")
        self.assertTrue(host.export.exists())

    def test_a_config_value_with_a_shell_character_is_refused(self) -> None:
        self.host(config={"export_dir": "/x;touch pwned"})
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("character this script will not pass on", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_arguments_other_than_dry_run_are_refused(self) -> None:
        self.host()
        for args in (["--run"], ["x"], ["--dry-run", "x"]):
            p = self.run_script(*args)
            self.assertEqual(p.returncode, 2, f"{args}\n{text(p)}")
        self.assertEqual(self.box.sudo_calls(), [])


class ApplyScript(BlockersBase):
    SCRIPT = "cutover-blockers-apply.sh"

    def request(self, doc=None, mode: int = 0o600) -> Path:
        doc = doc if doc is not None else {"action": "fix", "key": ROBIN, "value": SECRET_B64}
        p = self.box.root / "mine" / "request.json"
        p.parent.mkdir(exist_ok=True)
        p.unlink(missing_ok=True)
        p.write_bytes(doc if isinstance(doc, bytes) else json.dumps(doc).encode())
        p.chmod(mode)
        return p

    def test_fix_places_the_request_runs_the_helper_and_moves_the_result(self) -> None:
        host = self.host()
        req = self.request()
        p = self.run_script(str(req))
        self.assertEqual(p.returncode, 0, text(p))
        (call,) = self.app_calls()
        self.assertEqual(call["args"][2:4], ["fix", f"hex:{ROBIN}"])
        self.assertEqual(json.loads(call["from_text"]), [{"key": ROBIN, "value": SECRET_B64}])
        (result,) = self.delivered()
        self.assertRegex(result.name, r"^aorg-cutover-blockers-result-[0-9]{8}T[0-9]{6}Z\.txt$")
        self.assertEqual(stat.S_IMODE(result.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(result.parent.stat().st_mode), 0o700)
        self.assertIn(f"Fixed hex:{ROBIN}", result.read_text())
        self.assertIn(f"Fixed hex:{ROBIN}", p.stdout)
        self.assertNotIn(SECRET_B64, p.stdout)
        self.assertEqual(self.exported(), [], "the request and the result are gone")
        self.assertEqual(self.box.sudo_calls(), [f"sudo -n {host.libexec}/cutover-blockers-apply"])
        self.assertTrue(req.exists(), "the owner's own request file is left alone")

    def test_delete_runs_with_confirm_and_no_value(self) -> None:
        self.host()
        p = self.run_script(str(self.request({"action": "delete", "key": BATGIRL})))
        self.assertEqual(p.returncode, 0, text(p))
        (call,) = self.app_calls()
        self.assertEqual(call["args"][2:3] + call["args"][-1:], ["delete", "--confirm"])
        self.assertIn(f"hex:{BATGIRL}", call["args"])
        self.assertNotIn("from_text", call)

    def test_a_request_already_waiting_is_used_without_an_argument(self) -> None:
        host = self.host()
        (host.export / REQUEST).write_text(json.dumps({"action": "delete", "key": ROBIN}))
        (host.export / REQUEST).chmod(0o600)
        p = self.run_script()
        self.assertEqual(p.returncode, 0, text(p))
        self.assertEqual(len(self.app_calls()), 1)
        self.assertEqual(self.exported(), [])

    def test_the_same_request_in_place_is_reused_a_different_one_never_replaced(self) -> None:
        host = self.host()
        req = self.request({"action": "delete", "key": ROBIN})
        (host.export / REQUEST).write_bytes(req.read_bytes())
        (host.export / REQUEST).chmod(0o600)
        p = self.run_script(str(req))
        self.assertEqual(p.returncode, 0, text(p))
        self.assertIn("reusing", p.stdout)
        # A different request waiting: nothing changes, nothing runs.
        (host.export / REQUEST).write_text(json.dumps({"action": "delete", "key": BATGIRL}))
        (host.export / REQUEST).chmod(0o600)
        before = (host.export / REQUEST).read_bytes()
        calls = len(self.box.sudo_calls())
        p = self.run_script(str(req))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("a different request is already in", p.stderr)
        self.assertEqual((host.export / REQUEST).read_bytes(), before)
        self.assertEqual(len(self.box.sudo_calls()), calls)

    def test_a_bad_request_file_refuses_before_anything_is_placed_or_run(self) -> None:
        host = self.host()
        link = self.box.root / "mine" / "link.json"
        link.parent.mkdir(exist_ok=True)
        os.symlink(self.request(), link)
        big = self.box.root / "mine" / "big.json"
        with open(big, "wb") as f:
            f.truncate((16 << 20) + 1)
        big.chmod(0o600)
        empty = self.box.root / "mine" / "empty.json"
        empty.write_bytes(b"")
        empty.chmod(0o600)
        for label, arg in {
            "missing": str(self.box.root / "mine" / "nope.json"),
            "group readable": str(self.request(mode=0o640)),
            "other readable": str(self.request(mode=0o604)),
            "symlink": str(link),
            "oversize": str(big),
            "empty": str(empty),
            "a directory": str(self.box.root / "mine"),
        }.items():
            p = self.run_script(arg)
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertEqual(self.exported(), [], label)
        self.assertEqual(self.box.sudo_calls(), [])
        self.assertEqual(self.app_calls(), [])
        self.assertTrue(host.export.exists())

    def test_a_request_file_that_is_not_yours_is_refused(self) -> None:
        self.host()
        req = self.request()
        p = self.run_script(str(req), extra={"SHIM_FAKE_UID_FOR": req.name})
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is not owned by", p.stderr)
        self.assertEqual(self.exported(), [])
        self.assertEqual(self.box.sudo_calls(), [])

    def test_host_problems_refuse_before_anything_is_placed_or_run(self) -> None:
        host = self.host()
        req = self.request()

        def refused(why: str, **kw) -> None:
            p = self.run_script(str(req), **kw)
            self.assertNotEqual(p.returncode, 0, f"{why}\n{text(p)}")
            self.assertIn(why, p.stderr)
            self.assertEqual(self.box.sudo_calls(), [], why)
            self.assertEqual(self.app_calls(), [], why)

        host.export.chmod(0o755)
        refused("is not mode 0700")
        host.export.chmod(0o700)
        refused("is not owned by", extra={"SHIM_FAKE_UID_FOR": str(host.export)})
        stub = host.libexec / "cutover-blockers-apply"
        kept = stub.read_bytes()
        stub.unlink()
        refused("is not installed")
        stub.write_bytes(kept)
        stub.chmod(0o755)
        real = host.export.with_name("real-export")
        host.export.rename(real)
        os.symlink(real, host.export)
        refused("symlink")
        self.assertEqual(sorted(p.name for p in real.iterdir()), [], "nothing was placed")

    def test_a_request_that_is_a_symlink_is_refused(self) -> None:
        self.host()
        req = self.request()
        link = req.with_name("link.json")
        os.symlink(req, link)
        p = self.run_script(str(link))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("a symlink is refused", p.stderr)
        self.assertEqual(self.exported(), [])
        self.assertEqual(self.box.sudo_calls(), [])

    def test_a_waiting_copy_of_the_request_that_is_not_0600_is_refused_by_the_script(self) -> None:
        host = self.host()
        req = self.request()
        waiting = host.export / REQUEST
        waiting.write_bytes(req.read_bytes())
        waiting.chmod(0o644)
        p = self.run_script(str(req))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("must be mode 0600", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [], "refused here, not left to the helper")

    def test_a_placed_request_that_is_not_the_file_given_is_refused_before_the_helper(self) -> None:
        self.host()
        p = self.run_script(str(self.request()), extra={"SHIM_INSTALL_CORRUPT": ".request."})
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is not the file you gave", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_a_result_copy_that_is_not_the_file_is_refused_and_the_source_stays(self) -> None:
        host = self.host()
        p = self.run_script(
            str(self.request()), extra={"SHIM_INSTALL_CORRUPT": "aorg-cutover-blockers-result-"}
        )
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("does not match", p.stderr)
        self.assertEqual(len(list(host.export.glob("aorg-cutover-blockers-result-*"))), 1)

    def test_a_success_without_a_result_it_accepts_is_a_failure(self) -> None:
        host = self.host()
        real = host.libexec / "cutover-blockers-apply"
        shutil.copy2(real, real.with_name("cutover-blockers-apply.real"))
        evil = f"aorg-cutover-blockers-result-{STAMP}.txt.bak"
        line = self.printed(evil)
        self.fake_stub(
            "cutover-blockers-apply",
            f'"$(dirname "$0")/cutover-blockers-apply.real" >/dev/null\ncat <<\'EOF\'\n{line}\n'
            f"REQUEST-REMOVED {REQUEST}\nEOF",
        )
        p = self.run_script(str(self.request()))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("reported no result", p.stderr)
        self.assertEqual(self.delivered(), [])

    def test_a_request_that_is_still_there_after_a_reported_removal_is_a_failure(self) -> None:
        host = self.host()
        real = host.libexec / "cutover-blockers-apply"
        shutil.copy2(real, real.with_name("cutover-blockers-apply.real"))
        self.fake_stub(
            "cutover-blockers-apply",
            f'"$(dirname "$0")/cutover-blockers-apply.real"; rc=$?\n'
            f"printf '{{}}' > '{host.export}/{REQUEST}'\nexit $rc",
        )
        p = self.run_script(str(self.request()))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is still there", p.stderr)

    def test_a_waiting_request_that_is_not_yours_or_not_0600_is_refused(self) -> None:
        host = self.host()
        waiting = host.export / REQUEST
        waiting.write_text(json.dumps({"action": "delete", "key": ROBIN}))
        waiting.chmod(0o644)
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("must be mode 0600", p.stderr)
        waiting.chmod(0o600)
        p = self.run_script(extra={"SHIM_FAKE_UID_FOR": REQUEST})
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is not owned by", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_a_request_that_appears_while_placing_is_never_replaced(self) -> None:
        host = self.host()
        p = self.run_script(
            str(self.request()), extra={"SHIM_RACE_FILE": str(host.export / REQUEST)}
        )
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("could not place the request", p.stderr)
        self.assertEqual((host.export / REQUEST).read_text(), "RACE")
        self.assertEqual(self.box.sudo_calls(), [])
        self.assertEqual([f for f in self.exported() if f != REQUEST], [], "no temp file is left")

    def test_a_config_value_with_a_shell_character_is_refused(self) -> None:
        self.host(config={"export_dir": "/x;touch pwned"})
        p = self.run_script(str(self.request()))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("character this script will not pass on", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_nothing_given_and_nothing_waiting_refuses(self) -> None:
        self.host()
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("none waiting", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_dry_run_places_nothing_and_runs_nothing(self) -> None:
        self.host()
        p = self.run_script("--dry-run", str(self.request()))
        self.assertEqual(p.returncode, 0, text(p))
        self.assertEqual(self.exported(), [])
        self.assertEqual(self.box.sudo_calls(), [])
        self.assertEqual(self.app_calls(), [])
        self.assertIn("dry run only", p.stdout)

    def test_refuses_unless_the_service_is_stopped_and_places_nothing(self) -> None:
        self.host()
        req = self.request()
        for state in ("active", "activating", "deactivating", "reloading", None):
            self.box.set_state(state)
            p = self.run_script(str(req))
            self.assertNotEqual(p.returncode, 0, f"{state}\n{text(p)}")
            self.assertIn("never stops or starts it", p.stderr, str(state))
            self.assertEqual(self.exported(), [], str(state))
            self.assertEqual(self.box.sudo_calls(), [], str(state))

    def test_a_failed_apply_says_it_may_have_applied_and_keeps_the_request(self) -> None:
        self.host(blockers_exit=3)
        p = self.run_script(str(self.request()))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("MAY have been applied", p.stderr)
        self.assertIn("cutover-blockers-list.sh", p.stderr)
        self.assertEqual(REQUEST in self.exported(), True, "a failed apply keeps the request")

    def test_a_request_the_installed_helper_would_refuse_is_never_placed(self) -> None:
        self.host()
        bad = {
            "unknown action": {"action": "explode", "key": ROBIN},
            "uppercase key": {"action": "delete", "key": ROBIN.upper() + "A"},
            "fix without a value": {"action": "fix", "key": ROBIN},
            "unknown field": {"action": "delete", "key": ROBIN, "why": "x"},
        }
        for label, doc in bad.items():
            for flags in ((), ("--dry-run",)):
                p = self.run_script(*flags, str(self.request(doc)))
                self.assertNotEqual(p.returncode, 0, f"{label} {flags}\n{text(p)}")
                self.assertIn("not a request the installed helper accepts", p.stderr, label)
                self.assertEqual(self.exported(), [], label)
                self.assertEqual(self.box.sudo_calls(), [], label)
        self.assertEqual(self.app_calls(), [])

    def test_a_helper_refusal_before_it_started_takes_back_the_request_this_run_placed(
        self,
    ) -> None:
        host = self.host()
        host.transient_state.write_text("active\n")  # the helper's own view: not inactive
        req = self.request()
        p = self.run_script(str(req))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("NOT RUN", p.stderr)
        self.assertIn("the request this run placed was removed", p.stderr)
        self.assertNotIn("MAY have been applied", p.stderr)
        self.assertEqual(self.exported(), [], "nothing is left to get stuck")
        self.assertEqual(self.app_calls(), [])
        self.assertTrue(req.exists(), "the owner's own file is left alone")
        # and a corrected run just works
        host.transient_state.unlink()
        p = self.run_script(str(req))
        self.assertEqual(p.returncode, 0, text(p))

    def test_a_request_that_was_waiting_before_the_run_is_left_after_a_not_run(self) -> None:
        host = self.host()
        host.transient_state.write_text("active\n")
        (host.export / REQUEST).write_text(json.dumps({"action": "delete", "key": ROBIN}))
        (host.export / REQUEST).chmod(0o600)
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("NOT RUN", p.stderr)
        self.assertIn("is not one this run placed", p.stderr)
        self.assertEqual(self.exported(), [REQUEST])

    def test_the_placed_request_is_held_open_until_the_removal_decision(self) -> None:
        # The helper runs while the script decides nothing yet; at that moment the
        # script must have the file it placed open, so no other file can take over
        # its inode number before the decision.
        host = self.host()
        marker = self.box.root / "held"
        self.fake_stub(
            "cutover-blockers-apply",
            holds_open_probe(host.export / REQUEST, marker) + "echo NOT-RUN\nexit 4",
        )
        p = self.run_script(str(self.request()))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertTrue(
            marker.exists(), "the script did not hold the placed request open\n" + text(p)
        )
        self.assertIn("the request this run placed was removed", p.stderr)

    def test_a_not_run_leaves_a_request_that_was_rewritten_in_place(self) -> None:
        # Same file (same inode), different bytes: not what this run placed.
        host = self.host()
        self.fake_stub(
            "cutover-blockers-apply",
            f'printf another > "{host.export}/{REQUEST}"\necho NOT-RUN\nexit 4',
        )
        p = self.run_script(str(self.request()))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is not one this run placed", p.stderr)
        self.assertEqual((host.export / REQUEST).read_text(), "another")

    def test_a_not_run_never_removes_a_file_that_is_not_the_one_this_run_placed(self) -> None:
        host = self.host()
        # The helper says NOT-RUN, but by then the fixed name holds a different
        # file (made while the old one still exists, so a new inode).
        self.fake_stub(
            "cutover-blockers-apply",
            f'd={host.export}\necho another > "$d/.new" && mv -f "$d/.new" "$d/{REQUEST}"\n'
            "echo NOT-RUN\nexit 4",
        )
        p = self.run_script(str(self.request()))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("NOT RUN", p.stderr)
        self.assertIn("is not one this run placed", p.stderr)
        self.assertEqual((host.export / REQUEST).read_text(), "another\n")

    def test_a_not_run_needs_both_the_exit_status_and_the_line(self) -> None:
        self.host()
        req = self.request()
        for label, body in (
            ("status 4 without the line", "exit 4"),
            ("the line with status 1", "echo NOT-RUN; exit 1"),
            ("the line with status 0", "echo NOT-RUN"),
        ):
            self.fake_stub("cutover-blockers-apply", body)
            p = self.run_script(str(req))
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertNotIn("NOT RUN", p.stderr, label)
            self.assertEqual(self.exported(), [REQUEST], f"{label}: the request stays")
            (self.fh.export / REQUEST).unlink()

    def test_leftovers_of_an_interrupted_placement_are_cleared_and_never_block_a_run(self) -> None:
        host = self.host()
        req = self.request()
        # An interrupted `ln` then `rm`: the fixed name AND the temp name are one
        # file, which the helper refuses as hard-linked.
        (host.export / REQUEST).write_bytes(req.read_bytes())
        (host.export / REQUEST).chmod(0o600)
        os.link(host.export / REQUEST, host.export / ".request.4242")
        (host.export / ".request.7").write_text("x")
        p = self.run_script("--dry-run", str(req))
        self.assertEqual(p.returncode, 0, text(p))
        self.assertIn("a real run would remove these leftovers", p.stdout)
        self.assertEqual(self.exported(), sorted([REQUEST, ".request.4242", ".request.7"]))
        p = self.run_script(str(req))
        self.assertEqual(p.returncode, 0, text(p))
        self.assertIn("removed leftovers of an interrupted run", p.stdout)
        self.assertEqual(self.exported(), [])
        self.assertEqual(len(self.app_calls()), 1)

    def test_a_leftover_with_a_newline_in_its_name_is_deleted_whole_and_nothing_else_is(
        self,
    ) -> None:
        host = self.host()
        req = self.request()
        # Split on newlines, this name would read as two paths: ".request.a" and "keep".
        (host.export / ".request.a\nkeep").write_text("x")
        (host.export / "keep").write_text("not a leftover")
        p = self.run_script(str(req))
        self.assertEqual(p.returncode, 0, text(p))
        self.assertEqual(self.exported(), ["keep"])
        self.assertEqual((host.export / "keep").read_text(), "not a leftover")

    def test_the_owners_copy_is_deleted_after_a_success_only_when_asked(self) -> None:
        self.host()
        req = self.request()
        p = self.run_script(str(req))
        self.assertEqual(p.returncode, 0, text(p))
        self.assertTrue(req.exists(), "no terminal and no flag: left")
        self.assertIn("--delete-request", p.stdout)
        p = self.run_script("--delete-request", str(req))
        self.assertEqual(p.returncode, 0, text(p))
        self.assertFalse(req.exists())
        self.assertIn(f"deleted {req}", p.stdout)

    def test_the_owners_copy_is_kept_after_a_failure_even_when_asked(self) -> None:
        self.host(blockers_exit=3)
        req = self.request()
        p = self.run_script("--delete-request", str(req))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertTrue(req.exists())

    def test_success_without_the_removal_line_is_a_failure(self) -> None:
        host = self.host()
        name = f"aorg-cutover-blockers-result-{STAMP}.txt"
        body = b"Fixed it.\n"
        (host.export / name).write_bytes(body)
        self.fake_stub(
            "cutover-blockers-apply", f"cat <<'EOF'\nEXPORTED {name} {len(body)} {sha(body)}\nEOF"
        )
        p = self.run_script(str(self.request()))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("did not report removing the request", p.stderr)
        self.assertEqual([f.name for f in self.delivered()], [name], "the result is still kept")

    def test_a_result_that_is_not_what_was_reported_stays_put(self) -> None:
        host = self.host()
        name = f"aorg-cutover-blockers-result-{STAMP}.txt"
        (host.export / name).write_bytes(b"abc")
        self.fake_stub(
            "cutover-blockers-apply",
            f"cat <<'EOF'\nEXPORTED {name} 3 {SHA}\nREQUEST-REMOVED {REQUEST}\nEOF",
        )
        p = self.run_script(str(self.request()))
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn(name, self.exported())
        self.assertEqual(self.delivered(), [])

    def test_arguments(self) -> None:
        self.host()
        for args in (["--go"], ["a", "b"]):
            self.assertEqual(self.run_script(*args).returncode, 2, str(args))
        self.assertEqual(self.box.sudo_calls(), [])


# A Makefile whose install-rollback-helpers records what the installer was asked
# (INSTALL_LOG), "installs" rollback.conf from AFTER_CONF, and, for the undo, the
# bundle of the commit it runs from into LIBDIR_PATH.
P6_FAKE_MAKEFILE = (
    "install-rollback-helpers:\n"
    "\t@printf '%s\\n' \"APPLY=$(APPLY) REPLACE_CONF=$(REPLACE_CONF) UNIT=$(DEPLOY_UNIT) "
    'BIN=$(DEPLOY_BIN) DB=$(DEPLOY_DB) ARGS=$(ROLLBACK_INSTALL_ARGS)" >> "$$INSTALL_LOG"\n'
    '\t@if [ -n "$(APPLY)" ]; then cp "$$AFTER_CONF" "$$CONF_PATH"; fi\n'
    '\t@if [ -n "$(APPLY)" ] && [ -n "$$LIBDIR_PATH" ]; then '
    "cp deploy/rollback-helpers/rollback_helper.py deploy/rollback-helpers/restore-offline "
    'deploy/audiobook-organizer.service "$$LIBDIR_PATH/"; '
    '[ -z "$$LIBDIR_BREAK" ] || echo tampered >> "$$LIBDIR_PATH/$$LIBDIR_BREAK"; '
    '[ -z "$$LIBDIR_DROP" ] || rm -f "$$LIBDIR_PATH/$$LIBDIR_DROP"; fi\n'
)


class P6Base(unittest.TestCase):
    """r2-p6-reinstall.sh and r2-p6-undo.sh against a local repository whose
    Makefile records what the installer was asked."""

    SCRIPT = ""

    BEFORE = (
        "bin = {bin}\ndb = {db}\nstate_dir = {state}\nunit = audiobook-organizer.service\n"
        "service_user = alfred\narchive_dir = {arch}\nstage_bin = {sbin}\n"
        "stage_local_conf = {slc}\ncheckpoint_dir = \nservice_group = \n"
    )

    def setUp(self) -> None:
        self.box = Sandbox(self)
        r = self.box.root
        self.state = r / "state"
        self.state.mkdir()
        self.conf = r / "rollback.conf"
        self.after = r / "after.conf"
        self.installlog = r / "install.log"
        self.origin = r / "origin.git"
        work = r / "work"
        work.mkdir()
        (work / "Makefile").write_text(P6_FAKE_MAKEFILE)
        # The bundle of the pinned commit: the helper, a stub, the unit template.
        self.pin_files = {
            "rollback_helper.py": b"# the bundle of the pinned commit\n",
            "restore-offline": b"#!/bin/sh\n# the stub of the pinned commit\n",
            "audiobook-organizer.service": b"[Unit]\nDescription=the template of the pinned commit\n",
        }
        for name, body in self.pin_files.items():
            dest = (
                work / "deploy" / ("" if name.endswith(".service") else "rollback-helpers") / name
            )
            dest.parent.mkdir(parents=True, exist_ok=True)
            dest.write_bytes(body)
        # Tracked beside the bundle but never installed: not part of what the undo expects.
        for name in ("install_helpers.py", "rollback.conf.example"):
            (work / "deploy" / "rollback-helpers" / name).write_text("# not installed\n")
        self.pin_helper_sha = sha(self.pin_files["rollback_helper.py"])
        git = ["git", "-C", str(work), "-c", "user.name=Alfred", "-c", "user.email=a@wayne.invalid"]
        subprocess.run([*git[:3], "init", "-q", "-b", "main"], check=True)
        subprocess.run([*git, "add", "Makefile", "deploy"], check=True)
        subprocess.run([*git, "commit", "-q", "-m", "batcave"], check=True)
        self.pin = subprocess.run(
            [*git, "rev-parse", "HEAD"], check=True, capture_output=True, text=True
        ).stdout.strip()
        subprocess.run(["git", "clone", "-q", "--bare", str(work), str(self.origin)], check=True)
        self.write_conf(
            self.BEFORE.format(
                bin=r / "bin",
                db=r / "db",
                state=self.state,
                arch=r / "arch",
                sbin=r / "stage",
                slc=r / "stage.conf",
            )
            + self.PRE_EXTRA.format(state=self.state, export=self.export_dir)
        )
        # The helper bundle installed on the host before P6.
        self.libdir = r / "libdir"
        self.libdir.mkdir()
        self.installed_helper = self.libdir / "rollback_helper.py"
        self.installed_helper.write_text("# the bundle installed before P6\n")
        (self.libdir / "restore-offline").write_text("#!/bin/sh\n# the stub installed before P6\n")
        (self.libdir / "audiobook-organizer.service").write_text("[Unit]\nDescription=before P6\n")
        self.script = script_copy(
            self.box.scripts,
            self.SCRIPT,
            PIN=self.pin,
            CONF=str(self.conf),
            REPO=str(self.origin),
            **self.extra_subs(),
        )

    def extra_subs(self) -> dict[str, str]:
        return {"LIBDIR": str(self.libdir)}

    @property
    def saved(self) -> Path:
        return self.box.home / "aorg-owner" / "p6-before"

    @staticmethod
    def manifest(hashes: dict[str, str]) -> str:
        """libdir.sha256 as r2-p6-reinstall.sh writes it: `<sha>  <name>`, sorted."""
        return "".join(f"{h}  {n}\n" for n, h in sorted(hashes.items()))

    def libdir_manifest(self) -> str:
        return self.manifest(
            {q.name: sha(q.read_bytes()) for q in self.libdir.iterdir() if q.is_file()}
        )

    def pin_manifest(self, **over: str) -> str:
        hashes = {n: sha(b) for n, b in self.pin_files.items()}
        hashes.update(over)
        return self.manifest(hashes)

    PRE_EXTRA = ""

    @property
    def export_dir(self) -> Path:
        return self.box.home / "aorg-owner" / "export"

    def write_conf(self, body: str) -> None:
        self.conf.write_text(body)

    def run_env(self) -> dict[str, str]:
        return {
            "INSTALL_LOG": str(self.installlog),
            "AFTER_CONF": str(self.after),
            "CONF_PATH": str(self.conf),
        }

    def run_script(self, *args: str) -> subprocess.CompletedProcess:
        self.box.shims.joinpath("sudo-l").touch()
        return self.box.run(self.script, *args, extra=self.run_env())

    def installs(self) -> list[str]:
        return self.installlog.read_text().splitlines() if self.installlog.exists() else []

    def grants(self, stubs, tail: int = 0) -> None:
        # The host's own grants are always in a real listing; an empty one is a different case.
        # tail: that many unrelated lines AFTER the grants, a listing long enough that a
        # reader which stops at its first match is still being written to.
        lines = [f'    (root) NOPASSWD: {LIBDIR_REAL}/restore-offline "" ']
        lines += [f'    (root) NOPASSWD: {LIBDIR_REAL}/{s} ""' for s in stubs]
        lines += [f'    (root) NOPASSWD: /usr/bin/padding-{i} ""' for i in range(tail)]
        (self.box.shims / "sudo-l").write_text("\n".join(lines) + "\n")


class ReinstallScript(P6Base):
    SCRIPT = "r2-p6-reinstall.sh"

    def after_conf(self, offline: str | None = None, export: bool = True) -> None:
        body = self.conf.read_text()
        body = re.sub(r"^offline_env.*\n", "", body, flags=re.M)
        body = re.sub(r"^export_dir.*\n", "", body, flags=re.M)
        body += f"offline_env = {offline or f'HOME={self.state} ABO_CORE_PATHS_STATE_DIR={self.state}'}\n"
        if export:
            body += f"export_dir = {self.export_dir}\n"
        self.after.write_text(body)

    def test_an_unpinned_copy_refuses(self) -> None:
        text_ = (OWNER / self.SCRIPT).read_text()
        self.assertEqual(text_.count('PIN="__PIN__"'), 1)
        plain = self.box.scripts / "plain.sh"
        plain.write_text(text_)
        p = self.box.run(plain)
        self.assertEqual(p.returncode, 1, text(p))
        self.assertIn("no pinned commit", p.stderr)

    def test_dry_run_shows_the_installer_dry_run_and_changes_nothing(self) -> None:
        self.after_conf()
        before = self.conf.read_text()
        p = self.run_script("--dry-run")
        self.assertEqual(p.returncode, 0, text(p))
        (line,) = self.installs()
        self.assertTrue(line.startswith("APPLY= REPLACE_CONF=1 "), line)
        self.assertIn(
            f"--offline-env 'HOME={self.state} ABO_CORE_PATHS_STATE_DIR={self.state}'", line
        )
        self.assertIn(f"--export-dir {self.export_dir}", line)
        self.assertNotIn("ABK_STATE_DIR", line)
        self.assertEqual(self.box.sudo_calls(), [])
        self.assertEqual(self.conf.read_text(), before)
        self.assertEqual(stat.S_IMODE(self.export_dir.stat().st_mode), 0o700)

    def test_the_install_and_its_checks(self) -> None:
        self.after_conf()
        self.grants(STUBS)
        p = self.run_script()
        self.assertEqual(p.returncode, 0, text(p))
        dry, real = self.installs()
        self.assertTrue(dry.startswith("APPLY= "))
        self.assertTrue(real.startswith("APPLY=1 REPLACE_CONF=1 "), real)
        self.assertIn("P6 is in place", p.stdout)
        for s in STUBS:
            self.assertIn(f"ok: sudoers grants {s} with no arguments", p.stdout)
        # Run again: still fine.
        again = self.run_script()
        self.assertEqual(again.returncode, 0, text(again))

    def test_a_long_sudo_listing_does_not_turn_a_present_grant_into_a_missing_one(self) -> None:
        # `grep -q` stops at its first match; fed by a pipe under pipefail, the writer
        # then dies of SIGPIPE on a long listing and a grant that IS there read as missing.
        self.after_conf()
        self.grants(STUBS, tail=LONG_LISTING)
        p = self.run_script()
        self.assertEqual(p.returncode, 0, text(p))
        for s in STUBS:
            self.assertIn(f"ok: sudoers grants {s} with no arguments", p.stdout)
        self.assertNotIn("MISSING: sudoers line", p.stdout)

    def test_the_pre_p6_state_is_saved_once_before_the_install(self) -> None:
        self.after_conf()
        self.grants(())
        before_conf = self.conf.read_text()
        want = self.libdir_manifest()
        p = self.run_script("--dry-run")
        self.assertEqual(p.returncode, 0, text(p))
        self.assertFalse(self.saved.exists(), "a dry run saves nothing")
        self.assertIn("a real run saves the pre-P6 state", p.stdout)
        self.grants(STUBS)
        before_sudo_l = (self.box.shims / "sudo-l").read_text()
        p = self.run_script()
        self.assertEqual(p.returncode, 0, text(p))
        self.assertEqual((self.saved / "libdir.sha256").read_text(), want)
        self.assertEqual((self.saved / "rollback.conf").read_text(), before_conf)
        self.assertEqual((self.saved / "sudo-l.txt").read_text(), before_sudo_l)
        self.assertTrue((self.saved / "complete").exists())
        self.assertEqual(stat.S_IMODE(self.saved.stat().st_mode), 0o700)
        for name in ("libdir.sha256", "rollback.conf", "sudo-l.txt"):
            self.assertEqual(stat.S_IMODE((self.saved / name).stat().st_mode), 0o600, name)
        self.assertEqual(
            [q.name for q in self.saved.parent.glob("p6-before.tmp.*")], [], "no temp left over"
        )
        # A rerun, after P6 changed both the conf and the helper, keeps the first save.
        self.installed_helper.write_text("# the bundle P6 installed\n")
        again = self.run_script()
        self.assertEqual(again.returncode, 0, text(again))
        self.assertIn("already saved by an earlier run: kept", again.stdout)
        self.assertEqual((self.saved / "libdir.sha256").read_text(), want)
        self.assertEqual((self.saved / "rollback.conf").read_text(), before_conf)
        # And a dry run after a save says it will be kept.
        self.assertIn("already saved", self.run_script("--dry-run").stdout)

    def test_a_helper_that_is_not_installed_is_saved_as_absent(self) -> None:
        self.after_conf()
        self.grants(STUBS)
        self.installed_helper.unlink()
        again = self.run_script()
        self.assertEqual(again.returncode, 0, text(again))
        self.assertEqual((self.saved / "libdir.sha256").read_text().strip(), "absent")

    def test_every_file_in_the_helper_directory_is_hashed_not_only_the_helper(self) -> None:
        self.after_conf()
        self.grants(STUBS)
        (self.libdir / "extra-stub").write_text("#!/bin/sh\n")
        (self.libdir / "__pycache__").mkdir()  # a directory is not a file: ignored
        (self.libdir / "__pycache__" / "x.pyc").write_bytes(b"x")
        again = self.run_script()
        self.assertEqual(again.returncode, 0, text(again))
        saved = (self.saved / "libdir.sha256").read_text()
        self.assertEqual(saved, self.libdir_manifest())
        self.assertEqual(
            [ln.split("  ")[1] for ln in saved.splitlines()],
            ["audiobook-organizer.service", "extra-stub", "restore-offline", "rollback_helper.py"],
        )

    def test_sudo_is_asked_for_the_password_before_the_listing_is_saved(self) -> None:
        self.after_conf()
        self.grants(STUBS)
        again = self.run_script()
        self.assertEqual(again.returncode, 0, text(again))
        calls = self.box.sudo_calls()
        self.assertEqual(calls[0], "sudo -v")
        self.assertLess(calls.index("sudo -v"), calls.index("sudo -n -l"))
        # A password that is not accepted: nothing saved, nothing installed.
        shutil.rmtree(self.saved)
        self.installlog.unlink()
        (self.box.shims / "sudo-v.fail").write_text("")
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("sudo did not accept your password", p.stderr)
        self.assertFalse(self.saved.exists())
        self.assertEqual([i for i in self.installs() if i.startswith("APPLY=1")], [])

    def test_a_listing_without_the_hosts_own_grants_is_not_saved_and_nothing_is_installed(
        self,
    ) -> None:
        self.after_conf()
        for label, body in (
            ("empty", ""),
            ("no restore-offline", f'    (root) NOPASSWD: {LIBDIR_REAL}/inflight-probe ""\n'),
        ):
            (self.box.shims / "sudo-l").write_text(body)
            extra = {
                "INSTALL_LOG": str(self.installlog),
                "AFTER_CONF": str(self.after),
                "CONF_PATH": str(self.conf),
            }
            p = self.box.run(self.script, extra=extra)
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertIn("printed no restore-offline line", p.stderr, label)
            self.assertFalse(self.saved.exists(), label)
            self.assertEqual(
                [q.name for q in self.saved.parent.glob("p6-before.tmp.*")], [], "no temp left over"
            )
        self.assertEqual([i for i in self.installs() if i.startswith("APPLY=1")], [])

    def test_an_incomplete_save_is_not_trusted_or_overwritten(self) -> None:
        self.after_conf()
        self.grants(STUBS)
        self.saved.mkdir(mode=0o700)
        (self.saved / "rollback.conf").write_text("half")
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is not a complete save", p.stderr)
        self.assertEqual([i for i in self.installs() if i.startswith("APPLY=1")], [])
        self.assertEqual((self.saved / "rollback.conf").read_text(), "half")

    def test_each_check_fails_the_run(self) -> None:
        for label, setup in {
            "no export_dir": lambda: (self.after_conf(export=False), self.grants(STUBS)),
            "ABK left in offline_env": lambda: (
                self.after_conf(offline=f"HOME={self.state} ABK_STATE_DIR={self.state}"),
                self.grants(STUBS),
            ),
            "ABO and ABK both in offline_env": lambda: (
                self.after_conf(
                    offline=(
                        f"HOME={self.state} ABO_CORE_PATHS_STATE_DIR={self.state} "
                        f"ABK_STATE_DIR={self.state}"
                    )
                ),
                self.grants(STUBS),
            ),
            "a stub not granted": lambda: (self.after_conf(), self.grants(STUBS[:3])),
            "no stub granted": lambda: (self.after_conf(), self.grants(())),
        }.items():
            setup()
            p = self.run_script()
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertIn("send this output to the agents", p.stderr, label)

    def test_a_commit_not_on_main_or_a_dirty_checkout_refuses(self) -> None:
        self.after_conf()
        self.grants(STUBS)
        again = self.run_script("--dry-run")
        self.assertEqual(again.returncode, 0, text(again))
        src = self.box.home / "aorg-owner" / "src"
        (src / "Makefile").write_text("# edited\n")
        p = self.run_script("--dry-run")
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("local changes", p.stderr)
        # A commit that is not on origin/main.
        bogus = script_copy(
            self.box.scripts, self.SCRIPT, PIN="0" * 40, CONF=str(self.conf), REPO=str(self.origin)
        )
        p = self.box.run(bogus, "--dry-run", extra={"INSTALL_LOG": str(self.installlog)})
        self.assertNotEqual(p.returncode, 0, text(p))

    def test_a_value_with_a_shell_character_is_refused(self) -> None:
        self.after_conf()
        self.write_conf(
            self.conf.read_text().replace("stage_bin = ", "stage_bin = /x;touch pwned #")
        )
        p = self.run_script("--dry-run")
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("character this script will not pass on", p.stderr)
        self.assertEqual(self.installs(), [])

    def test_an_export_directory_that_cannot_be_made_0700_refuses(self) -> None:
        self.after_conf()
        self.grants(STUBS)
        self.export_dir.mkdir(mode=0o755)
        self.export_dir.chmod(0o755)
        chmod = self.box.shims / "chmod"
        chmod.write_text("#!/bin/sh\nexit 0\n")  # a chmod that changes nothing
        chmod.chmod(0o755)
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is not mode 0700", p.stderr)
        self.assertEqual(self.installs(), [])

    def test_a_symlinked_or_foreign_export_directory_refuses(self) -> None:
        self.after_conf()
        os.symlink(self.box.root, self.export_dir)
        p = self.run_script("--dry-run")
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("symlink", p.stderr)


class UndoScript(P6Base):
    SCRIPT = "r2-p6-undo.sh"
    PRE_EXTRA = (
        "offline_env = HOME={state} ABO_CORE_PATHS_STATE_DIR={state}\nexport_dir = {export}\n"
    )

    def run_env(self) -> dict[str, str]:
        return {**super().run_env(), "LIBDIR_PATH": str(self.libdir), **self.break_install}

    def setUp(self) -> None:
        super().setUp()
        self.break_install: dict[str, str] = {}
        self.export_dir.mkdir(mode=0o700)
        self.undone()
        self.save_before()
        self.grants(())  # a real listing: the host's own grants, none of the four

    GOOD_LISTING = f'    (root) NOPASSWD: {LIBDIR_REAL}/restore-offline "" \n'

    def save_before(
        self,
        manifest: str | None = None,
        conf: str | None = None,
        listing: str | None = None,
    ) -> None:
        """What r2-p6-reinstall.sh saved: a hash of every file of the PIN checkout's
        bundle, the pre-P6 rollback.conf (what the undo should restore) and the
        sudo -l text."""
        shutil.rmtree(self.saved, ignore_errors=True)
        self.saved.mkdir(mode=0o700)
        (self.saved / "libdir.sha256").write_text(manifest or self.pin_manifest())
        (self.saved / "rollback.conf").write_text(conf or self.after.read_text())
        (self.saved / "sudo-l.txt").write_text(self.GOOD_LISTING if listing is None else listing)
        (self.saved / "complete").write_text("")

    def undone(self, offline: str | None = None, export: bool = False) -> None:
        body = re.sub(r"^(offline_env|export_dir).*\n", "", self.conf.read_text(), flags=re.M)
        body += f"offline_env = {offline or f'HOME={self.state} ABK_STATE_DIR={self.state}'}\n"
        if export:
            body += f"export_dir = {self.export_dir}\n"
        self.after.write_text(body)

    def test_an_unpinned_copy_refuses(self) -> None:
        text_ = (OWNER / self.SCRIPT).read_text()
        self.assertEqual(text_.count('PIN="__PIN__"'), 1)
        plain = self.box.scripts / "plain.sh"
        plain.write_text(text_)
        p = self.box.run(plain)
        self.assertEqual(p.returncode, 1, text(p))
        self.assertIn("no pinned commit", p.stderr)

    def test_the_installer_is_asked_for_the_previous_environment_and_no_export_dir(self) -> None:
        p = self.run_script("--dry-run")
        self.assertEqual(p.returncode, 0, text(p))
        (line,) = self.installs()
        self.assertTrue(line.startswith("APPLY= REPLACE_CONF=1 "), line)
        self.assertIn(f"--offline-env 'HOME={self.state} ABK_STATE_DIR={self.state}'", line)
        self.assertNotIn("ABO_", line)
        self.assertNotIn("--export-dir", line)
        self.assertEqual(self.box.sudo_calls(), [])
        self.assertTrue(self.export_dir.is_dir(), "a dry run removes nothing")

    def test_the_undo_removes_an_empty_export_directory_and_checks(self) -> None:
        p = self.run_script()
        self.assertEqual(p.returncode, 0, text(p))
        self.assertFalse(self.export_dir.exists())
        self.assertIn("rollback.conf has no export_dir", p.stdout)
        self.assertIn("offline_env names ABK_STATE_DIR only", p.stdout)
        for s in STUBS:
            self.assertIn(f"sudoers no longer grants {s}", p.stdout)
        self.assertEqual(len(self.installs()), 2)
        for name in self.pin_files:
            self.assertIn(f"ok: installed {name} is the one saved before P6", p.stdout)
        # Again after a success: the save was retired, so there is nothing to put back.
        again = self.run_script()
        self.assertNotEqual(again.returncode, 0, text(again))
        self.assertIn("no saved pre-P6 state", again.stderr)

    def test_a_checkout_that_is_not_the_commit_p6_replaced_is_refused_before_anything(self) -> None:
        other = sha(b"# some other bundle\n")
        for label, manifest, why in (
            (
                "another commit's helper",
                self.pin_manifest(**{"rollback_helper.py": other}),
                "DIFFERS: rollback_helper.py",
            ),
            (
                "the same helper but another unit template",
                self.pin_manifest(**{"audiobook-organizer.service": other}),
                "DIFFERS: audiobook-organizer.service",
            ),
            (
                "another stub",
                self.pin_manifest(**{"restore-offline": other}),
                "DIFFERS: restore-offline",
            ),
            (
                "a file the PIN does not have",
                self.pin_manifest(**{"retired-stub": other}),
                "NOT IN",
            ),
            ("no helper was installed", "absent\n", "no previous bundle to put back"),
            (
                "a manifest with no helper line",
                self.manifest({"restore-offline": sha(self.pin_files["restore-offline"])}),
                "no rollback_helper.py line",
            ),
            (
                "a name that is a path",
                self.pin_manifest(**{"../Makefile": other}),
                "a name this script will not use",
            ),
        ):
            self.save_before(manifest=manifest)
            for flags in ((), ("--dry-run",)):
                p = self.run_script(*flags)
                self.assertNotEqual(p.returncode, 0, f"{label} {flags}\n{text(p)}")
                self.assertIn(why, p.stdout + p.stderr, label)
                self.assertEqual(self.installs(), [], label)
                self.assertEqual(self.box.sudo_calls(), [], label)
        self.assertTrue(self.export_dir.is_dir())

    def test_every_file_is_checked_and_named_when_the_checkout_is_right(self) -> None:
        p = self.run_script("--dry-run")
        self.assertEqual(p.returncode, 0, text(p))
        for name in self.pin_files:
            self.assertIn(f"ok: {name}", p.stdout)
        self.assertIn("every file in this checkout's bundle is the one P6 replaced", p.stdout)

    def refused_before_anything(self, label: str, why: str) -> subprocess.CompletedProcess:
        out_ = None
        for flags in ((), ("--dry-run",)):
            out_ = self.run_script(*flags)
            self.assertNotEqual(out_.returncode, 0, f"{label} {flags}\n{text(out_)}")
            self.assertIn(why, out_.stdout + out_.stderr, f"{label} {flags}")
            self.assertEqual(self.installs(), [], label)
            self.assertEqual(self.box.sudo_calls(), [], label)
        assert out_ is not None
        return out_

    def test_a_list_cut_short_is_refused_not_half_checked(self) -> None:
        full = self.pin_manifest()
        lines = full.splitlines(keepends=True)
        last = lines[-1].split()[1]
        # The last line has lost only its newline: `while read` alone would skip it.
        self.save_before(manifest=full.rstrip("\n"))
        p = self.refused_before_anything("no final newline", "does not end in a newline")
        self.assertIn(f"ok: {last}", p.stdout, "the unterminated line is still checked")
        # Cut inside the last line (the helper's, which sorts last): its line is gone.
        self.save_before(manifest=full[: -(len(lines[-1]) // 2)])
        self.refused_before_anything("cut mid-line", "no rollback_helper.py line")
        # Whole lines gone, every remaining line intact and newline-terminated.
        lost = lines[1].split()[1]  # not the helper's line: that has its own refusal
        self.save_before(manifest=lines[0] + "".join(lines[2:]))
        p = self.refused_before_anything("a line missing", "does not name the files")
        self.assertIn(f"names {len(lines) - 1} files", p.stdout)
        self.assertIn(f"installs {len(lines)}", p.stdout)
        self.assertIn(f"-{lost}", p.stdout)
        # A line twice.
        self.save_before(manifest=full + lines[0])
        self.refused_before_anything("a duplicate line", "does not name the files")
        # Not touched by any of that, and the whole list still passes.
        self.save_before()
        again = self.run_script("--dry-run")
        self.assertEqual(again.returncode, 0, text(again))

    def test_files_that_are_in_the_helper_directory_but_not_installed_are_not_expected(
        self,
    ) -> None:
        # The PIN checkout has install_helpers.py and rollback.conf.example beside the
        # bundle; a saved list without them is the right one, a list with them is not.
        for extra in ("install_helpers.py", "rollback.conf.example"):
            self.save_before(manifest=self.pin_manifest(**{extra: sha(b"# not installed\n")}))
            self.refused_before_anything(extra, "does not name the files")
        self.save_before()
        again = self.run_script("--dry-run")
        self.assertEqual(again.returncode, 0, text(again))

    def test_installed_files_that_are_not_the_saved_ones_fail_loudly(self) -> None:
        for label, env, why in (
            (
                "a file with other bytes",
                {"LIBDIR_BREAK": "restore-offline"},
                "restore-offline has sha256",
            ),
            (
                "a file that is not there",
                {"LIBDIR_DROP": "audiobook-organizer.service"},
                "unreadable or missing",
            ),
        ):
            self.break_install = env
            self.save_before()
            self.undone()
            self.export_dir.mkdir(mode=0o700, exist_ok=True)
            p = self.run_script()
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertIn("WRONG: installed", p.stdout, label)
            self.assertIn(why, p.stdout, label)
            self.assertIn("the installed files do not match", p.stdout, label)
            self.assertIn("send this output to the agents", p.stderr, label)
            self.assertTrue(self.saved.exists(), "a failed undo keeps the save")
            self.assertEqual(len(list(self.saved.parent.glob("p6-before.undone-*"))), 0, label)
        # Files that do match: it passes.
        self.break_install = {}
        self.save_before()
        self.undone()
        self.export_dir.mkdir(mode=0o700, exist_ok=True)
        again = self.run_script()
        self.assertEqual(again.returncode, 0, text(again))

    def test_a_dry_run_does_not_look_at_installed_files(self) -> None:
        self.break_install = {"LIBDIR_BREAK": "restore-offline"}
        p = self.run_script("--dry-run")
        self.assertEqual(p.returncode, 0, text(p))
        self.assertNotIn("installed restore-offline", p.stdout)

    def test_a_saved_listing_that_is_empty_or_incomplete_is_refused_before_anything(self) -> None:
        for label, listing in (
            ("empty", ""),
            ("no restore-offline", f'    (root) NOPASSWD: {LIBDIR_REAL}/inflight-probe ""\n'),
        ):
            self.save_before(listing=listing)
            for flags in ((), ("--dry-run",)):
                p = self.run_script(*flags)
                self.assertNotEqual(p.returncode, 0, f"{label} {flags}\n{text(p)}")
                self.assertIn("saved listing is empty or incomplete", p.stderr, label)
                self.assertEqual(self.installs(), [], label)
                self.assertEqual(self.box.sudo_calls(), [], label)

    def test_a_listing_after_the_undo_that_differs_from_the_saved_one_fails_with_the_diff(
        self,
    ) -> None:
        self.grants(())
        listing = (self.box.shims / "sudo-l").read_text()
        (self.box.shims / "sudo-l").write_text(
            listing + '    (root) NOPASSWD: /usr/bin/whoami ""\n'
        )
        # run_script would rewrite the listing; run the script with it as written.
        p = self.box.run(self.script, extra=self.run_env())
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("/usr/bin/whoami", p.stdout)
        self.assertIn("differs from the one saved before P6", p.stdout)
        self.assertIn("send this output to the agents", p.stderr)
        self.assertTrue(self.saved.exists(), "a failed undo keeps the save")
        # The same listing as before P6 passes.
        self.grants(())
        self.undone()
        self.export_dir.mkdir(mode=0o700, exist_ok=True)
        again = self.run_script()
        self.assertEqual(again.returncode, 0, text(again))
        self.assertIn("sudo -n -l lists what it listed before P6", again.stdout)

    def test_no_saved_state_means_nothing_to_put_back(self) -> None:
        shutil.rmtree(self.saved)
        p = self.run_script("--dry-run")
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("no saved pre-P6 state", p.stderr)
        self.assertEqual(self.installs(), [])
        self.save_before()
        (self.saved / "complete").unlink()
        refused = self.run_script("--dry-run")
        self.assertNotEqual(refused.returncode, 0, text(refused))

    def test_a_long_listing_with_the_hosts_own_grants_is_still_proof(self) -> None:
        # The same SIGPIPE shape at the restore-offline presence check: a listing that has
        # the line, first, then a long tail, must not read as "cannot tell".
        self.grants((), tail=LONG_LISTING)
        listing = (self.box.shims / "sudo-l").read_text()
        self.save_before(listing=listing)
        self.run_with_listing(listing)
        p = self.last
        self.assertEqual(p.returncode, 0, text(p))
        self.assertNotIn("CANNOT TELL", p.stdout)
        self.assertIn("sudo -n -l lists what it listed before P6", p.stdout)

    def test_a_long_listing_that_still_grants_a_stub_is_reported_as_still_granted(self) -> None:
        # Inverted by the same bug: the grant is there, the reader stops early, and the
        # script said "no longer grants".
        self.grants((STUBS[0],), tail=LONG_LISTING)
        listing = (self.box.shims / "sudo-l").read_text()
        self.run_with_listing(listing)
        p = self.last
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn(f"STILL GRANTED: sudoers line for {STUBS[0]}", p.stdout)
        self.assertNotIn(f"ok: sudoers no longer grants {STUBS[0]}", p.stdout)
        self.assertTrue(self.saved.exists(), "a failed undo keeps the save")

    def test_a_listing_that_is_empty_or_lacks_the_hosts_own_grants_is_not_proof(self) -> None:
        for label, body in (
            ("empty", ""),
            ("no restore-offline", f'    (root) NOPASSWD: {LIBDIR_REAL}/inflight-probe ""\n'),
        ):
            self.run_with_listing(body)
            p = self.last
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertIn("CANNOT TELL", p.stdout, label)
            self.assertIn("send this output to the agents", p.stderr, label)
            self.undone()
            self.save_before()
            self.export_dir.mkdir(mode=0o700, exist_ok=True)

    def run_with_listing(self, body: str) -> None:
        """Run the script with this exact `sudo -n -l` text (run_script's own
        helper would replace it)."""
        (self.box.shims / "sudo-l").write_text(body)
        self.last = self.box.run(self.script, extra=self.run_env())

    def test_a_restored_conf_that_differs_from_the_saved_one_fails_with_the_diff(self) -> None:
        self.save_before(conf=self.after.read_text() + "# a line the old file had\n")
        p = self.run_script()
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("a line the old file had", p.stdout)
        self.assertIn("differs from the copy saved before P6", p.stdout)
        self.assertIn("send this output to the agents", p.stderr)
        self.assertTrue(self.saved.exists(), "a failed undo keeps the save")
        # Safe to run again after a failure: once the saved copy matches, it passes.
        self.save_before()
        again = self.run_script()
        self.assertEqual(again.returncode, 0, text(again))

    def test_a_good_undo_says_the_conf_is_what_it_was_and_retires_the_save(self) -> None:
        p = self.run_script()
        self.assertEqual(p.returncode, 0, text(p))
        self.assertIn("rollback.conf is what it was before P6", p.stdout)
        self.assertFalse(self.saved.exists())
        (retired,) = self.saved.parent.glob("p6-before.undone-*")
        self.assertTrue((retired / "complete").exists())

    def test_a_non_empty_export_directory_is_left_with_a_note(self) -> None:
        (self.export_dir / "aorg-cutover-blockers-request.json").write_text("{}")
        p = self.run_script()
        self.assertEqual(p.returncode, 0, text(p))
        self.assertTrue(self.export_dir.is_dir())
        self.assertIn("is not empty", p.stdout)

    def test_each_check_fails_the_run(self) -> None:
        for label, setup in {
            "export_dir still there": lambda: (self.undone(export=True), self.grants(())),
            "ABO left in offline_env": lambda: (
                self.undone(offline=f"HOME={self.state} ABO_CORE_PATHS_STATE_DIR={self.state}"),
                self.grants(()),
            ),
            "ABK and ABO both in offline_env": lambda: (
                self.undone(
                    offline=(
                        f"HOME={self.state} ABK_STATE_DIR={self.state} "
                        f"ABO_CORE_PATHS_STATE_DIR={self.state}"
                    )
                ),
                self.grants(()),
            ),
            "a stub still granted": lambda: (self.undone(), self.grants(STUBS[:1])),
        }.items():
            setup()
            p = self.run_script()
            self.assertNotEqual(p.returncode, 0, f"{label}\n{text(p)}")
            self.assertIn("send this output to the agents", p.stderr, label)
            self.conf.write_text(self.conf.read_text())
            self.export_dir.mkdir(mode=0o700, exist_ok=True)


class ServiceScripts(unittest.TestCase):
    """service-stop.sh and service-start.sh: the state check, the one granted
    command, and the wait."""

    UNIT = "audiobook-organizer.service"

    def setUp(self) -> None:
        self.box = Sandbox(self)
        self.conf = self.box.root / "rollback.conf"
        self.conf.write_text(f"bin = /x\nunit = {self.UNIT}\n")

    def script(self, verb: str, **more: str) -> Path:
        sub = {
            "CONF": str(self.conf),
            "SYSTEMCTL": str(self.box.shims / "systemctl"),
            "WAIT_SEC": "2",
            "POLL_SEC": "0.1",
        }
        sub.update(more)
        return script_copy(self.box.scripts, f"service-{verb}.sh", **sub)

    def go(self, verb: str, *args: str, **more: str) -> subprocess.CompletedProcess:
        return self.box.run(self.script(verb, **more), *args)

    def derived(self, verb: str, shown: str, *args: str, **more: str):
        """Run with no fixed WAIT_SEC, so the wait comes from the unit's timeout
        (the shim prints `shown` for it)."""
        (self.box.shims / f"timeout.{verb}").write_text(shown + "\n")
        return self.go(verb, *args, WAIT_SEC="", **more)

    def state(self) -> str:
        p = self.box.shims / "state"
        return p.read_text().strip() if p.exists() else "inactive"

    def systemctl_calls(self) -> list[str]:
        if not self.box.log.exists():
            return []
        return [ln for ln in self.box.log.read_text().splitlines() if ln.startswith("systemctl")]

    def test_it_runs_the_one_granted_command_and_waits_for_the_state(self) -> None:
        for verb, before, after in (
            ("stop", "active", "inactive"),
            ("start", "inactive", "active"),
        ):
            self.box.log.unlink(missing_ok=True)
            self.box.set_state(before)
            p = self.go(verb)
            self.assertEqual(p.returncode, 0, text(p))
            self.assertEqual(self.state(), after, verb)
            self.assertEqual(
                self.box.sudo_calls(),
                [f"sudo -n {self.box.shims}/systemctl {verb} {self.UNIT}"],
                "the one command the drop-in grants, nothing else as root",
            )
            self.assertIn(f"is {after}", p.stdout, verb)

    def test_already_there_runs_nothing(self) -> None:
        for verb, now in (("stop", "inactive"), ("stop", "failed"), ("start", "active")):
            self.box.set_state(now)
            p = self.go(verb)
            self.assertEqual(p.returncode, 0, text(p))
            self.assertIn("nothing to do", p.stdout, verb)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_a_failed_unit_is_already_stopped(self) -> None:
        # A boot that refused with exit 78 ends failed; a stop would not clear
        # that, so waiting for inactive would never end.
        self.box.set_state("failed")
        p = self.go("stop")
        self.assertEqual(p.returncode, 0, text(p))
        self.assertIn("already stopped: it is failed", p.stdout)
        self.assertEqual(self.box.sudo_calls(), [])
        self.assertEqual(self.state(), "failed")

    def test_a_stop_that_ends_failed_is_stopped(self) -> None:
        self.box.set_state("active")
        (self.box.shims / "change.result").write_text("failed\n")
        p = self.go("stop")
        self.assertEqual(p.returncode, 0, text(p))
        self.assertIn("is failed: stopped", p.stdout)
        self.assertEqual(
            self.box.sudo_calls(), [f"sudo -n {self.box.shims}/systemctl stop {self.UNIT}"]
        )

    def test_a_stop_still_activating_is_not_stopped(self) -> None:
        # A unit waiting out Restart= reads activating: never treated as stopped.
        self.box.set_state("active")
        (self.box.shims / "change.result").write_text("activating\n")
        p = self.go("stop", WAIT_SEC="0")
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("still activating after 0 seconds; wanted inactive or failed", p.stderr)

    def test_dry_run_says_what_would_run_and_runs_nothing(self) -> None:
        for verb, now in (("stop", "active"), ("start", "failed")):
            self.box.set_state(now)
            p = self.go(verb, "--dry-run")
            self.assertEqual(p.returncode, 0, text(p))
            self.assertIn("dry run only", p.stdout)
            self.assertIn(f"{verb} {self.UNIT}", p.stdout)
            self.assertEqual(self.state(), now)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_an_unreadable_state_changes_nothing(self) -> None:
        self.box.set_state(None)
        for verb in ("stop", "start"):
            p = self.go(verb)
            self.assertNotEqual(p.returncode, 0, text(p))
            self.assertIn("cannot read the state", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_a_command_that_fails_is_a_failure(self) -> None:
        (self.box.shims / "change.fail").write_text("")
        for verb, now in (("stop", "active"), ("start", "inactive")):
            self.box.set_state(now)
            p = self.go(verb)
            self.assertNotEqual(p.returncode, 0, text(p))
            self.assertIn(f"systemctl {verb} exited non-zero", p.stderr)

    def test_the_wait_comes_from_the_units_own_timeout_plus_a_margin(self) -> None:
        for verb, now, shown, seconds_ in (
            ("start", "inactive", "5min", 360),
            ("stop", "active", "1min", 120),
            ("start", "inactive", "1min 30s", 150),
            ("start", "inactive", "250ms", 61),
            ("stop", "active", "250ms", 61),
            ("stop", "active", "1min 30s", 150),
            ("start", "inactive", "2h", 3600),
            ("stop", "active", "2h", 3600),
        ):
            self.box.set_state(now)
            p = self.derived(verb, shown, "--dry-run")
            self.assertEqual(p.returncode, 0, f"{verb} {shown}\n{text(p)}")
            prop = "TimeoutStartUSec" if verb == "start" else "TimeoutStopUSec"
            self.assertIn(f"({prop} {shown})", p.stdout)
            self.assertIn(f"wait up to {seconds_} s", p.stdout, f"{verb} {shown}")
        self.assertEqual(self.box.sudo_calls(), [])

    def test_an_infinite_timeout_uses_the_fallback(self) -> None:
        for verb, now, prop in (
            ("start", "inactive", "TimeoutStartUSec"),
            ("stop", "active", "TimeoutStopUSec"),
        ):
            self.box.set_state(now)
            p = self.derived(verb, "infinity", "--dry-run")
            self.assertEqual(p.returncode, 0, text(p))
            self.assertIn(f"{prop} is infinity, so 900 s", p.stdout)
            self.assertIn("wait up to 960 s", p.stdout)

    def test_a_zero_timeout_means_no_timeout_and_uses_the_same_fallback(self) -> None:
        # systemd turns a Timeout*Sec of 0 into infinity, so a 0 is "no timeout", not
        # "give up at once" and not something to refuse.
        for verb, now, prop in (
            ("start", "inactive", "TimeoutStartUSec"),
            ("stop", "active", "TimeoutStopUSec"),
        ):
            for shown in ("0", "0s", "0us", "0min"):
                self.box.set_state(now)
                p = self.derived(verb, shown, "--dry-run")
                self.assertEqual(p.returncode, 0, f"{verb} {shown}\n{text(p)}")
                self.assertIn(
                    f"{prop} is {shown}, which systemd reads as no timeout, so 900 s", p.stdout
                )
                self.assertIn("wait up to 960 s", p.stdout, f"{verb} {shown}")
            # A real run waits that long, not zero seconds: the unit stays activating.
        self.box.set_state("inactive")
        (self.box.shims / "change.result").write_text("activating")
        p = self.derived("start", "0", MARGIN_SEC="0", FALLBACK_SEC="1")
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("still activating after 1 seconds; wanted active", p.stderr)
        # Close to zero is still a timeout.
        self.box.set_state("inactive")
        p = self.derived("start", "0.5s", "--dry-run")
        self.assertIn("wait up to 61 s", p.stdout)

    def test_a_timeout_that_cannot_be_read_changes_nothing(self) -> None:
        for verb, now, shown in (
            ("start", "inactive", "soon"),
            ("stop", "active", "5 min"),
            ("start", "inactive", ""),
            ("start", "inactive", "-1s"),
        ):
            self.box.set_state(now)
            p = self.derived(verb, shown)
            self.assertNotEqual(p.returncode, 0, f"{verb} {shown!r}\n{text(p)}")
            self.assertIn("cannot read Timeout", p.stderr)
            self.assertEqual(self.state(), now)
        (self.box.shims / "timeout.fail").write_text("")
        for verb, now, prop in (
            ("stop", "active", "TimeoutStopUSec"),
            ("start", "inactive", "TimeoutStartUSec"),
        ):
            self.box.set_state(now)
            p = self.derived(verb, "1min")
            self.assertNotEqual(p.returncode, 0, text(p))
            self.assertIn(f"cannot read {prop}", p.stderr)
        self.assertEqual(self.box.sudo_calls(), [])

    def test_a_fixed_wait_replaces_the_derived_one_for_both_verbs(self) -> None:
        for verb, now, stuck, wanted in (
            ("stop", "active", "deactivating", "inactive"),
            ("start", "inactive", "activating", "active"),
        ):
            (self.box.shims / "change.result").write_text(stuck)
            self.box.set_state(now)
            # 5min would be 360 s; the fixed 2 s is what it waits.
            (self.box.shims / f"timeout.{verb}").write_text("5min\n")
            p = self.go(verb)
            self.assertNotEqual(p.returncode, 0, f"{verb}\n{text(p)}")
            self.assertIn(f"still {stuck} after 2 seconds; wanted {wanted}", p.stderr, verb)

    def test_a_real_run_waits_as_long_as_the_derived_wait_says(self) -> None:
        (self.box.shims / "change.result").write_text("activating")
        self.box.set_state("inactive")
        p = self.derived("start", "1s", MARGIN_SEC="0")
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("still activating after 1 seconds; wanted active", p.stderr)

    def test_a_unit_that_never_reaches_the_state_times_out_naming_it(self) -> None:
        (self.box.shims / "change.result").write_text("deactivating")
        self.box.set_state("active")
        p = self.go("stop")
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("still deactivating after 2 seconds; wanted inactive", p.stderr)

    def test_a_started_unit_that_fails_ends_the_wait_at_once(self) -> None:
        (self.box.shims / "change.result").write_text("failed")
        self.box.set_state("inactive")
        p = self.go("start")
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("is failed; read its journal", p.stderr)
        self.assertNotIn("after 2 seconds", p.stderr)

    def test_a_bad_config_refuses_before_anything_runs(self) -> None:
        for label, body in (
            ("no unit", "bin = /x\n"),
            ("a space", "unit = a b.service\n"),
            ("a dash first", "unit = -x.service\n"),
            ("not a service", "unit = audiobook-organizer.timer\n"),
            ("a quote", "unit = a'b.service\n"),
        ):
            self.conf.write_text(body)
            for verb in ("stop", "start"):
                p = self.go(verb)
                self.assertNotEqual(p.returncode, 0, f"{label} {verb}\n{text(p)}")
        self.conf.unlink()
        refused = self.go("stop")
        self.assertNotEqual(refused.returncode, 0, text(refused))
        self.assertEqual(self.box.sudo_calls(), [])

    def test_arguments(self) -> None:
        for verb in ("stop", "start"):
            for args in (["--go"], ["a"], ["--dry-run", "x"]):
                self.assertEqual(self.go(verb, *args).returncode, 2, f"{verb} {args}")
        self.assertEqual(self.box.sudo_calls(), [])


class Hygiene(unittest.TestCase):
    NAMES = (
        "cutover-blockers-list.sh",
        "cutover-blockers-apply.sh",
        "service-stop.sh",
        "service-start.sh",
        "r2-p6-reinstall.sh",
        "r2-p6-undo.sh",
    )

    def test_every_script_is_executable_has_a_header_and_strict_mode(self) -> None:
        for name in self.NAMES:
            path = OWNER / name
            text_ = path.read_text()
            lines = text_.splitlines()
            self.assertEqual(lines[0], "#!/usr/bin/env bash", name)
            self.assertTrue(lines[1].startswith(f"# file: deploy/owner/{name}"), name)
            self.assertRegex(lines[2], r"^# version: \d+\.\d+\.\d+$", name)
            self.assertRegex(lines[3], r"^# guid: [0-9a-f-]{36}$", name)
            self.assertIn("set -euo pipefail", text_, name)
            self.assertTrue(os.access(path, os.X_OK), name)
            self.assertNotIn("sudo -S", text_, name)
            self.assertIn("--dry-run", text_, name)

    def test_the_scripts_call_only_the_granted_stubs_with_no_arguments(self) -> None:
        for name in ("cutover-blockers-list.sh", "cutover-blockers-apply.sh"):
            text_ = (OWNER / name).read_text()
            calls = re.findall(r'sudo -n "[^"]*"[^\n]*', text_)
            for c in calls:
                # No arguments; the one allowed redirection closes the held request (fd 9).
                self.assertRegex(c, r'^sudo -n "\$LIBDIR/\$STUB"( 9<&-)?\)? ?(\|\| RC=\$\?)?$', c)
            self.assertEqual(len(calls), 1, name)
        # The service scripts run one thing as root: the granted systemctl line.
        for verb in ("stop", "start"):
            text_ = (OWNER / f"service-{verb}.sh").read_text()
            self.assertEqual(
                re.findall(r"^\s*sudo\b.*$", text_, re.M),
                [
                    f'sudo -n "$SYSTEMCTL" {verb} "$UNIT" || fail "systemctl {verb} exited non-zero; $UNIT is now $(active_state)"'
                ],
                verb,
            )
            self.assertIn("SYSTEMCTL=/usr/bin/systemctl", text_)

    @unittest.skipUnless(shutil.which("shellcheck"), "shellcheck is not installed")
    def test_shellcheck_is_clean(self) -> None:
        for name in self.NAMES:
            p = subprocess.run(
                ["shellcheck", str(OWNER / name)], capture_output=True, text=True, check=False
            )
            self.assertEqual(p.returncode, 0, f"{name}\n{p.stdout}")


class InstallStep0Script(unittest.TestCase):
    """install-step0-helpers.sh: the owner scripts of the pinned commit into
    ~/aorg-owner/ (r2-p6-reinstall.sh pinned), then P6, against a local origin
    whose deploy/owner/ holds this checkout's own scripts. Its r2-p6-reinstall.sh
    has the host paths rewritten to the sandbox and keeps PIN="__PIN__", which
    the script under test must set."""

    STAGED = ("service-stop.sh", "service-start.sh", "cutover-blockers-list.sh",
              "cutover-blockers-apply.sh", "r2-p6-reinstall.sh")

    def setUp(self) -> None:
        self.box = Sandbox(self)
        r = self.box.root
        self.state = r / "state"
        self.state.mkdir()
        self.conf = r / "rollback.conf"
        self.after = r / "after.conf"
        self.installlog = r / "install.log"
        self.libdir = r / "libdir"
        self.libdir.mkdir()
        (self.libdir / "rollback_helper.py").write_text("# the bundle installed before P6\n")
        self.origin = r / "origin.git"
        self.work = r / "work"
        (self.work / "deploy" / "owner").mkdir(parents=True)
        (self.work / "deploy" / "rollback-helpers").mkdir()
        (self.work / "Makefile").write_text(P6_FAKE_MAKEFILE)
        (self.work / "deploy" / "rollback-helpers" / "rollback_helper.py").write_text("# pinned\n")
        for name in self.STAGED[:-1] + ("r2-p6-undo.sh",):
            shutil.copy(OWNER / name, self.work / "deploy" / "owner" / name)
        p6 = script_copy(self.box.root, "r2-p6-reinstall.sh", CONF=str(self.conf),
                         REPO=str(self.origin), LIBDIR=str(self.libdir))
        shutil.copy(p6, self.work / "deploy" / "owner" / "r2-p6-reinstall.sh")
        self.pin = self.commit("batcave")
        subprocess.run(["git", "clone", "-q", "--bare", str(self.work), str(self.origin)], check=True)
        self.conf.write_text(P6Base.BEFORE.format(
            bin=r / "bin", db=r / "db", state=self.state, arch=r / "arch", sbin=r / "stage", slc=r / "stage.conf"))
        body = self.conf.read_text()
        body += f"offline_env = HOME={self.state} ABO_CORE_PATHS_STATE_DIR={self.state}\n"
        body += f"export_dir = {self.box.home / 'aorg-owner' / 'export'}\n"
        self.after.write_text(body)
        self.script = script_copy(self.box.scripts, "install-step0-helpers.sh", REPO=str(self.origin))

    def commit(self, msg: str) -> str:
        git = ["git", "-C", str(self.work), "-c", "user.name=Alfred", "-c", "user.email=a@wayne.invalid"]
        if not (self.work / ".git").exists():
            subprocess.run([*git[:3], "init", "-q", "-b", "main"], check=True)
        subprocess.run([*git, "add", "-A"], check=True)
        subprocess.run([*git, "commit", "-q", "--allow-empty", "-m", msg], check=True)
        return subprocess.run([*git, "rev-parse", "HEAD"], check=True, capture_output=True, text=True).stdout.strip()

    def run_script(self, *args: str) -> subprocess.CompletedProcess:
        self.box.shims.joinpath("sudo-l").touch()
        return self.box.run(self.script, *args, extra={
            "INSTALL_LOG": str(self.installlog), "AFTER_CONF": str(self.after), "CONF_PATH": str(self.conf)})

    def installs(self) -> list[str]:
        return self.installlog.read_text().splitlines() if self.installlog.exists() else []

    def own(self, name: str) -> Path:
        return self.box.home / "aorg-owner" / name

    def test_dry_run_stages_the_pinned_scripts_and_runs_only_p6s_dry_run(self) -> None:
        conf = self.conf.read_text()
        p = self.run_script("--pin", self.pin, "--dry-run")
        self.assertEqual(p.returncode, 0, text(p))
        for name in self.STAGED:
            f = self.own(name)
            self.assertEqual(stat.S_IMODE(f.stat().st_mode), 0o700, name)
            want = (self.work / "deploy" / "owner" / name).read_text()
            if name == "r2-p6-reinstall.sh":
                want = want.replace('PIN="__PIN__"', f'PIN="{self.pin}"')
            self.assertEqual(f.read_text(), want, name)
        self.assertFalse(self.own("r2-p6-undo.sh").exists())
        self.assertIn("not copied: r2-p6-undo.sh", p.stdout)
        (line,) = self.installs()
        self.assertTrue(line.startswith("APPLY= REPLACE_CONF=1 "), line)
        self.assertEqual(self.box.sudo_calls(), [])
        self.assertEqual(self.conf.read_text(), conf)
        self.assertIn("nothing was installed", p.stdout)

    def test_the_install_runs_p6_and_its_grant_checks(self) -> None:
        lines = [f'    (root) NOPASSWD: {LIBDIR_REAL}/restore-offline "" ']
        lines += [f'    (root) NOPASSWD: {LIBDIR_REAL}/{s} ""' for s in STUBS]
        (self.box.shims / "sudo-l").write_text("\n".join(lines) + "\n")
        self.box.shims.joinpath("sudo-l").touch()
        p = self.box.run(self.script, "--pin", self.pin, extra={
            "INSTALL_LOG": str(self.installlog), "AFTER_CONF": str(self.after), "CONF_PATH": str(self.conf)})
        self.assertEqual(p.returncode, 0, text(p))
        dry, real = self.installs()
        self.assertTrue(real.startswith("APPLY=1 REPLACE_CONF=1 "), real)
        for s in ("cutover-blockers-list", "cutover-blockers-apply"):
            self.assertIn(f"ok: sudoers grants {s} with no arguments", p.stdout)
        self.assertIn("the Step 0 helpers are in place", p.stdout)
        again = self.box.run(self.script, "--pin", self.pin, extra={
            "INSTALL_LOG": str(self.installlog), "AFTER_CONF": str(self.after), "CONF_PATH": str(self.conf)})
        self.assertEqual(again.returncode, 0, text(again))
        self.assertIn("unchanged: r2-p6-reinstall.sh", again.stdout)

    def test_a_missing_grant_fails_the_run(self) -> None:
        (self.box.shims / "sudo-l").write_text(f'    (root) NOPASSWD: {LIBDIR_REAL}/restore-offline "" \n')
        p = self.box.run(self.script, "--pin", self.pin, extra={
            "INSTALL_LOG": str(self.installlog), "AFTER_CONF": str(self.after), "CONF_PATH": str(self.conf)})
        self.assertNotEqual(p.returncode, 0, text(p))
        self.assertIn("MISSING: sudoers line for cutover-blockers-list", p.stdout)
        self.assertNotIn("helpers are in place", p.stdout)

    def test_arguments_and_the_pin_are_checked_before_anything(self) -> None:
        for args in ((), ("--dry-run",), ("--pin",), ("--pin", self.pin[:12]), ("--pin", self.pin.upper()),
                     ("--pin", self.pin, "--joker")):
            p = self.run_script(*args)
            self.assertEqual(p.returncode, 2, f"{args}: {text(p)}")
        self.assertFalse((self.box.home / "aorg-owner" / "src").exists())
        self.assertEqual(self.installs(), [])

    def test_a_commit_not_on_main_refuses_and_stages_nothing(self) -> None:
        p = self.run_script("--pin", "e" * 40, "--dry-run")
        self.assertEqual(p.returncode, 1, text(p))
        self.assertIn("not on origin/main", p.stderr)
        for name in self.STAGED:
            self.assertFalse(self.own(name).exists(), name)
        self.assertEqual(self.installs(), [])

    def test_a_pin_without_an_owner_script_refuses_and_stages_nothing(self) -> None:
        old = self.pin
        (self.work / "deploy" / "owner" / "cutover-blockers-apply.sh").unlink()
        pin = self.commit("no apply script")
        subprocess.run(["git", "-C", str(self.work), "push", "-q", str(self.origin), "main"], check=True)
        p = self.run_script("--pin", pin, "--dry-run")
        self.assertEqual(p.returncode, 1, text(p))
        self.assertIn("has no deploy/owner/cutover-blockers-apply.sh", p.stderr)
        self.assertFalse(self.own("service-stop.sh").exists())
        self.assertEqual(self.run_script("--pin", old, "--dry-run").returncode, 0)

    def test_a_symlink_or_directory_in_place_of_a_script_refuses_and_copies_nothing(self) -> None:
        for make in (lambda d: d.symlink_to(self.box.root / "joker"), lambda d: d.mkdir()):
            d = self.own("cutover-blockers-list.sh")
            make(d)
            p = self.run_script("--pin", self.pin, "--dry-run")
            self.assertEqual(p.returncode, 1, text(p))
            self.assertIn("symlink or not a regular file", p.stderr)
            self.assertFalse(self.own("service-stop.sh").exists())
            self.assertFalse((self.box.root / "joker").exists())
            d.unlink() if d.is_symlink() else d.rmdir()
        self.assertEqual(self.installs(), [])

    def test_a_checkout_with_local_changes_refuses(self) -> None:
        self.assertEqual(self.run_script("--pin", self.pin, "--dry-run").returncode, 0)
        src = self.box.home / "aorg-owner" / "src"
        (src / "Makefile").write_text("# the Riddler was here\n")
        p = self.run_script("--pin", self.pin, "--dry-run")
        self.assertEqual(p.returncode, 1, text(p))
        self.assertIn("has local changes", p.stderr)


if __name__ == "__main__":
    unittest.main()
