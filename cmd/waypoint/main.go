package main

// waypoint: A lightweight process checkpointing and restoration tool
//
// GitHub Repository: https://github.com/Alex-XJK/waypoint.git
// Designed and developed by Alex Jiakai Xu (https://alex-xjk.github.io/), DAPLab @ Columbia University (https://daplab.cs.columbia.edu/)

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/Alex-XJK/waypoint/pkg/waypoint"
)

var Version = "v0.8.2-dev"

// printExecResult writes the command output to stdout and exits with the
// command's own exit code.
func printExecResult(result *waypoint.ExecResult) {
	fmt.Print(result.Output)
	if result.Output != "" && !strings.HasSuffix(result.Output, "\n") {
		fmt.Println()
	}
	if result.TimedOut {
		fmt.Fprintln(os.Stderr, "Error: command timed out")
	}
	if result.ExitCode != 0 {
		os.Exit(result.ExitCode)
	}
}

// chainTokens is the image chain part of a checkpoint's phases line.
func chainTokens(c *waypoint.ChainInfo) string {
	if c == nil {
		return ""
	}
	return " " + c.String()
}

// execUsage is the usage line for `exec`.
const execUsage = "Usage: exec <session> <fork-id> -- '<bash command line>'"

// parseExecCommand returns the bash command line from the arguments after
// `exec <session> <fork-id> --`. Exactly one argument is accepted; several
// are refused rather than joined, which would lose the caller's quoting.
func parseExecCommand(rest []string) (string, error) {
	switch len(rest) {
	case 0:
		return "", fmt.Errorf("%s\n       exec takes one argument after --: the bash command line", execUsage)
	case 1:
		return rest[0], nil
	default:
		return "", fmt.Errorf("exec takes one command string; got %d arguments\n"+
			"       Quote the whole command so the fork's shell parses it: -- %s",
			len(rest), shellQuote(strings.Join(rest, " ")))
	}
}

// shellQuote renders s as one POSIX single-quoted word, for the hint above.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runExec runs command in the fork and exits with the command's status.
// A syntax error is reported on stderr with exit status 2, as bash does.
func runExec(sessionID, forkID, command string) {
	manager, err := waypoint.LoadManager(sessionID)
	if err != nil {
		fmt.Printf("Error loading session: %v\n", err)
		os.Exit(1)
	}
	result, err := manager.ExecuteForkCommand(forkID, command)
	if errors.Is(err, waypoint.ErrCommandSyntax) {
		fmt.Fprintf(os.Stderr, "waypoint exec: %v\n", err)
		os.Exit(2)
	}
	if err != nil {
		fmt.Printf("Error executing command: %v\n", err)
		os.Exit(1)
	}
	printExecResult(result)
}

type forkResult struct {
	fork *waypoint.Fork
	err  error
}

