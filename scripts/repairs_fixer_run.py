#!/usr/bin/env python3
# file: scripts/repairs_fixer_run.py
# version: 1.0.0
# guid: 4a7c1e58-2b93-4d06-8e5f-b19d03c6a742
# last-edited: 2026-12-02
"""Preview or apply one Repairs-lane fixer through the HTTP API.

Built for maintenance.import-library-state but works for any fixer id. It is
preview-first: `plan` writes nothing, and `apply` is a dry run unless --write
is given AND explicit rows are named (--row-ids, --sample N or
--all-applicable). The engine re-plans every row before writing and refuses one
that changed since the plan.

    # 1. trial (read-only): counts, skipped_by_kind and a sample of rows
    scripts/repairs_fixer_run.py plan --sample 10

    # 2. dry-run apply of the first 5 applicable rows (writes nothing)
    scripts/repairs_fixer_run.py apply --plan-op <id from step 1> --sample 5

    # 3. real apply of those 5, then read the result before going wider
    scripts/repairs_fixer_run.py apply --plan-op <id> --sample 5 --write

    # 4. everything applicable
    scripts/repairs_fixer_run.py apply --plan-op <id> --all-applicable --write

The API key is read from --token-file (default .claude/.api-token, either a bare
key or an "api_key=" line) or $ABK_API_KEY, and is never printed. The base URL
is --base-url or $ABK_API_URL; run this on the server against localhost.
"""

from __future__ import annotations

import argparse
import contextlib
import json
import os
import ssl
import sys
import time
import urllib.error
import urllib.request

DEFAULT_FIXER = "maintenance.import-library-state"
# Operation states (internal/operations/state): these three are still live;
# every other state ("completed", "failed", "canceled", "interrupted_*") is final.
LIVE_STATES = ("queued", "waiting_deps", "running")


def read_key(token_file: str) -> str:
    key = os.environ.get("ABK_API_KEY", "").strip()
    if key:
        return key
    try:
        with open(token_file) as f:
            lines = [ln.strip() for ln in f if ln.strip()]
    except OSError as e:
        sys.exit(f"cannot read token file {token_file}: {e}")
    for ln in lines:
        if ln.startswith("api_key="):
            return ln.split("=", 1)[1].strip()
    if len(lines) == 1 and "=" not in lines[0]:
        return lines[0]
    sys.exit(f"no bare key or api_key= line in {token_file}")


class Api:
    def __init__(self, base: str, key: str, insecure: bool):
        self.base, self.key = base.rstrip("/"), key
        self.ctx = ssl._create_unverified_context() if insecure else None

    def call(self, method: str, path: str, body: dict | None = None) -> tuple[int, dict]:
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(
            self.base + path,
            data=data,
            method=method,
            headers={"Authorization": f"Bearer {self.key}", "Content-Type": "application/json"},
        )
        try:
            with urllib.request.urlopen(req, timeout=60, context=self.ctx) as resp:
                raw = resp.read().decode()
                return resp.status, (json.loads(raw) if raw else {})
        except urllib.error.HTTPError as e:
            raw = e.read().decode(errors="replace")
            try:
                return e.code, json.loads(raw)
            except ValueError:
                return e.code, {"error": raw[:300]}


def data(body: dict) -> dict:
    return body.get("data", body)


def rows_path(fixer: str, plan_op: str, query: str) -> str:
    return f"/api/v1/repairs/{fixer}/plan/{plan_op}/rows?{query}"


def wait_for_plan(api: Api, fixer: str, plan_op: str, timeout: int) -> dict:
    """Poll the rows endpoint: 409 while the plan is still running, 200 when done."""
    deadline = time.time() + timeout
    while time.time() < deadline:
        code, body = api.call("GET", rows_path(fixer, plan_op, "limit=1&filter=applicable"))
        if code == 200:
            return data(body)
        if code not in (404, 409):
            sys.exit(f"plan read failed: HTTP {code}: {body}")
        time.sleep(3)
    sys.exit(f"plan {plan_op} did not complete within {timeout}s")


def applicable_ids(api: Api, fixer: str, plan_op: str, limit: int | None) -> list[str]:
    ids: list[str] = []
    offset = 0
    while limit is None or len(ids) < limit:
        code, body = api.call(
            "GET", rows_path(fixer, plan_op, f"filter=applicable&offset={offset}&limit=500")
        )
        if code != 200:
            sys.exit(f"rows read failed: HTTP {code}: {body}")
        rows = data(body).get("rows") or []
        ids += [r["row_id"] for r in rows]
        if len(rows) < 500:
            break
        offset += len(rows)
    return ids if limit is None else ids[:limit]


