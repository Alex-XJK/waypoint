#!/usr/bin/env bash
# Benchmark Waypoint's blame against git log
#
# Usage:
#   sudo ./scripts/bench-blame-baselines.sh <backend>
#
#   <backend> can be waypoint or git or git-fast
#
# Optional environment:
#   RUNS=10
#   WARMUP=1
#   WAYPOINT_BIN=/path/to/waypoint
#   BASELINE_BIN=/path/to/diff-blame-baseline
#   KEEP if set, don't clean up session directories produced by the benchmarking

set -euo pipefail
export LC_ALL=C

BASELINE_BIN="/users/alexxjk/dg-waypoint/bin/diff-blame-baseline"
BACKEND="${1:-waypoint}"
RUNS="${RUNS:-10}"
WARMUP="${WARMUP:-1}"
W="${WAYPOINT_BIN:-$(command -v waypoint || true)}"
B="${BASELINE_BIN:-$(command -v diff-blame-baseline || true)}"

WORK="$(mktemp -d /tmp/wp-blame.XXXXXX)"
DOCKER_DIR="$WORK/docker-context"
SESSION=""

die() {
    echo "ERROR: $*" >&2
    exit 1
}
cleanup() {
    local rc=$?                       # exit status of whatever ended the script
    trap - EXIT INT TERM              # don't re-enter the trap while cleaning up
    echo
    if [[ -n "${KEEP:-}" ]]; then
        echo "KEEP is set: leaving sessions and $WORK in place"
        exit "$rc"
    fi
    echo "Cleaning up..."
    if [[ -n "${SESSION:-}" && -n "${W:-}" ]]; then
        "$W" cleanup "$SESSION" --force >/dev/null 2>&1 || true
    fi
    if [[ -n "${WORK:-}" ]]; then
        rm -rf "$WORK"
    fi
    exit "$rc"                        # keep the original status, so failures still look like failures
}
trap cleanup EXIT
trap 'exit 130' INT                   # Ctrl-C: exit, which then runs the EXIT trap
trap 'exit 143' TERM

# ---------------------------------------------------------------------------
# Validate environment
# ---------------------------------------------------------------------------
[[ $EUID -eq 0 ]] || die "Run as root (e.g. sudo $0 ...)"
[[ -n "$W" ]] || die "Waypoint binary not found; set WAYPOINT_BIN"
[[ -n "$B" ]] || die "Baseline binary not found; set BASELINE_BIN"

[[ "$RUNS" =~ ^[1-9][0-9]*$ ]] || die "RUNS must be a positive integer"
command -v hyperfine >/dev/null || die "hyperfine not installed"
case "$BACKEND" in waypoint|git|git-fast) ;; *) die "unknown backend '$BACKEND'" ;; esac

echo "Warmup runs: $WARMUP"
echo "Measured runs: $RUNS"
echo "Backend: $BACKEND"

# ---------------------------------------------------------------------------
# Generate Docker build context
# ---------------------------------------------------------------------------

mkdir -p "$DOCKER_DIR"

cat >"$DOCKER_DIR/Dockerfile" <<EOF
FROM python:3.11-slim
EOF
echo "Generated Dockerfile in $DOCKER_DIR"

# ---------------------------------------------------------------------------
# Build environment and create checkpoints
# ---------------------------------------------------------------------------
echo "Building Waypoint environment with small filesystem base..."
BUILD_OUTPUT="$("$W" build "$DOCKER_DIR" --quiet)"
SESSION="$(printf '%s\n' "$BUILD_OUTPUT" | sed -n '1{s/,.*//;p;}')"
[[ -n "$SESSION" ]] || die "Could not parse session ID from waypoint build output"
echo "Session: $SESSION"
echo

# create the checkpoints to run against
echo "Creating checkpoints..."
echo "A checkpoints add the target, M modify, D delete, N don't touch it..."

"$W" exec "$SESSION" main -- 'mkdir /testdir'
"$W" exec "$SESSION" main -- 'touch /testdir/test.txt'
"$W" checkpoint "$SESSION" A1

"$W" exec "$SESSION" main -- 'touch /testdir/other.txt'
"$W" checkpoint "$SESSION" N2

"$W" exec "$SESSION" main -- 'echo apple > /testdir/test.txt'
"$W" checkpoint "$SESSION" M3

"$W" exec "$SESSION" main -- 'echo fruit > /testdir/test.txt'
"$W" checkpoint "$SESSION" M4

"$W" exec "$SESSION" main -- 'rm /testdir/other.txt'
"$W" checkpoint "$SESSION" N5

"$W" exec "$SESSION" main -- 'rm -rf /testdir'
"$W" exec "$SESSION" main -- 'mkdir /testdir'
"$W" checkpoint "$SESSION" D6

"$W" exec "$SESSION" main -- 'touch /testdir/test.txt'
"$W" checkpoint "$SESSION" A7

"$W" exec "$SESSION" main -- 'rm /testdir/test.txt'
"$W" checkpoint "$SESSION" D8

"$W" exec "$SESSION" main -- 'echo banana > /testdir/test.txt'
"$W" checkpoint "$SESSION" A9

"$W" exec "$SESSION" main -- 'echo strawberry >> /testdir/test.txt'
"$W" checkpoint "$SESSION" M10

# ---------------------------------------------------------------------------
# Run benchmarks on the given backends
# ---------------------------------------------------------------------------
print_version() {
    case "$BACKEND" in
        waypoint)        "$W" version 2>&1 | sed -n 1p ;;
        git|git-fast)             git --version ;;
    esac
}

run_scenario() {   # run_scenario <session> <ckpt> <target>
    local session=$1 ckpt=$2 target=$3
    local timing="/mydata/blame-baselines/$BACKEND.timing"
    local cmd

    if [[ "$BACKEND" == "waypoint" ]]; then
        cmd="'$W' blame '$session' $ckpt $target"
    elif [[ "$BACKEND" == "git-fast" ]]; then
        cmd="'$B' blame fast '$session' $ckpt $target"
    else
        cmd="'$B' blame normal '$session' $ckpt $target"
    fi

    echo
    echo "Measuring $BACKEND on ($session $ckpt $target)"
    : > "$timing"
     WAYPOINT_TIMING_FILE="$timing" hyperfine --warmup "$WARMUP" --runs "$RUNS" -N \
        --output "/mydata/blame-baselines/$BACKEND.txt" \
        --export-json "/mydata/blame-baselines/$BACKEND.json" \
        "$cmd"
}
echo

mkdir -p /mydata/blame-baselines
echo "Running benchmarks"
print_version
run_scenario "$SESSION" M10 /testdir/test.txt