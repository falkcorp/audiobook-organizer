#!/usr/bin/env python3
# file: scripts/ci/run_unittests_parallel.py
# guid: 3f6c1e2a-8b4d-4f7e-9a51-c2d7e8b90f14
"""Run `python3 -m unittest discover` for a directory, one process per test
module, several modules at once.

ci.yml's Repo Guards ran `unittest discover -s scripts` serially: 552 s of a
17-minute job in run 49217955825 (2026-12-14). The suites are mostly waiting on
subprocesses, so running modules side by side cuts the wall time to about the
slowest module. Each module's output is printed whole when it finishes, and the
exit code is non-zero when any module failed or found no tests to load.

usage: run_unittests_parallel.py [--jobs N] DIR [DIR ...]
"""

from __future__ import annotations

import argparse
import concurrent.futures
import os
import subprocess
import sys
import time
import unittest


def modules(start: str) -> list[str]:
    """Dotted names of the test modules `discover -s start -p test_*.py` loads."""
    suite = unittest.defaultTestLoader.discover(start, pattern="test_*.py", top_level_dir=start)
    found: set[str] = set()

    def walk(s: unittest.TestSuite) -> None:
        for t in s:
            if isinstance(t, unittest.TestSuite):
                walk(t)
            else:
                # A module that failed to import, or skipped itself at import
                # (raise SkipTest), is a placeholder test from unittest.loader
                # whose id is unittest.loader.<Class>.<dotted module>.
                mod = type(t).__module__
                if mod == "unittest.loader":
                    found.add(".".join(t.id().split(".")[3:]))
                else:
                    found.add(mod)

    walk(suite)
    for name in list(found):
        sys.modules.pop(name, None)
    return sorted(found)


def run(start: str, mod: str) -> tuple[str, int, float, str]:
    t0 = time.monotonic()
    # discover, not `unittest <module>`: a module that raises SkipTest at
    # import (a missing optional dependency) is a skip under discover, as in
    # the serial run, and an import error under a plain module name.
    *pkg, base = mod.split(".")
    res = subprocess.run(
        [
            sys.executable,
            "-m",
            "unittest",
            "discover",
            "-v",
            "-s",
            os.path.join(start, *pkg),
            "-t",
            start,
            "-p",
            base + ".py",
        ],
        # The caller's directory (the repo root), as for the serial run, which
        # some tests import from (`import scripts.x`).
        cwd=os.getcwd(),
        capture_output=True,
        text=True,
    )
    return mod, res.returncode, time.monotonic() - t0, res.stdout + res.stderr


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--jobs", type=int, default=(os.cpu_count() or 2) * 2)
    ap.add_argument("dirs", nargs="+")
    args = ap.parse_args()
    failed: list[str] = []
    for start in args.dirs:
        start = os.path.abspath(start)
        mods = modules(start)
        if not mods:
            print(f"::error::no test modules under {start}", flush=True)
            return 1
        print(f"{start}: {len(mods)} test modules, {args.jobs} at once", flush=True)
        with concurrent.futures.ThreadPoolExecutor(max_workers=args.jobs) as ex:
            futs = [ex.submit(run, start, m) for m in mods]
            for fut in concurrent.futures.as_completed(futs):
                mod, rc, secs, out = fut.result()
                status = "ok" if rc == 0 else "FAIL"
                print(f"=== {mod}: {status} in {secs:.0f}s", flush=True)
                print(out, end="" if out.endswith("\n") else "\n", flush=True)
                if rc != 0:
                    failed.append(f"{os.path.basename(start)}/{mod}")
    if failed:
        print(f"::error::{len(failed)} test module(s) failed: {', '.join(failed)}", flush=True)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
