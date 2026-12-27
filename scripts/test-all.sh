#!/bin/bash
# Run the runtime tests one after another and check the host for leftovers
# after each one.
#
# The leftover check compares the host before and after a script: mount points,
# pid namespaces, Waypoint's processes (waypoint, bash_init, criu, pasta),
# entries of the session, registry, runtime and temporary directories, and
# buildah containers and images named localhost/waypoint_*. It waits up to
# LEAK_WAIT seconds (default 15) for teardown to finish. It reads the whole
# host, so other Waypoint activity on the same host shows up as leftovers.
# LEAK_IGNORE is an extended regular expression for lines to leave out.
#
# waypoint and bash_init are built once unless WAYPOINT_BIN and BASH_INIT_BIN
# are given, and every script runs with that pair. A script is stopped after
# TEST_TIMEOUT seconds (default 900). Exits non-zero if a script fails, times
# out, or leaves something behind.
#
# Requires root and whatever the selected scripts require.
#
# Usage:  sudo ./scripts/test-all.sh [name...]
#   names: basic diff blame delete private-network search-workflow (the
#          default set), and ns-last-pid, which needs our CRIU build.
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
DEFAULT_TESTS=(basic diff blame delete private-network search-workflow)
TEST_TIMEOUT="${TEST_TIMEOUT:-900}"
LEAK_WAIT="${LEAK_WAIT:-15}"

[ "$(id -u)" -eq 0 ] || { echo "must run as root"; exit 1; }

TESTS=("$@")
[ "${#TESTS[@]}" -gt 0 ] || TESTS=("${DEFAULT_TESTS[@]}")
for t in "${TESTS[@]}"; do
  [ -x "$REPO/scripts/test-$t.sh" ] || { echo "no such test: scripts/test-$t.sh"; exit 1; }
done

TMP="$(mktemp -d /tmp/wpall.XXXXXX)"
trap 'rm -rf "$TMP"' EXIT

# ---------------------------------------------------------------------------
# Binaries
# ---------------------------------------------------------------------------
if [ -z "${WAYPOINT_BIN:-}" ] || [ -z "${BASH_INIT_BIN:-}" ]; then
  GO="$(command -v go || true)"
  for cand in /usr/local/go/bin/go "$HOME/go/bin/go" "/home/${SUDO_USER:-}/go/bin/go"; do
    [ -n "$GO" ] && break
    [ -x "$cand" ] && GO="$cand"
  done
  [ -n "$GO" ] || { echo "go toolchain not found; set WAYPOINT_BIN and BASH_INIT_BIN"; exit 1; }
  mkdir -p "$TMP/bin"
  ( cd "$REPO"
    env GOCACHE="${GOCACHE:-/tmp/waypoint-go-cache}" "$GO" build -o "$TMP/bin/waypoint" ./cmd/waypoint
    env GOCACHE="${GOCACHE:-/tmp/waypoint-go-cache}" CGO_ENABLED=0 "$GO" build -o "$TMP/bin/bash_init" ./cmd/bash-init )
  WAYPOINT_BIN="$TMP/bin/waypoint"; BASH_INIT_BIN="$TMP/bin/bash_init"
fi
export WAYPOINT_BIN BASH_INIT_BIN
echo "waypoint:  $WAYPOINT_BIN"
echo "bash_init: $BASH_INIT_BIN"
CRIU="${WAYPOINT_CRIU_BIN:-criu}"
echo "criu:      $(command -v "$CRIU" || echo 'not found')  $("$CRIU" --version 2>/dev/null | head -1)"

# ---------------------------------------------------------------------------
# Leftover check
# ---------------------------------------------------------------------------
INFO_JSON="$("$WAYPOINT_BIN" info 2>/dev/null || true)"
wp_config() {
  printf '%s\n' "$INFO_JSON" | sed -n "/\"$1\":/,/}/ s/.*\"value\": *\"\\([^\"]*\\)\".*/\\1/p" | head -1
}
# Waypoint creates these and keeps them; what counts is an entry inside one.
WAYPOINT_DIRS=(/run/waypoint)
for key in sessions_dir session_info_dir tmpfs_images_dir; do
  d="$(wp_config "$key")"
  [ -n "$d" ] && WAYPOINT_DIRS+=("$d")
done
WATCH_DIRS=(/tmp /dev/shm "${WAYPOINT_DIRS[@]}")
printf 'file %s\n' "${WAYPOINT_DIRS[@]}" > "$TMP/kept"
# incremental_dumps keeps the host's dump and restore times in the sessions dir.
d="$(wp_config sessions_dir)"
[ -n "$d" ] && printf 'file %s/.chain-costs.json\n' "$d" >> "$TMP/kept"

