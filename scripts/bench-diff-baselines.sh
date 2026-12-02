#!/usr/bin/env bash
# Benchmark Waypoint's filesystem diff against GNU diff.
#
# Usage:
#   sudo ./scripts/bench-fs-diff.sh NUM_DIRS FILES_PER_DIR
#
# Examples:
#   sudo ./scripts/bench-fs-diff.sh 5 3
#   sudo ./scripts/bench-fs-diff.sh 100 20
#
# Optional environment:
#   RUNS=10
#   WAYPOINT_BIN=/path/to/waypoint
#   FS_DIFF_TEST_BINARY=/path/to/fsdiff-test
#   TARGET_DIR=/
#   BENCH_COMMAND='touch /test.txt'

set -euo pipefail
export LC_ALL=C

REPO="$(cd "$(dirname "$0")/.." && pwd)"

NUM_DIRS="${1:?Usage: $0 NUM_DIRS FILES_PER_DIR}"
FILES_PER_DIR="${2:?Usage: $0 NUM_DIRS FILES_PER_DIR}"

# Validate numeric arguments before creating temporary files.
[[ "$NUM_DIRS" =~ ^[1-9][0-9]*$ ]] || {
    echo "ERROR: NUM_DIRS must be a positive integer" >&2
    exit 1
}

[[ "$FILES_PER_DIR" =~ ^[1-9][0-9]*$ ]] || {
    echo "ERROR: FILES_PER_DIR must be a positive integer" >&2
    exit 1
}

RUNS="${RUNS:-10}"
TARGET_DIR="${TARGET_DIR:-/}"
BENCH_COMMAND="${BENCH_COMMAND:-touch /test.txt}"

W="${WAYPOINT_BIN:-$(command -v waypoint || true)}"
FS_DIFF_TEST_BINARY="${FS_DIFF_TEST_BINARY:-$REPO/bin/fsdiff-test}"

WORK="$(mktemp -d /tmp/wp-fsdiff.XXXXXX)"
DOCKER_DIR="$WORK/docker-context"

SESSION=""
HELPER_PID=""
HELPER_IN=""
HELPER_OUT=""

cleanup() {
    local status=$?

    # Ask the Go helper to unmount its filesystems.
    if [[ -n "$HELPER_PID" ]]; then
        echo cleanup >&"${HELPER_IN}" 2>/dev/null || true
        wait "$HELPER_PID" 2>/dev/null || true
    fi

    # Clean up the Waypoint session.
    if [[ -n "$SESSION" && -n "$W" ]]; then
        "$W" cleanup "$SESSION" --force >/dev/null 2>&1 || true
    fi

    rm -rf "$WORK"
    exit "$status"
}
trap cleanup EXIT

die() {
    echo "ERROR: $*" >&2
    exit 1
}

# ---------------------------------------------------------------------------
# Validate environment
# ---------------------------------------------------------------------------

[[ $EUID -eq 0 ]] || die "Run as root (e.g. sudo $0 ...)"
[[ -n "$W" ]] || die "Waypoint binary not found; set WAYPOINT_BIN"
[[ -x "$FS_DIFF_TEST_BINARY" ]] || die "Go test binary not found: $FS_DIFF_TEST_BINARY"

command -v jq >/dev/null || die "jq is required"
command -v diff >/dev/null || die "GNU diff is required"

[[ "$RUNS" =~ ^[1-9][0-9]*$ ]] || die "RUNS must be a positive integer"

echo "Directories: $NUM_DIRS"
echo "Files per directory: $FILES_PER_DIR"
echo "Total initial files in addition to python:3.11-slim: $((NUM_DIRS * FILES_PER_DIR))"
echo "Target directory: $TARGET_DIR"
echo "Measured diff runs: $RUNS"
echo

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

echo "Creating checkpoint A..."
"$W" checkpoint "$SESSION" A

echo "Applying benchmark change for second checkpoint..."
"$W" exec "$SESSION" main -- "$BENCH_COMMAND"

echo "Creating checkpoint B..."
"$W" checkpoint "$SESSION" B

echo
echo "Checkpoints created."
echo

# ---------------------------------------------------------------------------
# Start Go helper.
#
# It creates the mounts, runs getFSDiff, prints JSON, and stays alive until
# Bash tells it to clean up.
# ---------------------------------------------------------------------------

echo "Starting Waypoint filesystem diff..."

coproc FS_DIFF {
    "$FS_DIFF_TEST_BINARY" \
        -test.run='^TestFSDiffServe$' \
        -- serve \
        --session "$SESSION" \
        --left A \
        --right B \
        --target "$TARGET_DIR" \
        --runs "$RUNS"
}

HELPER_PID="$FS_DIFF_PID"
HELPER_IN="${FS_DIFF[1]}"
HELPER_OUT="${FS_DIFF[0]}"

if ! IFS= read -r HELPER_RESULT <&"${HELPER_OUT}"; then
    die "Go helper exited before returning mount information"
fi

NUM_RUNS="$(jq -er '.num_runs' <<<"$HELPER_RESULT")"
AVG_WAYPOINT_MS="$(jq -er '.average_waypoint_ms' <<<"$HELPER_RESULT")"
MED_WAYPOINT_MS="$(jq -er '.median_waypoint_ms' <<<"$HELPER_RESULT")"
AVG_GNU_MS="$(jq -er '.average_gnu_ms' <<<"$HELPER_RESULT")"
MED_GNU_MS="$(jq -er '.median_gnu_ms' <<<"$HELPER_RESULT")"

# ---------------------------------------------------------------------------
# Results
# ---------------------------------------------------------------------------
echo
echo "Results"
echo "----------------------------------------"

printf "%-24s %12s\n" "Number of iterations" "$NUM_RUNS"
printf "%-24s %12s\n" "Waypoint getFSDiff average ms" "$AVG_WAYPOINT_MS"
printf "%-24s %12s\n" "Waypoint getFSDiff median ms" "$MED_WAYPOINT_MS"
printf "%-24s %12s\n" "GNU diff average ms" "$AVG_GNU_MS"
printf "%-24s %12s\n" "GNU diff median ms" "$MED_GNU_MS"
echo "Mounts and session will now be cleaned up."