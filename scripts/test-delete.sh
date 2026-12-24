#!/bin/bash
# Runtime test of `waypoint delete` on a busybox rootfs.
#
# Builds a small checkpoint tree and checks that delete removes a checkpoint
# nothing references (its directory, metadata and stored diffs) and frees its
# ID, and that it refuses a checkpoint another checkpoint or a fork record
# lists, until destroy removes the fork. Section 4 runs a fork or a destroy
# and a delete of the same checkpoint at once; section 5 deletes checkpoints
# whose images are still on tmpfs and parks the same ID again; section 6
# deletes a branch next to a chain that still has to restore.
#
# Requires root, criu, a static busybox, and Go unless WAYPOINT_BIN and
# BASH_INIT_BIN are given. Sessions, registry, tmpfs images and rootfs live in
# private temp dirs. Other WAYPOINT_* settings, such as
# WAYPOINT_INCREMENTAL_DUMPS, are passed through.
#
# Usage:  sudo ./scripts/test-delete.sh
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d /tmp/wpdel.XXXXXX)"
SHM="$(mktemp -d /dev/shm/wpdel.XXXXXX)"
ROOTFS="$WORK/rootfs"
BIN="$WORK/bin"
SESSION=""
CURRENT_SECTION="startup"
COMPLETED=0
PASS=0; FAIL=0

export WAYPOINT_SESSIONS_DIR="$WORK/s" WAYPOINT_SESSION_INFO_DIR="$WORK/i"
export WAYPOINT_TMPFS_DIR="$SHM"
export WAYPOINT_NETWORK=shared
export WAYPOINT_PRESERVE_SESSION_ON_CLEANUP=false

say()  { CURRENT_SECTION="$*"; printf '\n\033[1;36m== %s\033[0m\n' "$*"; }
ok()   { PASS=$((PASS+1)); printf '   \033[0;32mok\033[0m  %s\n' "$*"; }
bad()  { FAIL=$((FAIL+1)); printf '   \033[0;31mFAIL\033[0m %s\n' "$*"; }
check() { local desc="$1"; shift; if "$@"; then ok "$desc"; else bad "$desc"; fi; }

cleanup() {
  if [ "$COMPLETED" -ne 1 ]; then
    printf '\n\033[0;31m!! aborted during "%s"\033[0m\n' "$CURRENT_SECTION"
  fi
  [ -n "$SESSION" ] && "$W" cleanup "$SESSION" --force >/dev/null 2>&1 || true
  awk -v w="$WORK" 'index($5, w "/") == 1 {print $5}' /proc/self/mountinfo |
    sort -r | while read -r mp; do umount -l "$mp" 2>/dev/null || true; done
  rm -rf --one-file-system "$WORK" "$SHM"
}
trap cleanup EXIT

wx() { "$W" exec "$SESSION" "$1" -- "$2"; }
del() { "$W" delete "$SESSION" "$1" >"$WORK/del.out" 2>&1; }
fails() { ! "$@"; }
said() { grep -qF -- "$1" "$WORK/del.out"; }
base() { echo "$WAYPOINT_SESSIONS_DIR/$SESSION"; }
gone() { [ ! -e "$(base)/checkpoints/$1" ] && [ ! -e "$(base)/metadata/$1.json" ]; }
kept() { [ -d "$(base)/checkpoints/$1" ] && [ -f "$(base)/metadata/$1.json" ]; }
listed() { "$W" list "$SESSION" | grep -qE "^  $1 parent="; }
no_trash() { [ -z "$(ls -A "$(base)/trash" 2>/dev/null)" ]; }

# ---------------------------------------------------------------------------
say "Environment checks"
# ---------------------------------------------------------------------------
[ "$(id -u)" -eq 0 ] || { echo "must run as root"; exit 1; }
for c in criu busybox; do
  command -v "$c" >/dev/null || { echo "missing required command: $c"; exit 1; }
done
if ldd "$(command -v busybox)" >/dev/null 2>&1; then
  echo "busybox must be statically linked (package busybox-static)"; exit 1
fi

# ---------------------------------------------------------------------------
say "Build waypoint + bash_init"
# ---------------------------------------------------------------------------
if [ -n "${WAYPOINT_BIN:-}" ] && [ -n "${BASH_INIT_BIN:-}" ]; then
  W="$WAYPOINT_BIN"; export WAYPOINT_BASH_INIT_SRC="$BASH_INIT_BIN"