// forkCheckpointsConcurrently starts every requested materialization at once
// and stores each result in its request slot so callers can print stable output.
func forkCheckpointsConcurrently(count int, create func(int) (*waypoint.Fork, error)) []forkResult {
	results := make([]forkResult, count)
	var wg sync.WaitGroup
	wg.Add(count)
	for i := range results {
		go func(i int) {
			defer wg.Done()
			results[i].fork, results[i].err = create(i)
		}(i)
	}
	wg.Wait()
	return results
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: waypoint <command> [args...]")
		fmt.Println()
		fmt.Println("Session commands:")
		fmt.Println("  init <work-directory> [--quiet] [--shell]    - Initialize environment")
		fmt.Println("  build <dockerfile-directory> [--quiet]       - Build environment from Dockerfile")
		fmt.Println("  suspend <session>                            - End all live forks; keep checkpoints on disk")
		fmt.Println("  cleanup <session> [--force]                  - Clean up session")
		fmt.Println()
		fmt.Println("Checkpoint and fork commands:")
		fmt.Println("  checkpoint <session> <checkpoint-id>         - Snapshot main fork")
		fmt.Println("  fork <session> <checkpoint-id> [--id ID] [--n K] - Materialize live fork(s)")
		fmt.Println("  snapshot <session> <fork-id> <checkpoint-id> [--park] - Snapshot a live fork (--park: don't resume it)")
		fmt.Println("  destroy <session> <fork-id>                  - Destroy a live fork")
		fmt.Println("  delete <session> <checkpoint-id>             - Delete a checkpoint; its files go once nothing uses them")
		fmt.Println()
		fmt.Println("Fork access commands:")
		fmt.Println("  exec <session> <fork-id> -- '<command>'      - Run one bash command line in a fork")
		fmt.Println("  cp <session> <source> <destination>          - Copy host path <-> fork-id:/path")
		fmt.Println()
		fmt.Println("Status commands:")
		fmt.Println("  list <session> [--json]                      - List checkpoints and forks")
		fmt.Println("  info [session [checkpoint-id]]               - Show system, session, or checkpoint info")
		fmt.Println("  version                                      - Show version")
		fmt.Println()
		fmt.Println("Analysis commands:")
		fmt.Println("  diff <session> <checkpoint-id> <checkpoint-id> [--dir D] - Show diff between two checkpoints (--dir: restrict to directory D)")
		fmt.Println("  blame <session> <checkpoint-id> <path>... [--paths-from FILE|-] - Show the checkpoint that introduced each line of paths at a checkpoint")
		fmt.Println()
		fmt.Printf("Version: %s, DAPLab\n", Version)
		os.Exit(1)
	}

	switch os.Args[1] {
	case "__waypoint_restore_fork_child":
		if err := waypoint.RunForkRestoreChildFromArgs(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}

	case "__waypoint_flush_images":
		if err := waypoint.RunImageFlushFromArgs(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}

	case "init":
		if len(os.Args) < 3 {
			fmt.Println("Usage: init <work-directory> [--quiet] [--shell]")
			fmt.Println("  --shell: Start a shell in the initialized environment after setup")
			os.Exit(1)
		}
		workDir := os.Args[2]

		// Parse flags
		quiet := false
		shell := false

		for i := 3; i < len(os.Args); i++ {
			arg := os.Args[i]
			switch arg {
			case "--quiet":
				quiet = true
			case "--shell":
				shell = true
			default:
				fmt.Printf("Error: unknown flag: %s\n", arg)
				os.Exit(1)
			}
		}

		// Create a new manager with a random session
		manager, sessionID, err := waypoint.NewManagerWithSession()
		if err != nil {
			fmt.Printf("Error creating session: %v\n", err)
			os.Exit(1)
		}

		stagedDir, err := manager.StageEnvironment(workDir)
		if err != nil {
			fmt.Printf("Error staging environment: %v\n", err)
			os.Exit(1)
		}
		overlayPath, err := manager.InitEnvironment(stagedDir)
		if err != nil {
			fmt.Printf("Error initializing environment: %v\n", err)
			os.Exit(1)
		}

		shellPid := 0
		socketPath := ""
		if shell {
			shellPid, socketPath, err = manager.StartShell(overlayPath)
			if err != nil {
				fmt.Printf("Error starting shell: %v\n", err)
				os.Exit(1)
			}
		}

		if quiet {
			fmt.Printf("%s,%s\n", sessionID, overlayPath)
		} else {
			fmt.Printf("Environment initialized!\n")
			fmt.Printf("Session ID: %s\n", sessionID)
			fmt.Printf("Work in this directory: %s\n", overlayPath)
			if shell {
				fmt.Printf("Shell PID: %d [socket: %s]\n", shellPid, socketPath)
			}
			fmt.Printf("\nSave the session ID for future operations!\n")
		}

	case "build":
		if len(os.Args) < 3 {
			fmt.Println("Usage: build <dockerfile-directory> [--quiet]")
			os.Exit(1)
		}
		dockerfileDir := os.Args[2]

		// Parse flags
		quiet := false

		for i := 3; i < len(os.Args); i++ {
			arg := os.Args[i]
			switch arg {
			case "--quiet":
				quiet = true
			default:
				fmt.Printf("Error: unknown flag: %s\n", arg)
				os.Exit(1)
			}
		}

		// Create a new manager with a random session
		manager, sessionID, err := waypoint.NewManagerWithSession()
		if err != nil {
			fmt.Printf("Error creating session: %v\n", err)
			os.Exit(1)
		}

		overlayPath, bashPid, err := manager.BuildEnvironment(dockerfileDir, quiet)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error building image: %v\n", err)
			os.Exit(1)
		}

		if quiet {
			fmt.Printf("%s,%s,%d\n", sessionID, overlayPath, bashPid)
		} else {
			fmt.Printf("Environment built successfully!\n")
			fmt.Printf("Session ID: %s\n", sessionID)
			fmt.Printf("Work in this directory: %s\n", overlayPath)
			fmt.Printf("Shell PID: %d\n", bashPid)
			fmt.Printf("\nSave the session ID for future operations!\n")
		}

	case "checkpoint":
		if len(os.Args) != 4 {
			fmt.Println("Usage: checkpoint <session> <checkpoint-id>")
			os.Exit(1)
		}
		sessionID := os.Args[2]
		checkpointID := os.Args[3]

		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}

		ckpt, err := manager.SnapshotFork(waypoint.MainForkID, checkpointID)
		if err != nil {
			fmt.Printf("Error creating checkpoint: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Checkpoint '%s' created successfully\n", checkpointID)
		if ckpt.Metadata != nil && ckpt.Metadata.Snapshot != nil {
			fmt.Printf("phases %s%s\n", ckpt.Metadata.Snapshot, chainTokens(ckpt.Metadata.Chain))
		}

	case "fork":
		if len(os.Args) < 4 {
			fmt.Println("Usage: fork <session> <checkpoint-id> [--id ID] [--n K]")
			os.Exit(1)
		}
		sessionID := os.Args[2]
		checkpointID := os.Args[3]
		count := 1
		forkID := ""
		for i := 4; i < len(os.Args); i++ {
			switch os.Args[i] {
			case "--id":
				if i+1 >= len(os.Args) {
					fmt.Println("Error: --id requires a value")
					os.Exit(1)
				}
				forkID = os.Args[i+1]
				i++
			case "--n":
				if i+1 >= len(os.Args) {
					fmt.Println("Error: --n requires a value")
					os.Exit(1)
				}
				parsed, err := strconv.Atoi(os.Args[i+1])
				if err != nil || parsed <= 0 {
					fmt.Printf("Invalid fork count: %s\n", os.Args[i+1])
					os.Exit(1)
				}
				count = parsed
				i++
			default:
				fmt.Printf("Error: unknown flag: %s\n", os.Args[i])
				os.Exit(1)
			}
		}
		if forkID != "" && count != 1 {
			fmt.Println("Error: --id can only be used when creating one fork")
			os.Exit(1)
		}

		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}
		results := forkCheckpointsConcurrently(count, func(_ int) (*waypoint.Fork, error) {
			spec := waypoint.ForkSpec{}
			if forkID != "" {
				spec.ID = forkID
			}
			return manager.ForkCheckpoint(checkpointID, spec)
		})
		failed := false
		for _, result := range results {
			if result.err != nil {
				fmt.Printf("Error creating fork: %v\n", result.err)
				failed = true
				continue
			}
			f := result.fork
			line := fmt.Sprintf("%s pid=%d socket=%s duration=%s", f.ID, f.PID, f.SocketPath, f.RestoreDuration)
			if f.RestoreBreakdown != nil {
				line += " " + f.RestoreBreakdown.String()
			}
			fmt.Println(line)
		}
		if failed {
			os.Exit(1)
		}

	case "destroy":
		if len(os.Args) != 4 {
			fmt.Println("Usage: destroy <session> <fork-id>")
			os.Exit(1)
		}
		sessionID := os.Args[2]
		forkID := os.Args[3]

		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}
		if err := manager.DestroyFork(forkID); err != nil {
			fmt.Printf("Error destroying fork: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Fork '%s' destroyed successfully\n", forkID)

	case "delete":
		if len(os.Args) != 4 {
			fmt.Println("Usage: delete <session> <checkpoint-id>")
			os.Exit(1)
		}
		sessionID := os.Args[2]
		checkpointID := os.Args[3]

		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}
		refs, err := manager.DeleteCheckpoint(checkpointID)
		if err != nil {
			fmt.Printf("Error deleting checkpoint: %v\n", err)
			os.Exit(1)
		}
		if refs == nil {
			fmt.Printf("Checkpoint '%s' deleted\n", checkpointID)
			break
		}
		fmt.Printf("Checkpoint '%s' marked as deleted; its files are removed once nothing uses them\n", checkpointID)
		fmt.Printf("  in use by %s\n", refs)

	case "snapshot":
		park := false
		args := []string{}
		for _, a := range os.Args[2:] {
			if a == "--park" {
				park = true
			} else {
				args = append(args, a)
			}
		}
		if len(args) != 3 {
			fmt.Println("Usage: snapshot <session> <fork-id> <checkpoint-id> [--park]")
			os.Exit(1)
		}
		sessionID, forkID, checkpointID := args[0], args[1], args[2]

		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}
		var ckpt *waypoint.Checkpoint
		if park {
			ckpt, err = manager.ParkFork(forkID, checkpointID)
		} else {
			ckpt, err = manager.SnapshotFork(forkID, checkpointID)
		}
		if err != nil {
			fmt.Printf("Error snapshotting fork: %v\n", err)
			os.Exit(1)
		}
		if park {
			fmt.Printf("Fork '%s' parked as checkpoint '%s'\n", forkID, checkpointID)
		} else {
			fmt.Printf("Fork '%s' snapshotted as checkpoint '%s'\n", forkID, checkpointID)
		}
		if ckpt.Metadata != nil && ckpt.Metadata.Snapshot != nil {
			fmt.Printf("phases %s%s\n", ckpt.Metadata.Snapshot, chainTokens(ckpt.Metadata.Chain))
		}

	case "exec":
		if len(os.Args) < 5 || os.Args[4] != "--" {
			fmt.Println(execUsage)
			os.Exit(1)
		}
		command, err := parseExecCommand(os.Args[5:])
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		runExec(os.Args[2], os.Args[3], command)

	case "list":
		if len(os.Args) == 2 {
			sessions, err := waypoint.ListSessions()
			if err != nil {
				fmt.Printf("Error listing sessions: %v\n", err)
				os.Exit(1)
			}
			if len(sessions) == 0 {
				fmt.Println("No sessions found")
			} else {
				fmt.Println("Available sessions:")
				for _, session := range sessions {
					fmt.Printf("  %s\n", session)
				}
			}
			break
		}

		sessionID := os.Args[2]
		asJSON := false
		for i := 3; i < len(os.Args); i++ {
			switch os.Args[i] {
			case "--json":
				asJSON = true
			default:
				fmt.Printf("Error: unknown flag: %s\n", os.Args[i])
				os.Exit(1)
			}
		}

		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}

		listing, err := manager.ListSession()
		if err != nil {
			fmt.Printf("Error listing session: %v\n", err)
			os.Exit(1)
		}
		if asJSON {
			data, err := json.MarshalIndent(listing, "", "  ")
			if err != nil {
				fmt.Printf("Error encoding listing: %v\n", err)
				os.Exit(1)
			}
			fmt.Println(string(data))
			break
		}
		if len(listing.Checkpoints) == 0 {
			fmt.Println("No checkpoints found")
		} else {
			fmt.Println("Checkpoints:")
			for _, cp := range listing.Checkpoints {
				fmt.Printf("  %s parent=%s status=%s layers=%s\n", cp.ID, cp.ParentID, cp.Status, strings.Join(cp.LayerIDs, ","))
			}
		}
		if len(listing.Forks) > 0 {
			fmt.Println("Live forks:")
			for _, f := range listing.Forks {
				fmt.Printf("  %s checkpoint=%s status=%s pid=%d socket=%s\n", f.ID, f.BaseCheckpointID, f.Status, f.PID, f.SocketPath)
			}
		}

	case "suspend":
		if len(os.Args) != 3 {
			fmt.Println("Usage: suspend <session>")
			os.Exit(1)
		}
		manager, err := waypoint.LoadManager(os.Args[2])
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}
		if err := manager.Suspend(); err != nil {
			fmt.Printf("Error suspending session: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Session '%s' suspended; checkpoints remain on disk — `waypoint fork` any of them to resume\n", os.Args[2])

	case "cleanup":
		if len(os.Args) < 3 {
			fmt.Println("Usage: cleanup <session> [--force]")
			os.Exit(1)
		}
		sessionID := os.Args[2]

		force := false
		for i := 3; i < len(os.Args); i++ {
			switch os.Args[i] {
			case "--force":
				force = true
			default:
				fmt.Printf("Error: unknown flag: %s\n", os.Args[i])
				os.Exit(1)
			}
		}

		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}

		if force {
			if err := manager.CleanupForce(); err != nil {
				fmt.Printf("Error cleaning up session forcefully: %v\n", err)
				os.Exit(1)
			}
		} else {
			if err := manager.CleanupInteractive(); err != nil {
				fmt.Printf("Error cleaning up session: %v\n", err)
				fmt.Printf("Try: sudo waypoint cleanup %s --force\n", sessionID)
				os.Exit(1)
			}
		}
		fmt.Printf("Session '%s' cleaned up successfully\n", sessionID)

	case "info":
		if len(os.Args) > 4 {
			fmt.Println("Usage: info [session [checkpoint-id]]")
			os.Exit(1)
		}
		if err := printInfo(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "Error collecting info: %v\n", err)
			os.Exit(1)
		}

	case "cp":
		if len(os.Args) != 5 {
			fmt.Println("Usage: cp <session> <host-path> <fork-id>:/<path>")
			fmt.Println("       cp <session> <fork-id>:/<path> <host-path>")
			os.Exit(1)
		}
		sessionID := os.Args[2]
		source, err := parseCopyEndpoint(os.Args[3])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error copying: %v\n", err)
			os.Exit(1)
		}
		destination, err := parseCopyEndpoint(os.Args[4])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error copying: %v\n", err)
			os.Exit(1)
		}

		if err := runCopy(sessionID, source, destination); err != nil {
			fmt.Fprintf(os.Stderr, "Error copying: %v\n", err)
			os.Exit(1)
		}

	case "diff":
		if len(os.Args) < 5 {
			fmt.Println("Usage: diff <session> <checkpoint-id> <checkpoint-id> [--dir D]")
			os.Exit(1)
		}
		sessionID := os.Args[2]
		ckptIDFirst := os.Args[3]
		ckptIDSecond := os.Args[4]
		targetDir := ""

		// TODO: prevent duplicate of same flag? eg. --dir app --dir home (list/fork don't handle this either)
		for i := 5; i < len(os.Args); i++ {
			switch os.Args[i] {
			case "--dir":
				if i+1 >= len(os.Args) {
					fmt.Println("Error: --dir requires a value")
					os.Exit(1)
				}
				targetDir = os.Args[i+1]
				i++
			default:
				fmt.Printf("Error: unknown flag: %s\n", os.Args[i])
				os.Exit(1)
			}
		}

		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}
		if err := manager.PrintDiff(ckptIDFirst, ckptIDSecond, targetDir); err != nil {
			fmt.Printf("Error on diff: %v\n", err)
			os.Exit(1)
		}

	case "blame":
		if len(os.Args) < 5 {
			fmt.Println("Usage: blame <session> <checkpoint-id> <path>... [--paths-from FILE|-]")
			os.Exit(1)
		}
		sessionID := os.Args[2]
		ckptID := os.Args[3]
		paths := []string{}
		pathsFrom := ""

		// Arguments that are not flags are paths.
		for i := 4; i < len(os.Args); i++ {
			switch arg := os.Args[i]; {
			case arg == "--paths-from":
				if i+1 >= len(os.Args) || os.Args[i+1] == "" {
					fmt.Println("Error: --paths-from requires a value")
					os.Exit(1)
				}
				pathsFrom = os.Args[i+1]
				i++
			case strings.HasPrefix(arg, "--"):
				fmt.Printf("Error: unknown flag: %s\n", arg)
				os.Exit(1)
			default:
				paths = append(paths, arg)
			}
		}

		if err := runBlame(sessionID, ckptID, paths, pathsFrom); err != nil {
			fmt.Printf("Error on blame: %v\n", err)
			os.Exit(1)
		}

	case "version", "--version", "-v":
		fmt.Printf("waypoint version %s\n", Version)

	default:
		fmt.Printf("Unknown command: %s\n", os.Args[1])
		os.Exit(1)
	}
}
