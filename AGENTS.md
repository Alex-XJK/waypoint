# Working on Waypoint

This file provides general repository orientation and development guidance. Keep it
focused on the current design and reusable practices; put task plans, investigation
logs, benchmark results, and release-specific findings elsewhere.

## Collaborating with the human developer

Understand the affected code before changing it. Prefer extending the existing
components and abstractions, and keep changes focused enough for the developer to
review and explain. Preserve the session/checkpoint/fork model and the boundaries
between the CLI, runtime library, and shell supervisor.

For implementation changes, give the developer a brief high-level design explanation:

- Which components are involved and what responsibility each has.
- How the change fits into the existing control flow or state lifecycle.
- Which architectural invariants it preserves, and any meaningful tradeoffs or
  compatibility implications.
- What was validated and what remains unverified.

Scale this explanation to the change; a few sentences are enough for a small fix.
A list of edited files alone does not explain the design. Surface substantial
architectural departures early, with their motivation and alternatives, rather than
introducing a second state model or execution mechanism incidentally. For changes
limited to documentation or tests, summarize the content or coverage and validation;
a separate architecture explanation is unnecessary.

## Branches and releases

`develop` is the integration branch and the base of every pull request; treat it as
the project's working `main`. `main` holds releases only: the maintainer (Alex) opens
the pull request from `develop` to `main` after reviewing and testing the changes and
writing the release-facing text. Feature branches therefore leave `README.md`,
`CHANGELOG.md`, `CITATION.cff`, `CONTRIBUTORS.md`, and `docs/INSTALL.md` to the
release (`docs/architecture.md` and `docs/exec-protocol.md` change with the code
they describe); notes that a later change must act on go in this file, and code a
later release may re-enable is commented out rather than deleted. The version in
`cmd/waypoint/main.go` carries a `-dev` suffix on `develop` (for example
`v0.8.1-dev`) and drops it in the release pull request, which also updates
`CHANGELOG.md` and `CITATION.cff`.

## Repository orientation

Waypoint is a Linux tool for checkpointing and concurrently forking live process
state together with filesystem state. It combines CRIU process-tree dumps/restores,
OverlayFS copy-on-write layers, and a persistent Bash shell supervised on a PTY.
The runtime requires root and suitable kernel features. Forks share host networking
by default, or each get their own network namespace in `private` network mode; it
does not provide a complete container security boundary.

Start with [docs/architecture.md](docs/architecture.md) for the overall design,
[docs/exec-protocol.md](docs/exec-protocol.md) for shell communication, and
[docs/INSTALL.md](docs/INSTALL.md) for host setup. [README.md](README.md) documents
user-facing usage. Verify details against the implementation and tests when these
sources disagree, especially namespace and platform assumptions.

| Location | Responsibility |
|---|---|
| `cmd/waypoint/` | CLI parsing, presentation, exit status, and internal re-exec entry points. |
| `pkg/waypoint/manager.go`, `config.go` | Session registry, paths, configuration, cross-process locks, and atomic record writes. |
| `pkg/waypoint/checkpoint.go`, `fork.go` | Checkpoint DAG, live fork lifecycle, materialization, snapshotting, and exec client. |
| `pkg/waypoint/build.go`, `overlay.go`, `criu.go` | Rootfs staging/Buildah builds, shell startup, OverlayFS, and CRIU orchestration. |
| `pkg/waypoint/netns.go`, `fabric.go`, `guest.go` | Private network mode (per-fork netns + pasta), fabric attachment, and guest options. |
| `pkg/group/`, `pkg/compose/`, `cmd/waypoint/compose.go` | Compose projects: the multi-session coordinator, compose-file translation (the only compose-go importer), and its CLI. |
| `pkg/waypoint/copy.go`, `inspect.go`, `cleanup.go` | Fork-aware file transfer, runtime inspection, and process/mount teardown. |
| `pkg/waypoint/diff.go`, `diffshell.go`, `blame.go` | Read-only checkpoint comparison (`diff`) and per-path history (`blame`). |
| `pkg/waypoint/imagestore.go`, `chain.go`, `criustats.go` | Optional tmpfs image storage/flush, the full-or-incremental dump decision, and phase timing. |
| `cmd/bash-init/` | Namespace init and persistent shell supervisor; exec protocol server. |
| `contrib/bash-completion/`, `scripts/` | Bash completion and executable validation workflows. |
| `setup`, `Makefile`, `.github/workflows/` | Build/install/check entry points and CI/release automation. |

