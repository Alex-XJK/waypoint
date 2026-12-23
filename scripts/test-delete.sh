#!/bin/bash
# Runtime test of `waypoint delete` on a busybox rootfs.
#
# Builds a small checkpoint tree and checks that delete removes a checkpoint
# nothing uses (its directory, metadata and stored diffs) and frees its ID, and
# that it marks one a checkpoint or a fork still uses. A marked checkpoint is
# refused by fork, diff and blame, and goes with its last user, whether that
# ends by delete, destroy or suspend. Section 4 runs a fork or a destroy and a
# delete of the same checkpoint at once; section 5 deletes checkpoints whose
# images are still on tmpfs and parks the same ID again; section 6 restores a
# chain through a marked checkpoint.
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
marked() { kept "$1" && "$W" list "$SESSION" | grep -qE "^  $1 parent=.* status=deleted "; }
refused() { ! "$@" >"$WORK/refused.out" 2>&1 && grep -qF "is deleted" "$WORK/refused.out"; }
no_markers() { [ -z "$(ls -A "$(base)/deleted" 2>/dev/null)" ]; }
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
say "1. argument errors: A <- B, main runs on B"
# ---------------------------------------------------------------------------
OUTPUT="$("$W" init "$ROOTFS" --shell --quiet)"
SESSION="${OUTPUT%%,*}"
echo "session: $SESSION"
wx main 'echo a >/data/a' >/dev/null
"$W" checkpoint "$SESSION" A >/dev/null
wx main 'echo b >/data/b' >/dev/null
"$W" checkpoint "$SESSION" B >/dev/null

check "delete of a missing checkpoint fails" fails del nope
check "the error says not found" said "checkpoint nope not found"
check "delete with no checkpoint prints usage" eval '[ "$("$W" delete "$SESSION" 2>&1 || true)" = "Usage: delete <session> <checkpoint-id>" ]'
check "delete with no checkpoint exits 1" fails eval '"$W" delete "$SESSION" >/dev/null'
check "delete with an extra argument exits 1" fails eval '"$W" delete "$SESSION" A B >/dev/null'
check "A and B are kept" eval 'kept A && kept B && ! marked A && ! marked B'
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
say "3. a checkpoint in use is marked and goes with its last user"
# ---------------------------------------------------------------------------
"$W" fork "$SESSION" A --id f4 >/dev/null
wx f4 'echo c >/data/c' >/dev/null
"$W" snapshot "$SESSION" f4 C >/dev/null
"$W" diff "$SESSION" B C >/dev/null
check "delete C exits 0 while f4 runs on it" del C
check "delete C says it is marked" said "Checkpoint 'C' marked as deleted"
check "delete C names f4" said "in use by forks f4"
check "C stays, listed with status=deleted" marked C
check "list --json shows C as deleted" eval '"$W" list "$SESSION" --json | tr -d " \n" | grep -q "\"id\":\"C\"[^{}]*\"status\":\"deleted\""'
check "fork from C is refused" refused "$W" fork "$SESSION" C --id f9
check "no record is left for that fork" [ ! -e "$(base)/forks/f9" ]
check "diff B C is refused, although its result is stored" refused "$W" diff "$SESSION" B C
check "blame at C is refused" refused "$W" blame "$SESSION" C /data/c
check "C cannot be taken as a new ID yet" fails eval '"$W" snapshot "$SESSION" f4 C >/dev/null'
check "f4 still runs" eval '[ "$(wx f4 "cat /data/c")" = c ]'

wx f4 'echo d >/data/d' >/dev/null
check "f4 can be snapshotted on top of C" "$W" snapshot "$SESSION" f4 D
check "delete D exits 0 while f4 runs on it" del D
"$W" snapshot "$SESSION" f4 E --park >/dev/null
check "C and D stay after f4 is parked as E" eval 'marked C && marked D'
check "blame at E still names C" eval '"$W" blame "$SESSION" E /data/c | grep -q "\"C\""'
"$W" fork "$SESSION" E --id f5 >/dev/null
check "a fork of E sees the files of C and D" eval '[ "$(wx f5 "cat /data/c /data/d")" = "$(printf "c\nd")" ]'
check "delete E is marked: f5 runs on it" del E
check "delete E names f5 only" said "in use by forks f5"
"$W" destroy "$SESSION" f5 >/dev/null
check "destroy f5 removes E, D and C" eval 'gone E && gone D && gone C'
check "delete P exits 0" del P
check "no marker and no trash is left" eval 'no_markers && no_trash'
check "A and B are kept" eval 'kept A && kept B'

