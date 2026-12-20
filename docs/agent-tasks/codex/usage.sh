#!/bin/zsh
# file: docs/agent-tasks/codex/usage.sh
# guid: 41d37902-fa21-49e1-a49b-e5c3c15ad388
# Latest Codex plan usage (5-hour and weekly windows) from the newest session log.
f=$(ls -t ~/.codex/sessions/**/rollout-*.jsonl(.N) | head -1)
python3 - "$f" <<'PY'
import json,sys,time,datetime
last=None
for l in open(sys.argv[1]):
    if '"rate_limits"' in l:
        d=json.loads(l); rl=d.get("payload",{}).get("rate_limits") or d.get("rate_limits")
        if rl: last=rl
if not last: print("no rate_limits in", sys.argv[1]); sys.exit()
for k,label in (("primary","5h"),("secondary","weekly")):
    w=last[k]; r=datetime.datetime.fromtimestamp(w["resets_at"]).strftime("%a %b %d %I:%M %p")
    print(f"{label}: {w['used_percent']:.0f}% used, resets {r}")
PY