## Architectural invariants

- A **session** owns a checkpoint store and a live fork registry. A **checkpoint**
  stores a sealed filesystem delta and process image. A **fork** is a live mutable
  instance, with its own writable overlay and process tree. `main` is the initial
  fork, started by `init --shell` or `build`; plain `init` does not start a shell.
- Checkpoints form a DAG. `ParentID` is the logical parent; `LayerIDs` is the
  resolved filesystem chain from oldest to newest. Overlay lowerdirs reverse that
  chain and put the original rootfs last, at lowest priority.
- Sealed filesystem layers and checkpointed process state are shared inputs to
  materialization. Stage input rootfs directories into session-owned `original/`;
  do not use a mutable caller directory as a shared lower layer. Keep fork writes
  in private upper/work directories. Preserve OverlayFS whiteout semantics and
  recursive snapshot/fork behavior.
- Snapshotting normally seals a fork and rebases/resumes it on the new checkpoint.
  Parking saves the checkpoint without resuming that fork. Backtracking materializes
  a new fork from an earlier checkpoint; there is no destructive `restore` command
  or session-global mutable "current checkpoint" to switch.
- The CLI runs as separate processes. Use the existing file locks for coordination;
  a process-local mutex cannot protect another invocation. Same-fork exec, copy,
  snapshot, and destroy operations serialize; different forks can run concurrently.
  Keep session locks around short metadata transitions, outside long CRIU, shell,
  mount, and teardown work. Keep lockfiles in the stable session `locks/` directory,
  outside removable fork directories. Preserve existing lock ordering and atomic
  writes.
- Runtime views belong to namespaces. The host's session `work/` directory is not
  a universal live view of every fork. Resolve live sockets/files through the
  verified fork process, using the existing `/proc/<pid>/root` helpers. Preserve
  PID/start-time identity checks, path validation, and scoped teardown.
- Keep CLI parsing and presentation in `cmd/waypoint`, lifecycle/storage logic in
  `pkg/waypoint`, and PTY/shell supervision in `cmd/bash-init`. Reuse these paths
  when adding operations so locking, configuration, and failure handling agree.

## CLI conventions

The command dispatch in `cmd/waypoint/main.go` and copy parser in
`cmd/waypoint/copy.go` define the supported syntax. Common forms are:

```text
waypoint init <rootfs-directory> [--quiet] [--shell] [--attach NETNS=ADDR]
waypoint build <dockerfile-directory> [--quiet] [--attach NETNS=ADDR]
waypoint checkpoint <session> <checkpoint-id>
waypoint fork <session> <checkpoint-id> [--id ID] [--n K] [--attach NETNS=ADDR]
waypoint exec <session> <fork-id> -- <command>
waypoint cp <session> <host-path> <fork-id>:/<path>
waypoint cp <session> <fork-id>:/<path> <host-path>
waypoint snapshot <session> <fork-id> <checkpoint-id> [--park]
waypoint diff <session> <checkpoint-id> <checkpoint-id> [--dir D]
waypoint blame <session> <checkpoint-id> <path>
waypoint destroy <session> <fork-id>
waypoint list
waypoint list <session> [--json]
waypoint info [session [checkpoint-id]]
waypoint suspend <session>
waypoint cleanup <session> [--force]
waypoint version
waypoint compose up [-f FILE]... [-p NAME] [--quiet]
waypoint compose checkpoint <project> <checkpoint-id>
waypoint compose snapshot <project> <replica> <checkpoint-id> [--park]
waypoint compose fork <project> <checkpoint-id> [--id ID] [--n K]
waypoint compose exec <project> <replica> <service> -- <command>
waypoint compose destroy <project> <replica>
waypoint compose suspend <project>
waypoint compose list [project] [--json]
waypoint compose cleanup <project> [--force]
```

A compose project's state is its member sessions plus small records under the
session registry (`groups/<project>/`); keep replica changes going through
`pkg/group` so members stay in step, and keep compose-go out of every package
but `pkg/compose`. The session commands that mutate forks, checkpoints, or
session lifetime refuse a live project's member sessions and `--attach` onto a
project fabric; new mutating session commands should load through the same
guard (`loadStandaloneSession`). `exec`, `cp`, and the read-only `list`, `info`,
`diff`, and `blame` work on member sessions and load them directly.

