#!/usr/bin/env python3
# file: scripts/ci/require_all_success.py
# version: 0.1.0
# guid: d59cb5da-6ecd-4ead-b15c-b3ca42ce8f52
# last-edited: 2026-12-02
"""Fail unless every named job result is `success`.

Usage: require_all_success.py NAME=RESULT [NAME=RESULT ...]

nightly.yml's `nightly-go-summary` job passes it each needed job's
`needs.<job>.result`. A job that was skipped or cancelled is a failure here,
not only one that failed: a shard that never ran is no evidence that its tests
pass, and GitHub reports a job as `skipped` when an upstream job it needs
failed. Anything that is not exactly `success` fails, including an empty
result (a job missing from `needs`), so a future result value cannot pass by
being unrecognised. Stdlib only.
"""

from __future__ import annotations

import sys


def check(pairs: list[str]) -> list[str]:
    """The `name=result` entries that are not a success, as messages."""
    if not pairs:
        return ["no job results given: nothing was checked"]
    bad = []
    for pair in pairs:
        name, sep, result = pair.partition("=")
        if not sep or not name:
            bad.append(f"malformed argument {pair!r}, want NAME=RESULT")
        elif result != "success":
            bad.append(f"{name}: {result or 'no result'}")
    return bad


def main(argv: list[str]) -> int:
    for pair in argv:
        print(pair)
    bad = check(argv)
    for msg in bad:
        print(f"::error::{msg}")
    if bad:
        print(f"{len(bad)} of {len(argv)} jobs did not succeed")
        return 1
    print(f"all {len(argv)} jobs succeeded")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
