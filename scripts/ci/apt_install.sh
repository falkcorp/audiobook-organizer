#!/usr/bin/env bash
# file: scripts/ci/apt_install.sh
# guid: 3b7e9d52-6a14-4c8f-b0e1-5d2a7f9c4e68
#
# Retrying, time-bounded apt-get update + install for CI runners. A mirror
# hang once held a job for 34 minutes; every apt call is capped here.
# Usage: scripts/ci/apt_install.sh <package>...
#
# Each attempt is update, then a download-only install, then the real install
# (which finds every .deb already downloaded and so needs no network):
#   * Mirror rotation. Attempt 1 uses whatever mirror the runner is configured
#     with. Attempt 2 points the Ubuntu archive at the first host of APT_MIRRORS,
#     attempt 3 at the second, and so on round the list. A runner whose default
#     mirror trickles (us-east-2.ec2.archive.ubuntu.com delivered a 67 MB ffmpeg
#     set at 108 kB/s on 2026-11-18) no longer fails all three attempts on that
#     one host. Three source shapes are rewritten:
#       - a deb822 `URIs:` line or classic `deb` line naming a *archive.ubuntu.com
#         host (the host is replaced);
#       - a `mirror+file:/path`, `mirror+http(s)://...` or `mirror:` URI, which is
#         how the hosted ubuntu-26.04 runner image configures the archive: its
#         /etc/apt/sources.list.d/ubuntu.sources says
#         `URIs: mirror+file:/etc/apt/apt-mirrors.txt`, and the real host
#         (us-east-2.ec2.archive.ubuntu.com, priority 1) is only in that list file
#         (the whole URI is replaced by http://HOST/ubuntu/);
#       - nothing else: security.ubuntu.com and ports.ubuntu.com are left alone,
#         and comment lines are never touched.
#     The rewrite is left in place afterwards: the runner is discarded, and a
#     mirror that worked is the one later steps want. A call that rewrote
#     nothing says so on stderr.
#   * Partial downloads are kept. Nothing here deletes apt's archive directory
#     between attempts, so a killed attempt's partial .deb files are resumed
#     (HTTP Range) by the next one, from whichever mirror it uses.
#   * Throughput floor. The download of attempts 1 .. N-1 runs under
#     apt_watchdog.py, which kills it when the archive directory grows by less
#     than APT_INSTALL_MIN_KIBPS KiB/s (default 400) over 20 s, after a 20 s
#     grace; apt's own Acquire timeout only fires on a full stall. The watchdog
#     logs the measured rate when it kills, and the average when a download
#     finishes. The LAST attempt has no floor, only the wall-clock cap, so a
#     uniformly slow network still finishes if it can. APT_INSTALL_MIN_KIBPS=0
#     turns the floor off.
#
# APT_INSTALL_CALL_TIMEOUT (seconds, default 600) caps each apt-get call. A
# caller that also sets a step timeout-minutes should pick a value so that
# 3 attempts x 3 calls x the cap, plus the backoff, fits inside the step; in
# practice the floor ends a slow attempt long before the cap, and the offline
# install call takes seconds. Where the cap does not fit, the step cap fires
# first and the last attempt may never start.
#
#   * A missing archive. When no Ubuntu archive source is configured at all
#     (a runner whose cloud-init did not write ubuntu.sources), a fallback
#     deb822 source is added before attempt 1; see ensure_archive_source.
#
#   * Third-party sources dropped. Before attempt 1, every sources file whose
#     live lines name a host in APT_DROP_SOURCE_HOSTS (default
#     packages.microsoft.com) and that holds no Ubuntu archive source is moved
#     aside (renamed with a .disabled-by-apt-install suffix, which apt skips).
#     No package this script installs comes from there, but apt-get update
#     exits non-zero when any one repo fails, and from 2026-12-15 the hosted
#     ubuntu-26.04 image's microsoft-prod source answered 403 on every runner,
#     failing all three attempts. APT_DROP_SOURCE_HOSTS="" keeps them.
#
# Test hooks (scripts/test_apt_install.py): APT_SOURCES_FILES (space-separated
# files to rewrite), APT_FALLBACK_SOURCES (where the fallback source goes),
# APT_OS_RELEASE, APT_DPKG_ARCH, APT_DROP_SOURCE_HOSTS, APT_UBUNTU_KEYRING, APT_INSTALL_ATTEMPTS, APT_INSTALL_BACKOFF (seconds per
# attempt number), APT_WATCHDOG_DIR, APT_WATCHDOG_ARGS.
# CI-proof hook: APT_INSTALL_TEST_DL_LIMIT_KIB=N caps attempt 1's download at
# N KiB/s (Acquire::http(s)::Dl-Limit), so a real run can show the floor killing
# a slow first attempt and the rotation then succeeding. Attempts 2.. are never
# limited. Unset in every workflow except a throwaway proof PR.
set -uo pipefail
[ "$#" -ge 1 ] || { echo "usage: $0 <package>..." >&2; exit 2; }
export DEBIAN_FRONTEND=noninteractive
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
call_timeout="${APT_INSTALL_CALL_TIMEOUT:-600}"
attempts="${APT_INSTALL_ATTEMPTS:-3}"
backoff="${APT_INSTALL_BACKOFF:-10}"
floor_kib="${APT_INSTALL_MIN_KIBPS:-400}"
read -ra mirrors <<<"${APT_MIRRORS:-archive.ubuntu.com azure.archive.ubuntu.com}"
opts=(-o Acquire::Retries=3 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30)
archive_dir=/var/cache/apt/archives
# APT_INSTALL_EXTRA_OPTS: extra apt-get -o options, space separated (used by
# apt_cached_install.sh to keep the downloaded .deb files in a cacheable directory).
if [ -n "${APT_INSTALL_EXTRA_OPTS:-}" ]; then
  read -ra extra_opts <<<"$APT_INSTALL_EXTRA_OPTS"
  opts+=("${extra_opts[@]}")
  for o in "${extra_opts[@]}"; do
    case "$o" in Dir::Cache::archives=*) archive_dir="${o#Dir::Cache::archives=}" ;; esac
  done