else
  GO="$(command -v go || true)"
  for cand in /usr/local/go/bin/go "$HOME/go/bin/go" "/home/${SUDO_USER:-}/go/bin/go"; do
    [ -n "$GO" ] && break
    [ -x "$cand" ] && GO="$cand"
  done
  [ -n "$GO" ] || { echo "go toolchain not found; set WAYPOINT_BIN and BASH_INIT_BIN"; exit 1; }
  mkdir -p "$BIN"
  ( cd "$REPO"
    env GOCACHE="${GOCACHE:-/tmp/waypoint-go-cache}" "$GO" build -o "$BIN/waypoint" ./cmd/waypoint
    env GOCACHE="${GOCACHE:-/tmp/waypoint-go-cache}" CGO_ENABLED=0 "$GO" build -o "$BIN/bash_init" ./cmd/bash-init )
  W="$BIN/waypoint"; export WAYPOINT_BASH_INIT_SRC="$BIN/bash_init"
fi
echo "waypoint: $W"

# ---------------------------------------------------------------------------
say "Assemble a busybox rootfs"
# ---------------------------------------------------------------------------
mkdir -p "$ROOTFS"/{bin,tmp,proc,sys,root,etc,data}
cp "$(command -v bash)" "$ROOTFS/bin/bash"
{ ldd "$ROOTFS/bin/bash" 2>/dev/null | grep -oE '/[^ ]+\.so[^ ]*' || true; } | while read -r lib; do
  [ -f "$lib" ] || continue
  mkdir -p "$ROOTFS$(dirname "$lib")"
  [ -e "$ROOTFS$lib" ] || cp "$(readlink -f "$lib")" "$ROOTFS$lib"
done
for l in /lib64/ld-linux-x86-64.so.2 /lib/ld-linux-aarch64.so.1; do
  [ -f "$l" ] && [ ! -e "$ROOTFS$l" ] && { mkdir -p "$ROOTFS$(dirname "$l")"; cp "$l" "$ROOTFS$l"; }
done
cp "$(command -v busybox)" "$ROOTFS/bin/busybox"
for a in sh cat true; do ln -s busybox "$ROOTFS/bin/$a"; done

# ---------------------------------------------------------------------------
say "1. refusals: A <- B, main runs on B"
# ---------------------------------------------------------------------------
OUTPUT="$("$W" init "$ROOTFS" --shell --quiet)"
SESSION="${OUTPUT%%,*}"
echo "session: $SESSION"
wx main 'echo a >/data/a' >/dev/null
"$W" checkpoint "$SESSION" A >/dev/null
wx main 'echo b >/data/b' >/dev/null
"$W" checkpoint "$SESSION" B >/dev/null

check "delete A fails" fails del A
check "the error names B and main" said "checkpoint A is referenced by checkpoints B and forks main"
check "delete B fails" fails del B
check "the error names main" said "checkpoint B is referenced by forks main"
check "A and B are kept" eval 'kept A && kept B'
check "delete of a missing checkpoint fails" fails del nope
check "the error says not found" said "checkpoint nope not found"
check "delete with no checkpoint prints usage" eval '[ "$("$W" delete "$SESSION" 2>&1 || true)" = "Usage: delete <session> <checkpoint-id>" ]'
check "delete with no checkpoint exits 1" fails eval '"$W" delete "$SESSION" >/dev/null'
check "delete with an extra argument exits 1" fails eval '"$W" delete "$SESSION" A B >/dev/null'
check "main still runs" eval '[ "$(wx main "cat /data/a /data/b")" = "$(printf "a\nb")" ]'

# ---------------------------------------------------------------------------
say "2. a parked leaf is deleted and its ID is free again"
# ---------------------------------------------------------------------------
"$W" fork "$SESSION" A --id f1 >/dev/null
wx f1 'echo first >/data/p' >/dev/null
"$W" snapshot "$SESSION" f1 P --park >/dev/null
"$W" diff "$SESSION" B P >/dev/null
"$W" diff "$SESSION" P P >/dev/null
DIFFS_BEFORE="$(ls "$(base)/diffs" | wc -l)"
check "diff B P stored a result" [ "$DIFFS_BEFORE" -ge 1 ]
check "delete P exits 0" del P
check "delete P prints a confirmation" said "Checkpoint 'P' deleted"
check "P's directory and metadata are gone" gone P
check "list does not show P" fails listed P
check "P's stored diffs are gone" [ -z "$(ls -A "$(base)/diffs")" ]
check "the trash is empty" no_trash
check "fork from P fails" fails eval '"$W" fork "$SESSION" P --id f9 >/dev/null'
check "no record is left for that fork" [ ! -e "$(base)/forks/f9" ]
check "A and B are kept" eval 'kept A && kept B'

