#!/usr/bin/env python3
# file: scripts/added_at_backfill.py
# version: 1.0.0
# guid: 4c9e2a71-8b3d-4f60-a2e5-7d1b0c93f548
# last-edited: 2026-12-02
"""Preview and apply the "Fix the date added on organized copies" repair.

The fixer is maintenance.added-at-from-source. It sets Book.AddedAt on
organize copies made before 2026-12-02 so AudioBooth's Recently Added stops
listing old books as new. Every write is journaled: "undo last apply" on a
book, or reverting the apply operation, takes it back.

USAGE (from a checkout that holds .env and .claude/.api-token)
    python3 scripts/added_at_backfill.py preview
        Show the server's enabled_sort_indexes, run a fresh plan, and print
        the counts and the first 20 rows that would be written. Writes nothing.
    python3 scripts/added_at_backfill.py apply-sample <plan_op_id>
        Apply the first 20 applicable rows of that plan (the sample gate).
        Check them in the library / AudioBooth before going further.
    python3 scripts/added_at_backfill.py apply-rest <plan_op_id> [--include-group-fallback]
        Apply every remaining applicable row of the same preview plan (the 20
        sample rows are re-checked, found already dated, and left alone; they
        show as refused outcomes, not writes). Rows dated by the weaker
        group-fallback link (flag group_fallback, risk "review") are left
        out unless --include-group-fallback is given.

CONNECTION
    Base URL: AUDIOBOOK_API_URL from .env, else https://<server_ip>:<api_port>
    from .claude/.api-token. The key is the api_key= line of
    .claude/.api-token (or --token-file). The key is handed to curl on stdin,
    so it never appears in argv, the terminal, or this script's output.
    curl is used instead of urllib because macOS blocks Python's own LAN
    connections (Local Network privacy) while curl works.
"""

from __future__ import annotations

import argparse
import json
import pathlib
import subprocess
import sys
import time

FIXER = "maintenance.added-at-from-source"
SAMPLE = 20
PAGE = 500  # the rows endpoint's MaxLimit
APPLY_BATCH = 500


def read_kv(path: pathlib.Path) -> dict[str, str]:
    out: dict[str, str] = {}
    try:
        text = path.read_text()
    except OSError:
        return out
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        k, v = line.split("=", 1)
        out[k.strip()] = v.strip().strip('"').strip("'")
    return out


class API:
    def __init__(self, base: str, key: str):
        self.base = base.rstrip("/")
        self.key = key

    def call(self, method: str, path: str, body: object | None = None) -> tuple[int, object]:
        cmd = [
            "curl",
            "-sk",
            "-X",
            method,
            "-H",
            "@-",
            "-w",
            "\n%{http_code}",
            "--max-time",
            "120",
            self.base + path,
        ]
        if body is not None:
            cmd[2:2] = ["-H", "Content-Type: application/json", "--data-binary", json.dumps(body)]
        r = subprocess.run(
            cmd, input=f"Authorization: Bearer {self.key}\n", capture_output=True, text=True
        )
        if r.returncode != 0:
            sys.exit(f"curl failed (exit {r.returncode}) on {method} {path}: {r.stderr.strip()}")
        raw, _, code = r.stdout.rpartition("\n")
        try:
            data: object = json.loads(raw) if raw.strip() else None
        except json.JSONDecodeError:
            data = raw[:500]
        # A success body is {"data": ...}; an error is a problem+json object.
        if isinstance(data, dict) and set(data) == {"data"}:
            data = data["data"]
        return int(code or 0), data


def config_value(cfg: object, name: str) -> object | None:
    """GET /config answers {keys: [{name, class, value}, ...]}."""
    keys = cfg.get("keys") if isinstance(cfg, dict) else None
    for entry in keys if isinstance(keys, list) else []:
        if isinstance(entry, dict) and entry.get("name") == name:
            return entry.get("value")
    return None


def rows_page(api: API, op: str, offset: int, limit: int) -> dict:
    code, data = api.call(
        "GET",
        f"/api/v1/repairs/{FIXER}/plan/{op}/rows?filter=applicable&offset={offset}&limit={limit}",
    )
    if code != 200 or not isinstance(data, dict):
        sys.exit(f"reading plan rows failed: HTTP {code}: {data}")
    return data


# Operation states (internal/operations/state): these three are still live;
# every other state ("completed", "failed", "canceled", "interrupted_*") is final.
LIVE_STATES = ("queued", "waiting_deps", "running")


def wait_op(api: API, op: str, what: str, timeout_s: int = 3600) -> object:
    """Wait for op to finish; return its result_data. Exit unless it completed.

    The state is GET /operations/v2/:id -> operation.status; the result is
    GET /operations/:id/result -> result_data (it carries no state itself).
    """
    deadline = time.time() + timeout_s
    status = ""
    while time.time() < deadline:
        code, data = api.call("GET", f"/api/v1/operations/v2/{op}?limit=1")
        status = ""
        if code == 200 and isinstance(data, dict) and isinstance(data.get("operation"), dict):
            status = str(data["operation"].get("status") or "")
        if status and status not in LIVE_STATES:
            break
        time.sleep(5)
    else:
        sys.exit(
            f"{what} {op} still {status or 'unreadable'} after {timeout_s}s; check Settings > Repairs"
        )
    print(f"{what} {op}: {status}")
    if status != "completed":
        sys.exit(f"{what} {op} ended {status}; nothing further was sent")
    code, data = api.call("GET", f"/api/v1/operations/{op}/result")
    if code != 200 or not isinstance(data, dict):
        sys.exit(f"reading the result of {op} failed: HTTP {code}: {data}")
    return data.get("result_data")


