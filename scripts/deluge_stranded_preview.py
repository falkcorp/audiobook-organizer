#!/usr/bin/env python3
# file: scripts/deluge_stranded_preview.py
# version: 1.0.0
# guid: 9e4b6d21-7c3a-4f58-a0b2-6d8e1f3c5a97
# last-edited: 2026-12-01
"""List stranded Deluge downloads for review. READ-ONLY.

A stranded download is a labeled torrent Deluge finished (or lost the
.torrent metadata of) whose content is in no book: Deluge never moved it to an
import path, so the organizer never saw it. This script asks the server for
them (GET /api/v1/deluge/discover?stranded=true) and prints one row per
torrent, grouped by status:

  finished       Deluge reports it complete; content on disk; no book holds it.
  metadata_lost  Deluge lost the metadata (no size, no file list), so it never
                 completes or moves; content on disk, completeness unverified.
  not_on_disk    content path missing on the server; usually a save path in
                 Deluge's container namespace with no deluge_path_mappings row.

It only issues GET requests. It never imports, moves or removes anything; an
import is a separate, per-torrent POST /api/v1/deluge/discover/import (single
file) or the folder import, after review.

Cross-check before importing: a download imported without its torrent link
and then organized as a copy can still be listed, because discovery matches
paths against each book's current file path, not against every file row.

The route needs deluge_discovery_enabled=true and the integrations.manage
permission.

Usage:
  scripts/deluge_stranded_preview.py --base https://<server>:<port> [--insecure]
      [--token-file PATH] [--label audiobooks] [--tsv out.tsv]
"""

from __future__ import annotations

import argparse
import csv
import json
import os
import ssl
import sys
import urllib.parse
import urllib.request

DEFAULT_TOKEN_FILE = os.path.expanduser("~/.config/audiobook-organizer/api-key")
STATUS_ORDER = ("finished", "metadata_lost", "not_on_disk")
COLUMNS = (
    "status",
    "hash",
    "name",
    "state",
    "progress",
    "total_size",
    "content_path",
    "remote_content_path",
    "reason",
)


def read_token(token_file: str) -> str:
    """Read the API key: a bare abk_... line or an api_key=... line."""
    try:
        with open(token_file) as f:
            lines = [ln.strip() for ln in f if ln.strip()]
    except OSError as e:
        sys.exit(f"FATAL: cannot read token file {token_file}: {e}")
    for ln in lines:
        if ln.startswith("api_key="):
            return ln.split("=", 1)[1].strip()
    if len(lines) == 1 and "=" not in lines[0]:
        return lines[0]
    sys.exit(f"FATAL: no bare token or api_key= line found in {token_file}")


def discover_url(base: str, label: str | None) -> str:
    query = {"stranded": "true"}
    if label:
        query["label"] = label
    return base.rstrip("/") + "/api/v1/deluge/discover?" + urllib.parse.urlencode(query)


def fetch_stranded(url: str, token: str, insecure: bool, timeout: int = 120) -> list[dict]:
    """GET the stranded list. The only request this script makes."""
    req = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}"}, method="GET")
    ctx = ssl._create_unverified_context() if insecure else None
    with urllib.request.urlopen(req, timeout=timeout, context=ctx) as resp:
        body = json.loads(resp.read().decode())
    return (body.get("data") or {}).get("candidates") or []


def group_rows(candidates: list[dict]) -> list[dict]:
    """Rows sorted by status (known order first), then name."""
    rank = {s: i for i, s in enumerate(STATUS_ORDER)}
    rows = [{c: cand.get(c, "") for c in COLUMNS} for cand in candidates]
    rows.sort(key=lambda r: (rank.get(r["status"], len(rank)), str(r["name"]).lower()))
    return rows


def summary(rows: list[dict]) -> str:
    counts: dict[str, int] = {}
    for r in rows:
        counts[r["status"]] = counts.get(r["status"], 0) + 1
    parts = [f"{s}={counts[s]}" for s in sorted(counts, key=lambda s: (s not in STATUS_ORDER, s))]
    return f"{len(rows)} stranded: " + (", ".join(parts) if parts else "none")


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument(
        "--base", default=os.environ.get("ABK_API_URL"), help="API base URL (or set ABK_API_URL)"
    )
    ap.add_argument("--token-file", default=DEFAULT_TOKEN_FILE)
    ap.add_argument(
        "--label", default=None, help="Deluge label (default: the server's deluge_discovery_label)"
    )
    ap.add_argument(
        "--insecure", action="store_true", help="skip TLS verification (self-signed cert)"
    )
    ap.add_argument("--tsv", default=None, help="also write the rows to this TSV file")
    args = ap.parse_args(argv)
    if not args.base:
        ap.error("--base is required (or set ABK_API_URL)")

    rows = group_rows(
        fetch_stranded(
            discover_url(args.base, args.label), read_token(args.token_file), args.insecure
        )
    )
    out = csv.DictWriter(sys.stdout, fieldnames=COLUMNS, delimiter="\t", lineterminator="\n")
    out.writeheader()
    out.writerows(rows)
    if args.tsv:
        with open(args.tsv, "w", newline="") as f:
            w = csv.DictWriter(f, fieldnames=COLUMNS, delimiter="\t", lineterminator="\n")
            w.writeheader()
            w.writerows(rows)
    print(summary(rows), file=sys.stderr)
    return 0


if __name__ == "__main__":
    sys.exit(main())