"$W" fork "$SESSION" A --id f2 >/dev/null
wx f2 'echo second >/data/p' >/dev/null
check "a new checkpoint can take the ID P" "$W" snapshot "$SESSION" f2 P --park
"$W" fork "$SESSION" P --id f3 >/dev/null
check "a fork of the new P sees the new P's files" eval '[ "$(wx f3 "cat /data/p")" = second ]'
check "diff B P is computed for the new P" eval '"$W" diff "$SESSION" B P | grep -q "\"/data/p\""'
"$W" destroy "$SESSION" f3 >/dev/null

# ---------------------------------------------------------------------------
say "3. a live fork keeps its checkpoint until destroy"
# ---------------------------------------------------------------------------
"$W" fork "$SESSION" A --id f4 >/dev/null
"$W" snapshot "$SESSION" f4 C >/dev/null
check "delete C fails while f4 runs on it" fails del C
check "the error names f4" said "checkpoint C is referenced by forks f4"
"$W" destroy "$SESSION" f4 >/dev/null
check "delete C exits 0 after destroy" del C
check "C is gone" gone C
check "delete P exits 0" del P
check "delete A still fails" fails del A
check "the error names only B and main" said "checkpoint A is referenced by checkpoints B and forks main"

# ---------------------------------------------------------------------------
say "4. fork and delete of the same checkpoint at once"
# ---------------------------------------------------------------------------
RACES=8; BOTH=0; NEITHER=0
for i in $(seq 1 "$RACES"); do
  "$W" fork "$SESSION" A --id "r$i" >/dev/null
  "$W" snapshot "$SESSION" "r$i" "R$i" --park >/dev/null
  "$W" fork "$SESSION" "R$i" --id "g$i" >"$WORK/fork$i.out" 2>&1 & FP=$!
  "$W" delete "$SESSION" "R$i" >"$WORK/del$i.out" 2>&1 & DP=$!
  frc=0; drc=0
  wait "$FP" || frc=$?
  wait "$DP" || drc=$?
  if [ "$frc" -eq 0 ] && [ "$drc" -eq 0 ]; then BOTH=$((BOTH+1)); fi
  if [ "$frc" -ne 0 ] && [ "$drc" -ne 0 ]; then NEITHER=$((NEITHER+1)); fi
  if [ "$frc" -eq 0 ]; then
    kept "R$i" || BOTH=$((BOTH+1))
    "$W" destroy "$SESSION" "g$i" >/dev/null
    "$W" delete "$SESSION" "R$i" >/dev/null
  else
    [ ! -e "$(base)/forks/g$i" ] || NEITHER=$((NEITHER+1))
  fi
  printf '   race %d: fork %s, delete %s %s\n' "$i" "$frc" "$drc" "$(cat "$WORK/fork$i.out" | head -1 | cut -c1-80)"
done
check "never both a fork and a delete of one checkpoint" [ "$BOTH" -eq 0 ]
check "one of the two always succeeds" [ "$NEITHER" -eq 0 ]
check "the race checkpoints are all gone" eval '! ls "$(base)/checkpoints" | grep -q "^R"'

LATE=0
for i in 1 2 3 4; do
  "$W" fork "$SESSION" A --id "h$i" >/dev/null
  "$W" snapshot "$SESSION" "h$i" "H$i" >/dev/null
  "$W" destroy "$SESSION" "h$i" >/dev/null & XP=$!
  "$W" delete "$SESSION" "H$i" >/dev/null 2>&1 & DP=$!
  xrc=0; drc=0
  wait "$XP" || xrc=$?
  wait "$DP" || drc=$?
  [ "$xrc" -eq 0 ] || LATE=$((LATE+100))
  if [ "$drc" -ne 0 ]; then "$W" delete "$SESSION" "H$i" >/dev/null || LATE=$((LATE+1)); fi
  gone "H$i" && [ ! -e "$(base)/forks/h$i" ] || LATE=$((LATE+1))
  printf '   race %d: destroy %s, delete %s\n' "$i" "$xrc" "$drc"
