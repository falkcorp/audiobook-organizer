#!/usr/bin/env python3
# file: core/scripts/ci/core_kit_coverage.py
# guid: 0f4c7a8e-5b21-4d9a-b3e6-91c2d7f05a44
"""SC5 test kits: coverage of the SDK test kits, measured through their consumers.

A test kit (``auth/authtest``, ``rbac/rbactest``, ``storage/index/indextest`` ...)
is a public SDK package that holds a conformance suite, fakes or fixtures for an
app's own tests. It has no test file of its own by design: the suite is proven by
running it against a real implementation, and that run lives in the package that
owns the implementation (``internal/authstore`` runs ``authtest``). Measured the
usual way, each kit is in the profile at 0 % although every line of it runs on
every PR, so SC5 reported eight such kits as untested.

This script finds the kits (SDK packages named ``*test`` with no test file of
their own; ``kernel/``, ``internal/`` and ``examples/`` are not SDK packages),
finds every package whose tests import one, and runs those tests once with
``-coverpkg`` set to the kits. The resulting profile holds only kit files;
core_coverage_by_package.py --kit-profile takes each kit's figure from it. A kit
nothing imports stays at 0 % and still fails the floor.

Writes kits.out (the profile) and kits-test.log under --out. Exits with go
test's status, so the caller can report a failing run the way it reports the
main run's. Stdlib only.
"""

from __future__ import annotations

import argparse
import json
import pathlib
import re
import subprocess
import sys

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import core_ci_lib as lib  # noqa: E402

CORE_DIR = pathlib.Path(__file__).resolve().parents[2]
NOT_SDK = re.compile(r"(^|/)(kernel|internal|examples)(/|$)")
KIT_NAME = re.compile(r"[a-z0-9]+test$")


def list_packages(core: pathlib.Path) -> list[dict]:
    """go list -json ./... decoded (a stream of objects, not an array)."""
    res = subprocess.run(
        ["go", "list", "-json", "./..."],
        cwd=core,
        env=lib.go_env(),
        capture_output=True,
        text=True,
        check=True,
    )
    decoder = json.JSONDecoder()
    text, pos, out = res.stdout, 0, []
    while True:
        while pos < len(text) and text[pos].isspace():
            pos += 1
        if pos >= len(text):
            return out
        obj, pos = decoder.raw_decode(text, pos)
        out.append(obj)


def kits_and_consumers(packages: list[dict], module: str) -> tuple[list[str], list[str]]:
    prefix = module.rstrip("/") + "/"
    kits = []
    for p in packages:
        path = p["ImportPath"]
        rel = path[len(prefix) :] if path.startswith(prefix) else path
        if NOT_SDK.search(rel) or not KIT_NAME.fullmatch(rel.rpartition("/")[2]):
            continue
        if p.get("TestGoFiles") or p.get("XTestGoFiles"):
            continue
        kits.append(path)
    wanted = set(kits)
    consumers = sorted(
        p["ImportPath"]
        for p in packages
        if wanted & set(p.get("TestImports", []) + p.get("XTestImports", []))
    )
    return sorted(kits), consumers


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--out", type=pathlib.Path, required=True, help="directory for kits.out")
    args = parser.parse_args(argv)
    args.out.mkdir(parents=True, exist_ok=True)
    profile = args.out / "kits.out"
    log = args.out / "kits-test.log"
    module = lib.module_path(CORE_DIR)
    kits, consumers = kits_and_consumers(list_packages(CORE_DIR), module)
    if not kits or not consumers:
        profile.write_text("mode: set\n", encoding="utf-8")
        log.write_text(f"kits: {kits}\nconsumers: {consumers}\nnothing to run\n", encoding="utf-8")
        return 0
    res = subprocess.run(
        ["go", "test", "-short", "-count=1", "-coverpkg=" + ",".join(kits),
         "-coverprofile=" + str(profile), *consumers],
        cwd=CORE_DIR,
        env=lib.go_env(),
        capture_output=True,
        text=True,
        check=False,
    )
    log.write_text(
        f"kits: {' '.join(kits)}\nconsumers: {' '.join(consumers)}\n\n" + res.stdout + res.stderr,
        encoding="utf-8",
    )
    return res.returncode


if __name__ == "__main__":
    sys.exit(main())
