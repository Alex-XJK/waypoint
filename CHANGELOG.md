# Changelog

## Unreleased
- Added `--attach <fabric-netns>=<ipv4/prefix>` to `init --shell`, `build`, and `fork` (`private` network mode): the fork is connected by a veth pair to the bridge `br0` of a caller-owned network namespace, so forks of different sessions can hold TCP connections that survive snapshot and fork. Destroy, park, suspend, and cleanup detach it.
- `setup check` now verifies that pasta can serve a Waypoint network namespace, and explains the SELinux workaround where pasta is confined.
- Added `scripts/test-fabric.sh`, a runtime test of connected forks across snapshot, fork, park, suspend, and cleanup.
- Added `waypoint compose` (`up`, `checkpoint`, `snapshot`, `fork`, `exec`, `destroy`, `list`, `suspend`, `cleanup`): a compose file becomes a project of one private-mode session per service on a shared fabric, reachable by service name; projects are checkpointed behind a fabric barrier and forked into replicas whose inter-service TCP connections survive. Compose files are parsed with compose-go; unsupported settings are warned about and ignored. `x-waypoint-rootfs` and `x-waypoint-subnet` extensions. Session commands that change forks, checkpoints, or the session (`fork`, `checkpoint`, `snapshot`, `destroy`, `suspend`, `cleanup`) refuse a project's member sessions, and `--attach` refuses a project's fabric.
- `build` sessions now record the image's `ENTRYPOINT`/`CMD`; sessions can be given guest environment, working directory, hostname, and `/etc/hosts` entries (`Manager.SetGuestOptions`).
- Added `scripts/test-compose.sh`.

