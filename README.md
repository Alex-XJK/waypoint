# <img src="./docs/Waypoint-logo-notext.png" height="30" /> Waypoint

Branchable agent containers: checkpoint a running environment (files, memory and live terminal sessions) and fork it into many independent live copies. Built on CRIU and OverlayFS.

> **Naming note:** Waypoint was previously called **Checkpoint-lite**. Some older blog posts, videos, and public announcements may still use the Checkpoint-lite name; they refer to the same project lineage.

## Overview 🌟

`waypoint` provides a simple interface to checkpoint running processes and restore them into concurrent live forks,
while capturing their memory state, live terminal sessions, and filesystem changes. Unlike full container
engines, this tool focuses on minimal overhead by directly orchestrating existing kernel features and redesigning
terminal session management.

### Key Features

- **Hybrid State Capture**: Combines filesystem (OverlayFS) and memory (CRIU) checkpointing
- **Parallel Forking**: Non-destructively materialize many live, independently mutable forks from one immutable checkpoint
- **Terminal Session Support**: Preserves live terminal sessions and their state across checkpoints
- **Multi-Session Support**: Concurrent usage by multiple applications with isolated sessions
- **Minimal Overhead**: Direct system calls without unnecessary container abstractions
- **Minimal File IO**: Uses multiple lower-layer designs to achieve true inter-checkpoint deduplication
- **Incremental Memory Checkpoints**: Snapshots of a restored fork write only the memory it changed, with a full dump taken when measured chain costs call for one (since v0.8.0)
- **Simple CLI**: Straightforward command-line interface for checkpoint operations
- **Bash Completion**: Completes commands, flags, host paths, sessions, checkpoints, and live fork IDs
- **Session Management**: Automatic cleanup and resource management

## Architecture 🧱

### Design Philosophy

