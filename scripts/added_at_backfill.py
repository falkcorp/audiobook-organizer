#!/usr/bin/env python3
# file: scripts/added_at_backfill.py
# version: 1.1.0
# guid: 4c9e2a71-8b3d-4f60-a2e5-7d1b0c93f548
# last-edited: 2026-12-03
"""Preview and apply the "Fix the date added on organized copies" repair.

The fixer is maintenance.added-at-from-source. It sets Book.AddedAt on
organize copies made before 2026-12-02 so AudioBooth's Recently Added stops
listing old books as new. Every write is journaled: "undo last apply" on a
book, or reverting the apply operation, takes it back.

USAGE (from a checkout that holds .env and .claude/.api-token)
    python3 scripts/added_at_backfill.py check-config
        Run BEFORE deploying the binary that ships this fixer. Reports the
        server's modules.books.search.enabled_sort_indexes: its effective
        value, where it comes from (default, stored override, env, file) and
        whether the new binary will index added_at. The new default is
        ["year", "created_at", "added_at"], but it applies only while the key
        is at its default: a stored override or an env/file setting replaces
        it whole, and one without "added_at" leaves Recently Added sorting
        the whole library in memory on every home-screen load. Exits 1 and
        prints the fix when that is the case. Writes nothing.
    python3 scripts/added_at_backfill.py preview
        Show the server's enabled_sort_indexes, run a fresh plan, and print
        the counts and the first 20 rows that would be written. Writes nothing.
    python3 scripts/added_at_backfill.py apply-sample <plan_op_id> [--include-group-fallback]
        Apply the first 20 applicable rows of that plan (the sample gate),
        chosen exactly as apply-rest chooses: rows dated by the weaker
        group-fallback link are left out unless --include-group-fallback is
        given (preview lists the same rows). Check them in the library /
        AudioBooth before going further.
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

ROLLBACK
    The previous binary does not know Book.added_at: any write of a whole
    book row it makes (a scan, an edit, an organize) drops the field, so
    the dates this repair wrote are lost for every book it touches. Do not
    run apply-rest until rolling back the deploy is ruled out. A rollback
    after apply-rest is recovered by deploying forward again and re-running
    preview / apply-rest (the repair re-finds the copies it lost).
"""

from __future__ import annotations

import argparse
import json
import pathlib
import subprocess
import sys
import time

FIXER = "maintenance.added-at-from-source"
SORT_KEY = "modules.books.search.enabled_sort_indexes"
NEW_DEFAULT = ["year", "created_at", "added_at"]
ROLLBACK_NOTE = (
    "rollback: the previous binary drops added_at on every whole-row book write; "
    "run apply-rest only once rolling back this deploy is ruled out"
)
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


def config_entry(cfg: object, name: str) -> dict:
    """GET /config answers {keys: [{name, class, value, locked_by}, ...]}."""
    keys = cfg.get("keys") if isinstance(cfg, dict) else None
    for entry in keys if isinstance(keys, list) else []:
        if isinstance(entry, dict) and entry.get("name") == name:
            return entry
    return {}


def config_value(cfg: object, name: str) -> object | None:
    return config_entry(cfg, name).get("value")


def rows_page(api: API, op: str, offset: int, limit: int) -> dict:
    code, data = api.call(
        "GET",
        f"/api/v1/repairs/{FIXER}/plan/{op}/rows?filter=applicable&offset={offset}&limit={limit}",
    )
    if code != 200 or not isinstance(data, dict):
        sys.exit(f"reading plan rows failed: HTTP {code}: {data}")
    return data


def select_rows(fetch, include_group: bool, limit: int | None = None) -> tuple[list[dict], int]:
    """Return (applicable rows to write, group-fallback rows left out).

    The one selection apply-sample, apply-rest and preview all use, so the
    sample can never contain a row apply-rest would leave out. Rows dated by
    the weaker group-fallback link (flag group_fallback) are dropped unless
    include_group. fetch(offset, limit) returns one page of the rows endpoint.
    With a limit it stops once that many rows are selected, paging past
    dropped rows so the sample still fills.
    """
    rows: list[dict] = []
    skipped = 0
    offset = 0
    while True:
        page = fetch(offset, PAGE)
        got = page.get("rows") or []
        for r in got:
            if not include_group and "group_fallback" in (r.get("flags") or []):
                skipped += 1
                continue
            rows.append(r)
            if limit is not None and len(rows) >= limit:
                return rows, skipped
        offset += len(got)
        if not got or offset >= int(page.get("total") or 0):
            return rows, skipped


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


def problem(code: int, data: object) -> str:
    """HTTP status plus the problem+json code, if any."""
    what = data.get("code") if isinstance(data, dict) else None
    return f"HTTP {code}" + (f" {what}" if what else "")