# Host activity that is not Waypoint's, and this script's own directory.
IGNORE='^mount (/run/user/|/run/credentials/|/run/snapd/|/snap/|/proc/sys/fs/binfmt_misc)'
IGNORE+='|^file /tmp/(wpall\.|go-build|waypoint-go-cache$|systemd-private-|snap-private-tmp$)'
[ -z "${LEAK_IGNORE:-}" ] || IGNORE+="|$LEAK_IGNORE"

snapshot() {
  {
    awk '{ for (i = 7; i <= NF; i++) if ($i == "-") { print "mount", $5, $(i + 1); break } }' /proc/self/mountinfo
    lsns -n -t pid -o NS 2>/dev/null | awk '{ print "pidns", $1 }'
    ps -eo comm=,pid=,lstart= | awk '$1 ~ /^(waypoint|bash_init|criu|pasta.*)$/ {
      printf "process %s %s", $1, $2; for (i = 3; i <= NF; i++) printf "_%s", $i; print "" }'
    for d in "${WATCH_DIRS[@]}"; do
      [ -d "$d" ] && find "$d" -mindepth 1 -maxdepth 1 -printf 'file %p\n'
    done
    if command -v buildah >/dev/null 2>&1; then
      buildah containers --format '{{.ContainerName}}' 2>/dev/null | sed 's/^/container /'
      buildah images --format '{{.Name}}:{{.Tag}}' 2>/dev/null | grep '^localhost/waypoint_' | sed 's/^/image /'
    fi
  } | grep -v -E "$IGNORE" | grep -v -x -F -f "$TMP/kept" | LC_ALL=C sort -u || true
}

# leftovers <before-file>: prints what the host has now and did not have before.
leftovers() {
  local before="$1" waited=0 left
  while :; do
    left="$(LC_ALL=C comm -13 "$before" <(snapshot))"
    [ -z "$left" ] && return 0
    [ "$waited" -ge "$LEAK_WAIT" ] && break
    sleep 1; waited=$((waited + 1))
  done
  printf '%s\n' "$left"
}

describe() {
  local kind what rest
  while read -r kind what rest; do
    case "$kind" in
      pidns)   lsns -n -t pid -o NS,NPROCS,PID,COMMAND 2>/dev/null | awk -v ns="$what" '$1 == ns' ;;
      process) ps -o pid=,ppid=,etime=,args= -p "${rest%%_*}" 2>/dev/null | cut -c1-200 || true ;;
      mount)   awk -v mp="$what" '$5 == mp' /proc/self/mountinfo | cut -c1-200 ;;
    esac
  done
}

# ---------------------------------------------------------------------------
# Run
# ---------------------------------------------------------------------------
group()    { [ "${GITHUB_ACTIONS:-}" = true ] && echo "::group::$*" || printf '\n\033[1;35m#### %s\033[0m\n' "$*"; }
endgroup() { [ "${GITHUB_ACTIONS:-}" = true ] && echo "::endgroup::" || true; }
annotate() { [ "${GITHUB_ACTIONS:-}" = true ] && echo "::error::$*" || true; }

RESULTS=(); FAILED=0
for t in "${TESTS[@]}"; do
  snapshot > "$TMP/before"
  group "test-$t"
  rc=0; start="$(date +%s)"
  timeout -k 30 "$TEST_TIMEOUT" "$REPO/scripts/test-$t.sh" || rc=$?
  secs=$(( $(date +%s) - start ))
  endgroup

  case "$rc" in
    0)       result=pass ;;
    124|137) result=timeout ;;
    *)       result="fail($rc)" ;;
  esac
  left="$(leftovers "$TMP/before")"
  nleft=0
  if [ -n "$left" ]; then
    nleft="$(printf '%s\n' "$left" | wc -l)"
    printf '\n\033[0;31mtest-%s left %s item(s) behind:\033[0m\n' "$t" "$nleft"
    printf '%s\n' "$left" | sed 's/^/  /'
    printf '%s\n' "$left" | describe
    annotate "test-$t left $nleft item(s) behind"
  fi
  [ "$result" = pass ] || annotate "test-$t: $result"
  [ "$result" = pass ] && [ "$nleft" -eq 0 ] || FAILED=1
  RESULTS+=("$(printf 'test-%-18s %-10s %9s %8s' "$t" "$result" "$nleft" "$secs")")
done

printf '\n%-23s %-10s %9s %8s\n' script result leftovers seconds
printf '%s\n' "${RESULTS[@]}"
exit "$FAILED"
