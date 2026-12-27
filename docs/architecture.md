# Waypoint Architecture

Waypoint materializes many live, isolated, observation-equivalent copies of a
terminal execution session from a single checkpoint — "fork a running shell,
with its cwd, variables, background jobs, and local servers intact." It composes
three Linux facilities:

- **OverlayFS** for copy-on-write filesystem layering (shared read-only lower
  layers + a private writable upper per fork).
- **CRIU** for checkpoint/restore of a process tree's memory and kernel state.
- **A persistent PTY-backed shell** (`bash_init`) that is the thing being
  checkpointed, so hidden process state survives.

## The mental model

```
Session  = a checkpoint store + a live fork registry   (one workspace)
Checkpoint = an immutable node in a DAG                 (frozen state)
Fork     = a live, mutable instance of one checkpoint   (a running shell)

  checkpoint --fork--> live fork --snapshot--> new checkpoint --fork--> ...
```

- **Checkpoint**: sealed OverlayFS upper layer + CRIU memory image. Immutable.
  Nodes form a DAG via `ParentID`; `LayerIDs` is the resolved layer chain.
- **Fork**: its own upper/work dirs, its own PID+mount+IPC+UTS namespaces, its
  own restored shell + control socket. Many can run at once from one checkpoint.
  The network namespace is the host's by default, so forks share a port space
  with each other and the host; in `private` network mode each fork has its own
  (see [Networking](#networking)).
- **`main`** is just the first fork, created by `init --shell`.
- **snapshot** seals a live fork into a new checkpoint and rebases the fork
  onto it — this is what makes recursive forking ordinary. The CLI's
  `checkpoint <session> <id>` is shorthand for snapshotting `main`;
  `fork --n K` materializes K forks off one checkpoint in one command.

## Component map

```
                          waypoint CLI  (cmd/waypoint/main.go)
                          parses argv, one Manager per command
                                     |
                                     v
        +----------------------------------------------------------+
        |                    Manager  (pkg/waypoint)               |
        |   session paths, checkpoint store, fork registry, locks  |
        +----------------------------------------------------------+
          |            |              |            |            |
          v            v              v            v            v
     Materializer  Filesystem     Memory       Fork/       Locks +
     (CRIU C/R)    (OverlayFS)    (CRIU dump)  Metadata     Session
          |            |              |         records      registry
          |            |              |
          |   builds the overlay a fork's shell sees
          |
          | restore helper re-enters as a namespaced child
          v
   __waypoint_restore_fork_child  ---->  criu restore
                                              |
                                              v
                              bash_init  (cmd/bash-init/main.go)
                              PID 1 of the fork's namespaces
                                  |
                                  +-- /bin/bash on a PTY  (the shell)
                                  +-- Unix socket  (command RPC, protocol v2)
                                  +-- /.waypoint/exec.done FIFO (completion)
```

Two binaries, one library:

| Binary | Role |
|---|---|
| `cmd/waypoint` | The CLI. Thin argv dispatch over the `waypoint` package. Also hosts the hidden re-exec entry points: `__waypoint_restore_fork_child` (namespaced restore helper) and `__waypoint_flush_images` (background tmpfs-image flusher). |
| `cmd/bash-init` | The in-container shell supervisor. Staged inside each session's overlay, checkpointed and restored as part of every fork. See `docs/exec-protocol.md`. |
| `pkg/waypoint` | Everything else: session/checkpoint/fork lifecycle, CRIU and OverlayFS plumbing, locking, and the `diff` and `blame` of stored checkpoints. |

## File-by-file (`pkg/waypoint`)

- `manager.go` — the `Manager` handle and everything session-level:
  `NewManagerWithSession` (mint a session), `LoadManager` (rehydrate one by ID),
  the global session registry under `/tmp/waypoint-sessions-info/`
  (`LoadSessionInfo`, `ListSessions`), the on-disk layout (path helpers),
  `flock`-based `withSessionLock` / `withForkLock` (cross-process, because each
  CLI invocation is a separate process), `atomicWriteFile`, and
  `ListSession` / `SessionListing` (the stable `list --json` shape).
- `config.go` — configuration loading (`loadConfig`: env/file overrides, each
  tracked back to its source) and `LoadConfigInfo` / `ConfigInfo` for the
  `info` command. Knobs: sessions dir, bash_init path,
  `preserve_session_on_cleanup`, `tmpfs_images` + `tmpfs_images_dir` (see
  `imagestore.go`), `incremental_dumps` (parent-chained CRIU images; off
  while `tmpfs_images` is on) with `full_dump_ratio` and `max_chain_sets`
  (see `chain.go`), `phase_stats` (see `criustats.go`),
  `waypoint_log_level` (criu's `-v` for every dump and restore, default 2; the
  restore helper child resolves it again with `loadConfig`), and `criu_bin`
  (the criu of every dump, restore and check: a command name or an absolute
  path, default `criu`).
- `checkpoint.go` — immutable checkpoints: `Metadata` (checkpoint record:
  `ParentID`, `LayerIDs`, `PID`, `Status`, and with `incremental_dumps` the
  `Chain` record) and its JSON persistence, plus the
  `Materializer` interface + `CRIUMaterializer`:
  - `Materialize` — checkpoint -> new live fork (allocate record under the
    session lock, then restore under the fork lock). The checkpoint's metadata
    is read again under the session lock, so a concurrent `delete` either sees
    the new fork record or the fork fails with "not found".
  - `snapshotFork` — dump the fork, seal its upper into a checkpoint, rebase the
    fork onto the new checkpoint. With park (`snapshot --park` / `ParkFork`),
    skip the re-restore and release the fork instead: the node survives only as
    the checkpoint (cheapest persist; revive later with `fork`). `main` cannot
    be parked.
- `fork.go` — live forks: the `Fork` record (paths, socket, PID, status) and
  its persistence; `newForkRecord` (a fresh fork off a checkpoint),
  `saveMainFork` (record `main` after `init --shell`), `DestroyFork`; and the
  client half of the exec protocol (`ExecuteForkCommand` -> `execCommand`: dial
  the fork's socket, send a length-prefixed command, parse the
  `WP2 <status> <code>` response with v1 fallback). Server half lives in
  `cmd/bash-init`.
- `delete.go` — `DeleteCheckpoint`: remove a checkpoint that no other
  checkpoint's metadata and no fork record lists in `LayerIDs`, else return a
  `CheckpointReferencedError` naming them. It takes the checkpoint's flush lock
  (waiting for a running image flush), then the session lock. Under both it
  checks the references and that no diff with the checkpoint as one end is
  running, then removes the leftover workspaces of those diffs, renames the
  checkpoint directory (under the images lock), the pairs' `diffs/`
  directories and whatever earlier deletes left in `trash/` into a new
  directory under `trash/`, removes the tmpfs images, and removes the metadata
  last; the trash is deleted after the locks are released. A checkpoint still
  `creating` is refused while the fork that snapshots it is locked; once that
  lock is free the snapshot has ended and the checkpoint can be deleted.
- `criu.go` — every criu(8) interaction: `createMemoryCheckpoint` (the
  `criu dump` command, including the `--external mnt[...]:waypoint-work` mapping
  so CRIU treats the overlay as externally managed); and the restore side —
  `runRestoreHelper` / `RunForkRestoreChildFromArgs` / `restoreForkChild`
  re-exec into fresh mount/IPC namespaces, mount this fork's overlay at
  the canonical path, and `criu restore` the image. With `incremental_dumps`,
  the restore adds `--track-mem --next-images-dir` so that the fork's next dump
  can be incremental, and that dump names the set as `--prev-images-dir` (see
  `chain.go`). A fork with its own network namespace is dumped with that
  namespace marked external and restored into it with `--inherit-fd`. Waypoint
  requires the `waypoint` branch of our CRIU fork (README, Install CRIU); host
  compatibility (criu present, recent enough, kernel features, the ARM64 PAC /
  CRIU-4.0 rule) is validated out of band by `./setup check`, and nothing at
  runtime detects another build.
- `netns.go` — `private` network mode: `newForkNetwork` (create a fork's
  network namespace, pinned under `/run/waypoint`, and start its pasta),
  `releaseNetwork` / `sweepSessionNetwork` (teardown), `startInNetNS` (start
  `main`'s `bash_init` inside its namespace), `externalNetNSArg` (the dump's
  `--external net[...]`), and the guest `resolv.conf`.
- `overlay.go` — the CoW layer: `InitEnvironment` (first overlay mount for
  `main`), the single `mountOverlay` used both on the host and inside a
  restore child's namespace, runtime pseudo-fs mounts (`/proc`, `/sys`), and
  `overlayLowerDirs` (turn a `LayerIDs` chain into ordered overlay lowerdirs:
  newest checkpoint first, original rootfs last).
- `imagestore.go` — the `tmpfs_images` fast path: `prepareCheckpointImagesDir`
  makes `checkpoints/<ckpt>/criu` a symlink into a tmpfs dir the dump writes
  to; `spawnImageFlusher` / `RunImageFlushFromArgs` / `FlushCheckpointImages`
  copy the images to `checkpoints/<ckpt>/criu.disk` in the background and
  atomically repoint the symlink; an images `flock` keeps restores and the
  flusher from racing, and a flush `flock` (`locks/flush-<ckpt>.lock`), held
  for the whole flush, serializes flushes of one checkpoint and keeps
  `delete` out of them. With the flag off, `criu` is a plain directory.
- `chain.go` — the full-or-incremental decision (`incremental_dumps` only).
  Every checkpoint carries a `ChainInfo`: its place in its memory-image chain
  (`Sets` image sets back to the chain's `Root`), what its dump cost (from
  `stats-dump`), and the `DumpDecision` that produced it; with `phase_stats` on,
  the `phases` line of a checkpoint or snapshot prints them. Before dumping a fork
  whose restore left a parent image set, `chainStateFrom` walks the base
  checkpoint's chain back to its full dump and computes two times. The rent
  (`chainRent`) is the restore time the chain has added: every restore of the
  chain's checkpoints, by any fork, from the `restore-stats.jsonl` that
  `recordRestore` appends on each restore, above the mean of the first restored
  level's, with the host's restore time per page for the difference in pages.
  The price is the extra time of a full dump now: the host's dump time per page
  written times the pages only a full dump would write (resident minus dirty),
  which `softDirtyPages` (`pagemap.go`) counts in the fork's process tree;
  without the scan they are the pages of the base checkpoint's dump.
  `decideFullDump` calls for a full dump once the rent reaches `full_dump_ratio`
  times the price; `max_chain_sets` caps the chain, and a base without a chain
  record gets a full dump. The host's times per page are least-squares slopes
  (`costLine`) of dump time over pages written and of restore time over pages
  restored, kept in `.chain-costs.json` of the sessions dir and updated by
  `recordChainCosts` after every snapshot. Until the host has a dump slope that
  covers the pages to price, a chain whose full dump is the session's first one
  is priced from that dump's time per page, which is lower, so the first chain
  is cut early; until it has a restore slope, a restore that is slower because
  its tree has more pages counts as rent in full. An incremental dump's own
  time also grows with the chain and is not part of the rent, so under uniform
  writes a chain is cut a little after its best length.
- `pagemap.go` — the page counts behind the price. `softDirtyPages` runs the
  `PAGEMAP_SCAN` ioctl (Linux 6.7) over every process of a fork's tree and
  counts the pages a full dump would write (resident: present or swapped,
  neither file pages nor the zero page) and those of them an incremental dump
  would (soft-dirty: written since the tree's last restore or dump). It runs
  before every snapshot of a restored fork, and its time (`scan_ms` in the
  decision) grows with the tree's resident pages.
- `criustats.go` — the `phase_stats` instrumentation: `RestoreBreakdown` /
  `SnapshotBreakdown` (persisted in fork.json / checkpoint metadata, printed
  as flat `key_ms=` tokens) and a minimal protobuf-varint parser for CRIU's
  `stats-dump` / `stats-restore` images.
- `cleanup.go` — `Suspend` (end all live forks and sweep processes/mounts
  while keeping the checkpoint DAG on disk and the session registered;
  pending tmpfs images are flushed to durable disk first, as they are for
  preserve-mode cleanup) plus the three `Cleanup*` variants (graceful,
  forced, interactive) and their machinery: identity-checked kills (pidfd + `/proc` start time, so
  a recycled PID is never signaled; straight SIGKILL — namespace inits
  discard SIGTERM, and killing the init tears down the whole tree),
  `/proc`-walk straggler discovery, and mountinfo-driven unmounting. No
  external binaries.
- `build.go` — `StartShell` (stage `bash_init` into the overlay and launch it
  namespaced), `StageEnvironment` (snapshot a source dir into the session's
  `original/` lowerdir via `cp --reflink=auto`), `BuildEnvironment` /
  `BuildFromDockerfile` (buildah-based rootfs build), and
  `PrepareNetworkDeps` (seed name-resolution files, applied by
  `InitEnvironment` through the merged view). The sandbox `/dev` is built
  entirely at session start by `bash_init`'s `mountDeviceRuntime` — see the
  `init --shell` walkthrough.
- `diff.go` — `diff`, the comparison of two checkpoints without restoring
  either (`PrintDiff`). The filesystem part mounts each checkpoint's layer
  chain read-only in a workspace under `diffs/` (`setupDiffFS`), takes as
  candidates the entries of the layers the two chains do not share
  (`getAllCandidates`), walks only the directories that hold candidates, and
  compares the candidates on a worker pool. Paths are opened through `os.Root`
  handles on the two mounts, so a symlink cannot lead a comparison out of a
  view. The process part (`getProcDiff`) reads `pstree.img` and the
  `core-<pid>.img` files of both checkpoints with go-criu's `crit`, under the
  shared images lock, and matches processes by pid; it runs concurrently with
  the filesystem part. The result is stored next to the workspace and printed
  as is by a later identical call. `claimDiffWorkspace`, under the session
  lock, hands out the stored result, a new flocked workspace, or the workspace
  of a running diff to wait for, and removes a workspace that an interrupted
  run left behind.
- `diffshell.go` — the `shell` part of a diff: the session shell's working
  directory and umask (`fs-<pid>.img`, `files.img`) and its terminal's
  foreground job and settings (`tty-info.img`). It reads what the kernel knows
  about the shell, not what lives in bash's memory.
- `blame.go` — `blame`, the origin of each line of a path at a checkpoint.
  `LoadBlameChain` resolves the checkpoint's rootfs and layer chain once.
  `Blame` follows the path through each layer's `upper/` directly, with no
  mount (`lookupLayer` / `advance`, which handle whiteouts and opaque
  directories), to collect the versions of the path, then traces the lines of
  the target version backward with `matchLines` and stops once every line has
  an origin, so older versions that no surviving line comes from are not read.
  A version with a NUL byte in its first 8000 bytes or larger than 512 MiB is
  binary and is not read into memory; a text version is read whole. A layer
  whose `upper/` is gone, because its checkpoint was deleted during the walk,
  is an error. `BlameBatch` blames several paths in parallel and emits each result once it
  and the ones before it are ready. `blameDiffBudgetBytes` bounds the text that
  the walks of one command hold at once, and a file too large for the bound is
  blamed alone.
- `linematch.go` — `matchLines`, the line matching between two versions for
  `blame`: an exact longest common subsequence (Myers' algorithm with
  linear-space bisection) that keeps non-blank lines first. Past a work budget
  the match comes from a bounded diff and the result is marked `approximate`.

## On-disk layout

```
/tmp/waypoint-sessions/<session>/
  work/                     canonical merged mountpoint (mounted per-fork,
                              differently, in each fork's mount namespace)
  temp/
    shell_<session>.log     host-side shell startup log
  metadata/<ckpt>.json      checkpoint DAG nodes
  checkpoints/<ckpt>/
    upper/                  sealed, immutable filesystem delta
    criu/                   CRIU memory image (+ dump.log); with tmpfs_images
                              a symlink (tmpfs first, criu.disk/ once flushed)
    next/<fork>-<rand>/     incremental_dumps only: the page-less image set a
                              restore from this checkpoint wrote; the fork's
                              next dump is taken against it, and Waypoint's
                              CRIU links that dump's parent past it to this
                              checkpoint's criu/. Removed with the session,
                              not by destroy
    restore-stats.jsonl     incremental_dumps only: one line per restore from
                              this checkpoint (criu restore time, pages)
  diffs/<pair>/             one directory per ordered pair of checkpoints
                              compared with diff, named by the start of the
                              two IDs and a hash of both
    result-v<N>-<hash>.json   the stored result for one --dir
    temp-<hash>/              the workspace of a running diff: left_mount/
                              and right_mount/, removed when it ends
  forks/<fork>/
    fork.json               live fork record
    upper/                  this fork's private CoW layer; contains the socket
                              inode below tmp/waypoint-sessions/<session>/temp/
    work/                   OverlayFS scratch space
    temp/                   currently unused
    restore.log restore.pid
    pasta.log               pasta's startup output (private network mode)
  trash/<ckpt>-<rand>/      a deleted checkpoint's directory and stored diffs,
                              removed by delete once it releases the session
                              lock
  locks/
    session.lock            session-wide flock
    fork-<fork>.lock        stable per-fork flock
    flush-<ckpt>.lock       held by an image flush and by delete

/tmp/waypoint-sessions/.chain-costs.json     incremental_dumps only: the host's
                                             dump and restore times per page,
                                             from every session in the sessions
                                             dir (chain.go)
/tmp/waypoint-sessions-info/<session>.json   global registry (find a session)
/dev/shm/waypoint/<session>/<ckpt>/          tmpfs images (tmpfs_images only)
/run/waypoint/<session>/<fork>/netns         network namespace pin, and
/run/waypoint/<session>/<fork>/pasta.pid       pasta's PID (private network mode)
```

`/tmp/waypoint-sessions/<session>/temp/shell_<session>.sock` is the canonical
socket path inside every fork namespace; it is not a host-side entry in the
session's top-level `temp/`. The inode lives at
`forks/<fork>/upper/tmp/waypoint-sessions/<session>/temp/shell_<session>.sock`,
and the host connects through `/proc/<pid>/root/<canonical-socket-path>`.

Overlay lowerdir order for a fork on checkpoint chain `[A,B,C]`:

```
lowerdir = C/upper : B/upper : A/upper : <original rootfs>   (highest prio left)
upperdir = forks/<fork>/upper      (private, writable)
```

## How the tree evolves

The layout above is a steady-state snapshot. What makes the design legible is
how few filesystem operations ever mutate it: every command is some
combination of *make empty dirs*, *mount an overlay*, *criu dump/restore*, and
exactly one `rename(2)`. Below, one session (`S`) walks through the whole
lifecycle. `(empty)` marks a directory that exists but has no entries; `◄` marks
what changed in that step.

### Step 1 — `init <rootfs> --shell`: one fork, zero checkpoints

```
/tmp/waypoint-sessions/S/
├── work/                        ◄ overlay MOUNTED here (host mount, main only)
│                                    lowerdir = <rootfs>
│                                    upperdir = forks/main/upper
│                                    workdir  = forks/main/work
├── temp/
│   └── shell_S.log              ◄ host-side shell startup log
├── metadata/                    (empty — no checkpoints yet)
├── checkpoints/                 (empty)
├── forks/
│   └── main/
│       ├── fork.json            ◄ PID + socket of the running shell
│       ├── upper/               ◄ every write the shell makes lands here
│       │   └── tmp/waypoint-sessions/S/temp/shell_S.sock
│       │                            ◄ main's socket backing inode
│       ├── work/                  (overlayfs scratch space)
│       └── temp/                  (empty; currently unused)
└── locks/                        (empty; lock files are created lazily)

/tmp/waypoint-sessions-info/S.json   ◄ global registry entry
```

`main` is an ordinary fork that happens to have no base checkpoint: its
`LayerIDs` is empty, so its overlay is just `rootfs + main/upper`. The shell
runs *inside* the mounted `work/` tree (pivot_root), so `work/` is both the
mountpoint and the root the checkpointed process believes is `/`.

### Step 2 — `snapshot S main A`: seal main's delta, rebase main onto it

The core move is a single atomic rename — the fork's upper dir *becomes* the
checkpoint's layer. Nothing is copied.

```
1. criu dump main's tree     ─────►  checkpoints/A/criu/   (memory image)
2. unmount work/                     (main's host mount only)
3. rename forks/main/upper   ─────►  checkpoints/A/upper   ◄ THE seal (rename(2))
4. recreate forks/main/{upper,work,temp} empty
5. criu restore main from A          (in fresh namespaces; work/ now mounts
                                      lowerdir = A/upper : <rootfs>)
```

```
/tmp/waypoint-sessions/S/
├── work/                        (mounted per-fork in namespaces from here on)
├── metadata/
│   └── A.json                   ◄ {ParentID:"", LayerIDs:["A"], PID, Status:ready}
├── checkpoints/
│   └── A/
│       ├── upper/               ◄ was forks/main/upper — now sealed, immutable
│       └── criu/                ◄ CRIU image + dump.log
└── forks/
    └── main/
        ├── fork.json            ◄ rebased: BaseCheckpointID=A, LayerIDs=[A]
        ├── upper/               ◄ fresh writable layer; restored socket lands here
        ├── work/                  (recreated)
        └── temp/                  (empty; currently unused)
```

### Step 3 — `fork S A --id f1`: a second live instance of A

Forking adds live runtime state under `forks/` and a stable per-fork lock under
`locks/`; checkpoints are never written after sealing.

```
/tmp/waypoint-sessions/S/
├── checkpoints/
│   └── A/  upper/ criu/         (untouched, shared read-only by main and f1)
└── forks/
    ├── main/  ...               (still running, unaffected)
    └── f1/                      ◄ all new
        ├── fork.json
        ├── upper/               ◄ f1's private writes
        │   └── tmp/waypoint-sessions/S/temp/shell_S.sock
        │                            ◄ f1's socket backing inode
        ├── work/
        ├── temp/                  (empty; currently unused)
        ├── restore.log
        └── restore.pid
```

Both forks mount an overlay at the *same canonical path* `<session>/work` — but
each in its own mount namespace, so the mounts don't collide:

```
main's namespace:  work = main/upper  over  A/upper  over  rootfs
f1's   namespace:  work = f1/upper    over  A/upper  over  rootfs
                                            ~~~~~~~~~~~~~~~~~~~~~ shared, read-only
```

### Step 4 — `snapshot S f1 B`: recursive forking is just step 2 again

```
f1/upper ──rename──► checkpoints/B/upper      metadata/B.json:
f1 rebased: LayerIDs=[A,B], fresh writable upper  ParentID: A
                                                LayerIDs: [A, B]
```

Now the checkpoint DAG and the layer chains diverge per branch:

```
        (rootfs)
           │
           A ──── main still runs on [A]        work = main/upper : A/upper : rootfs
           │
           B ──── f1 now runs on [A,B]          work = f1/upper : B/upper : A/upper : rootfs
```

### Step 5 — `snapshot S f1 C --park`: persist without resuming

Park is steps 1–3 of a snapshot, then deletion instead of restore:

```
1. criu dump f1            ─────►  checkpoints/C/criu/
2. rename f1/upper         ─────►  checkpoints/C/upper
3. rm -rf forks/f1/                ◄ fork record and live runtime dir — gone
```

```
├── metadata/    A.json  B.json  C.json      (C: ParentID=B, LayerIDs=[A,B,C])
├── checkpoints/ A/      B/      C/          ◄ C is f1's only restorable state
├── forks/       main/                       ◄ f1 has left the registry
└── locks/       ... fork-f1.lock             ◄ stable lock inode remains
```

The node survives purely as data. `fork S C --id f2` later revives it —
which is just step 3, so the revived fork gets a new private upper on chain
`[A,B,C]`. (`main` can't be parked; the session needs one live fork.)

### Step 6 — `delete S C`: remove a node nothing uses

C was parked, so no fork runs on it, and no checkpoint has C in its
`LayerIDs`. Under C's flush lock and the session lock:

```
1. rename trash/<leftovers>/    ─►  trash/C-<rand>/old-<name>   (earlier deletes that were killed)
2. rename diffs/<pairs with C>/ ─►  trash/C-<rand>/diff-<n>
3. rename checkpoints/C/   ─────►  trash/C-<rand>/checkpoint
4. rm -rf the tmpfs images of C    (tmpfs_images only)
5. rm metadata/C.json              ◄ last: a delete stopped half-way can run again
```

and `rm -rf trash/C-<rand>/` after the locks are released. The ID `C` is free
again. Now nothing lists B either, so `delete S B` succeeds next, while
`delete S A` is refused as long as `main` runs on `[A]`: the checkpoint a fork
runs on is always referenced, and `destroy` is what drops a fork's references.

### Invariants worth internalizing

- **`checkpoints/<id>/upper` is written exactly once** — by the rename that
  sealed it. After that it only ever appears on the read-only side of
  overlay mounts. Deleting a checkpoint that others chain on would corrupt
  every descendant — and, with `incremental_dumps`, every memory image that
  references its `criu/` as a parent — which is why nodes are immutable DAG
  entries, and why `delete` removes a checkpoint only once no other
  checkpoint and no fork record lists it in `LayerIDs`. Every image chain
  follows the parent edges, so that one test covers the layer and the images,
  which are removed together.
- **A fork's cost is its delta.** `forks/<id>/upper` is created empty on every
  fork *and* after every snapshot, then receives private runtime writes such as
  the restored socket; history lives in the sealed layers.
- **The DAG is the filesystem.** `metadata/*.json` (`ParentID`) is the edge
  list; `checkpoints/*/upper` are the nodes' payloads; a fork's `LayerIDs` is
  a root-to-node path through the DAG, applied left-to-right (oldest at the
  bottom) as overlay lowerdirs.
- **`work/` is a name, not a place.** After the first snapshot, nothing is
  mounted there in the host namespace; each fork mounts its own overlay at
  that canonical path privately, so CRIU images (which bake in absolute
  paths) stay valid for every fork.

One refinement when `tmpfs_images` is enabled: `checkpoints/<ckpt>/criu` is a
*symlink*, first to a tmpfs dir the dump writes into (fast), then — after a
background flusher copies the images — atomically repointed at
`checkpoints/<ckpt>/criu.disk` (durable). Restores follow the symlink either
way; see `imagestore.go`.

## Networking

In the default `shared` network mode every fork runs in the host network
namespace: one port space for all forks and the host. Forks of a checkpoint
that holds a listening socket still restore, each with its own listener on the
same port, and a connection to that port may reach any of them.

In `private` mode (`network` in `config.json`, or `WAYPOINT_NETWORK=private`)
each fork, `main` included, owns a network namespace pinned at
`/run/waypoint/<session>/<fork>/netns`, and a pasta process connects it to the
outside through host sockets. pasta copies the host's addresses and routes into
the namespace, so every fork is configured identically, and nothing is added to
the host (no bridge, routes, or firewall rules). No ports are forwarded in
either direction. The pasta gateway address reaches the host's loopback
services, which is also how DNS reaches a loopback host resolver: a guest
`resolv.conf` seeded by Waypoint names pasta's forwarder, `169.254.1.1`.

The namespace is fork runtime, not checkpoint state. The dump marks it
external (`--external net[<inode>]:waypoint-net`) and the restore joins the
fork's pinned namespace (`--inherit-fd fd[3]:waypoint-net`), so a checkpoint
holding listening sockets or loopback connections can be restored into any
number of forks at once. A new fork gets a new namespace; a snapshot restores
the fork into the one it had; park, destroy, suspend, and cleanup release it.
criu locks the namespace around each dump and restore; the session records
whether it uses criu's nftables method (when criu supports it) or the default
iptables method, so that a dump and the restore that unlocks it agree.

A session keeps the mode it was created with (`network` in its registry
record); sessions from earlier releases are `shared`.

## Three flows end to end

### `waypoint init <rootfs> --shell`

```
CLI (main.go)
  -> NewManagerWithSession                 (manager.go)
       mint session ID
       scaffold <sessions>/<session>/ + global session registry
  -> Manager.StageEnvironment(rootfs)       (build.go)
       snapshot rootfs -> <session>/original  (cp --reflink=auto: CoW-instant
                                               on xfs/btrfs, plain copy
                                               elsewhere; OverlayFS forbids a
                                               live lower, so sessions never
                                               use the caller's dir directly)
  -> Manager.InitEnvironment(<session>/original)  (overlay.go)
       create forks/main/{upper,work,temp}
       mount overlay at <session>/work:
         lowerdir = <session>/original
         upperdir = forks/main/upper
         workdir  = forks/main/work
       mount runtime pseudo-fs under the merged root (/proc, /sys)
       seed /etc/hosts, nsswitch.conf, resolv.conf through the merged view
         if the image ships none (lands in main's upper, source untouched)
  -> Manager.StartShell(<session>/work)     (build.go)
       require bash_init statically linked (it re-execs inside the rootfs)
       copy host bash_init -> <session>/work/.waypoint/bash_init
       verify /bin/bash exists (its libraries are the image's own problem —
         startup failures relay the loader's error via the shell log)
       compute canonical socket:
         <session>/temp/shell_<session>.sock
       private network mode: create main's network namespace + pasta
       start host bash_init in NEWPID|NEWNS|NEWIPC|NEWUTS namespaces
         (private network mode: inside main's network namespace)
         with a fixed OCI-style guest env (PATH, HOME, TERM, LANG — never
         the invoking user's environment, which would be baked into every
         checkpoint):
         bash_init <canonical-socket> <session>/work
         WAYPOINT_NAMESPACED=1
         WAYPOINT_REEXEC_PATH=/.waypoint/bash_init
       wait for /proc/<pid>/root/<canonical-socket> to become dialable
       save forks/main/fork.json + session shell PID/socket
```

(`build` reaches the same point through `BuildFromDockerfile`, which writes
the buildah rootfs straight into `<session>/original`.)

The important bootstrap happens inside `bash_init` before it starts bash:

```
bash_init first image (loaded from the host; refuses to run outside
waypoint-provided namespaces)
  setupNamespaceRuntime(<session>/work)       (cmd/bash-init/main.go)
    make mounts private
    sethostname("waypoint")                   (own UTS ns; guests neither see
                                               nor can rename the host's)
    bind-mount <session>/work onto itself     (pivot_root requires a mount)
    pivot_root(<session>/work, .waypoint-old-root)
    chdir("/")
    lazy-unmount /.waypoint-old-root
    assemble /dev inside the session root     (mountDeviceRuntime; OCI-style;
                                               sole owner — images may ship
                                               an empty /dev)
      mknod the basic char devices, 0666      (null, zero, full, random,
                                               urandom, tty; replaces
                                               image-shipped impostors)
      symlink fd/stdin/stdout/stderr          -> /proc/self/fd[/N]
      mount a private tmpfs on /dev/shm
      mount a private devpts on /dev/pts      (newinstance, ptmxmode=0666)
      symlink /dev/ptmx -> pts/ptmx
    mount /proc, /sys
  execve("/.waypoint/bash_init", socket, "/")

bash_init second image (loaded from inside the overlay)
  open PTY master/slave, set a sane terminal mode + size
  create /.waypoint/exec.done FIFO for out-of-band exit codes
  start /bin/bash on the PTY slave as its controlling terminal
  release bash's pidfd so CRIU does not see an undumpable anon inode
  prove bash can run commands, then listen on the Unix socket
  detach stdio to namespace /dev/null so host log fds are not checkpointed
```

With the old model, `bash_init` ran from the host and only its child bash was 
chrooted, so CRIU recorded host executable paths and other host-root references. 
Now the checkpointed supervisor is `/.waypoint/bash_init` inside the overlay, 
with bash, PTY devices, the completion FIFO, and the control socket all in the 
same session filesystem view. Every later fork can provide that same internal 
view in its own mount namespace.

`/dev` is assembled the way OCI runtimes (runc et al.) do it — device nodes,
symlinks, and per-session `devpts`/`tmpfs` mounts created inside the session's
own CoW root — with one deliberate difference: the nodes live in the overlay
itself (created here, at session start, in main's upper) rather than on a
tmpfs, so fork restores get them from the overlay lowers with no extra
mount. **Never mount `devtmpfs` here.** It is a kernel-wide singleton
superblock shared with the host's `/dev`; a private mount namespace isolates
the mount table, not file contents, so mutations like the `/dev/ptmx` symlink
swap would propagate to the host and break `forkpty(3)` for every unprivileged
host process until reboot. `scripts/test-basic.sh` asserts host `/dev/ptmx` integrity
after every run to keep this invariant honest.

### `waypoint fork <session> A --id f1`

```
CLI (main.go)
  -> Manager.ForkCheckpoint            (checkpoint.go)
       LoadCheckpoint A                (metadata + paths)
       CRIUMaterializer.Materialize:
         withSessionLock: newForkRecord + mkdir upper/work/temp + save fork.json
         withForkLock:
           private network mode: create f1's network namespace + pasta
           runRestoreHelper -> re-exec `__waypoint_restore_fork_child`
             new NEWNS|NEWIPC namespaces                 (restoreForkChild)
             mount f1's overlay at <session>/work        (mountOverlay)
             criu restore --restore-detached --pidfile   (CRIU rebuilds the
                                                          pid and uts ns from
                                                          the image)
           read restored PID, rewrite socket to /proc/<pid>/root/...
           dial socket until ready -> status = running
```

### `waypoint exec <session> f1 -- 'echo hi'`

```
CLI (main.go)
  -> Manager.ExecuteForkCommand        (fork.go)
       withForkLock (serializes same-fork commands):
         load fork.json, check status == running
         execCommand(socket, "echo hi\n")               (fork.go)
           -> bash_init handleClient                    (cmd/bash-init)
                inject command into PTY + a completion printf to the FIFO
                read exit code off /.waypoint/exec.done
                reply "WP2 ok 0\n<output>"
       print output, exit with the command's code        (printExecResult)
```

Different forks take different fork locks, so they run concurrently; commands
on the same fork serialize on its lock.
