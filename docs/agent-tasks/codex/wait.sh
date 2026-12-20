#!/bin/zsh
# file: docs/agent-tasks/codex/wait.sh
# guid: 3e49ce33-7c5c-4633-b728-e188dd80f16a
# usage: wait.sh <run-dir> ; blocks until codex exits, records usage
RUN=$1; P=$(cat $RUN/pid); while kill -0 $P 2>/dev/null; do sleep 20; done
date +%s > $RUN/end; "$(dirname $0)/usage.sh" > $RUN/usage-after.txt
echo "$(basename $RUN): exited after $(( $(cat $RUN/end)-$(cat $RUN/start) ))s"; cat $RUN/usage-before.txt $RUN/usage-after.txt
python3 "$(dirname $0)/summarize.py" $RUN/events.jsonl 2 | tail -1
