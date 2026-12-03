#!/usr/bin/env bash
# file: scripts/ci/go_mod_download.sh
# version: 1.0.0
# guid: 4d8b2f61-9a37-4e05-b6c3-1f7a0e5d9c82
# last-edited: 2026-12-03
#
# Retrying, time-bounded `go mod download` for CI runners, run BEFORE a vet or
# build step so a stalled module fetch fails (and retries) in minutes instead
# of freezing the vet step.
# Usage: scripts/ci/go_mod_download.sh [module-dir]...   (default: . core)
#
# Why it exists. On 2026-12-03 vet-integration, vet-darwin and Go Vet & Build
# restored no module cache (the repo cache is over its cap, so "Cache not
# found" on every run) and let `go vet` fetch ~140 modules itself. Go printed
# its last "go: downloading" line within about 10 s of starting, then nothing:
# the runner received a shutdown signal after 6-7 minutes (exit 143), or the
# job ran to its limit, and one run died on a proxy.golang.org HTTP/2
# "stream error ... INTERNAL_ERROR". A cold download of both modules takes
# about 9 s when it works, so each attempt here is capped at 90 s.
#
# Each attempt keeps what earlier attempts downloaded (the module cache is
# per-file), so a retry only fetches the rest. Attempts rotate the fetch path:
#   1, 2  GOPROXY=https://proxy.golang.org|direct  (`|` falls back to direct on
#         ANY proxy error, the default `,` only on 404/410); attempt 2 also sets
#         GODEBUG=http2client=0, since the logged failure was an HTTP/2 stream
#         error (an assumption: not shown to be the cause of the stalls)
#   3     GOPROXY=direct   (version control, no proxy at all)
# go.sum still verifies every module, whichever path served it.
set -uo pipefail

ATTEMPT_TIMEOUT="${GO_MOD_DOWNLOAD_TIMEOUT:-90}"
ATTEMPTS=3
dirs=("$@")
[ "${#dirs[@]}" -gt 0 ] || dirs=(. core)

for d in "${dirs[@]}"; do
  ok=false
  for attempt in $(seq 1 "$ATTEMPTS"); do
    case "$attempt" in
      1) proxy='https://proxy.golang.org|direct'; debug="${GODEBUG:-}" ;;
      2) proxy='https://proxy.golang.org|direct'; debug="${GODEBUG:+$GODEBUG,}http2client=0" ;;
      *) proxy='direct'; debug="${GODEBUG:-}" ;;
    esac
    echo "go mod download: dir=$d attempt=$attempt/$ATTEMPTS GOPROXY=$proxy timeout=${ATTEMPT_TIMEOUT}s"
    start="$(date +%s)"
    if GOPROXY="$proxy" GODEBUG="$debug" timeout --kill-after=10 "$ATTEMPT_TIMEOUT" go -C "$d" mod download; then
      echo "go mod download: dir=$d ok in $(( $(date +%s) - start ))s"
      ok=true
      break
    fi
    echo "::warning::go mod download: dir=$d attempt $attempt/$ATTEMPTS failed or timed out after $(( $(date +%s) - start ))s"
    sleep $(( attempt * 5 ))
  done
  if [ "$ok" != true ]; then
    echo "::error::go mod download: dir=$d failed after $ATTEMPTS attempts"
    exit 1
  fi
done
