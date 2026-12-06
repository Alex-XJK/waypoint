#!/usr/bin/env bash
# Benchmark Waypoint's filesystem diff against GNU diff.
#
# Usage:
#   sudo ./scripts/bench-fs-diff.sh <backend>
#
# Examples:
#   sudo ./scripts/bench-fs-diff.sh waypoint
#   sudo ./scripts/bench-fs-diff.sh git
#
# Optional environment:
#   NUM_DIRS=5
#   FILES_PER_DIR=5
#   RUNS=10
#   WARMUP=1
#   WAYPOINT_BIN=/path/to/waypoint
#   BASELINE_BIN=/path/to/bench-diff-baseline
#   TARGET_DIR=/
#   BENCH_COMMAND='touch /test.txt'

set -euo pipefail
export LC_ALL=C

REPO="$(cd "$(dirname "$0")/.." && pwd)"

BACKEND="${1:-waypoint}"
RUNS="${RUNS:-3}"
WARMUP="${WARMUP:-1}"
TARGET_DIR="${TARGET_DIR:-/}"
BENCH_COMMAND="${BENCH_COMMAND:-touch /test.txt}"
NUM_DIRS="${NUM_DIRS:-5}"
FILES_PER_DIR="${FILES_PER_DIR:-5}"
W="${WAYPOINT_BIN:-$(command -v waypoint || true)}"
B="${BASELINE_BIN:-$(command -v bench-diff-baseline || true)}"

WORK="$(mktemp -d /tmp/wp-fsdiff.XXXXXX)"
DOCKER_DIR="$WORK/docker-context"
SESSION=""

die() {
    echo "ERROR: $*" >&2
    exit 1
}

# ---------------------------------------------------------------------------
# Validate environment
# ---------------------------------------------------------------------------
[[ $EUID -eq 0 ]] || die "Run as root (e.g. sudo $0 ...)"
[[ -n "$W" ]] || die "Waypoint binary not found; set WAYPOINT_BIN"
[[ -n "$B" ]] || die "Baseline binary not found; set BASELINE_BIN"

[[ "$RUNS" =~ ^[1-9][0-9]*$ ]] || die "RUNS must be a positive integer"

echo "Directories: $NUM_DIRS"
echo "Files per directory: $FILES_PER_DIR"
echo "Target directory: $TARGET_DIR"
echo "Warmup runs: $WARMUP"
echo "Measured runs: $RUNS"
echo "Backend: $BACKEND"

# ---------------------------------------------------------------------------
# Generate Docker build context
# ---------------------------------------------------------------------------

mkdir -p "$DOCKER_DIR"

cat >"$DOCKER_DIR/Dockerfile" <<EOF
FROM python:3.11-slim

ARG NUM_DIRS=$NUM_DIRS
ARG FILES_PER_DIR=$FILES_PER_DIR

RUN for i in \$(seq 1 \$NUM_DIRS); do \\
      mkdir -p /app/dir_\$i; \\
      for j in \$(seq 1 \$FILES_PER_DIR); do \\
        touch /app/dir_\$i/file_\$j.txt; \\
      done; \\
    done
EOF

echo "Generated Dockerfile in $DOCKER_DIR"

# ---------------------------------------------------------------------------
# Build environment and create checkpoints
# ---------------------------------------------------------------------------
echo "Building Waypoint environment..."
BUILD_OUTPUT="$("$W" build "$DOCKER_DIR" --quiet)"
SESSION="$(printf '%s\n' "$BUILD_OUTPUT" | sed -n '1{s/,.*//;p;}')"
[[ -n "$SESSION" ]] || die "Could not parse session ID from waypoint build output"
echo "Session: $SESSION"
echo

# create the checkpoints to run against
# 1) A vs B: A is base, B is direct child with one file change
"$W" checkpoint "$SESSION" A
echo "Exec command: $BENCH_COMMAND"
"$W" exec "$SESSION" main -- "$BENCH_COMMAND"
"$W" checkpoint "$SESSION" B

# ---------------------------------------------------------------------------
# Run benchmarks on the given backends
# ---------------------------------------------------------------------------
CACHE_DIR="/mydata/waypoint-sessions/$SESSION/diffs"

if [[ "$BACKEND" == "waypoint" ]]; then
    echo
    echo "Measuring waypoint diff $SESSION A B --dir $TARGET_DIR"
    hyperfine --warmup "$WARMUP" --runs "$RUNS" -N --show-output \
        --prepare "rm -rf '$CACHE_DIR'/A-B-* && ! ls '$CACHE_DIR' 2>/dev/null" \
        --export-json "waypoint-diff-results.json" \
        "'$W' diff '$SESSION' A B --dir '$TARGET_DIR'"
fi
if [[ "$BACKEND" == "git" ]]; then
    echo
    echo "Measuring git baseline $SESSION A B --dir $TARGET_DIR"
    hyperfine --warmup "$WARMUP" --runs "$RUNS" -N --show-output \
        --prepare "rm -rf '$CACHE_DIR'/A-B-* && ! ls '$CACHE_DIR' 2>/dev/null" \
        --export-json "git-diff-results.json" \
        "'$B' git '$SESSION' A B --dir '$TARGET_DIR'"
fi

echo 
echo "Cleaning up..."
if [[ -n "$SESSION" && -n "$W" ]]; then
    "$W" cleanup "$SESSION" --force >/dev/null 2>&1 || true
fi

rm -rf "$WORK"
exit