def cmd_preview(api: API) -> None:
    code, cfg = api.call("GET", "/api/v1/config")
    idx = config_value(cfg, "enabled_sort_indexes") if code == 200 else None
    shown = idx if idx is not None else f"(not reported, HTTP {code})"
    print(f"enabled_sort_indexes: {shown}")
    if isinstance(idx, list) and "added_at" not in idx:
        print(
            "  note: added_at is not indexed here; Recently Added still works (it sorts in memory)."
        )

    code, started = api.call("POST", f"/api/v1/repairs/{FIXER}/plan", {})
    if code not in (200, 202) or not isinstance(started, dict):
        sys.exit(f"starting the plan failed: HTTP {code}: {started}")
    op = started["operation_id"]
    print(f"plan operation: {op} (waiting for it to finish)")
    wait_op(api, op, "plan")
    page = rows_page(api, op, 0, SAMPLE)
    print(f"applicable rows: {page.get('applicable')}")
    print(f"held, by reason: {json.dumps(page.get('skipped_by_kind') or {}, sort_keys=True)}")
    print(f"flagged: {json.dumps(page.get('by_flag') or {}, sort_keys=True)}")
    print(f"\nfirst {SAMPLE} rows (these are what apply-sample writes):")
    for r in page.get("rows") or []:
        cur, prop = r.get("current") or {}, r.get("proposed") or {}
        flag = " [group_fallback]" if "group_fallback" in (r.get("flags") or []) else ""
        print(
            f"  {r.get('title')!s:60.60}  created {cur.get('created_at', '?')[:19]}"
            f" -> added {prop.get('added_at', '?')[:19]}{flag}"
        )
    print(f"\nnext: python3 scripts/added_at_backfill.py apply-sample {op}")


def apply_rows(api: API, op: str, ids: list[str]) -> None:
    for i in range(0, len(ids), APPLY_BATCH):
        batch = ids[i : i + APPLY_BATCH]
        code, started = api.call(
            "POST",
            f"/api/v1/repairs/{FIXER}/apply",
            {"plan_op_id": op, "row_ids": batch, "dry_run": False},
        )
        if code not in (200, 202) or not isinstance(started, dict):
            sys.exit(f"apply failed: HTTP {code}: {started}")
        result = wait_op(api, started["operation_id"], f"apply of {len(batch)} rows")
        r = result if isinstance(result, dict) else {}
        print(
            f"  applied: {r.get('applied', '?')}  failed: {r.get('failed', '?')}"
            f"  outcomes: {json.dumps(r.get('by_outcome') or {}, sort_keys=True)}"
        )
        if r.get("failed") or r.get("partially_applied") or r.get("aborted"):
            sys.exit(
                "the apply reported failed, partial or aborted rows; stopping. See Settings > Repairs."
            )


def cmd_apply_sample(api: API, op: str) -> None:
    page = rows_page(api, op, 0, SAMPLE)
    ids = [r["row_id"] for r in page.get("rows") or []]
    if not ids:
        sys.exit("no applicable rows in that plan")
    print(f"applying the {len(ids)}-row sample of plan {op}")
    apply_rows(api, op, ids)
    print(
        "check those books in the library and AudioBooth, then run apply-rest with the same plan id"
    )


def cmd_apply_rest(api: API, op: str, include_group: bool) -> None:
    ids: list[str] = []
    skipped_group = 0
    # Every applicable row of the preview plan, the sample included: a row
    # already written is refused when it is re-checked at apply (the copy now
    # carries a date added), so nothing is written twice. The preview plan is
    # never pruned; only the refresh plans an apply starts are.
    offset = 0
    while True:
        page = rows_page(api, op, offset, PAGE)
        rows = page.get("rows") or []
        for r in rows:
            if not include_group and "group_fallback" in (r.get("flags") or []):
                skipped_group += 1
                continue
            ids.append(r["row_id"])
        offset += len(rows)
        if not rows or offset >= int(page.get("total") or 0):
            break
    print(
        f"applying {len(ids)} rows of plan {op}"
        + (
            f"; leaving {skipped_group} group-fallback rows (pass --include-group-fallback)"
            if skipped_group
            else ""
        )
    )
    if ids:
        apply_rows(api, op, ids)


def main() -> None:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("command", choices=["preview", "apply-sample", "apply-rest"])
    ap.add_argument("plan_op_id", nargs="?")
    ap.add_argument("--include-group-fallback", action="store_true")
    ap.add_argument("--repo", default=".", help="checkout holding .env and .claude/.api-token")
    ap.add_argument("--token-file", help="default: <repo>/.claude/.api-token")
    args = ap.parse_args()

    repo = pathlib.Path(args.repo)
    env = read_kv(repo / ".env")
    tok = read_kv(
        pathlib.Path(args.token_file) if args.token_file else repo / ".claude" / ".api-token"
    )
    key = tok.get("api_key", "")
    if not key:
        sys.exit("no api_key= line in the token file; run the server-bootstrap skill to mint one")
    base = env.get("AUDIOBOOK_API_URL") or (
        f"https://{tok['server_ip']}:{tok['api_port']}"
        if tok.get("server_ip") and tok.get("api_port")
        else ""
    )
    if not base:
        sys.exit("no AUDIOBOOK_API_URL in .env and no server_ip/api_port in the token file")
    api = API(base, key)

    if args.command == "preview":
        cmd_preview(api)
    elif not args.plan_op_id:
        sys.exit(f"{args.command} needs the plan_op_id that preview printed")
    elif args.command == "apply-sample":
        cmd_apply_sample(api, args.plan_op_id)
    else:
        cmd_apply_rest(api, args.plan_op_id, args.include_group_fallback)


if __name__ == "__main__":
    main()
