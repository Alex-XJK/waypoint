package waypoint

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type fsDiffBenchResult struct {
	WaypointMS float64 `json:"waypoint_ms"`
	WriteWaypointMS    float64 `json:"write_waypoint_ms"`
	GNUMS     float64 `json:"gnu_ms"`
}

// TestFSDiffServe runs as a small helper process.
//
// It needs access to unexported Waypoint methods. 
// It does not create checkpoints or spawn child processes.
func TestFSDiffServe(t *testing.T) {
	if testing.Short() {
		t.Skip("filesystem diff helper")
	}

	args := argsAfterDoubleDash(os.Args)
	if len(args) == 0 || args[0] != "serve" {
		t.Skip("not running as filesystem diff helper")
	}

	if err := serveFSDiff(args[1:]); err != nil {
		t.Fatal(err)
	}
}

func argsAfterDoubleDash(args []string) []string {
	for i, arg := range args {
		if arg == "--" {
			return args[i+1:]
		}
	}
	return nil
}

func serveFSDiff(args []string) error {
	fs := flag.NewFlagSet("fsdiff-bench", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	sessionID := fs.String("session", "", "Waypoint session ID")
	leftID := fs.String("left", "A", "Left checkpoint ID")
	rightID := fs.String("right", "B", "Right checkpoint ID")
	targetDir := fs.String("target", "/", "Target directory")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if *sessionID == "" {
		return fmt.Errorf("missing --session")
	}

	// Load the session created by the normal Waypoint CLI.
	manager, err := LoadManager(*sessionID)
	if err != nil {
		return fmt.Errorf("load session %q: %w", *sessionID, err)
	}

	normalizedTargetDir, err := normalizeTargetDir(*targetDir)
	if err != nil {
		return fmt.Errorf("normalize target directory: %w", err)
	}

	// Set up the two checkpoint filesystem views.
	d, cachedData, err := manager.setupDiffFS(
		*leftID,
		*rightID,
		normalizedTargetDir,
	)
	if err != nil {
		return fmt.Errorf("setup diff filesystem: %w", err)
	}
	if cachedData != nil {
		d.close()
		return fmt.Errorf("unexpected cached diff data")
	}

	// Keep the mounts alive until Bash sends "cleanup" or closes stdin.
	defer d.close()

	// One warm up before each measured run for cache effects.
	// WAYPOINT DIFF
	_, _, warmWaypointErr := runWaypointDiff(manager, d, normalizedTargetDir, false)
	if warmWaypointErr != nil {
		return fmt.Errorf("run Waypoint diff: %w", warmWaypointErr)
	}
	fsDuration, writeDuration, waypointErr := runWaypointDiff(manager, d, normalizedTargetDir, true)
	if waypointErr != nil {
		return fmt.Errorf("run Waypoint diff: %w", waypointErr)
	}

	// UNIX DIFF
	_, warmUnixErr := runUnixDiff(d, true)
	if warmUnixErr != nil {
		return fmt.Errorf("run UNIX diff: %w", warmUnixErr)
	}
	unixDuration, unixErr := runUnixDiff(d, false)
	if unixErr != nil {
		return fmt.Errorf("run UNIX diff: %w", unixErr)
	}

	// Write out timing result
	result := fsDiffBenchResult{
		WaypointMS: float64(fsDuration.Nanoseconds()) / 1e6,
		WriteWaypointMS:    float64(writeDuration.Nanoseconds()) / 1e6,
		GNUMS:     float64(unixDuration.Nanoseconds()) / 1e6,
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return fmt.Errorf("write helper result: %w", err)
	}

	// Wait for Bash to finish running its other baselines.
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		command := strings.TrimSpace(scanner.Text())
		if command == "cleanup" {
			return nil
		}
		return fmt.Errorf("unexpected helper command %q", command)
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read helper command: %w", err)
	}

	// EOF also triggers deferred unmounting.
	return nil
}

func runWaypointDiff(manager *Manager, d *DiffFS, normalizedTargetDir string, measureWrite bool) (time.Duration, time.Duration, error) {
	
	start := time.Now()
	result, err := manager.getFSDiff(d, normalizedTargetDir)
	fsDuration := time.Since(start)

	if err != nil {
		return 0, 0, fmt.Errorf("getFSDiff: %w", err)
	}

	writeDuration := time.Duration(0)
	if measureWrite {
		start = time.Now()
		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return 0, 0, fmt.Errorf("marshal diff result: %w", err)
		}
		if _, err := os.Stderr.Write(append(data, '\n')); err != nil {
			return 0, 0, fmt.Errorf("write diff result to stderr: %w", err)
		}
		writeDuration = time.Since(start)
	}

	return fsDuration, writeDuration, nil
}

func runUnixDiff(d *DiffFS, warmup bool) (time.Duration, error) {
	unixCmd := exec.Command(
		"diff",
		"-qr",
		"--no-dereference",
		d.leftMountPoint,
		d.rightMountPoint,
	)
	// if warmup, print out results, otherwise discard
	if warmup {
		unixCmd.Stdout = os.Stderr
		unixCmd.Stderr = os.Stderr
	} else {
		unixCmd.Stdout = io.Discard
		unixCmd.Stderr = io.Discard 
	}
	start := time.Now()
	err := unixCmd.Run()
	unixDuration := time.Since(start)

	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return 0, fmt.Errorf("GNU diff failed: %w", err)
		}
	}
	return unixDuration, nil
}