`checkpoint` snapshots `main`; `snapshot` selects a fork. `main` cannot be parked.
`destroy` removes a selected fork; session teardown uses `suspend` or `cleanup`.
`suspend` ends the session's live forks while retaining checkpoint history; it does
not snapshot unsaved fork edits. `create` and `fork-exec` are legacy aliases; prefer
the primary commands. Names beginning `__waypoint_` are internal re-exec entry points.

`exec` requires `--` followed by exactly one argument: the Bash input string,
delivered to the fork's shell unchanged. Extra arguments are refused, not joined;
unparseable input is refused before the fork lock is taken. Preserve the PTY
protocol's completion signaling and command exit status; stdout/stderr share the
PTY. `cp` requires exactly one fork endpoint and uses exact destination paths. It
supports regular files/directories, with explicit limits on symlinks and metadata
preservation documented in `pkg/waypoint/copy.go`.

Changes to public commands should account for help/usage, documentation, completion,
and their tests. Completion obtains dynamic IDs through existing read-only CLI
commands and filters their output; keep completion free of runtime mutations.

## Build and configuration

Use the Go version declared in `go.mod`. The Makefile delegates to `setup`:

```bash
./setup build       # bin/waypoint and bin/bash_init; also: make build
./setup test        # Bash completion tests and go test ./...; also: make test
sudo ./setup check # host commands, kernel features, and CRIU checks
```

`bash_init` must be statically linked: it re-execs inside arbitrary session rootfses,
and startup rejects a dynamically linked helper. `setup build` sets `CGO_ENABLED=0`
for it. Rebuild both binaries when changing runtime code or the exec protocol so
local validation uses a matching pair. For local runtime work, select the helper
explicitly, for example:

```bash
sudo env WAYPOINT_BASH_INIT_SRC="$PWD/bin/bash_init" \
  ./bin/waypoint init /path/to/rootfs --shell
```

Configuration is resolved in `pkg/waypoint/config.go`: direct `WAYPOINT_*` overrides
win over a selected config file, then defaults apply. `WAYPOINT_CONFIG` selects an
explicit file; otherwise discovery checks beside the executable, user configuration,
then system configuration. Use the public loading paths when accessing persisted
sessions so configuration is resolved consistently.

`WAYPOINT_SESSIONS_DIR` holds runtime/checkpoint data; `WAYPOINT_SESSION_INFO_DIR`
holds registry records. Both default under `/tmp`. Use durable locations for both
when persistence across reboots matters. Keep runtime paths short enough for Unix
sockets and valid for OverlayFS mount options. `WAYPOINT_TMPFS_IMAGES`,
`WAYPOINT_INCREMENTAL_DUMPS`, and `WAYPOINT_PHASE_STATS` are opt-in; pending tmpfs
images are not durable until flushed, and incremental dumps chain a checkpoint's
memory image to its parent's (`chain.go` decides when a full dump starts a new
chain). `WAYPOINT_LOG_LEVEL` is CRIU's `-v` for every dump and restore (default 2).
`WAYPOINT_NETWORK=private` (opt-in, needs pasta) gives each fork of a new session its
own network namespace; a session keeps the mode it was created with.

Installation and dependency setup modify the host. `sudo ./setup install` installs
the CLI, static helper, Bash completion, and a helper-path config, preserving existing
configuration by default. See `./setup help` and `docs/INSTALL.md` for path overrides
and dependency installation; neither is needed for a documentation edit.

## Runtime constraints and validation

Preserve the startup sequence: enter the managed mount/PID/IPC/UTS environment,
make mount propagation private, pivot into the overlay, assemble guest `/dev`,
`/proc`, and `/sys`, and re-exec the helper inside the rootfs. Readiness requires a working shell control socket, not
just a PID. Avoid retaining host-root log descriptors or child pidfds in checkpointed
processes; keep the existing descriptor-release and stdio-detachment handling.

A supplied rootfs needs Bash, its ELF loader/shared libraries, and the commands the
workload uses. Guest configuration starts from controlled defaults and, for builds,
OCI image `ENV`/`WORKDIR`; unattended shell settings and internal plumbing take
precedence. The invoking host's environment is not passed through wholesale.

CRIU compatibility depends on the host. `setup check` verifies features and enforces
a CRIU minimum on aarch64 for pointer-authentication support. Preserve the existing
external-mount mapping and synchronous detached-restore protocol when changing CRIU
integration; a successful build cannot establish that dump/restore works.

