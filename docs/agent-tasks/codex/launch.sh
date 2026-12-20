#!/bin/zsh
# file: docs/agent-tasks/codex/launch.sh
# guid: c497f69b-54f0-4f8a-a53a-0357a3713368
# usage: launch.sh <topic> <task-file-relative-to-repo> [effort] [extra-notes-file]
set -e
TOPIC=$1; TASK=$2; EFFORT=${3:-medium}; NOTES=$4
REPO=${REPO:-$(dirname "$(git -C "$(dirname $0)" rev-parse --path-format=absolute --git-common-dir)")}
git -C $REPO fetch -q origin main
git -C $REPO worktree add -q $REPO/.worktrees/$TOPIC -b agent/$TOPIC origin/main
W=$REPO/.worktrees/$TOPIC
RUN=~/ai/codex-runs/$TOPIC-$(date +%Y%m%d-%H%M); mkdir -p $RUN
{ sed "1,3d" $W/docs/agent-tasks/codex/preamble.md; echo; cat $W/$TASK; [ -n "$NOTES" ] && cat $NOTES; true; } > $RUN/prompt.md
"$(dirname $0)/usage.sh" > $RUN/usage-before.txt
cd $W; date +%s > $RUN/start
# Codex never writes a cache that real builds use: a private GOCACHE per run
# (thrown away with the run dir), the shared module cache readable only, and
# no downloads (GOPROXY=off; a missing module fails fast).
mkdir -p $RUN/gocache
GOCACHE=$RUN/gocache GOPROXY=off GOFLAGS=-mod=readonly \
nohup codex exec -C "$W" -s workspace-write -c approval_policy=never \
  --add-dir "$RUN/gocache" \
  -c model_reasoning_effort=$EFFORT --json -o $RUN/last-message.md - < $RUN/prompt.md \
  > $RUN/events.jsonl 2> $RUN/stderr.log &
echo $! > $RUN/pid
echo $RUN