After analysis of existing checkpoint/restore solutions using our analysis tool [StateFork](https://github.com/Alex-XJK/StateFork)
and [StraceTools](https://github.com/Alex-XJK/stracetools), we identified that many traditional solutions often bundle 
unnecessary features like network isolation, security policies, and registry operations. 
`waypoint` takes a minimalist approach:

1. **Filesystem State**: Uses OverlayFS to capture directory changes without copying entire filesystems
2. **Memory State**: Leverages CRIU for process memory and execution state
3. **Terminal Sessions**: Implements a custom RPC-style PTY session management to preserve live terminal sessions across checkpoints
4. **Isolation**: Session-based isolation instead of full containerization
5. **Performance**: Direct tool orchestration minimizes call overhead

### Core Components

```
┌─────────────────┐    ┌─────────────────┐           ┌─────────────────┐
│   Filesystem    │    │     Memory      │ ───────── │   PTY Session   │
│   (OverlayFS)   │    │     (CRIU)      │           │   Management    │
└─────────────────┘    └─────────────────┘           └─────────────────┘
         │                       │
         └───────────┬───────────┘
                     │
            ┌─────────────────┐
            │   waypoint      │
            │   Session Mgr   │
            └─────────────────┘
```

- **OverlayFS Integration**: Creates layered filesystem views with minimal storage overhead
- **CRIU Orchestration**: Manages process memory dumping and restoration
- **PTY Session Management**: Uses an RPC-style approach to capture and communicate with terminal sessions
- **Session Manager**: Manages each session's checkpoint history and concurrent live forks

A **session** holds a checkpoint history and a set of live forks. A **checkpoint**
is an immutable snapshot of filesystem and process state; a **fork** is a running,
writable instance of that state. Each fork has a private filesystem layer and process
tree, so changes in one fork do not overwrite another fork or its source checkpoint.

### Go Language Technology Decision
The tool is implemented in Go for its simplicity, performance, and strong concurrency support.
See [our architecture decision record](./docs/tech_selection_note.md) for more details on why Go was chosen.

## Installation 🔧

Waypoint can be installed either through the project setup targets or manually.
For full details, see [Installing Waypoint](./docs/INSTALL.md).

### Scripted Setup (Recommended)

This path uses the repository `Makefile` to install system packages, build the
binaries, install the CLI/helper pair and Bash completion, and run a root-level
host check.

```bash
git clone https://github.com/Alex-XJK/waypoint.git
cd waypoint

# Ubuntu/Debian helper for host packages, CRIU, and Go. This mutates system state.
sudo make deps-ubuntu

make build
make test
sudo make install
sudo make check

sudo waypoint version
```

If you do not want to use `make`, the `./setup` script provides equivalent
commands, such as `./setup build`, `sudo ./setup install`, and
`sudo ./setup check`.

### Manual Installation

#### Prerequisites

- Linux system with root privileges
- OverlayFS support (most modern Linux distributions)
- CRIU, including the `criu` and `crit` commands: the `waypoint` branch of [our CRIU fork](https://github.com/Alex-XJK/criu/tree/waypoint), 4.2.1.20261101 or later (see [Install CRIU](#install-criu)); the stock CRIU package is not fully supported since v0.8.0
- Host utilities used by Waypoint: `cp` and `uname` (coreutils); teardown and mount handling are pure syscalls
- `/bin/bash` inside the workspace/rootfs when using `--shell`
- Go 1.25 or the version listed in `go.mod` (for building from source)
- Optional: `buildah` for the build from Dockerfile approach (since v0.5.0)
- Optional: `pasta` (package `passt`) for the `private` network mode (since v0.7.1)

#### Install Go (just for reference)

```bash
# Install Go (version 1.25.0)
wget https://go.dev/dl/go1.25.0.linux-amd64.tar.gz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.25.0.linux-amd64.tar.gz

# Add to ~/.bashrc or ~/.profile
export PATH=$PATH:/usr/local/go/bin
export GOPATH=$HOME/go
export GOBIN=$GOPATH/bin

# Reload shell
source ~/.bashrc

# Verify installation
go version
```

#### Install CRIU

Since v0.8.0, Waypoint runs on the `waypoint` branch of
[our CRIU fork](https://github.com/Alex-XJK/criu/tree/waypoint) rather than on
the distribution package. On top of CRIU 4.2 it restores each pid namespace's
`ns_last_pid`, fixes a restore crash on socketpairs whose holders have inverted
pids, and adds the incremental dumps that `incremental_dumps` uses. Keep the
distribution package, which `sudo make deps-ubuntu` installs, for CRIU's runtime
libraries and the `crit` command, and install our `criu` beside it; the build
dependencies are listed at <https://criu.org/Installation>:

```bash
git clone -b waypoint https://github.com/Alex-XJK/criu.git
cd criu
make -j"$(nproc)"
sudo make install-criu        # /usr/local/sbin/criu, ahead of /usr/sbin in root's PATH

# Verify installation: Version 4.2.1.20261101 or later
criu --version
sudo criu check
```

`sudo waypoint info` reports the `criu --version` Waypoint finds. With the stock
CRIU package Waypoint still runs, with full dumps only: `incremental_dumps` fails
at the first fork, and a restored tree hands out pids below the ones it already
holds, so a tree that then holds a socketpair across such pids cannot be restored
from its next snapshot. Earlier releases worked around this in a pre-resume hook,
which v0.8.0 removes.

#### Build from Source

```bash
git clone https://github.com/Alex-XJK/waypoint.git
cd waypoint
go build -o waypoint ./cmd/waypoint
# bash_init re-execs inside arbitrary session rootfses, so it must be built
# statically; waypoint refuses a dynamically linked bash_init at session start.
CGO_ENABLED=0 go build -o bash_init ./cmd/bash-init

# Install this pair, Bash completion, and the helper-path configuration
sudo env BIN_DIR="$PWD" ./setup install
```

#### Check Waypoint Version

```bash
sudo waypoint version
# Output: waypoint version v0.8.0
```

You can also run the root-level host check from the setup script after manual
installation:

```bash
sudo ./setup check
```

### Bash Completion (since v0.6.3)

The scripted installation includes Bash completion. In v0.7.0, it also completes
live fork IDs and the `fork-id:/` prefixes used by `cp`, alongside commands, flags,
session/checkpoint IDs, and local paths. Guest file paths and commands remain
user-supplied. See [Installing Waypoint](./docs/INSTALL.md#bash-completion) for
loading the helper in your shell.

## Usage 🗂

The examples below use the installed `waypoint` command with root privileges.
Since v0.7.0, `exec` selects a live fork explicitly, and returning to a checkpoint
creates a new fork with `fork` instead of overwriting the session with `restore`.

### 0. [Optional] Configure Global Settings

You can create a configuration file to set global options. Example content:
```json
{
  "sessions_dir": "/custom/path/waypoint-sessions",
  "session_info_dir": "/custom/path/waypoint-sessions-info",
  "bash_init_src": "/custom/compiled/bash_init",
  "preserve_session_on_cleanup": false,
  "tmpfs_images": false,
  "incremental_dumps": false,
  "full_dump_ratio": 1,
  "max_chain_sets": 128,
  "phase_stats": false,
  "waypoint_log_level": 2,
  "network": "shared"
}
```

Configuration takes effect in the following order of precedence:

1. The direct environment variable `WAYPOINT_SESSIONS_DIR`, `WAYPOINT_SESSION_INFO_DIR`, `WAYPOINT_BASH_INIT_SRC`, `WAYPOINT_PRESERVE_SESSION_ON_CLEANUP`, etc. (if set)
2. Load from configuration file (if exists):
   - Explicit `WAYPOINT_CONFIG` environment variable
   - Binary-side config: `./config.json` (same dir as executable)
   - User config: `$XDG_CONFIG_HOME/waypoint/config.json` or `~/.waypoint/config.json`
   - System config: `/etc/waypoint/config.json`
3. Default settings.

Note: the default `sessions_dir` and `session_info_dir` live under `/tmp`, which is a tmpfs on many distros. Sessions that should survive a reboot (see `suspend`) need both configured onto durable storage.

The optional `tmpfs_images` setting (`WAYPOINT_TMPFS_IMAGES`) writes CRIU images to
tmpfs and flushes them to disk asynchronously; images are not durable until that
flush completes. `phase_stats` (`WAYPOINT_PHASE_STATS`) adds checkpoint/fork timing
breakdowns. Both options default to `false`.

`incremental_dumps` (`WAYPOINT_INCREMENTAL_DUMPS`, default `false`; since v0.8.0)
makes a checkpoint or snapshot of a restored fork write only the memory pages
changed since that restore. The new image references the earlier ones as its
parent chain, so a fork from such a checkpoint reads one image set per link of the
chain. It needs [our CRIU build](#install-criu) and has no effect while
`tmpfs_images` is on. Each restore of such a checkpoint leaves a small image set
under `checkpoints/<ckpt>/next/`, removed together with the session.

With `incremental_dumps` on, Waypoint also decides for every dump whether to extend
the chain or to start a new one with a full dump. It measures from CRIU's own
statistics how much each link of the chain adds to restores and dumps, and takes a
full dump once another link would cost more than the chain's average per snapshot,
so that the long-run time per snapshot stays lowest. `full_dump_ratio`
(`WAYPOINT_FULL_DUMP_RATIO`, default `1`) weighs the estimated extra time of a
full dump in that comparison: `0` makes every dump full, a larger value keeps
chains longer. `max_chain_sets` (`WAYPOINT_MAX_CHAIN_SETS`, default `128`) caps
the chain length regardless. Each checkpoint's metadata records the decision and
its inputs as `chain`, and the `phases` line prints them with `phase_stats` on.
The cost of a full dump is learned from the full dumps of restored trees and
remembered per session and per sessions directory; until one has been measured,
a session prices its first chain from its first dump, which is cheaper, and cuts
that chain early.

`waypoint_log_level` (`WAYPOINT_LOG_LEVEL`, default `2`; since v0.8.0) is the
CRIU log level of every dump and restore, written to `dump.log` in the checkpoint
and `restore.log` in the fork: `0` none, `1` errors, `2` warnings, `3` info, `4`
debug. A failed dump or restore reports its log path and the end of that log.
Levels `3` and `4` log every piece of memory read at every link of a chain, so
raise the level to debug a failure rather than by default.

`network` (`WAYPOINT_NETWORK`) is `shared` (default) or `private`. In `shared`
mode every fork runs in the host network namespace. In `private` mode each fork,
including `main`, gets its own network namespace, so forks of one checkpoint can
all listen on the same port; outbound traffic goes through a
[pasta](https://passt.top) process per fork (package `passt`). A session keeps
the mode it was created with. Private-mode forks can also be connected to each
other across sessions; see [Connect Forks of Different Sessions](#41-connect-forks-of-different-sessions)
and [Multi-Service Projects with Compose Files](#9-multi-service-projects-with-compose-files).
Where SELinux confines pasta (Fedora, for example), it cannot open Waypoint's
network namespaces; `sudo ./setup check` detects this and prints a workaround.

### 1. Initialize Environment

#### 1.1. Initialize with Workspace

Create a managed environment from a root filesystem containing your application.
The example below starts the `main` shell fork; omit `--shell` to prepare only the
filesystem:

```bash
sudo waypoint init /path/to/your/workspace --shell
```

Output:
```
Environment initialized!
Session ID: a1b2c3d4e5f6g7h8
Work in this directory: /tmp/waypoint-sessions/a1b2c3d4e5f6g7h8/work
Shell PID: 1234 [socket: /proc/1234/root/tmp/waypoint-sessions/a1b2c3d4e5f6g7h8/temp/shell_a1b2c3d4e5f6g7h8.sock]

Save the session ID for future operations!
```

**Important**: Save the session ID and use `exec` and `cp` to work with a live fork.
Waypoint stages a copy of the supplied rootfs into the session; later edits to the
source directory are not edits to the running environment. The host-side work
directory is not a live view of every fork.

Special options:

- `--quiet` to output only the session ID and work directory, separated by a comma. (Since v0.2.1)
- `--shell` to start a shell in the managed environment immediately after initialization. (Since v0.5.0)
  - The provided rootfs must contain `/bin/bash`, its ELF loader and shared libraries, and any commands your application uses.

#### 1.2. Build Environment with Dockerfile (since v0.5.0)

You can alternatively build an environment directly with the `build` command, just like a Docker build.
This will set up an environment with the provided Dockerfile and start
the `main` Bash fork in it.

```bash
sudo waypoint build /path/to/your/Dockerfile-directory
```

Output:
```
(Some build output from buildah...)
Environment built successfully!
Session ID: a1b2c3d4e5f6g7h8
Work in this directory: /tmp/waypoint-sessions/a1b2c3d4e5f6g7h8/work
Shell PID: 1234

Save the session ID for future operations!
```

Special options:

- `--quiet` to output only the session ID, work directory, and bash PID, separated by commas.

Since v0.6.3, sessions created with `build` apply the built image's `ENV` and
`WORKDIR` settings instead of silently replacing them with the host defaults.
The invoking host's environment is not passed through wholesale. Managed-shell
unattended settings take precedence over conflicting image values, and
`WAYPOINT_*` variables are reserved for internal use.

> Credit: This `buildah`-based workflow was originally designed by [Tianle Zhou](https://www.linkedin.com/in/tian-le-zhou-99a145221/)
in his TBench integration for v0.2.0.

### 2. Run Your Application

#### 2.1. Execute Shell Commands in a Fork

Initializing with `--shell` (or using `build`) gives you a live, isolated shell
called the `main` fork. You run commands in a fork with `exec`, and the fork
keeps its shell state (cwd, environment variables, background jobs) across calls:

```bash
sudo waypoint exec a1b2c3d4e5f6g7h8 main -- 'cat hello_world.txt'
sudo waypoint exec a1b2c3d4e5f6g7h8 main -- 'cd /app; export ENV_VAR=start'
```

Everything after `--` is one argument: the bash command line, parsed by the
fork's shell as `bash -c` would. Quote the whole command; several arguments are
refused rather than joined. Input bash cannot parse (an unterminated quote or
here-document, an open `if`) is refused with exit status 2 before it reaches the
fork; see [docs/exec-protocol.md](docs/exec-protocol.md#syntax-precheck).
`exec` exits with the command's own exit code. Commands on the same fork
serialize; commands on different forks run concurrently.

Since v0.6.3, managed shell sessions also use unattended defaults for common
pagers, editors, Git authentication, package-management tools, and Python
tooling so automation does not stall on an interactive prompt.

#### 2.2. Copy Files Between the Host and a Fork (since v0.7.0)

Use `cp` to bring preparation files into a running fork or retrieve its results:

```bash
sudo waypoint cp a1b2c3d4e5f6g7h8 ./preparation main:/app/preparation
sudo waypoint cp a1b2c3d4e5f6g7h8 main:/app/result.txt ./result.txt
```

Exactly one endpoint must use `fork-id:/absolute/path`; the other is a host path.
Destinations are exact paths: directory contents merge into the destination
directory, and any other existing entry is replaced rather than followed. Regular
files and directories are supported; source symlinks and special files are not.
Copies preserve file permission bits, but not ownership or timestamps.

> **Warning:** this applies to host destinations too: copying out onto `./results`
when that is a symlink replaces the link instead of writing through it.

### 3. Create Checkpoints

A checkpoint saves a fork's filesystem and memory state as an immutable node in the
session's history. `checkpoint` saves the `main` fork; use `snapshot` to select a
different fork (see section 4).

```bash
sudo waypoint checkpoint a1b2c3d4e5f6g7h8 checkpoint-name
```

Checkpoint IDs must be new names within the session. The legacy `create` command
remains an alias for `checkpoint`; it also always selects `main`.

### 4. Fork and Snapshot

`fork` materializes a live, writable instance from any checkpoint. Fork the same
checkpoint several times to explore divergent branches in parallel — each fork
gets its own private copy-on-write filesystem and its own process tree:

```bash
sudo waypoint fork a1b2c3d4e5f6g7h8 checkpoint-name --id f1
sudo waypoint fork a1b2c3d4e5f6g7h8 checkpoint-name --id f2
```

For a batch of concurrent forks with generated IDs, use `--n`:

```bash
sudo waypoint fork a1b2c3d4e5f6g7h8 checkpoint-name --n 4
```

The command prints each new fork ID. `--id` names a single fork and cannot be
combined with a count greater than one.

`snapshot` seals a live fork's current state into a new checkpoint, then resumes
that fork on fresh writable layers. The checkpoint can itself be forked again,
so the same operations build successive branches of the checkpoint history.
`destroy` tears down a selected fork and discards its unsaved changes:

```bash
sudo waypoint snapshot a1b2c3d4e5f6g7h8 f2 checkpoint-name-2
sudo waypoint destroy a1b2c3d4e5f6g7h8 f1
```

To save a fork without resuming it, add `--park`. The checkpoint remains available
for a later `fork`; `main` cannot be parked:

```bash
sudo waypoint snapshot a1b2c3d4e5f6g7h8 f2 checkpoint-name-3 --park
```

To return to an earlier checkpoint, create another fork from it and direct later
`exec` and `cp` calls to that fork. Existing forks are left intact:

```bash
sudo waypoint fork a1b2c3d4e5f6g7h8 checkpoint-name --id retry
sudo waypoint exec a1b2c3d4e5f6g7h8 retry -- 'echo "Back at the saved state"'
```

#### 4.1. Connect Forks of Different Sessions

In `private` network mode, `--attach <fabric-netns>=<ipv4/prefix>` on `init --shell`,
`build`, or `fork` also connects the new fork, through a veth pair, to the bridge
`br0` in a *fabric*: a network namespace you create and own. Forks attached to one
fabric reach each other directly at their fabric addresses, so a TCP connection
between them is part of each fork's checkpointed state. Give every copy of a fork
the same address on its own fabric, and the connections restore in every copy:

```bash
# One fabric per copy of the system; addresses repeat across fabrics.
sudo ip netns add fab-main && sudo ip -n fab-main link add br0 type bridge && sudo ip -n fab-main link set br0 up
sudo env WAYPOINT_NETWORK=private waypoint init ./web-rootfs --shell --attach /run/netns/fab-main=10.89.0.2/24
sudo env WAYPOINT_NETWORK=private waypoint init ./db-rootfs --shell --attach /run/netns/fab-main=10.89.0.3/24
# ... start db, connect web to 10.89.0.3, snapshot both mains to checkpoint G ...
sudo ip netns add fab-r1 && sudo ip -n fab-r1 link add br0 type bridge && sudo ip -n fab-r1 link set br0 up
sudo waypoint fork <web-session> G --id r1 --attach /run/netns/fab-r1=10.89.0.2/24
sudo waypoint fork <db-session> G --id r1 --attach /run/netns/fab-r1=10.89.0.3/24
```

The fabric's owner assigns addresses and keeps them unique on each fabric; one
fork per `--attach`, so `--n` cannot be combined with it. The fabric subnet must
not overlap the host's networks, which pasta copies into every fork. To snapshot
connected forks consistently, stop traffic on the fabric's bridge (for example
with an nft `bridge` drop rule) while their snapshots run; TCP retransmits what was
dropped, though traffic can stall for a few seconds afterwards. Destroy, park,
suspend, and cleanup remove a fork from its fabric; the fabric itself is never
touched. `scripts/test-fabric.sh` walks the whole flow.

### 5. List Available Sessions, Checkpoints, and Forks

```bash
sudo waypoint list
sudo waypoint list a1b2c3d4e5f6g7h8
sudo waypoint list a1b2c3d4e5f6g7h8 --json
```

Without a session ID, `list` shows all recorded session IDs. With a session ID,
it shows that session's checkpoints and its live forks; add `--json` for the
stable machine-readable shape.

### 6. Inspect System, Session, and Checkpoint Info

```bash
sudo waypoint info
sudo waypoint info a1b2c3d4e5f6g7h8
sudo waypoint info a1b2c3d4e5f6g7h8 checkpoint-name
```

The `info` command prints JSON for system/configuration details, a specific session, or a specific checkpoint.

### 7. Suspend Session

```bash
sudo waypoint suspend a1b2c3d4e5f6g7h8
```

Ends the session's live compute while retaining its checkpoint history. Running
forks are destroyed and their unsaved changes are discarded — `snapshot` a fork
first if you want to keep its latest state. The session stays registered, and
`sudo waypoint fork <session> <checkpoint>` creates a live fork from a saved
checkpoint later.

For use after a reboot, both session directories must be on durable storage
(see section 0), and any tmpfs images must have finished flushing to disk. Check
for teardown or flush warnings before relying on suspension or disk durability.

### 8. Clean Up Session

```bash
sudo waypoint cleanup a1b2c3d4e5f6g7h8
```
If this basic version of the cleanup command fails, **waypoint** will automatically suggest further actions. You can use:

- `--force` to forcefully remove and unmount all related resources.

For debugging, set `preserve_session_on_cleanup` to `true` in the config file, or set `WAYPOINT_PRESERVE_SESSION_ON_CLEANUP=true`. Cleanup will still stop processes and unmount resources, but it will keep the session directory and session registry entry for inspection.

### 9. Multi-Service Projects with Compose Files

`waypoint compose` runs a compose file as a *project*: one session per service,
all in `private` network mode, connected by a project network on which each
service is reachable by its name. A whole project is checkpointed and forked as
one unit, and connections between its services survive both:

```bash
cd my-project                    # holds compose.yaml
sudo waypoint compose up         # or: up -f FILE [-f OVERRIDE] -p NAME
sudo waypoint compose exec my-project main web -- 'curl -s http://api:8000/health'
sudo waypoint compose checkpoint my-project ready
sudo waypoint compose fork my-project ready --n 4      # prints four replica IDs
sudo waypoint compose exec my-project r-1a2b3c4d web -- 'run-episode'
sudo waypoint compose snapshot my-project r-1a2b3c4d step-1 [--park]
sudo waypoint compose list my-project [--json]
sudo waypoint compose destroy my-project r-1a2b3c4d
sudo waypoint compose suspend my-project               # end all replicas, keep checkpoints
sudo waypoint compose cleanup my-project [--force]
```

- A **replica** is one live copy of the whole project: the fork of the same
  name in every service's session. `up` starts replica `main`; `fork` creates
  more from a group checkpoint. Each replica has its own network, and every
  replica gives each service the same address, so a forked service still finds
  the connections it had.
- A **group checkpoint** is a checkpoint of the same name in every service's
  session. While it is taken, traffic between the replica's services is held
  back, so the services' snapshots agree on what was sent and received; TCP
  retransmits what was held, and traffic may pause for about a second after.
  Connections to the outside world (through pasta) are not preserved by a fork.
- The member sessions are ordinary sessions (`compose list` shows their IDs), so
  `waypoint exec`, `cp`, `info`, `list`, `diff`, and `blame` work on them directly. Commands that
  change forks, checkpoints, or the session itself (`fork`, `checkpoint`,
  `snapshot`, `destroy`, `suspend`, `cleanup`) refuse a member session, as does
  `--attach` onto a project's fabric: change a project through `compose`, so
  that its services stay in step. (A lone fork of one service could not restore
  its connections, and one attached to a live replica's fabric would collide
  with that replica's addresses.)

Supported compose settings: `image`, `build` (`context`, `dockerfile`, `args`,
`target`), `command`, `entrypoint` (with the image's `ENTRYPOINT`/`CMD` as
defaults, as in Docker), `environment` (and `env_file`), `working_dir`, and
`depends_on` (start order only). Interpolation, `.env`, overrides, `extends`,
and profiles are handled by [compose-go](https://github.com/compose-spec/compose-go).
Each service's command runs as a background job of its persistent shell, with
output in `/.waypoint/service.log`; its hostname is the service name. Other
settings (`ports`, `volumes`, `healthcheck`, `restart`, extra networks,
resource limits, ...) are reported as warnings and ignored. Two extensions:
`x-waypoint-rootfs: <dir>` on a service uses a directory as its rootfs, as for
`init`, instead of an image; `x-waypoint-subnet: <cidr>` at the top level sets
the project subnet (default `10.89.0.0/24`), which must not overlap the host's
networks. Go 1.24+ programs listen with MPTCP by default, which CRIU cannot
checkpoint; set `GODEBUG=multipathtcp=0` in their `environment`.

## Demo 🎥

- **Waypoint Videos** – Subscribe to the [Waypoint YouTube playlist](https://www.youtube.com/playlist?list=PLQLBrJURYsZQ) for demos and updates.

For executable examples with assertions, run:

```bash
sudo ./scripts/demo.sh
sudo ./scripts/test-search-workflow.sh
```

The demo covers the CLI lifecycle. The search workflow uses an offline Dockerfile
and exercises preparation copies, concurrent candidates, recursive snapshots,
backtracking, result export, and cleanup.

`sudo ./scripts/benchmark.sh` reports how many milliseconds each basic operation
takes on the current host, in both network modes.

## Example Workflow 🧩

### Parallel Forking with a Shell Session

This example assumes the Dockerfile supplies `/app/run-app.sh` and that the host
has a `./preparation` directory to copy into the environment. Replace the example
session ID with the one returned by `build`.

```bash
# Initialize environment using a Dockerfile
sudo waypoint build /home/docker-tasks/context
## (Some build output from buildah...)
## Environment built successfully!
## Session ID: abc123def456
## Work in this directory: /tmp/waypoint-sessions/abc123def456/work
## Shell PID: 123456
##
## Save the session ID for future operations!

# Copy preparation files into main before checkpointing
sudo waypoint cp abc123def456 ./preparation main:/app/preparation

# Build up some hidden shell state in the main fork
sudo waypoint exec abc123def456 main -- 'cd /app; export ENV_VAR=start'

# Checkpoint the main fork into an immutable checkpoint
sudo waypoint checkpoint abc123def456 before-run
## Checkpoint 'before-run' created successfully

# Create two live branches from the same saved state
sudo waypoint fork abc123def456 before-run --id runA
sudo waypoint fork abc123def456 before-run --id runB

# Each fork inherits the state, then runs independently and concurrently
sudo waypoint exec abc123def456 runA -- './run-app.sh --mode fast && export ENV_VAR=finished-A' &
run_a_pid=$!
sudo waypoint exec abc123def456 runB -- './run-app.sh --mode slow && export ENV_VAR=finished-B' &
run_b_pid=$!

# Wait for both CLI calls; each wait reports that command's exit status
wait "$run_a_pid"
wait "$run_b_pid"

sudo waypoint exec abc123def456 runA -- 'echo VALUE: $ENV_VAR PWD: $(pwd)'
## VALUE: finished-A PWD: /app
sudo waypoint exec abc123def456 runB -- 'echo VALUE: $ENV_VAR PWD: $(pwd)'
## VALUE: finished-B PWD: /app

# Snapshot runA's diverged state and continue in a new descendant
sudo waypoint snapshot abc123def456 runA after-run-A
## Fork 'runA' snapshotted as checkpoint 'after-run-A'
sudo waypoint fork abc123def456 after-run-A --id runA-next
sudo waypoint exec abc123def456 runA-next -- 'echo Inherited: $ENV_VAR'
## Inherited: finished-A

# Backtrack independently to the original state
sudo waypoint fork abc123def456 before-run --id retry
sudo waypoint exec abc123def456 retry -- 'echo Original: $ENV_VAR'
## Original: start

# Copy the selected branch's files to the host before cleanup
sudo waypoint cp abc123def456 runA:/app ./results/runA

# Inspect the checkpoint/fork DAG
sudo waypoint list abc123def456

# Clean up when done (kills forks, unmounts overlays, removes the session)
sudo waypoint cleanup abc123def456
```

## Directory Structure 🗃

```
/custom/path/waypoint-sessions/    # Configured sessions directory
    ├── .full-dump-rate.json        # incremental_dumps: full dump time, all sessions
    └── abc123def456/               # A session
        ├── original/               # Session-owned rootfs, shared read-only
        ├── checkpoints/            # Immutable checkpoint DAG nodes
        │   └── before-run/
        │       ├── upper/          # Sealed, immutable filesystem delta
        │       ├── criu/           # CRIU memory image (+ dump.log)
        │       │   └── *.img
        │       ├── next/           # incremental_dumps: one image set per restore
        │       └── restore-stats.jsonl  # incremental_dumps: criu restore times
        ├── forks/                  # Live, mutable fork instances
        │   ├── main/               # The main fork (from init --shell or build)
        │   │   ├── fork.json       # Live fork record
        │   │   └── upper/  work/   # This fork's private CoW layers
        │   ├── runA/
        │   │   ├── fork.json
        │   │   ├── upper/  work/
        │   │   └── restore.log
        │   └── runB/
        ├── metadata/               # Checkpoint metadata
        │   └── before-run.json     # "Metadata" for the before-run checkpoint
        ├── full-dump-rate.json     # incremental_dumps: measured full dump time
        ├── locks/                  # Session/fork flocks
        ├── temp/                   # Main shell startup/restore log
        └── work/                   # Canonical merged mountpoint (per-fork)

/custom/path/waypoint-sessions-info/ # Configured global session registry
    ├── abc123def456.json           # "SessionInfo" for the session above
    └── groups/my-project/          # waypoint compose: project, replica, and checkpoint records
```

The merged `work/` path is mounted separately in each fork's namespace. The shell
control socket uses a canonical path inside that view; host communication resolves
it through the running fork's `/proc/<pid>/root`. Use `cp` to transfer live files
instead of treating the host-side `work/` directory as the selected fork. With
`tmpfs_images` enabled, a checkpoint's `criu` entry is a symlink to its active image
location while images are flushed to disk.

## Technical Details ⌨️

![v0.7.0 Architecture Diagram](./docs/waypoint-v070.drawio.png)

The [v0.6.0 diagram](./docs/waypoint-v060.drawio.png) is kept for reference.

### OverlayFS Initialization

- **Lower Layers**: The session-owned rootfs in `original/` plus the checkpoint chain's sealed upper layers (read-only), with newer layers taking priority
- **Upper Layer**: This fork's private changes (copy-on-write)
- **Work Layer** (`forks/<fork>/work/`): Temporary storage for OverlayFS internal operations
- **Merged View** (`work/`): Combines the fork's upper with the lower layers for the process to see

### Snapshot (fork → checkpoint)

- **CRIU Dump**: Dumps the fork's process memory, file descriptors, and execution state; with `incremental_dumps`, only the memory pages changed since the fork's restore, as a new link of the checkpoint's image chain (since v0.8.0)
- **Seal Upper**: Moves the fork's upper layer into the checkpoint as an immutable, shareable delta
- **Rebase**: Gives the fork fresh upper/work layers stacked on the new checkpoint and resumes it; `--park` keeps only the checkpoint without resuming the fork
- **Metadata Management**: Records the checkpoint's `ParentID` and resolved `LayerIDs` chain

### Fork (checkpoint → live fork)

- **Non-destructive**: The source checkpoint is immutable, so one checkpoint can be forked many times
- **Private Overlay**: Each fork mounts its own overlay (checkpoint layers + a private upper) in its own mount namespace
- **CRIU Restore**: Rebuilds the fork's process tree from the checkpoint's memory image; the command waits for readiness, and different forks can be restored concurrently. With `incremental_dumps`, the restore also starts tracking the pages the fork changes, for its next dump

### Session Isolation
Each session gets:

- Unique randomly generated session ID
- Isolated directory structure
- Checkpoint IDs scoped to the session
- Shared immutable layers with a private writable overlay for each live fork
- A dedicated shell supervisor and process tree for each live fork

Forks use separate filesystem views and process namespaces. By default they
share the host network namespace, and with it one port space. In `private`
network mode each fork has its own network namespace and port space, with every
fork configured identically.

### Terminal Session Management

- **RPC server**: A controlling process that manages a PTY session and listens for commands via Unix domain socket
- **Isolated bash core**: A long-running Bash session supervised by `bash_init`, which enters the fork's filesystem with `pivot_root` and runs as its namespace init
- **RPC-style communication**: The shell supervisor receives commands, forwards them to Bash, and returns output and exit status; a separate completion FIFO keeps control messages out of application output
- **RPC client**: The main waypoint process acts as a client to send commands to the bash server

> Credit: This is an iterated version of the command injection method implemented by 
[Georgios Liargkovas](https://liargkovas.com/) in the v0.4.0 series. It was first designed and trialed by 
[Alex Jiakai Xu](https://alex-xjk.github.io/) in his [pty-rpc-shell](https://github.com/Alex-XJK/pty-rpc-shell) side project.

## Limitations

- Requires root privileges (CRIU and OverlayFS requirement)
- Requires [our CRIU build](#install-criu) since v0.8.0; the stock CRIU package runs with full dumps only and can hand out low pids after a restore
- Linux-specific (depends on CRIU and OverlayFS)
- In the default `shared` network mode, forks share host networking, so services using the same ports conflict; forking a checkpoint that already listens on a port gives no error, but the copies share that port and a fork's connections may reach another fork's server. `private` mode gives each fork its own port space. Network connections may not survive checkpoint/restore
- Exec uses one persistent PTY: stdout/stderr are combined, and output is returned when the command finishes rather than streamed
- A checkpoint captures supported process/filesystem state; it does not provide a full security boundary for untrusted workloads

## Citation

If you use waypoint in academic research, please cite:
```bibtex
@misc{xu2026statefork,
      title={StateFork: Branchable Infrastructure for Agent Exploration},
      author={Jiakai Xu and Tianle Zhou and Georgios Liargkovas and Danielle Gillai and Ruizhe Fu and Patrick Shen and Eugene Wu and Kostis Kaffes},
      year={2026},
      eprint={2609.38648},
      archivePrefix={arXiv},
      primaryClass={cs.OS},
      url={https://arxiv.org/abs/2609.38648}
}
```
