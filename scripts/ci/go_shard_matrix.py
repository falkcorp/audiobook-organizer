#!/usr/bin/env python3
# file: scripts/ci/go_shard_matrix.py
# version: 0.1.0
# guid: 14275ffe-bf89-4982-ad1c-e127f3549930
# last-edited: 2026-12-02
"""Print the Go test shard matrices, the single definition ci.yml and nightly.yml share.

ci.yml's `go-test-short-shards` and `fixture-tests` jobs and nightly.yml's
`go-short-shards` and `go-fixture-shards` jobs all take their matrix from this
script's output through `fromJSON`, so a shard added or removed here reaches
both workflows and neither can drift from the other. The counts live where the
code that consumes them lives:

  short    short_test_shards.SHORT_SHARDS root shards `K/N`, then `core/N`
  fixture  fixture_test_packages.SHARDS shards `K/N`

With --github-output FILE (the Actions $GITHUB_OUTPUT file) it appends
`short=<json>` and `fixture=<json>` lines; it always prints them.
scripts/tests/test_go_shard_matrix.py pins the workflows to this script.
Stdlib only.
"""

from __future__ import annotations

import argparse
import json
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import fixture_test_packages as ftp  # noqa: E402
import short_test_shards as sts  # noqa: E402


def short_shards() -> list[str]:
    n = sts.SHORT_SHARDS
    return [f"{k}/{n}" for k in range(1, n + 1)] + [f"core/{n}"]


def fixture_shards() -> list[str]:
    n = ftp.SHARDS
    return [f"{k}/{n}" for k in range(1, n + 1)]


def render() -> dict[str, str]:
    return {
        "short": json.dumps(short_shards(), separators=(",", ":")),
        "fixture": json.dumps(fixture_shards(), separators=(",", ":")),
    }


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n", 1)[0])
    ap.add_argument("--github-output", help="append short=... and fixture=... to this file")
    args = ap.parse_args(argv)
    lines = [f"{k}={v}" for k, v in render().items()]
    for line in lines:
        print(line)
    if args.github_output:
        with open(args.github_output, "a", encoding="utf-8") as fh:
            fh.write("\n".join(lines) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