## v0.8.0 — Incremental Memory Checkpoints
**Checkpoints that write only the memory a fork changed, on Waypoint's own CRIU build**
- Designed and added incremental memory dumps: a checkpoint or snapshot of a restored fork writes only the memory changed since that restore, chained to the earlier image, and a full dump is taken when the measured cost of the chain calls for one (`incremental_dumps`, off by default).
- Added a configurable CRIU log level for every dump and restore (`waypoint_log_level`).
- Waypoint now requires the `waypoint` branch of [our CRIU fork](https://github.com/Alex-XJK/criu/tree/waypoint). On the stock CRIU package not every capability is available: Waypoint runs with full dumps only and no longer works around CRIU's pid allocation after a restore, which v0.7.1 did in a pre-resume hook.

## v0.7.1 — Per-Fork Network Namespaces
**Private networking for concurrent forks, with restore and copy fixes**
- Added the `private` network mode (`WAYPOINT_NETWORK=private` or `network` in the config file): each fork, including `main`, gets its own network namespace and port space, with outbound traffic through a per-fork pasta process. `shared` remains the default.
- Fixed restored trees handing out pids below the ones they already hold, so a child could get a lower pid than its parent; `ns_last_pid` is now advanced in CRIU's pre-resume hook.
- Made `cp` replace an existing non-directory destination, symlinks included, instead of following it or failing, and unlink it only right before the rename.
- Added runtime tests for private networking and the restored pid allocator, and a benchmark script for the basic operations.
- Added the v0.7.0 architecture diagram and updated the citation to the StateFork paper.

## v0.7.0 — Concurrent Fork Architecture
**Many live forks from one immutable checkpoint, running and diverging in parallel**
- Redesigned sessions as an immutable checkpoint DAG plus live forks, each running in private PID, mount, IPC, and UTS namespaces over its own OverlayFS layer and sharing only the host network.
- Added `fork`, `snapshot` (with `--park`), `destroy`, `suspend`, and `cp` to create, seal, retire, pause, and exchange files with live forks; `list --json` reports checkpoints and forks.
- Replaced the destructive `restore` with forking from any checkpoint, and made `exec` target a fork with a single Bash command string.
- Rewrote the exec protocol with out-of-band completion signalling, real exit codes, and bounded request and output sizes.
- Added optional tmpfs CRIU images and phase timing, a configurable session registry directory, hardened teardown and identifier validation, and a statically linked `bash_init`.
- Added architecture and exec-protocol guides, and an asserting end-to-end test scripts.

## v0.6.3 — Image Environment and Bash Completion
**Dockerfile runtime fidelity and command-line usability improvements**
- Applied `ENV` and `WORKDIR` settings from built images to Waypoint shell sessions.
- Centralized unattended shell defaults for pagers, editors, Git, Debian tools, and Python tooling to avoid interactive prompts.
- Added Bash completion for Waypoint commands, flags, host directories, sessions, and checkpoints.

## v0.6.2 — CRIU Compatibility and Restore Readiness
**Synchronous restore completion and broader workload support**
- Made CRIU restore synchronous so `restore` returns only after the restored process is ready for immediate follow-up commands.
- Added CRIU support for checkpointing and restoring processes that hold file locks.
- Added inode reverse-map and deleted-file remapping support for Node.js workloads with inotify watches and unlinked-but-open files.
- Improved cgroup handling and restore preparation to reduce process-ID reuse conflicts.

## v0.6.1 — Setup Workflow and CLI Inspection
**Installation polish, release automation, and small usability fixes**
- Added `setup` script for building, installing, checking, uninstalling, and cleaning Waypoint.
- Added an Ubuntu/Debian dependency helper and host check workflow for CRIU, OverlayFS, and related system utilities.
- Extended `list` to show all recorded sessions when no session ID is provided.
- Added `info` to inspect system configuration, host dependencies, sessions, and checkpoint metadata as JSON.
- Fixed Dockerfile/buildah image builds for context directory names that need image-tag sanitization.

## v0.6.0 — Waypoint Rename
**Project rename and public identity update**
- Renamed the project from **Checkpoint-lite** to **Waypoint**. Older blog posts, videos, and public announcements may still use the Checkpoint-lite name.

## v0.5.2 — Robust Shell & Cleanup Refinements
**Reliability-focused polish for shell sessions, restore preparation, and cleanup**
- Improved shell-session command handling for longer and multi-line commands.
- Made shell command cancellation and timeout handling more predictable for disconnected clients.
- Improved process cleanup before restore to reduce CRIU restore conflicts.
- Added runtime filesystem and device setup improvements for Dockerfile-built environments.
- Added `preserve_session_on_cleanup` for users who want cleanup to unmount and stop processes while keeping session files for debugging.

## v0.5.0 — Isolated Shell Sessions & Dockerfile-Based Environment Build
**Persistent shell isolation and environment construction workflow**
- Designed and implemented an RPC-based Shell Session Manager to maintain persistent, isolated shell states across checkpoints and restores.
- Extended the `exec` command to execute within the context of a managed shell session.
- Introduced a new `build` command to construct environments from a Dockerfile.
- Updated the CLI to support shell-session lifecycle management and Dockerfile-based build workflows.
- Refactored project structure.

## v0.4.0 — New Filesystem Architecture
**Major redesign of filesystem checkpointing and restore pipeline**
- Introduced a fully new filesystem architecture with parent-tracking logic.
- Re-implemented `init`, `create`, and `restore` to match the new model.
- Verified all functionalities through manual tests.
- Added various minor fixes and debugging improvements.

## v0.3.0 — Sandbox Mode & Customizable Path Config
**Filesystem isolation + configuration overhaul**
- Added Sandbox Mode using Linux namespaces and `pivot_root`.
- Optimized checkpoint/restore by excluding the working directory.
- Added customizable path configuration with a 5-level precedence order.

## v0.2.0 — Performance & Usability Improvements
**Incremental improvements before the major FS redesign**
- Added quiet CSV output mode.
- Supported skipping memory checkpoints.
- Improved default cleanup behavior and cleanup levels.
- Updated installation instructions, documentation, and workflow diagram (v0.2.1).
- Added multithreaded reader-writer test.

## v0.1.0 — Foundational Features & Experimental Work
**Initial system architecture, CLI, and experimental features**
- Designed core structures and initial CLI.
- Refactored core checkpoint/restore logic.
- Fixed CRIU TTY and background-process issues.
- Added experimental features:
    - Parallel-Checkpoints (validated)
    - Unsafe-FsRestore (disabled)
- Added a test target program.
- Improved README and added Go installation guide.

## v0.0.1 — Initial Setup
**Project bootstrap**
- Initial commit and technical architecture selection.
- Set up the Go environment and drafted core structures.
- Added CLI usage documentation.
