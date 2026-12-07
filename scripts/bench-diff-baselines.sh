#!/usr/bin/env bash
# Benchmark Waypoint's filesystem diff against baselines
#
# Usage:
#   sudo ./scripts/bench-diff-baselines.sh <backend>
#
#   <backend> can be waypoint, git, rsync, or gnu
#
# Optional environment:
#   RUNS=10
#   WARMUP=1
#   WAYPOINT_BIN=/path/to/waypoint
#   BASELINE_BIN=/path/to/bench-diff-baseline
#   KEEP if set, don't clean up session directories produced by the benchmarking

set -euo pipefail
export LC_ALL=C

BASELINE_BIN="/users/alexxjk/dg-waypoint/bin/diff-blame-baseline"
BACKEND="${1:-waypoint}"
RUNS="${RUNS:-10}"
WARMUP="${WARMUP:-1}"
TARGET_DIR="/"    # baselines compare the whole tree, so every backend must use /
W="${WAYPOINT_BIN:-$(command -v waypoint || true)}"
B="${BASELINE_BIN:-$(command -v bench-diff-baseline || true)}"

WORK="$(mktemp -d /tmp/wp-fsdiff.XXXXXX)"
DOCKER_DIR_SMALL_BASE="$WORK/docker-context-small"
DOCKER_DIR_LARGE_BASE="$WORK/docker-context-large"
SESSION_S=""
SESSION_L=""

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
    if [[ -n "${SESSION_S:-}" && -n "${W:-}" ]]; then
        "$W" cleanup "$SESSION_S" --force >/dev/null 2>&1 || true
    fi
    if [[ -n "${SESSION_L:-}" && -n "${W:-}" ]]; then
        "$W" cleanup "$SESSION_L" --force >/dev/null 2>&1 || true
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
case "$BACKEND" in waypoint|git|gnu|rsync) ;; *) die "unknown backend '$BACKEND'" ;; esac

echo "Target directory: $TARGET_DIR"
echo "Warmup runs: $WARMUP"
echo "Measured runs: $RUNS"
echo "Backend: $BACKEND"

# ---------------------------------------------------------------------------
# Generate Docker build context
# ---------------------------------------------------------------------------

mkdir -p "$DOCKER_DIR_SMALL_BASE"
mkdir -p "$DOCKER_DIR_LARGE_BASE"

cat >"$DOCKER_DIR_SMALL_BASE/Dockerfile" <<EOF
FROM python:3.11-slim
EOF
echo "Generated Dockerfile in $DOCKER_DIR_SMALL_BASE"

cat >"$DOCKER_DIR_LARGE_BASE/Dockerfile" <<EOF
FROM python:3.11-slim
ARG NUM_DIRS=100
ARG FILES_PER_DIR=100

RUN for i in \$(seq 1 \$NUM_DIRS); do \\
      mkdir -p /app/dir_\$i; \\
      for j in \$(seq 1 \$FILES_PER_DIR); do \\
        touch /app/dir_\$i/file_\$j.txt; \\
      done; \\
    done
EOF
echo "Generated Dockerfile in $DOCKER_DIR_LARGE_BASE"

# ---------------------------------------------------------------------------
# Build environment and create checkpoints
# ---------------------------------------------------------------------------
echo "Building Waypoint environment with small filesystem base..."
BUILD_OUTPUT="$("$W" build "$DOCKER_DIR_SMALL_BASE" --quiet)"
SESSION_S="$(printf '%s\n' "$BUILD_OUTPUT" | sed -n '1{s/,.*//;p;}')"
[[ -n "$SESSION_S" ]] || die "Could not parse session ID from waypoint build output"
echo "# of files:"
find /mydata/waypoint-sessions/$SESSION_S/original | wc -l
echo "size on disk:"
du -sxh /mydata/waypoint-sessions/$SESSION_S/original
echo "Session: $SESSION_S"
echo

echo "Building Waypoint environment with large filesystem base..."
BUILD_OUTPUT="$("$W" build "$DOCKER_DIR_LARGE_BASE" --quiet)"
SESSION_L="$(printf '%s\n' "$BUILD_OUTPUT" | sed -n '1{s/,.*//;p;}')"
[[ -n "$SESSION_L" ]] || die "Could not parse session ID from waypoint build output"
echo "# of files:"
find /mydata/waypoint-sessions/$SESSION_L/original | wc -l
echo "size on disk:"
du -sxh /mydata/waypoint-sessions/$SESSION_L/original
echo "Session: $SESSION_L"
echo