# The same through the last child's delete.
"$W" fork "$SESSION" A --id f6 >/dev/null
"$W" snapshot "$SESSION" f6 G1 >/dev/null
"$W" snapshot "$SESSION" f6 G2 >/dev/null
"$W" snapshot "$SESSION" f6 G3 --park >/dev/null
check "delete G1 and G2 mark them" eval 'del G1 && said "in use by checkpoints G2, G3" && del G2 && said "in use by checkpoints G3" && marked G1 && marked G2'
check "delete G3 removes all three" eval 'del G3 && said "Checkpoint '"'G3'"' deleted" && gone G1 && gone G2 && gone G3'

# A diff that is still running: comparing two sparse files takes a while.
"$W" fork "$SESSION" A --id f7 >/dev/null
wx f7 'busybox truncate -s 8G /data/big' >/dev/null
"$W" snapshot "$SESSION" f7 D1 >/dev/null
wx f7 'busybox rm /data/big; busybox truncate -s 8G /data/big' >/dev/null
"$W" snapshot "$SESSION" f7 D2 --park >/dev/null
"$W" diff "$SESSION" D1 D2 >"$WORK/diff.out" 2>"$WORK/diff.err" & XP=$!
for _ in $(seq 200); do
  compgen -G "$(base)/diffs/D1-D2-*/temp-*/right_mount/data" >/dev/null && break
  sleep 0.01
done
check "delete D1 marks it: D2 uses it" eval 'del D1 && said "in use by checkpoints D2"'
check "delete D2 is marked while diff D1 D2 runs" eval 'del D2 && said "in use by a running diff"'
check "the diff is still running, and D1 and D2 stay" eval 'kill -0 $XP && marked D1 && marked D2'
check "the diff succeeds" wait "$XP"
check "its result is complete" eval 'tr -d " \n" <"$WORK/diff.out" | grep -q "\"from\":\"D1\",\"to\":\"D2\".*}$" && [ ! -s "$WORK/diff.err" ]'
check "the end of the diff removes D1 and D2" eval 'gone D1 && gone D2'

# What a removal that was killed leaves in trash/ goes with any later call.
mkdir -p "$(base)/trash/left/X/checkpoint/upper"
"$W" fork "$SESSION" A --id f8 >/dev/null
"$W" destroy "$SESSION" f8 >/dev/null
check "destroy clears old trash" no_trash

# ---------------------------------------------------------------------------
say "4. fork and delete of the same checkpoint at once"
# ---------------------------------------------------------------------------
RACES=8; WRONG=0
for i in $(seq 1 "$RACES"); do
  "$W" fork "$SESSION" A --id "r$i" >/dev/null
  "$W" snapshot "$SESSION" "r$i" "R$i" --park >/dev/null
  "$W" fork "$SESSION" "R$i" --id "g$i" >"$WORK/fork$i.out" 2>&1 & FP=$!
  "$W" delete "$SESSION" "R$i" >"$WORK/del$i.out" 2>&1 & DP=$!
  frc=0; drc=0
  wait "$FP" || frc=$?
  wait "$DP" || drc=$?
  [ "$drc" -eq 0 ] || WRONG=$((WRONG+1))
  if [ "$frc" -eq 0 ]; then
    marked "R$i" && wx "g$i" true || WRONG=$((WRONG+1))
    "$W" destroy "$SESSION" "g$i" >/dev/null
  fi
  gone "R$i" && [ ! -e "$(base)/forks/g$i" ] || WRONG=$((WRONG+1))
  printf '   race %d: fork %s, delete %s %s\n' "$i" "$frc" "$drc" "$(head -1 "$WORK/fork$i.out" | cut -c1-80)"
done
check "delete succeeds, and a fork that won keeps the checkpoint until destroy" [ "$WRONG" -eq 0 ]

WRONG=0
for i in $(seq 1 "$RACES"); do
  "$W" fork "$SESSION" A --id "h$i" >/dev/null
  "$W" snapshot "$SESSION" "h$i" "H$i" >/dev/null
  # Odd rounds give the destroy a head start, even rounds the delete.
  if (( i % 2 )); then XWAIT=0; DWAIT="0.0$i"; else XWAIT="0.00$i"; DWAIT=0; fi
  { sleep "$XWAIT"; "$W" destroy "$SESSION" "h$i"; } >/dev/null 2>"$WORK/destroy$i.err" & XP=$!
  { sleep "$DWAIT"; "$W" delete "$SESSION" "H$i"; } >"$WORK/del$i.out" 2>&1 & DP=$!
  xrc=0; drc=0
  wait "$XP" || xrc=$?
  wait "$DP" || drc=$?
  [ "$xrc" -eq 0 ] && [ "$drc" -eq 0 ] && [ ! -s "$WORK/destroy$i.err" ] || WRONG=$((WRONG+1))
  gone "H$i" && [ ! -e "$(base)/forks/h$i" ] || WRONG=$((WRONG+1))
  printf '   race %d: destroy %s, delete %s: %s\n' "$i" "$xrc" "$drc" "$(head -1 "$WORK/del$i.out" | cut -c1-60)"
