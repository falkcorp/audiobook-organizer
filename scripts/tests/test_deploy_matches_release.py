#!/usr/bin/env python3
# file: scripts/tests/test_deploy_matches_release.py
# guid: 93a1226c-0563-4a32-b500-4d411219a748
"""`make deploy` ships build-linux's binary; `make deploy-release` and the
automatic deploy ship .goreleaser.yml's. The live server must run the same program
on either route: same CGO setting, build tags and compile flags."""

import re
import subprocess
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]


def make_build() -> dict:
    out = subprocess.run(
        ["make", "-n", "build-linux", "VERSION=v0"],
        cwd=REPO,
        check=True,
        capture_output=True,
        text=True,
    ).stdout.replace("\\\n", " ")
    line = next(
        ln for ln in out.splitlines() if "go build" in ln and "audiobook-organizer-linux" in ln
    )
    return {
        "cgo": re.search(r"CGO_ENABLED=(\d)", line)[1],
        "tags": sorted(re.search(r'-tags "([^"]*)"', line)[1].split()),
        "trimpath": "-trimpath" in line,
        "stripped": "-s -w" in line,
        "static_glue": "-extldflags" in line,
    }


def release_build() -> dict:
    text = (REPO / ".goreleaser.yml").read_text()
    build = text[text.index("\nbuilds:") : text.index("\narchives:")]

    def items(key: str) -> list[str]:
        block = re.search(rf"^    {key}:\n((?:      - .*\n)+)", build, re.M)
        return [ln.strip()[2:] for ln in block[1].splitlines()] if block else []

    return {
        "cgo": next(e for e in items("env") if e.startswith("CGO_ENABLED=")).split("=")[1],
        "tags": sorted(items("tags")),
        "trimpath": "-trimpath" in items("flags"),
        "stripped": "-s -w" in items("ldflags"),
        "static_glue": any("-extldflags" in f for f in items("ldflags")),
    }


class DeployMatchesRelease(unittest.TestCase):
    def test_both_deploy_routes_build_the_same_program(self) -> None:
        self.assertEqual(make_build(), release_build())
        self.assertIn("embed_frontend", release_build()["tags"])


if __name__ == "__main__":
    unittest.main()
