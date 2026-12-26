#!/usr/bin/env bash
# file: scripts/ci/git_fetch_retry.sh
# guid: dfbdacd1-1878-430e-9dd8-d7f062a3887d
#
# Usage: git_fetch_retry.sh <git fetch arguments...>
#
# git fetch, tried up to four times. One dropped connection to GitHub ("Error
# in the HTTP2 framing layer", 2026-12-25) failed a whole test shard before it
# ran a single test. The last attempt's exit code is returned.
set -uo pipefail

delay=${GIT_FETCH_RETRY_DELAY:-3}
for attempt in 1 2 3 4; do
  rc=0
  git fetch "$@" || rc=$?
  if [ "$rc" -eq 0 ]; then exit 0; fi
  if [ "$attempt" -lt 4 ]; then
    echo "::warning::git fetch failed (exit $rc), attempt $attempt of 4; retrying in ${delay}s" >&2
    sleep "$delay"
    delay=$((delay * 2))
  fi
done
exit "$rc"