done
check "destroy and delete at once: both succeed and the checkpoint goes" [ "$WRONG" -eq 0 ]
check "no marker and no trash is left" eval 'no_markers && no_trash'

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

# Marked while its flush may still be running, removed by destroy.
"$W" fork "$SESSION" A --id t6 >/dev/null
WAYPOINT_TMPFS_IMAGES=1 "$W" snapshot "$SESSION" t6 T4 >/dev/null
check "delete T4 marks it" eval 'del T4 && marked T4'
"$W" destroy "$SESSION" t6 >/dev/null
check "destroy removes T4" gone T4
check "T4's tmpfs images are gone" [ ! -e "$SHM/$SESSION/T4" ]
check "the trash is empty" no_trash

# ---------------------------------------------------------------------------
say "6. a chain through a marked checkpoint"
# ---------------------------------------------------------------------------
"$W" fork "$SESSION" A --id u1 >/dev/null
wx u1 'X=one; echo one >/data/u' >/dev/null
"$W" snapshot "$SESSION" u1 U1 >/dev/null
wx u1 'Y=two; echo two >/data/u' >/dev/null
"$W" snapshot "$SESSION" u1 U2 --park >/dev/null
"$W" fork "$SESSION" A --id v1 >/dev/null
"$W" snapshot "$SESSION" v1 V1 --park >/dev/null
check "delete V1 removes it" eval 'del V1 && gone V1'
check "delete U1 marks it" eval 'del U1 && said "in use by checkpoints U2" && marked U1'
"$W" fork "$SESSION" U2 --id u3 >/dev/null
check "a fork of U2 has U2's files and shell" eval '[ "$(wx u3 "cat /data/u; echo \$X \$Y")" = "$(printf "two\none two")" ]'
"$W" snapshot "$SESSION" u3 U3 --park >/dev/null
check "delete U2 marks it" eval 'del U2 && marked U2'
"$W" fork "$SESSION" U3 --id u4 >/dev/null
check "a fork of U3 has the same" eval '[ "$(wx u4 "cat /data/u; echo \$X \$Y")" = "$(printf "two\none two")" ]'
"$W" destroy "$SESSION" u4 >/dev/null
check "U1 and U2 stay for U3" eval 'marked U1 && marked U2'
check "delete U3 removes the chain" eval 'del U3 && gone U1 && gone U2 && gone U3'
check "the trash is empty" no_trash

# ---------------------------------------------------------------------------
say "7. suspend removes what only live forks used"
# ---------------------------------------------------------------------------
"$W" fork "$SESSION" A --id s1 >/dev/null
"$W" snapshot "$SESSION" s1 S1 >/dev/null
"$W" fork "$SESSION" A --id s2 >/dev/null
"$W" snapshot "$SESSION" s2 S2 --park >/dev/null
check "delete S1, B and A mark them" eval 'del S1 && del B && said "in use by forks main" && del A && marked S1 && marked B && marked A'
check "main still runs" eval '[ "$(wx main "cat /data/a /data/b")" = "$(printf "a\nb")" ]'
"$W" suspend "$SESSION" >/dev/null
check "suspend removes S1 and B" eval 'gone S1 && gone B'
check "A stays for S2" eval 'marked A && kept S2'
"$W" fork "$SESSION" S2 --id s3 >/dev/null
check "S2 can still be forked" eval '[ "$(wx s3 "cat /data/a")" = a ]'
"$W" destroy "$SESSION" s3 >/dev/null
check "delete S2 removes A too" eval 'del S2 && gone S2 && gone A'
check "no marker and no trash is left" eval 'no_markers && no_trash'

"$W" cleanup "$SESSION" >/dev/null
SESSION=""
check "nothing is mounted under the work dir" eval '! awk -v w="$WORK" "index(\$5, w \"/\") == 1 {f=1} END {exit !f}" /proc/self/mountinfo'

COMPLETED=1
say "Summary"
echo "$PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