# create the checkpoints to run against
# SMALL BASE
echo "Creating checkpoints on small base..."
echo "Checkpoint A is the base; each subsequent checkpoint c# alternately adds or removes /test.txt"
"$W" checkpoint "$SESSION_S" A
N=10
n=0
echo "Number of checkpoints after A: $((N * 2))"
for ((i = 1; i <= N; i++)); do
    "$W" exec "$SESSION_S" main -- 'touch /test.txt'
    n=$((n + 1)); "$W" checkpoint "$SESSION_S" "c$n"

    "$W" exec "$SESSION_S" main -- 'rm /test.txt'
    n=$((n + 1)); "$W" checkpoint "$SESSION_S" "c$n"
done
CN="c$n"
echo

# Large BASE
echo "Creating checkpoints on large base..."
echo "Checkpoint A is the base"
"$W" checkpoint "$SESSION_L" A

echo "Checkpoint c1 has a single file added to root directory" 
"$W" exec "$SESSION_L" main -- 'touch /test.txt'
"$W" checkpoint "$SESSION_L" c1

echo "Checkpoint C modifies 1 files in each of the 100 dirs"
echo "Checkpoint D modifies those same files while keeping their size"
echo "Verify payloads are same size:"
"$W" exec "$SESSION_L" main -- 'head -c 4095 /dev/zero | tr "\0" a > /tmp/p1; echo x >> /tmp/p1; head -c 4095 /dev/zero | tr "\0" a > /tmp/p2; echo y >> /tmp/p2'
"$W" exec "$SESSION_L" main -- 'wc -c /tmp/p1 /tmp/p2'
"$W" exec "$SESSION_L" main -- 'tee /app/dir_{1..100}/file_1.txt < /tmp/p1 > /dev/null'
"$W" checkpoint "$SESSION_L" C
"$W" exec "$SESSION_L" main -- 'tee /app/dir_{1..100}/file_1.txt < /tmp/p2 > /dev/null'
"$W" checkpoint "$SESSION_L" D
echo 

# ---------------------------------------------------------------------------
# Run benchmarks on the given backends
# ---------------------------------------------------------------------------
# name | session | from | to | description
SCENARIOS=(
  "small-A-c1|$SESSION_S|A|c1|Small base, parent-child checkpoints: 1 file added."
  "small-c1-cN|$SESSION_S|c1|$CN|Small base, long ancestry chain ($n checkpoints deep). Each checkpoint in the chain affects the same file, 1 file ultimately removed."
  "large-A-c1|$SESSION_L|A|c1|Large number of files in base (~10k empty files spread over 100 directories), adjacent checkpoints: 1 file added."
  "large-C-D|$SESSION_L|C|D|Large number of files in base, 100 files rewritten with same-size, different content. Forces a real content comparison."
)
print_version() {
    case "$BACKEND" in
        waypoint)        "$W" version 2>&1 | sed -n 1p ;;
        git)             git --version ;;
        gnu)             diff --version | sed -n 1p ;;
        rsync) rsync --version | sed -n 1p ;;
    esac
}

run_scenario() {   # run_scenario <name> <session> <from> <to>
    local name=$1 session=$2 from=$3 to=$4 desc=$5
    local cache_dir="/mydata/waypoint-sessions/$session/diffs"
    local timing="/mydata/baselines/$BACKEND-$name.timing"
    local cmd
    if [[ "$BACKEND" == "waypoint" ]]; then
        cmd="'$W' diff '$session' $from $to --dir '$TARGET_DIR'"
    else
        cmd="'$B' diff $BACKEND '$session' $from $to --dir '$TARGET_DIR'"
    fi

    echo
    echo "Measuring $BACKEND on $name ($session $from -> $to)"
    echo "  $desc"
    : > "$timing"
     WAYPOINT_TIMING_FILE="$timing" hyperfine --warmup "$WARMUP" --runs "$RUNS" -N \
        --output "/mydata/baselines/$BACKEND-$name.txt" \
        --prepare "rm -rf '$cache_dir'" \
        --export-json "/mydata/baselines/$BACKEND-$name.json" \
        "$cmd"
}
echo "Running benchmarks"
print_version
for entry in "${SCENARIOS[@]}"; do
    IFS='|' read -r name session from to desc <<< "$entry"
    run_scenario "$name" "$session" "$from" "$to" "$desc"
done