def wait_for_op(api: Api, op_id: str, timeout: int) -> tuple[str, object]:
    """Wait for the operation to leave a live state; return (status, result_data).

    The state is GET /operations/v2/:id -> data.operation.status. The result is
    GET /operations/:id/result -> data.result_data (the v2 body carries no
    result). The result is read for a failed or interrupted op too: a partial
    apply's counts say what was written.
    """
    deadline = time.time() + timeout
    status = ""
    while time.time() < deadline:
        code, body = api.call("GET", f"/api/v1/operations/v2/{op_id}?limit=1")
        op = data(body).get("operation") if code == 200 else None
        status = str(op.get("status") or "") if isinstance(op, dict) else ""
        if status and status not in LIVE_STATES:
            break
        time.sleep(3)
    else:
        sys.exit(
            f"operation {op_id} still {status or 'unreadable'} after {timeout}s; "
            "check Settings > Repairs"
        )
    code, body = api.call("GET", f"/api/v1/operations/{op_id}/result")
    if code != 200:
        sys.exit(
            f"operation {op_id} ended {status}; reading its result failed: HTTP {code}: {body}"
        )
    result = data(body).get("result_data")
    if isinstance(result, str):
        with contextlib.suppress(ValueError):
            result = json.loads(result)
    return status, result


def cmd_plan(api: Api, a: argparse.Namespace) -> None:
    code, body = api.call("POST", f"/api/v1/repairs/{a.fixer}/plan", {})
    if code not in (200, 202):
        sys.exit(f"plan start failed: HTTP {code}: {body}")
    plan_op = data(body)["operation_id"]
    page = wait_for_plan(api, a.fixer, plan_op, a.timeout)
    print(f"plan_op_id      {plan_op}")
    print(f"applicable      {page.get('applicable')}")
    print(f"skipped_by_kind {json.dumps(page.get('skipped_by_kind') or {}, sort_keys=True)}")
    if a.sample:
        code, body = api.call(
            "GET", rows_path(a.fixer, plan_op, f"filter=applicable&limit={a.sample}")
        )
        for r in (data(body).get("rows") or []) if code == 200 else []:
            print(
                f"  {r['row_id']}  {r.get('title', '')!r}  {r.get('current')} -> {r.get('proposed')}"
            )
    print("nothing was written")


def cmd_apply(api: Api, a: argparse.Namespace) -> None:
    if a.row_ids:
        ids = [x for x in a.row_ids.split(",") if x]
    elif a.sample:
        ids = applicable_ids(api, a.fixer, a.plan_op, a.sample)
    elif a.all_applicable:
        ids = applicable_ids(api, a.fixer, a.plan_op, None)
    else:
        sys.exit("name the rows: --row-ids, --sample N or --all-applicable")
    if not ids:
        sys.exit("no rows selected")
    code, body = api.call(
        "POST",
        f"/api/v1/repairs/{a.fixer}/apply",
        {"plan_op_id": a.plan_op, "row_ids": ids, "dry_run": not a.write},
    )
    if code not in (200, 202):
        sys.exit(f"apply start failed: HTTP {code}: {body}")
    op_id = data(body)["operation_id"]
    status, result = wait_for_op(api, op_id, a.timeout)
    mode = "WRITE" if a.write else "dry run (nothing written)"
    print(f"mode {mode}; rows selected {len(ids)}; operation {op_id}; status {status}")
    if isinstance(result, dict):
        print(
            f"applied {result.get('applied')}  failed {result.get('failed')}  "
            f"by_outcome {json.dumps(result.get('by_outcome') or {}, sort_keys=True)}"
        )
    else:
        print(f"result {result}")
    if status != "completed":
        sys.exit(f"operation {op_id} ended {status}, not completed")


def main() -> None:
    p = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    p.add_argument(
        "--base-url",
        default=os.environ.get("ABK_API_URL"),
        help="server base URL (or $ABK_API_URL)",
    )
    p.add_argument("--token-file", default=os.environ.get("ABK_TOKEN_FILE", ".claude/.api-token"))
    p.add_argument("--fixer", default=DEFAULT_FIXER)
    p.add_argument(
        "--insecure", action="store_true", help="skip TLS verification (self-signed localhost)"
    )
    p.add_argument("--timeout", type=int, default=1800, help="seconds to wait for each operation")
    sub = p.add_subparsers(dest="cmd", required=True)
    sp = sub.add_parser("plan", help="run the trial (read-only) and print the summary")
    sp.add_argument("--sample", type=int, default=10, help="rows to print")
    sa = sub.add_parser("apply", help="apply rows of a plan (dry run unless --write)")
    sa.add_argument("--plan-op", required=True)
    sa.add_argument("--row-ids", help="comma-separated row ids")
    sa.add_argument("--sample", type=int, help="the first N applicable rows")
    sa.add_argument("--all-applicable", action="store_true")
    sa.add_argument(
        "--write", action="store_true", help="actually write; without it the apply is a dry run"
    )
    a = p.parse_args()
    if not a.base_url:
        sys.exit("--base-url or $ABK_API_URL is required")
    api = Api(a.base_url, read_key(a.token_file), a.insecure)
    {"plan": cmd_plan, "apply": cmd_apply}[a.cmd](api, a)


if __name__ == "__main__":
    main()
