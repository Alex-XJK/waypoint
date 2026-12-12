#!/bin/bash
# Runtime test of `waypoint blame` on a busybox rootfs.
#
# Takes checkpoints A, B and C of main with changes to files under /data in
# between, and checkpoint S of a fork of B. Checks the JSON of plain blame and
# of `--lines` for each kind of change, on main's chain and on the fork's,
# then several paths and `--paths-from`, binary and large files (with the peak
# memory of `--lines`), argument errors, and refusal of a checkpoint that is
# not ready. Blame must leave the session directory and the mount table as
# they were.
#
# Requires root, criu, a static busybox, python3, and Go unless WAYPOINT_BIN and
# BASH_INIT_BIN are given. Sessions, registry and rootfs live in a private temp
# dir.
#
# Usage:  sudo ./scripts/test-blame.sh
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d /tmp/wpblame.XXXXXX)"
ROOTFS="$WORK/rootfs"
BIN="$WORK/bin"
OUT="$WORK/out"
SESSION=""
CURRENT_SECTION="startup"
COMPLETED=0
PASS=0; FAIL=0

# Peak resident memory allowed for `blame --lines` on a 1 GiB binary file.
MAX_RSS_KB="${MAX_RSS_KB:-262144}"

export WAYPOINT_SESSIONS_DIR="$WORK/s" WAYPOINT_SESSION_INFO_DIR="$WORK/i"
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
  rm -rf --one-file-system "$WORK"
}
trap cleanup EXIT

