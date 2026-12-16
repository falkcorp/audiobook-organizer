#!/usr/bin/env python3
# file: scripts/check_private_info.py
# guid: 3f6c2b8e-9d41-4a7f-b5e2-1c8a0d7f4e93
"""Reject private hosts, home paths and internal IPs in this public repo.

The deny list is stored as salted SHA-256 hashes, so this file does not
republish the names it guards. Every host-like token is split into its labels
and dot-suffixes, and each piece is hashed and looked up; home directories
(`/Users/<name>`, `/home/<name>`, `-Users-<name>-`) are checked by user name.
Internal 172.16.x.y addresses are matched structurally.

Modes:
  check_private_info.py            scan every tracked file (CI)
  check_private_info.py --staged   scan lines added in the index (pre-commit)
  check_private_info.py --hash X   print the hash to add a new deny entry

Use placeholders instead: /path/to/audiobook-organizer, /Users/owner,
u0-host / u1-host, books.example.com, 192.0.2.x (RFC 5737).
"""

from __future__ import annotations

import hashlib
import re
import subprocess
import sys

SALT = b"abo-private-guard-v1:"

# sha256(SALT + token) for host labels/domains, names and addresses.
DENY_TOKENS = {
    "04425d685111ddbec9c07a3447140611e0d581664c4a863a812ab70670a4aa10",
    "58a8c0997dca0fe679b45bdf4f07a3aced7973c86fb06ae9aa7ce15bddf71c45",
    "fd6a805e53c02e9a1b5d97b0a8cc1d13fb2aca54bdcd1a106cc223216299ce96",
    "8ee4779650872ba98389605de54c75c9a13ad7fe9c5d2b7f14d6c4f86d53e818",
    "b4387e5c955239e90b656714c76b6feccdce3f5ab9066026ceca5e2527611896",
    "4680bbab96ad258c9c2d69215a80909057fe3e397584bb681d8b3c89115ce928",
    "0c1133638e4b580727c3e17ec9980b046590497a6d659f91bbfc462610f57ca0",
    "5eb729a2ec777935fb68010c91b35074baf771e7059e54301e79d28f746a94cb",
}

# sha256(SALT + "user:" + name) for home-directory user names.
DENY_USERS = {
    "f42d906c8f9e09b4425cfa4af26aef79397f4c66ea306fed901c9282ef1a445c",
}

TOKEN_RE = re.compile(rb"[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*")
HOME_RE = re.compile(rb"(?i)(?:users|home)[/\\-]+([A-Za-z0-9._]+)")
IP_RE = re.compile(rb"\b172\.16\.\d{1,3}\.\d{1,3}\b")


def _h(value: bytes) -> str:
    return hashlib.sha256(SALT + value).hexdigest()


_SEEN: dict[bytes, bool] = {}


def _token_hits(token: bytes) -> bool:
    token = token.lower()
    cached = _SEEN.get(token)
    if cached is not None:
        return cached
    _SEEN[token] = hit = _token_hits_uncached(token)
    return hit


def _token_hits_uncached(token: bytes) -> bool:
    labels = token.split(b".")
    pieces = set(labels)
    for i in range(len(labels)):
        pieces.add(b".".join(labels[i:]))
    pieces.add(token)
    return any(_h(p) in DENY_TOKENS for p in pieces if p)


def line_problems(line: bytes) -> list[str]:
    problems = []
    if IP_RE.search(line):
        problems.append("internal IP (use 192.0.2.x)")
    for m in HOME_RE.finditer(line):
        if _h(b"user:" + m.group(1).lower()) in DENY_USERS:
            problems.append("owner home path (use /Users/owner or /path/to/...)")
            break
    for m in TOKEN_RE.finditer(line):
        if _token_hits(m.group(0)):
            problems.append("private host/name (use u0-host, example.com, owner@example.com)")
            break
    return problems


def _is_binary(data: bytes) -> bool:
    return b"\0" in data[:8000]


def scan_tracked() -> list[str]:
    files = subprocess.run(["git", "ls-files", "-z"], capture_output=True, check=True).stdout.split(
        b"\0"
    )
    out = []
    for name in filter(None, files):
        path = name.decode(errors="replace")
        for p in line_problems(name):
            out.append(f"{path}: (file name) {p}")
        try:
            with open(name, "rb") as fh:
                data = fh.read()
        except (FileNotFoundError, IsADirectoryError):
            continue
        if _is_binary(data):
            continue
        for lineno, line in enumerate(data.splitlines(), 1):
            for p in line_problems(line):
                out.append(f"{path}:{lineno}: {p}")
    return out


def scan_staged() -> list[str]:
    diff = subprocess.run(
        ["git", "diff", "--cached", "--unified=0", "--no-color", "--no-ext-diff"],
        capture_output=True,
        check=True,
    ).stdout
    out = []
    path = "?"
    for line in diff.splitlines():
        if line.startswith(b"+++ "):
            path = line[6:].decode(errors="replace") if line.startswith(b"+++ b/") else "?"
            for p in line_problems(line[4:]):
                out.append(f"{path}: (file name) {p}")
            continue
        if line.startswith(b"+"):
            for p in line_problems(line[1:]):
                out.append(f"{path}: {p}")
    return out


def main(argv: list[str]) -> int:
    if len(argv) == 3 and argv[1] == "--hash":
        print(_h(argv[2].lower().encode()))
        return 0
    problems = scan_staged() if "--staged" in argv else scan_tracked()
    if not problems:
        return 0
    print("This repo is public. Private hosts, paths or IPs found:", file=sys.stderr)
    for p in problems[:50]:
        print(f"  {p}", file=sys.stderr)
    if len(problems) > 50:
        print(f"  ... and {len(problems) - 50} more", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