Waypoint requires the `waypoint` branch of our CRIU fork (`criu --version` reports
4.2.1.20261101 or later): it restores `ns_last_pid`, fixes the socketpair restore
crash, and provides `restore --next-images-dir` with dumps that link their parent
past that image set, which `incremental_dumps` needs. Waypoint neither detects nor
works around other builds; with the stock 4.2 package `scripts/test-ns-last-pid.sh`
fails, a snapshot of a restored tree that holds a socketpair across inverted pids
cannot be restored, and with `incremental_dumps` on the first fork fails. Whether to
detect the stock build at run time and degrade is the maintainer's decision; do not
add such a check as part of another change.

Choose validation for the affected behavior:

- Go tests cover configuration, metadata, filesystem helpers, locks, parsing, and
  related logic. `./setup test` also runs the Bash completion tests. These do not
  replace real CRIU/namespace lifecycle checks.
- For changes to CRIU, mounts, namespaces, lifecycle, `bash_init`, or the exec
  protocol, run `sudo ./scripts/test-basic.sh` as the baseline runtime check, plus focused
  coverage for the change. It rebuilds binaries and asserts CLI behavior and cleanup;
  its Dockerfile section requires Buildah and reports a skip if unavailable.
- For changes to private network mode, also run `sudo ./scripts/test-private-network.sh`
  (per-fork ports, egress through pasta, and namespace lifecycle across snapshot,
  park, destroy, suspend, and cleanup).
- For changes to `pkg/group`, `pkg/compose`, the compose CLI, or guest options,
  also run `sudo ./scripts/test-compose.sh` (a two-service project: name
  resolution, guest config, an optional Buildah build, group checkpoints,
  forks, park, destroy, suspend, cleanup, and connection survival).
- For changes to fabric attachment, also run `sudo ./scripts/test-fabric.sh`
  (TCP connections between attached forks of two sessions across snapshot,
  fork, park, suspend, and cleanup; refusals; fabric ports removed on release).
