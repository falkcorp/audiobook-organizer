#!/usr/bin/env bash
# file: deploy/owner/install-step0-helpers.sh
# version: 0.1.0
# guid: daaa189e-a80d-497a-91a4-ac5eb947c8e6
# last-edited: 2026-12-01
#
# The ONE owner step that puts the R2 Step 0 path on the host before the F4-08
# deploy: the cutover-blockers-list / -apply root helpers with their sudoers
# lines, and the owner scripts that drive them. Without it, a first boot that
# refuses with exit 78 (rows the cutover cannot convert) has no list/apply path
# on the host, and `make rollback-restore` fails on the flipped host because the
# installed offline environment still names the retired state-dir variable.
#
# The owner runs, on the server, as themselves (never with sudo):
#   bash ~/aorg-owner/install-step0-helpers.sh --pin <deploy SHA> --dry-run
#   bash ~/aorg-owner/install-step0-helpers.sh --pin <deploy SHA>
# (get this script with: git -C ~/aorg-owner/src show origin/main:deploy/owner/install-step0-helpers.sh)
#
# What it does, in order; it stops at the first failure:
#   1. checks out --pin (the full 40-character deploy SHA, which must be on
#      origin/main) in ~/aorg-owner/src, refusing a checkout with local changes;
#   2. copies the owner scripts of THAT commit into ~/aorg-owner/ (mode 0700):
#      service-stop.sh, service-start.sh, cutover-blockers-list.sh,
#      cutover-blockers-apply.sh, and r2-p6-reinstall.sh with its pinned commit
#      set to --pin. A destination that is a symlink or not a regular file is
#      refused before anything is copied; an existing file is replaced;
#   3. runs r2-p6-reinstall.sh (precondition P6), which reinstalls the rollback
#      helper bundle of --pin: the export and cutover-blockers helpers, their
#      sudoers lines, export_dir, the ABO_ offline environment. It saves the
#      pre-P6 state first, asks for the sudo password, and checks every grant.
#
# r2-p6-undo.sh is NOT copied: its pinned commit is the one whose bundle is
# installed on the host now, which this script cannot know. Ask the agents for
# a pinned copy if P6 ever has to be undone.
#
#   --dry-run   steps 1 and 2, then P6's own dry run (no sudo, nothing installed).
#
# Safe to run again. Exits non-zero on any failure.

set -euo pipefail

OWN="$HOME/aorg-owner"
SRC="$OWN/src"
REPO=https://github.com/falkcorp/audiobook-organizer.git
SCRIPTS=(service-stop.sh service-start.sh cutover-blockers-list.sh cutover-blockers-apply.sh r2-p6-reinstall.sh)

usage() { echo "usage: $0 --pin <40-character commit> [--dry-run]" >&2; exit 2; }
say()  { printf '\n==> %s\n' "$*"; }
fail() { printf '\nFAILED: %s\n' "$*" >&2; exit 1; }

PIN=""
DRY=0
while [ $# -gt 0 ]; do
  case "$1" in
    --pin) [ $# -ge 2 ] || usage; PIN=$2; shift 2 ;;
    --dry-run) DRY=1; shift ;;
    *) usage ;;
  esac
done
[[ "$PIN" =~ ^[0-9a-f]{40}$ ]] || usage

[ "$(id -u)" -ne 0 ] || fail "run this as yourself, not with sudo; P6 asks for sudo when it needs it"
if [ -L "$OWN" ]; then fail "$OWN is a symlink"; fi
[ -d "$OWN" ] || mkdir -m 700 "$OWN"

# 1. The checkout the scripts and the bundle come from, at exactly --pin.
say "1/3 checkout at $PIN"
if [ ! -d "$SRC/.git" ]; then
  git clone -q --filter=blob:none "$REPO" "$SRC"
fi
git -C "$SRC" fetch -q origin main
git -C "$SRC" cat-file -e "$PIN^{commit}" 2>/dev/null || fail "commit $PIN is not on origin/main yet"
git -C "$SRC" merge-base --is-ancestor "$PIN" origin/main || fail "commit $PIN is not on origin/main"
[ -z "$(git -C "$SRC" status --porcelain --untracked-files=no)" ] || fail "$SRC has local changes; it must match $PIN exactly"
git -C "$SRC" checkout -q --detach "$PIN"
[ "$(git -C "$SRC" rev-parse HEAD)" = "$PIN" ] || fail "checkout is not at $PIN"
echo "    $SRC is at $(git -C "$SRC" rev-parse --short HEAD)"

# 2. The owner scripts of that commit, into ~/aorg-owner/.
say "2/3 owner scripts into $OWN"
for s in "${SCRIPTS[@]}"; do
  [ -f "$SRC/deploy/owner/$s" ] && [ ! -L "$SRC/deploy/owner/$s" ] || fail "commit $PIN has no deploy/owner/$s"
  d="$OWN/$s"
  if [ -L "$d" ] || { [ -e "$d" ] && [ ! -f "$d" ]; }; then
    fail "$d is a symlink or not a regular file; nothing was copied"
  fi
done
n=$(grep -c '^PIN="__PIN__"' "$SRC/deploy/owner/r2-p6-reinstall.sh" || true)
[ "$n" = 1 ] || fail "r2-p6-reinstall.sh at $PIN does not have exactly one PIN line to set"
for s in "${SCRIPTS[@]}"; do
  d="$OWN/$s"
  tmp=$(mktemp "$OWN/.$s.XXXXXX")
  if [ "$s" = r2-p6-reinstall.sh ]; then
    sed "s/^PIN=\"__PIN__\"/PIN=\"$PIN\"/" "$SRC/deploy/owner/$s" > "$tmp"
  else
    cat "$SRC/deploy/owner/$s" > "$tmp"
  fi
  chmod 700 "$tmp"
  if [ -f "$d" ] && cmp -s "$tmp" "$d"; then
    rm -f "$tmp"; echo "    unchanged: $s"
  else
    word=new; [ ! -e "$d" ] || word=replaced
    mv -f -- "$tmp" "$d"; echo "    $word: $s"
  fi
  [ "$(stat -c %a "$d")" = 700 ] || chmod 700 "$d"
done
grep -Eq "^PIN=\"$PIN\"([[:space:]]|\$)" "$OWN/r2-p6-reinstall.sh" || fail "the copied r2-p6-reinstall.sh is not pinned to $PIN"
echo "    not copied: r2-p6-undo.sh (its pin is the bundle installed now; ask the agents for a pinned copy)"

# 3. P6: the helper bundle of --pin, with the Step 0 helpers and their sudoers lines.
say "3/3 P6 (r2-p6-reinstall.sh)"
if [ "$DRY" -eq 1 ]; then
  bash "$OWN/r2-p6-reinstall.sh" --dry-run
  say "dry run only: the scripts are in $OWN, nothing was installed"
  exit 0
fi
bash "$OWN/r2-p6-reinstall.sh"
say "done: the Step 0 helpers are in place (P6 checked every grant above)"