fi
archive_dir="${APT_WATCHDOG_DIR:-$archive_dir}"

fallback_file="${APT_FALLBACK_SOURCES:-/etc/apt/sources.list.d/zz-apt-install-ubuntu-archive.sources}"

sources_files() {
  if [ -n "${APT_SOURCES_FILES:-}" ]; then
    # Plus the fallback this script may have written (ensure_archive_source),
    # so a later attempt's rotation rewrites it like any other archive
    # source. Without the hook the *.sources glob already lists it.
    case " $APT_SOURCES_FILES " in
      *" $fallback_file "*) echo "$APT_SOURCES_FILES" ;;
      *) echo "$APT_SOURCES_FILES $fallback_file" ;;
    esac
  else
    echo /etc/apt/sources.list /etc/apt/sources.list.d/*.sources /etc/apt/sources.list.d/*.list
  fi
}

# has_archive_source: is any Ubuntu archive configured? A live (uncommented)
# line naming a *archive.ubuntu.com host, a mirror+/mirror: URI (the hosted
# image's shape), or a URI whose path is exactly /ubuntu or /ubuntu-ports,
# which covers ports.ubuntu.com (the archive of the non-x86 architectures) and
# an operator's own mirror. security.ubuntu.com is not an archive (it serves
# only -security), so its lines are dropped before the test, and a third-party
# repo such as packages.microsoft.com/ubuntu/26.04/prod does not match.
has_archive_source() {
  local f live
  for f in $(sources_files); do
    [ -f "$f" ] || continue
    live=$(grep -v -e '^[[:space:]]*#' -e 'security\.ubuntu\.com' "$f" || true)
    if grep -Eq 'https?://[^/[:space:]]*archive\.ubuntu\.com|mirror(\+[a-z]+)?:[^[:space:]]+|https?://[^/[:space:]]+/ubuntu(-ports)?/?([[:space:]]|$)' <<<"$live"; then
      return 0
    fi
  done
  return 1
}

# ensure_archive_source HOST: when no Ubuntu archive is configured at all, add
# one. On 2026-11-22 an ubuntu-26.04 runner (image 20261116.88.1) came up with
# only packages.microsoft.com in its sources (cloud-init had not written
# ubuntu.sources), so every attempt failed with "Unable to locate package
# libtag1-dev" while sibling runners of the same image installed it; the
# rotation below had nothing to rewrite. The fallback is a deb822 file of its
# own (no existing file is edited) naming HOST for the release in os-release,
# with the -updates, -backports and -security suites, signed by the image's
# Ubuntu archive keyring when it has one. Non-x86 architectures use
# ports.ubuntu.com instead, which the archive mirrors do not carry.
ensure_archive_source() {
  local host="$1" codename arch uri keyring
  has_archive_source && return 0
  # shellcheck source=/dev/null
  codename=$(. "${APT_OS_RELEASE:-/etc/os-release}" 2>/dev/null && echo "${VERSION_CODENAME:-${UBUNTU_CODENAME:-}}")
  if [ -z "$codename" ]; then
    echo "apt_install: no Ubuntu archive source and no release codename in ${APT_OS_RELEASE:-/etc/os-release}; not adding one" >&2
    return 0
  fi
  arch="${APT_DPKG_ARCH:-$(dpkg --print-architecture 2>/dev/null || echo amd64)}"
  case "$arch" in
    amd64 | i386) uri="http://${host}/ubuntu/" ;;
    *) uri="http://ports.ubuntu.com/ubuntu-ports/" ;;
  esac
  keyring="${APT_UBUNTU_KEYRING:-/usr/share/keyrings/ubuntu-archive-keyring.gpg}"
  {
    printf 'Types: deb\nURIs: %s\nSuites: %s %s-updates %s-backports %s-security\n' "$uri" "$codename" "$codename" "$codename" "$codename"
    printf 'Components: main restricted universe multiverse\n'
    if [ -f "$keyring" ]; then printf 'Signed-By: %s\n' "$keyring"; fi
  } | sudo tee "$fallback_file" >/dev/null || {
    echo "apt_install: no Ubuntu archive source, and writing ${fallback_file} failed" >&2
    return 0
  }
  echo "apt_install: no Ubuntu archive source was configured; added ${fallback_file} (${uri} ${codename})" >&2
}

# drop_third_party_sources: move aside each sources file that names a host in
# APT_DROP_SOURCE_HOSTS on a live line and carries no Ubuntu archive source of
# its own (a file mixing both is left alone, so the archive is never lost).
# See the header for why.
drop_third_party_sources() {
  local f live h
  local -a hosts
  read -ra hosts <<<"${APT_DROP_SOURCE_HOSTS-packages.microsoft.com}"
  [ "${#hosts[@]}" -gt 0 ] || return 0
  for f in $(sources_files); do
    [ -f "$f" ] || continue
    live=$(grep -v '^[[:space:]]*#' "$f" || true)
    if grep -Eq 'https?://[^/[:space:]]*archive\.ubuntu\.com|mirror(\+[a-z]+)?:[^[:space:]]+' <<<"$live"; then
      continue
    fi
    for h in "${hosts[@]}"; do
      if grep -Fq "://${h}/" <<<"$live" || grep -Fq "://${h} " <<<"$live"; then
        if sudo mv "$f" "${f}.disabled-by-apt-install"; then
          echo "apt_install: disabled ${f} (names ${h}; no package here comes from it)" >&2
        else
          echo "apt_install: could not disable ${f} (names ${h})" >&2
        fi
        break
      fi
    done
  done
}

# set_mirror HOST: point the Ubuntu archive sources at HOST. See the header for
# the shapes handled. Comment lines are skipped so a commented-out example never
# counts as a hit.
set_mirror() {
  local host="$1" f hit=0 live
  for f in $(sources_files); do
    [ -f "$f" ] || continue
    live=$(grep -v '^[[:space:]]*#' "$f" || true)
    if grep -Eq 'https?://[^/[:space:]]*archive\.ubuntu\.com' <<<"$live"; then
      sudo sed -i -E "/^[[:space:]]*#/! s#(https?://)[^/[:space:]]*archive\.ubuntu\.com#\1${host}#g" "$f" && hit=1
    fi
    if grep -Eq 'mirror(\+[a-z]+)?:[^[:space:]]+' <<<"$live"; then
      sudo sed -i -E "/^[[:space:]]*#/! s#mirror(\+[a-z]+)?:[^[:space:]]+#http://${host}/ubuntu/#g" "$f" && hit=1
    fi
  done
  if [ "$hit" = 1 ]; then
    echo "apt_install: archive mirror is now ${host}" >&2
  else
    echo "apt_install: no Ubuntu archive source (archive.ubuntu.com host or mirror+ URI) to point at ${host}; keeping the configured mirror" >&2
  fi
}

# download: the download-only install, under the throughput floor except on
# the last attempt.
download() {
  local attempt="$1" dl_opts=()
  shift
  if [ "$attempt" = 1 ] && [ -n "${APT_INSTALL_TEST_DL_LIMIT_KIB:-}" ]; then
    echo "apt_install: TEST HOOK: attempt 1 download limited to ${APT_INSTALL_TEST_DL_LIMIT_KIB} KiB/s" >&2
    dl_opts=(-o "Acquire::http::Dl-Limit=${APT_INSTALL_TEST_DL_LIMIT_KIB}" -o "Acquire::https::Dl-Limit=${APT_INSTALL_TEST_DL_LIMIT_KIB}")
  fi
  if [ "$attempt" -lt "$attempts" ] && [ "$floor_kib" != 0 ] && command -v python3 >/dev/null 2>&1; then
    local wd_args=()
    if [ -n "${APT_WATCHDOG_ARGS:-}" ]; then read -ra wd_args <<<"$APT_WATCHDOG_ARGS"; fi
    # The watchdog runs as root (inside sudo) because the process group it
    # kills is root's.
    timeout -k 10 "$call_timeout" sudo python3 "$here/apt_watchdog.py" \
      --dir "$archive_dir" --floor-kib "$floor_kib" ${wd_args[@]+"${wd_args[@]}"} -- \
      apt-get "${opts[@]}" ${dl_opts[@]+"${dl_opts[@]}"} install -y --no-install-recommends --download-only "$@"
  else
    timeout -k 10 "$call_timeout" sudo apt-get "${opts[@]}" ${dl_opts[@]+"${dl_opts[@]}"} install -y --no-install-recommends --download-only "$@"
  fi
}

# The LAST mirror of the list, so attempt 2 (which starts the rotation at the
# first) moves to a different host.
drop_third_party_sources
ensure_archive_source "${mirrors[$((${#mirrors[@]} - 1))]}"
for attempt in $(seq 1 "$attempts"); do
  if [ "$attempt" -gt 1 ]; then
    set_mirror "${mirrors[$(((attempt - 2) % ${#mirrors[@]}))]}"
  fi
  if timeout -k 10 "$call_timeout" sudo apt-get "${opts[@]}" update &&
    download "$attempt" "$@" &&
    timeout -k 10 "$call_timeout" sudo apt-get "${opts[@]}" install -y --no-install-recommends "$@"; then
    exit 0
  fi
  echo "apt_install: attempt ${attempt}/${attempts} failed for: $*" >&2
  [ "$attempt" -lt "$attempts" ] && sleep $((attempt * backoff))
done
echo "apt_install: all ${attempts} attempts failed installing: $*" >&2
exit 1
