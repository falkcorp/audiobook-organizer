#!/usr/bin/env python3
# file: docs/agent-tasks/codex/summarize.py
# guid: 8528628e-18bc-4ea5-9f50-030611e5c27e
"""Summarize a codex exec --json event log: one line per event, plus token totals."""
import json, sys
path = sys.argv[1]; tail = int(sys.argv[2]) if len(sys.argv) > 2 else 25
lines, usage = [], {}
for raw in open(path):
    try: d = json.loads(raw)
    except Exception: continue
    t = d.get("type"); it = d.get("item", {}) or {}
    if t == "turn.completed":
        for k, v in (d.get("usage") or {}).items(): usage[k] = usage.get(k, 0) + v
    if t != "item.completed": continue
    k = it.get("type")
    if k == "command_execution":
        lines.append(f"$ {it.get('command','')[:160]}  -> exit {it.get('exit_code')}")
    elif k == "agent_message":
        lines.append(f"> {it.get('text','')[:300]}")
    elif k == "file_change":
        lines.append("~ " + ", ".join(f"{c.get('kind')} {c.get('path','').split('/')[-1]}" for c in it.get('changes', [])))
    elif k not in ("tool_call", "reasoning"):
        lines.append(f"[{k}]")
print("\n".join(lines[-tail:])); print("usage:", usage)