- For changes to restore, also run
  `sudo ./scripts/test-ns-last-pid.sh` (new pids after checkpoint, fork, and a
  second-generation fork stay above the restored tree's).
- For changes to dumps, restores, or `chain.go`, also run
  `sudo ./scripts/bench-memory.sh` with `INCREMENTAL="0 1"`: it times checkpoints,
  snapshots, and forks against a memory-heavy holder, with incremental dumps off
  and on, and asserts the holder's state after every chain. `MEM_MB=128 DEPTH=4
  FORKS=2 PATTERNS=random` is a quick check.
- For changes to `diff`, also run `sudo ./scripts/test-diff.sh` (records between
  two checkpoints, argument errors, and refusal of checkpoints that are not ready).
- `sudo ./scripts/test-search-workflow.sh` adds an offline Dockerfile build, file
  transfer, concurrent branching, recursive snapshots/backtracking, export, and
  cleanup workload. Its header documents prerequisites and scaling options.
- `sudo ./scripts/bench-basic.sh` times each basic operation (median/min/max ms) for
  comparing hosts or spotting performance regressions; it asserts no behavior
  beyond success and cleanup.
- `sudo ./scripts/test-all.sh` runs `test-basic.sh`, `test-diff.sh`,
  `test-private-network.sh`, and `test-search-workflow.sh` in turn with one build, and
  after each compares the host with its state before: mounts, pid namespaces,
  Waypoint processes, session and temporary directories, and Buildah containers and
  images. Other Waypoint activity on the same host shows up as leftovers. Give it
  test names to run a subset; `ns-last-pid` is accepted by name.
- Run Waypoint runtime operations as root through `sudo` or a root test harness.
  Use private test sessions/paths, clean only resources created by the test, and
  verify that their processes and mounts are gone. Use the same registry/config
  overrides for cleanup as for creation.
- Run `gofmt` on changed Go files and check the diff. For documentation-only edits,
  verify statements, examples, and links; runtime tests are unnecessary. For test
  changes, exercise the affected tests. Report commands, failures, skips, and coverage
  limits explicitly; do not describe a build or helper test as runtime validation.

The `CI` workflow (`.github/workflows/ci.yml`) runs on pull requests, pushes to
`main`, release tags, and manual runs. Its unit job checks `gofmt`, runs `go vet`,
builds for amd64 and arm64, and runs the Bash completion tests and `go test ./...`.
Its runtime job installs the host dependencies with `./setup deps-ubuntu` and runs
`scripts/test-all.sh` as root. That CRIU is the distribution package, so CI covers
full dumps only: `incremental_dumps` and `scripts/test-ns-last-pid.sh` need our CRIU
build and are run by hand. Both jobs send coverage to Codecov, the runtime job from a
`go build -cover` binary; the Codecov statuses are informational
(`.github/codecov.yml`).

## Performance

Waypoint's operations run on every agent step, so a change must not make them
noticeably slower by accident.

- Before committing a change to runtime code, compare the build before the change
  with the build after it, on the same machine: `sudo ./scripts/bench-basic.sh` for
  the basic operations, `sudo ./scripts/bench-memory.sh` for dumps and restores, and
  `sudo env BASELINE_BIN=<waypoint before the change> ./scripts/bench-diff-blame.sh`
  for `diff` and `blame`.
- Run the two builds in turn (before, after, before, after, ...), several times each,
  and compare medians. Timing one build after the other in blocks has given false
  regressions.
- A difference within the spread between runs of the same build, or a slight cost
  that comes with the feature, is fine. Report the comparison in relative terms;
  absolute numbers depend on the host and stay out of commits and pull requests.
- If an operation gets clearly slower, stop and ask the human developer. Do not
  decide on your own that the cost is acceptable. If the developer accepts it, the
  commit has a body that says what got slower and why the change is worth it.

## Development notes

Notes on changes since the last release, to fold into the public documents at the
next one.

- **Full-dump rule (`chain.go`, `pagemap.go`).** With `incremental_dumps` on, a dump
  is full once the chain's rent reaches `full_dump_ratio` times the price of a full
  dump, or at `max_chain_sets`.
  - **Rent:** the time of every restore of the chain's checkpoints above the mean of
    its first level's restores, with the host's restore time per page for the
    difference in pages. Restores by any fork count.
  - **Price:** the host's dump time per page written times the pages only a full dump
    would write (resident minus dirty). `PAGEMAP_SCAN` (Linux 6.7) counts them in the
    fork's process tree before the dump; without it they are the pages of the base
    checkpoint's dump.
  - **Host times:** least-squares slopes of dump time over pages written and of
    restore time over pages restored, kept in `.chain-costs.json` of the sessions dir
    and updated after every snapshot. `.full-dump-rate.json` and a session's
    `full-dump-rate.json` are no longer written.
  - **New host:** until the host has measured a dump of a restored tree as large as
    the fork's, a chain whose full dump is the session's first one is priced from
    that dump's time per page, about half the real one, so the first chain is cut
    early. Until it has a restore time per page, a restore that is slower because
    the tree has more pages counts as rent in full.
  - **Not counted:** an incremental snapshot's own time also grows with the chain;
    the rent holds only restores, so under uniform writes a chain is cut a little
    after its best length. The scan runs before every snapshot of a restored fork
    and its time (`scan_ms` in the decision) grows with the tree's resident pages.
  - The README (the `full_dump_ratio` paragraphs and the sessions-dir tree) and
    `docs/architecture.md` (the `chain.go` entry and the file list) still describe
    the v0.8.0 rule.
- **Script names.** Tests are named `test-*.sh` and benchmarks `bench-*.sh`:
  `scripts/demo.sh` is now `scripts/test-basic.sh`, `scripts/benchmark.sh` is
  `scripts/bench-basic.sh` and `scripts/membench.sh` is `scripts/bench-memory.sh`.
  The README still names `scripts/demo.sh` and `scripts/benchmark.sh`.
- **Compose and fabric attachment.** `--attach`, `waypoint compose`, guest options,
  the member-session guard, and the `setup check` pasta test are not yet in the
  public documents. Draft text from before this rule is in commit `d9fb8e8`:
  - README (`git show d9fb8e8:README.md`): section 4.1, "Connect Forks of Different
    Sessions", and section 9, "Multi-Service Projects with Compose Files". Also its
    pointer to both from the private-mode paragraph, and `groups/<project>/` in the
    session-registry tree.
  - CHANGELOG: the `Unreleased` entries.
  - INSTALL: a paragraph under the `private` mode requirements on SELinux-confined
    pasta and the unconfined-copy workaround that `setup check` prints.