# wx <fork> <command>: runs command in the fork's shell.
wx() { "$W" exec "$SESSION" "$1" -- "$2"; }
# blame_to <name> <checkpoint> <args...>: runs blame, saves stdout to
# $OUT/<name>.json, and returns blame's exit status.
blame_to() {
  local name="$1" ckpt="$2"; shift 2
  "$W" blame "$SESSION" "$ckpt" "$@" >"$OUT/$name.json" 2>"$OUT/$name.err"
}
# field <name> <python expression on j>: prints a value from a saved result.
field() { python3 -c 'import json,sys; j=json.load(open(sys.argv[1])); print(eval(sys.argv[2]))' "$OUT/$1.json" "$2" 2>/dev/null; }
# is <name> <python expression on j> <expected>: compares a value of a saved result.
is() { [ "$(field "$1" "$2")" = "$3" ]; }
# records <name>: prints "checkpoint:change ..." of a plain blame.
records() { field "$1" '" ".join(r["checkpoint_id"] + ":" + r["change_type"] for r in j["blamed_checkpoints"])'; }
# versions <name>: prints "checkpoint:change ..." of a line-level blame.
versions() { field "$1" '" ".join(v["checkpoint_id"] + ":" + v["change_type"] for v in j["versions"])'; }
# lines <name>: prints "checkpoint:start:line|line ..." of a line-level blame.
lines() { field "$1" '" ".join(r["checkpoint_id"] + ":" + str(r["start"]) + ":" + "|".join(r["text"]) for r in j["lines"])'; }
# origins <name>: prints "checkpoint:count ..." of a line-level blame, sorted.
origins() { field "$1" '" ".join(k + ":" + str(v) for k, v in sorted(j["origins"].items()))'; }
# diff_has <name> <checkpoint> <line>: true when that checkpoint's record of a
# plain blame has the unified-diff line.
diff_has() {
  python3 - "$OUT/$1.json" "$2" "$3" <<'EOF' 2>/dev/null
import json, sys
for r in json.load(open(sys.argv[1]))["blamed_checkpoints"]:
    if r["checkpoint_id"] == sys.argv[2] and sys.argv[3] in r["line_by_line_diff"]:
        sys.exit(0)
sys.exit(1)
EOF
}
# peak_rss_kb <command...>: prints the command's peak resident memory in kB,
# or -1 if it fails.
peak_rss_kb() {
  python3 - "$@" <<'EOF'
import resource, subprocess, sys
rc = subprocess.run(sys.argv[1:], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode
print(resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss if rc == 0 else -1)
EOF
}
# below_limit <kB>: true for a peak memory that was measured and is under the limit.
below_limit() { [ "$1" -gt 0 ] && [ "$1" -lt "$MAX_RSS_KB" ]; }
fails() { ! "$@"; }
# host_state: the session directory's entries and the mounts under $WORK.
host_state() {
  ( cd "$WORK/s/$SESSION" && ls -A | sort )
  awk -v w="$WORK" 'index($5, w "/") == 1 {print $5}' /proc/self/mountinfo | sort
}

# ---------------------------------------------------------------------------
say "Environment checks"
# ---------------------------------------------------------------------------
[ "$(id -u)" -eq 0 ] || { echo "must run as root"; exit 1; }
for c in criu busybox python3; do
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
mkdir -p "$ROOTFS"/{bin,tmp,proc,sys,root,etc} "$OUT"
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
for a in sh cat true chmod dd ln mkdir rm touch; do ln -s busybox "$ROOTFS/bin/$a"; done

D="$ROOTFS/data"
mkdir -p "$D/sub"
printf 'a\nb\nc\n' >"$D/app.py"
echo c >"$D/chmod.txt"; echo d >"$D/del.txt"; echo k >"$D/keep.txt"; echo t >"$D/sub/touched"
ln -s app.py "$D/link"

# ---------------------------------------------------------------------------
say "1. checkpoints A, B, C of main and S of a fork of B"
# ---------------------------------------------------------------------------
OUTPUT="$("$W" init "$ROOTFS" --shell --quiet)"
SESSION="${OUTPUT%%,*}"
echo "session: $SESSION"
"$W" checkpoint "$SESSION" A >/dev/null
wx main 'cd /data && printf "a\nB\nc\nd\n" >app.py && chmod 600 chmod.txt && rm del.txt &&
    echo n >new.txt && touch sub/touched && printf "x\0y\n" >bin.dat &&
    dd if=/dev/null of=big.bin bs=1 count=0 seek=1073741824 2>/dev/null' >/dev/null
"$W" checkpoint "$SESSION" B >/dev/null
wx main 'cd /data && printf "x\na\nB\nc\nd\n" >app.py && echo d2 >del.txt && echo n2 >>new.txt &&
    rm big.bin && dd if=/dev/null of=big.bin bs=1 count=0 seek=1073741825 2>/dev/null' >/dev/null
"$W" checkpoint "$SESSION" C >/dev/null
"$W" fork "$SESSION" B --id side >/dev/null
wx side 'cd /data && printf "a\nB\nc\nd\nside\n" >app.py' >/dev/null
"$W" snapshot "$SESSION" side S >/dev/null
STATE_BEFORE="$(host_state)"

# ---------------------------------------------------------------------------
say "2. plain blame of one path"
# ---------------------------------------------------------------------------
check "blame C /data/app.py exits 0" blame_to app C /data/app.py
check "target_path is /data/app.py" is app 'j["target_path"]' /data/app.py
check "target_checkpoint_id is C" is app 'j["target_checkpoint_id"]' C
check "edited in B and C: two modified records" [ "$(records app)" = "B:modified C:modified" ]
check "B's record has the removed line" diff_has app B "-b"
check "B's record has the added line" diff_has app B "+B"
check "C's record has the added line" diff_has app C "+x"
check "a path without the leading slash is the same path" blame_to apprel C data/app.py
check "its target_path is /data/app.py" is apprel 'j["target_path"]' /data/app.py
check "blame C /data/chmod.txt exits 0" blame_to chmod C /data/chmod.txt
check "chmod only: metadata" [ "$(records chmod)" = "B:metadata" ]
check "blame C /data/sub/touched exits 0" blame_to touched C /data/sub/touched
check "touch only: metadata" [ "$(records touched)" = "B:metadata" ]
check "blame C /data/del.txt exits 0" blame_to del C /data/del.txt
check "deleted in B and written again in C" [ "$(records del)" = "B:deleted C:added" ]
check "blame C /data/new.txt exits 0" blame_to new C /data/new.txt
check "created in B and edited in C" [ "$(records new)" = "B:added C:modified" ]
check "blame C /data/keep.txt exits 0" blame_to keep C /data/keep.txt
check "never changed: no records" [ "$(records keep)" = "" ]
check "blame C /data/nope.txt exits 0" blame_to nope C /data/nope.txt
check "never existed: no records" [ "$(records nope)" = "" ]
check "blame A /data/app.py exits 0" blame_to appa A /data/app.py
check "an earlier checkpoint does not see later changes" [ "$(records appa)" = "" ]
check "blame S /data/app.py exits 0" blame_to apps S /data/app.py
check "the fork's chain has B and S, not C" [ "$(records apps)" = "B:modified S:modified" ]

# ---------------------------------------------------------------------------
say "3. blame --lines of one path"
# ---------------------------------------------------------------------------
check "blame C /data/app.py --lines exits 0" blame_to lapp C /data/app.py --lines
check "exists, a regular text file of 5 lines" \
  is lapp '(j["exists"], j["file_type"], j.get("binary", False), j["line_count"])' "(True, 'regular', False, 5)"
check "versions are those of plain blame" [ "$(versions lapp)" = "$(records app)" ]
check "each line has the checkpoint that introduced it" \
  [ "$(lines lapp)" = "C:1:x original:2:a B:3:B original:4:c B:5:d" ]
check "origins count the lines per checkpoint" [ "$(origins lapp)" = "B:2 C:1 original:2" ]
check "the flag may come before the path" blame_to lapp2 C --lines /data/app.py
check "the result is the same" cmp -s "$OUT/lapp.json" "$OUT/lapp2.json"
check "blame B /data/app.py --lines exits 0" blame_to lappb B /data/app.py --lines
check "an earlier checkpoint has its own version" [ "$(lines lappb)" = "original:1:a B:2:B original:3:c B:4:d" ]
check "blame A /data/app.py --lines exits 0" blame_to lappa A /data/app.py --lines
check "unchanged at A: all lines from the original rootfs" [ "$(lines lappa)" = "original:1:a|b|c" ]
check "blame S /data/app.py --lines exits 0" blame_to lapps S /data/app.py --lines
check "the fork's chain: lines from the original, B and S" \
  [ "$(lines lapps)" = "original:1:a B:2:B original:3:c B:4:d S:5:side" ]
check "blame C /data/chmod.txt --lines exits 0" blame_to lchmod C /data/chmod.txt --lines
check "chmod only: metadata, as in plain blame" [ "$(versions lchmod)" = "B:metadata" ]
check "chmod only: the line stays with the original rootfs" [ "$(lines lchmod)" = "original:1:c" ]
check "blame C /data/del.txt --lines exits 0" blame_to ldel C /data/del.txt --lines
check "deleted and written again: versions" [ "$(versions ldel)" = "B:deleted C:added" ]
check "deleted and written again: the line is C's" [ "$(lines ldel)" = "C:1:d2" ]
check "blame B /data/del.txt --lines exits 0" blame_to ldelb B /data/del.txt --lines
check "deleted at B: absent, no lines" is ldelb '(j["exists"], j["line_count"], j["lines"])' "(False, 0, [])"
check "blame C /data/new.txt --lines exits 0" blame_to lnew C /data/new.txt --lines
check "created in B, appended in C" [ "$(lines lnew)" = "B:1:n C:2:n2" ]
check "blame C /data/nope.txt --lines exits 0" blame_to lnope C /data/nope.txt --lines
check "never existed: absent, no versions" is lnope '(j["exists"], j["versions"])' "(False, [])"
check "blame C /data/link --lines exits 0" blame_to llink C /data/link --lines
check "a symlink has no lines" is llink '(j["exists"], j["file_type"], j["line_count"])' "(True, 'symlink', 0)"

# ---------------------------------------------------------------------------
say "4. several paths and --paths-from"
# ---------------------------------------------------------------------------
check "blame C with two paths exits 0" blame_to two C /data/app.py /data/new.txt
check "two paths: an array with one entry per path, in order" \
  is two '[e["target_path"] for e in j]' "['/data/app.py', '/data/new.txt']"
check "each entry is that path's blame" \
  is two '[len(e["blamed_checkpoints"]) for e in j]' "[2, 2]"
check "blame C with two paths and --lines exits 0" blame_to twol C /data/app.py /data/new.txt --lines
check "each entry is that path's line-level blame" is twol '[e["line_count"] for e in j]' "[5, 2]"
printf '/data/app.py\n\n/data/chmod.txt\n' >"$WORK/paths"
check "blame C --paths-from FILE exits 0" blame_to pfile C --paths-from "$WORK/paths"
check "--paths-from FILE: one entry per line, blank lines skipped" \
  is pfile '[e["target_path"] for e in j]' "['/data/app.py', '/data/chmod.txt']"
if "$W" blame "$SESSION" C --paths-from - --lines <"$WORK/paths" >"$OUT/pstdin.json" 2>"$OUT/pstdin.err"; then
  ok "blame C --paths-from - exits 0"
else
  bad "blame C --paths-from - exits 0"
fi
check "--paths-from -: paths from standard input" \
  is pstdin '[e["target_path"] for e in j]' "['/data/app.py', '/data/chmod.txt']"
check "a path argument and --paths-from together exit 0" blame_to pboth C /data/new.txt --paths-from "$WORK/paths"
check "arguments come before the paths of the file" \
  is pboth '[e["target_path"] for e in j]' "['/data/new.txt', '/data/app.py', '/data/chmod.txt']"
printf '/data/app.py\n' >"$WORK/onepath"
check "--paths-from with one path exits 0" blame_to pone C --paths-from "$WORK/onepath"
check "--paths-from with one path is still an array" is pone 'type(j).__name__, len(j)' "('list', 1)"
check "a bad path among several exits 0" blame_to mixed C /data/app.py / ../etc/passwd /data/new.txt
check "the bad paths have an error entry, the others their blame" \
  is mixed '["error" in e for e in j]' "[False, True, True, False]"
check "a bad path alone is an error" fails blame_to badone C /
check "a path above the root alone is an error" fails blame_to badup C ../etc/passwd

# ---------------------------------------------------------------------------
say "5. binary and large files"
# ---------------------------------------------------------------------------
check "blame C /data/bin.dat exits 0" blame_to bin C /data/bin.dat
check "a file with a NUL byte: binary, no diff lines" \
  is bin '[(r["change_type"], r.get("binary", False), r["line_by_line_diff"]) for r in j["blamed_checkpoints"]]' \
  "[('added', True, [])]"
check "blame C /data/bin.dat --lines exits 0" blame_to lbin C /data/bin.dat --lines
check "--lines: binary, no lines" is lbin '(j["exists"], j["binary"], j["line_count"], j["lines"])' "(True, True, 0, [])"
check "blame C /data/big.bin exits 0" blame_to big C /data/big.bin
check "a 1 GiB file in two versions: binary records" \
  is big '[(r["checkpoint_id"], r["change_type"], r.get("binary", False)) for r in j["blamed_checkpoints"]]' \
  "[('B', 'added', True), ('C', 'modified', True)]"
check "blame C /data/big.bin --lines exits 0" blame_to lbig C /data/big.bin --lines
check "--lines: binary, no lines" is lbig '(j["exists"], j["binary"], j["line_count"])' "(True, True, 0)"
RSS_PLAIN="$(peak_rss_kb "$W" blame "$SESSION" C /data/big.bin)"
RSS_LINES="$(peak_rss_kb "$W" blame "$SESSION" C /data/big.bin --lines)"
echo "   peak memory on the 1 GiB file: plain ${RSS_PLAIN} kB, --lines ${RSS_LINES} kB (limit ${MAX_RSS_KB} kB)"
check "plain blame does not read the 1 GiB file into memory" below_limit "$RSS_PLAIN"
check "--lines does not read the 1 GiB file into memory" below_limit "$RSS_LINES"

# ---------------------------------------------------------------------------
say "6. arguments and checkpoint status"
# ---------------------------------------------------------------------------
check "no path is rejected" fails blame_to nopath C
check "--lines without a path is rejected" fails blame_to nopathl C --lines
check "unknown flag is rejected" fails blame_to badflag C /data/app.py --line
check "--paths-from without a value is rejected" fails blame_to novalue C /data/app.py --paths-from
check "--paths-from given twice is rejected" fails blame_to twice C --paths-from "$WORK/paths" --paths-from "$WORK/paths"
check "a missing paths file is rejected" fails blame_to nofile C --paths-from "$WORK/no-such-file"
check "an unknown checkpoint is refused" fails blame_to unknown NOPE /data/app.py
check "an unknown checkpoint is refused for several paths" fails blame_to unknown2 NOPE /data/app.py /data/new.txt
check "an unknown checkpoint is refused with --lines" fails blame_to unknownl NOPE /data/app.py --lines
check "blame leaves the session directory and the mounts as they were" [ "$(host_state)" = "$STATE_BEFORE" ]
"$W" checkpoint "$SESSION" F >/dev/null
python3 - "$WORK/s/$SESSION/metadata/F.json" <<'EOF'
import json, sys
path = sys.argv[1]
meta = json.load(open(path))
meta["status"] = "failed"
json.dump(meta, open(path, "w"), indent=2)
EOF
check "a failed checkpoint is refused" fails blame_to failed F /data/app.py
check "a failed checkpoint is refused with --lines" fails blame_to failedl F /data/app.py --lines

"$W" cleanup "$SESSION" >/dev/null
SESSION=""

COMPLETED=1
say "Summary"
echo "$PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
