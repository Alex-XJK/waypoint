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
	"sort"
	"strings"
	"testing"
	"time"
)

type fsDiffBenchResult struct {
	NumRuns  int     `json:"num_runs"`
	AvgWaypointMS float64 `json:"average_waypoint_ms"`
	MedWaypointMS float64 `json:"median_waypoint_ms"`
	AvgGNUMS     float64 `json:"average_gnu_ms"`
	MedGNUMS     float64 `json:"median_gnu_ms"`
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
	numRuns := fs.Int("runs", 5, "Number of runs to average")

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

	// Warm results: one warm up for each with output, then alternate *numRuns measured runs for cache effects.
	_, warmWaypointErr := runWaypointDiff(manager, d, normalizedTargetDir, true)
	if warmWaypointErr != nil {
		return fmt.Errorf("run Waypoint diff: %w", warmWaypointErr)
	}
	_, warmGNUErr := runGNUDiff(d, true)
	if warmGNUErr != nil {
		return fmt.Errorf("run GNU diff: %w", warmGNUErr)
	}
	var fsDurs []time.Duration
	var gnuDurs []time.Duration
	for i := 0; i < *numRuns; i++ {
		fsDuration, waypointErr := runWaypointDiff(manager, d, normalizedTargetDir, false)
		if waypointErr != nil {
			return fmt.Errorf("run Waypoint diff: %w", waypointErr)
		}
		fsDurs = append(fsDurs, fsDuration)

		gnuDuration, gnuErr := runGNUDiff(d, false)
		if gnuErr != nil {
			return fmt.Errorf("run GNU diff: %w", gnuErr)
		}
		gnuDurs = append(gnuDurs, gnuDuration)
	}

	// get average and mean
	averageMs := func(durs []time.Duration) float64 {
		var total time.Duration
		for _, dur := range durs {
			total += dur
		}
		return float64(total.Nanoseconds()) / float64(len(durs)) / 1e6
	}
	medianMs := func(durs []time.Duration) float64 {
		n := len(durs)
		if n == 0 {
			return 0
		}
		sorted := make([]time.Duration, n)
		copy(sorted, durs)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i] < sorted[j]
		})
		if n%2 == 1 {
			return float64(sorted[n/2].Nanoseconds()) / 1e6
		}
		return float64((sorted[n/2-1]+sorted[n/2]).Nanoseconds()) / 2e6
	}

	// Write out timing result in ms
	result := fsDiffBenchResult{
		NumRuns: *numRuns,
		AvgWaypointMS: averageMs(fsDurs),
		MedWaypointMS: medianMs(fsDurs),
		AvgGNUMS:     averageMs(gnuDurs),
		MedGNUMS:     medianMs(gnuDurs),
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

func runWaypointDiff(manager *Manager, d *DiffFS, normalizedTargetDir string, warmup bool) (time.Duration, error) {
	
	start := time.Now()
	result, err := manager.getFSDiff(d, normalizedTargetDir)
	fsDuration := time.Since(start)

	if err != nil {
		return 0, fmt.Errorf("getFSDiff: %w", err)
	}

	if warmup {
		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return 0, fmt.Errorf("marshal diff result: %w", err)
		}
		if _, err := os.Stderr.Write(append(data, '\n')); err != nil {
			return 0, fmt.Errorf("write diff result to stderr: %w", err)
		}
	}

	return fsDuration, nil
}

func runGNUDiff(d *DiffFS, warmup bool) (time.Duration, error) {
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