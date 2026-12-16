#!/usr/bin/env python3
# file: core/scripts/ci/test_core_kit_coverage.py
# guid: 6e2b9d14-3a7c-4f05-8e91-b4d0c6a2f37e
"""Tests for core_kit_coverage.py (12 §12.3 SC5). Run: python3 -m unittest discover -s core/scripts/ci -p 'test_*.py'."""

from __future__ import annotations

import pathlib
import sys
import unittest

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import core_kit_coverage as kc  # noqa: E402

MOD = "github.com/falkcorp/mediacore"


def pkg(rel: str, tests: bool = False, imports: tuple[str, ...] = ()) -> dict:
    p = {"ImportPath": f"{MOD}/{rel}", "TestImports": [f"{MOD}/{i}" for i in imports]}
    if tests:
        p["TestGoFiles"] = ["x_test.go"]
    return p


class KitsTest(unittest.TestCase):
    def test_kits_are_untested_sdk_packages_named_test_and_consumers_import_them(self) -> None:
        packages = [
            pkg("auth/authtest"),
            pkg("coretest", tests=True),  # has its own tests: measured the usual way
            pkg("internal/fooTest"),
            pkg("internal/bartest"),  # not SDK
            pkg("rbac/rbactest"),
            pkg("internal/authstore", tests=True, imports=("auth/authtest",)),
            pkg("rbac", tests=True, imports=("rbac/rbactest", "library")),
            pkg("library", tests=True, imports=("coretest",)),
        ]
        kits, consumers = kc.kits_and_consumers(packages, MOD)
        self.assertEqual(kits, [f"{MOD}/auth/authtest", f"{MOD}/rbac/rbactest"])
        self.assertEqual(consumers, [f"{MOD}/internal/authstore", f"{MOD}/rbac"])


if __name__ == "__main__":
    unittest.main()
