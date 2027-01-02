# file: scripts/tests/test_check_core_pin.py
# guid: a13d364d-9dab-4052-8485-9961de84e875
"""Tests for scripts/ci/check_core_pin.py."""

from __future__ import annotations

import copy
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "ci"))

import check_core_pin as ccp  # noqa: E402

GO_MOD = (
    "module x\n\nrequire (\n\tgithub.com/falkcorp/mediacore v0.4.0\n\tgithub.com/a/b v1.0.0\n)\n"
)
PACKAGE = {"dependencies": {"@mediacore/shell": "0.4.0", "react": "^19.0.0"}}
REG = "https://registry.npmjs.org/@mediacore/"
LOCK = {
    "packages": {
        "": {},
        "node_modules/@mediacore/shell": {"version": "0.4.0", "resolved": REG + "shell-0.4.0.tgz"},
        "node_modules/@mediacore/ui-kit": {
            "version": "0.4.0",
            "resolved": REG + "ui-kit-0.4.0.tgz",
        },
    }
}


class GoTests(unittest.TestCase):
    def test_release_passes(self) -> None:
        self.assertEqual(ccp.go_problems(GO_MOD), ("v0.4.0", []))

    def test_single_line_require_with_comment(self) -> None:
        mod = f"require {ccp.MODULE} v1.2.3 // indirect\n"
        self.assertEqual(ccp.go_problems(mod), ("v1.2.3", []))

    def test_replace_fails_in_both_spellings(self) -> None:
        for line in (
            f"replace {ccp.MODULE} => ../mediacore\n",
            f"replace (\n\t{ccp.MODULE} v0.4.0 => ./core\n)\n",
        ):
            self.assertEqual(len(ccp.go_problems(GO_MOD + line)[1]), 1, line)

    def test_pseudo_version_and_missing_fail(self) -> None:
        mod = GO_MOD.replace("v0.4.0", "v0.4.1-0.20270102000000-abcdefabcdef")
        self.assertEqual(len(ccp.go_problems(mod)[1]), 1)
        self.assertEqual(ccp.go_problems("module x\n")[0], None)


class NpmTests(unittest.TestCase):
    def problems(self, want: str = "0.4.0", **entry: object) -> list[str]:
        lock = copy.deepcopy(LOCK)
        lock["packages"]["node_modules/@mediacore/ui-kit"].update(entry)
        return ccp.npm_problems(PACKAGE, lock, want)

    def test_equal_versions_pass(self) -> None:
        self.assertEqual(self.problems(), [])

    def test_go_moved_alone_fails(self) -> None:
        self.assertEqual(len(self.problems(want="0.5.0")), 3)

    def test_transitive_package_on_another_version_fails(self) -> None:
        self.assertEqual(len(self.problems(version="0.3.0")), 1)

    def test_link_or_file_source_fails(self) -> None:
        self.assertEqual(len(self.problems(link=True)), 1)
        self.assertEqual(len(self.problems(resolved="file:../x.tgz")), 1)

    def test_range_in_package_json_fails(self) -> None:
        package = {"dependencies": {"@mediacore/shell": "^0.4.0"}}
        self.assertEqual(len(ccp.npm_problems(package, LOCK, "0.4.0")), 1)

    def test_declared_but_not_locked_fails(self) -> None:
        package = {"dependencies": {"@mediacore/api-client": "0.4.0"}}
        self.assertEqual(len(ccp.npm_problems(package, LOCK, "0.4.0")), 1)


class TreeTests(unittest.TestCase):
    def test_core_directory_and_go_work_fail(self) -> None:
        self.assertEqual(ccp.tree_problems([]), [])
        self.assertEqual(len(ccp.tree_problems(["core/go.mod", "core/x.go", "go.work"])), 2)


if __name__ == "__main__":
    unittest.main()
