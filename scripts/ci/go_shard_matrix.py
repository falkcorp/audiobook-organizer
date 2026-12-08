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

  short    short_test_shards.SHORT_SHARDS root shards `K/N`, then
           short_test_shards.CORE_SHARDS core shards `core/K/C`
  fixture  fixture_test_packages.SHARDS shards `K/N`

With --github-output FILE (the Actions $GITHUB_OUTPUT file) it appends
`short=<json>` and `fixture=<json>` lines; it always prints them.
With --coverage-profiles DIR it instead prints the coverage profile paths the
root short shards upload (`DIR/coverage-1.out ...`), which ci.yml's `coverage`
job merges, so that job names no shard count either; --core-coverage-profiles
DIR does the same for the core shards (`DIR/coverage-core-1.out ...`).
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
    n, c = sts.SHORT_SHARDS, sts.CORE_SHARDS
    return [f"{k}/{n}" for k in range(1, n + 1)] + [f"core/{k}/{c}" for k in range(1, c + 1)]


def fixture_shards() -> list[str]:
    n = ftp.SHARDS
    return [f"{k}/{n}" for k in range(1, n + 1)]


def coverage_profiles(directory: str) -> list[str]:
    """The coverage profile every root short shard uploads, as `DIR/coverage-K.out`.

    ci.yml's go-test-short-shards names each root shard's artifact
    `coverage-K` (K from the shard's `K/N`) and skips the upload for the core
    shard, which writes no profile. The `coverage` job merges exactly this
    list, so a shard added here is merged and a shard whose artifact is missing
    fails the merge instead of silently lowering the total.
    """
    return [
        f"{directory}/coverage-{spec.split('/')[0]}.out"
        for spec in short_shards()
        if not spec.startswith("core/")
    ]


def core_coverage_profiles(directory: str) -> list[str]:
    """The coverage profile every core shard uploads, as `DIR/coverage-core-K.out`.

    ci.yml's go-test-short-shards names a core shard's artifact `coverage-core-K`
    (K from its `core/K/C`), and the `coverage` job merges exactly this list
    into core/coverage.out for `make -C core coverage-floor`.
    """
    return [
        f"{directory}/coverage-core-{spec.split('/')[1]}.out"
        for spec in short_shards()
        if spec.startswith("core/")
    ]


def render() -> dict[str, str]:
    return {
        "short": json.dumps(short_shards(), separators=(",", ":")),
        "fixture": json.dumps(fixture_shards(), separators=(",", ":")),
    }


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n", 1)[0])
    ap.add_argument("--github-output", help="append short=... and fixture=... to this file")
    ap.add_argument(
        "--coverage-profiles",
        metavar="DIR",
        help="print the root shards' coverage profile paths under DIR, space-separated, and exit",
    )
    ap.add_argument(
        "--core-coverage-profiles",
        metavar="DIR",
        help="print the core shards' coverage profile paths under DIR, space-separated, and exit",
    )
    args = ap.parse_args(argv)
    if args.core_coverage_profiles:
        print(" ".join(core_coverage_profiles(args.core_coverage_profiles)))
        return 0
    if args.coverage_profiles:
        print(" ".join(coverage_profiles(args.coverage_profiles)))
        return 0
    lines = [f"{k}={v}" for k, v in render().items()]
    for line in lines:
        print(line)
    if args.github_output:
        with open(args.github_output, "a", encoding="utf-8") as fh:
            fh.write("\n".join(lines) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