def cmd_check_config(api: API) -> int:
    """Report whether the deployed binary will index added_at. 0 = fine, 1 = act."""
    code, settings = api.call("GET", "/api/core/v1/settings")
    view = settings.get(SORT_KEY) if code == 200 and isinstance(settings, dict) else None
    code_legacy, cfg = api.call("GET", "/api/v1/config")
    legacy = config_entry(cfg, "enabled_sort_indexes") if code_legacy == 200 else {}
    built = legacy.get("value")
    print(f"{SORT_KEY}:")
    if isinstance(view, dict):
        effective = view.get("effective")
        source = str(view.get("source") or "?")
        locked = str(view.get("locked_by") or "")
        pending = bool(view.get("pending"))
        print(f"  effective: {json.dumps(effective)}")
        print(f"  source:    {source}" + (f" (locked by {locked})" if locked else ""))
        if pending:
            print("  pending:   a stored change takes effect at the next restart")
    else:
        effective, source, pending = built, "", False
        locked = str(legacy.get("locked_by") or "")
        print(f"  core settings not readable here ({problem(code, settings)});")
        print("  falling back to /api/v1/config, which does not say where the value comes from")
        if built is None:
            print(f"  /api/v1/config: {problem(code_legacy, cfg)}")
    if built is not None:
        print(f"  built now: {json.dumps(built)} (the indexes the running store holds)")

    if pending:
        print("UNKNOWN: a stored change is waiting for a restart and its value is not shown;")
        print("check Settings > Search, or restart and run this again, before deploying.")
        return 1
    if source == "default":
        print(
            f"OK: the key is at its default, so the new binary indexes {json.dumps(NEW_DEFAULT)}."
        )
        return 0
    if isinstance(effective, list) and "added_at" in effective:
        print("OK: the configured list already names added_at.")
        return 0
    if isinstance(effective, list) and not source and not locked:
        print("UNKNOWN: this server does not say whether the list is its default or a stored")
        print('setting. If it is the default (["year", "created_at"] before this deploy), the new')
        print(f'binary indexes {json.dumps(NEW_DEFAULT)}; if it is stored, add "added_at" in')
        print("Settings > Search after the deploy and restart.")
        return 1
    if not isinstance(effective, list):
        print("UNKNOWN: could not read the value. Run this where preview runs (a peer_refused")
        print("answer means the server does not accept API calls from this host), or check")
        print("Settings > Search before deploying.")
        return 1
    want = list(effective) + ["added_at"]
    print("ACTION: this list replaces the new default whole and has no added_at, so after the")
    print("deploy Recently Added would sort the whole library in memory on every home-screen load.")
    if locked.startswith("env"):
        print(f"  It comes from the environment ({locked}). Set it in deploy/local.conf to")
        print(
            f"  ABO_BOOKS_SEARCH_ENABLED_SORT_INDEXES='{json.dumps(want, separators=(',', ':'))}'"
        )
        print("  and deploy with that change (make deploy-debug).")
    elif locked:
        print(f'  It comes from {locked}: add "added_at" there before deploying.')
    else:
        print("  It is a stored setting. After the deploy (this binary's schema may not know")
        print("  added_at yet), set it in Settings, or:")
        print(f"    PATCH /api/core/v1/settings {json.dumps({'set': {SORT_KEY: want}})}")
        print("  then restart the service (the index set is read once, when the store opens).")
    return 1


def cmd_preview(api: API) -> None:
    code, cfg = api.call("GET", "/api/v1/config")
    idx = config_value(cfg, "enabled_sort_indexes") if code == 200 else None
    shown = idx if idx is not None else f"(not reported, HTTP {code})"
    print(f"enabled_sort_indexes: {shown}")
    if isinstance(idx, list) and "added_at" not in idx:
        print(
            "  note: added_at is not indexed here; Recently Added still works but sorts in"
            " memory. Run check-config for where the list comes from and how to fix it."
        )

    code, started = api.call("POST", f"/api/v1/repairs/{FIXER}/plan", {})
    if code not in (200, 202) or not isinstance(started, dict):
        sys.exit(f"starting the plan failed: HTTP {code}: {started}")
    op = started["operation_id"]
    print(f"plan operation: {op} (waiting for it to finish)")
    wait_op(api, op, "plan")
    page = rows_page(api, op, 0, 1)
    print(f"applicable rows: {page.get('applicable')}")
    print(f"held, by reason: {json.dumps(page.get('skipped_by_kind') or {}, sort_keys=True)}")
    print(f"flagged: {json.dumps(page.get('by_flag') or {}, sort_keys=True)}")
    sample, _ = select_rows(lambda o, n: rows_page(api, op, o, n), False, SAMPLE)
    print(f"\nfirst {SAMPLE} rows (these are what apply-sample writes):")
    for r in sample:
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


def cmd_apply_sample(api: API, op: str, include_group: bool) -> None:
    rows, skipped_group = select_rows(lambda o, n: rows_page(api, op, o, n), include_group, SAMPLE)
    ids = [r["row_id"] for r in rows]
    if not ids:
        sys.exit("no applicable rows in that plan")
    print(
        f"applying the {len(ids)}-row sample of plan {op}"
        + (
            f"; leaving {skipped_group} group-fallback rows (pass --include-group-fallback)"
            if skipped_group
            else ""
        )
    )
    apply_rows(api, op, ids)
    print(
        "check those books in the library and AudioBooth, then run apply-rest with the same plan id"
    )
    print(ROLLBACK_NOTE)


def cmd_apply_rest(api: API, op: str, include_group: bool) -> None:
    print(ROLLBACK_NOTE)
    # Every applicable row of the preview plan, the sample included: a row
    # already written is refused when it is re-checked at apply (the copy now
    # carries a date added), so nothing is written twice. The preview plan is
    # never pruned; only the refresh plans an apply starts are.
    rows, skipped_group = select_rows(lambda o, n: rows_page(api, op, o, n), include_group)
    ids = [r["row_id"] for r in rows]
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
    ap.add_argument("command", choices=["check-config", "preview", "apply-sample", "apply-rest"])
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

    if args.command == "check-config":
        sys.exit(cmd_check_config(api))
    if args.command == "preview":
        cmd_preview(api)
    elif not args.plan_op_id:
        sys.exit(f"{args.command} needs the plan_op_id that preview printed")
    elif args.command == "apply-sample":
        cmd_apply_sample(api, args.plan_op_id, args.include_group_fallback)
    else:
        cmd_apply_rest(api, args.plan_op_id, args.include_group_fallback)


if __name__ == "__main__":
    main()