done
check "destroy and delete at once: destroy succeeds and the checkpoint goes" [ "$LATE" -eq 0 ]

# ---------------------------------------------------------------------------
say "5. images still on tmpfs (WAYPOINT_TMPFS_IMAGES=1)"
# ---------------------------------------------------------------------------
"$W" fork "$SESSION" A --id t1 >/dev/null
WAYPOINT_TMPFS_IMAGES=1 "$W" snapshot "$SESSION" t1 T1 --park >/dev/null
check "delete T1 right after the park exits 0" del T1
sleep 2
check "T1's directory stays gone after its flusher ends" gone T1
check "T1's tmpfs images are gone" [ ! -e "$SHM/$SESSION/T1" ]

"$W" fork "$SESSION" A --id t2 >/dev/null
WAYPOINT_TMPFS_IMAGES=1 "$W" snapshot "$SESSION" t2 T2 --park >/dev/null
for _ in $(seq 1 50); do
  [ "$(readlink "$(base)/checkpoints/T2/criu")" = criu.disk ] && break
  sleep 0.2
done
check "T2's images were flushed to disk" [ "$(readlink "$(base)/checkpoints/T2/criu")" = criu.disk ]
check "delete T2 exits 0" del T2
check "T2 is gone" gone T2
check "the session's tmpfs dir is gone" [ ! -e "$SHM/$SESSION" ]

# The same ID parked again while the first one's flush may still be running.
"$W" fork "$SESSION" A --id t3 >/dev/null
wx t3 'echo old >/data/t' >/dev/null
WAYPOINT_TMPFS_IMAGES=1 "$W" snapshot "$SESSION" t3 T3 --park >/dev/null
check "delete T3 right after the park exits 0" del T3
"$W" fork "$SESSION" A --id t4 >/dev/null
wx t4 'echo new >/data/t' >/dev/null
check "T3 can be parked again at once" eval 'WAYPOINT_TMPFS_IMAGES=1 "$W" snapshot "$SESSION" t4 T3 --park >/dev/null'
for _ in $(seq 1 50); do
  [ "$(readlink "$(base)/checkpoints/T3/criu")" = criu.disk ] && break
  sleep 0.2
done
check "the new T3's images were flushed to disk" [ "$(readlink "$(base)/checkpoints/T3/criu")" = criu.disk ]
check "the new T3's flushed images are complete" [ -n "$(ls "$(base)/checkpoints/T3/criu.disk")" ]
"$W" fork "$SESSION" T3 --id t5 >/dev/null
check "a fork of the new T3 sees the new T3's files" eval '[ "$(wx t5 "cat /data/t")" = new ]'
"$W" destroy "$SESSION" t5 >/dev/null
check "delete T3 exits 0" del T3
check "the trash is empty" no_trash

# ---------------------------------------------------------------------------
say "6. deleting a branch next to a chain"
# ---------------------------------------------------------------------------
"$W" fork "$SESSION" A --id u1 >/dev/null
wx u1 'echo one >/data/u' >/dev/null
"$W" snapshot "$SESSION" u1 U1 >/dev/null
wx u1 'echo two >/data/u' >/dev/null
"$W" snapshot "$SESSION" u1 U2 --park >/dev/null
"$W" fork "$SESSION" A --id v1 >/dev/null
"$W" snapshot "$SESSION" v1 V1 --park >/dev/null
check "delete V1 exits 0" del V1
check "delete U1 fails" fails del U1
check "the error names U2 only" said "checkpoint U1 is referenced by checkpoints U2"
"$W" fork "$SESSION" U2 --id u3 >/dev/null
check "a fork of U2 restores and sees U2's files" eval '[ "$(wx u3 "cat /data/u")" = two ]'
"$W" destroy "$SESSION" u3 >/dev/null
check "delete U2, then U1, exits 0" eval 'del U2 && del U1'
check "U1, U2 and V1 are gone" eval 'gone U1 && gone U2 && gone V1'
check "the trash is empty" no_trash

"$W" cleanup "$SESSION" >/dev/null
SESSION=""
check "nothing is mounted under the work dir" eval '! awk -v w="$WORK" "index(\$5, w \"/\") == 1 {f=1} END {exit !f}" /proc/self/mountinfo'

COMPLETED=1
say "Summary"
echo "$PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
