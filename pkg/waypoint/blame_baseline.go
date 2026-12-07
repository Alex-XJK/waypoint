package waypoint

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// BenchGitLog is the git baseline for blame
//
// It builds a throwaway git history with one commit per checkpoint in the
// ancestry chain (the original directory first, then each layer in LayerIDs),
// where each commit holds only the target path as it looks in that
// checkpoint's merged view. It then runs `git log -p` on that path and prints
// the raw output to stdout. Commit messages are the checkpoint IDs.
func (m *Manager) BenchGitLog(ckptID, path string) error {
	if err := validateCheckpointID(ckptID); err != nil {
		return fmt.Errorf("invalid checkpoint ID %s: %w", ckptID, err)
	}
	metadata, err := m.loadMetadata(ckptID)
	if err != nil {
		return fmt.Errorf("failed to read metadata for checkpoint %s: %w", ckptID, err)
	}
	if metadata.Status != CheckpointStatusReady {
		return fmt.Errorf("checkpoint %s is not ready (status: %s)", ckptID, metadata.Status)
	}
	normalizedTargetPath, err := normalizePath(path)
	if err != nil {
		return err
	}
	// normalizePath returns "/test.txt"; git pathspecs need it relative to the view root.
	target := strings.TrimPrefix(normalizedTargetPath, "/")

	ckptIDs := append([]string(nil), metadata.LayerIDs...)
	originalDir := metadata.OriginalDir
	if originalDir == "" {
		originalDir = m.originalDir
	}
	ckptsDir := m.checkpointsDir()

	// Use the session's diffs dir as a scratch space: mount point, bare repo and index.
	// For benchmark purposes only, so nothing here is kept, no handling of interaction with diff command
	base := m.diffsDir()
	if err := os.MkdirAll(base, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", base, err)
	}
	scratch, err := os.MkdirTemp(base, "gitlog-")
	if err != nil {
		return err
	}
	scratch, err = filepath.Abs(scratch)
	if err != nil {
		return err
	}
	mountPoint := filepath.Join(scratch, "mnt")
	gitDir := filepath.Join(scratch, "gitrepo")
	indexFile := filepath.Join(scratch, "index")
	if err := os.Mkdir(mountPoint, 0o755); err != nil {
		os.RemoveAll(scratch)
		return err
	}

	// Never RemoveAll while something might still be mounted under scratch.
	keepScratch := false
	defer func() {
		if !keepScratch {
			os.RemoveAll(scratch)
		}
	}()

	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_INDEX_FILE="+indexFile,
		"GIT_AUTHOR_NAME=bench", "GIT_AUTHOR_EMAIL=bench@localhost",
		"GIT_COMMITTER_NAME=bench", "GIT_COMMITTER_EMAIL=bench@localhost",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2000-01-01T00:00:00Z",
		"LC_ALL=C",
	)

	// run executes git against the scratch repo and returns raw stdout.
	// With a work tree, git runs inside it so the pathspec is relative to its root.
	run_count := 0
	run := func(workTree string, args ...string) ([]byte, error) {
		full := []string{"--git-dir=" + gitDir}
		dir := scratch
		if workTree != "" {
			full = append(full, "--work-tree="+workTree)
			dir = workTree
		}
		full = append(full, args...)
		cmd := exec.Command("git", full...)
		cmd.Dir = dir
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		run_count++
		return stdout.Bytes(), nil
	}

	if out, err := exec.Command("git", "init", "-q", "--bare", gitDir).CombinedOutput(); err != nil {
		return fmt.Errorf("git init: %w: %s", err, strings.TrimSpace(string(out)))
	}
	for _, kv := range [][2]string{
		{"core.bare", "false"},    // allow add/rm with an explicit --work-tree
		{"core.compression", "0"}, // same cheap-build settings as the diff baseline
		{"core.excludesFile", "/dev/null"},
	} {
		if _, err := run("", "config", kv[0], kv[1]); err != nil {
			return err
		}
	}

	// presentInView reports whether anything exists at the target path in the
	// view rooted at root. It only lstat's the full path; what kind of thing is
	// there (file, symlink, directory, symlinked parent) is left to git, so the
	// baseline does not re-implement Waypoint's lookup rules.
	presentInView := func(root string) (bool, error) {
		_, err := os.Lstat(filepath.Join(root, target))
		if err == nil {
			return true, nil
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			return false, nil
		}
		return false, err
	}

	parent := ""
	prevTree := ""
	rootCommit := ""
	// commitView records the target's state in workTree as a commit chained to
	// the previous one. Checkpoints that don't change the file are skipped.
	commitView := func(id, workTree string) error {
		present, err := presentInView(workTree)
		if err != nil {
			return err
		}
		if present {
			_, err = run(workTree, "add", "-f", "--", target)
		} else {
			_, err = run(workTree, "rm", "--cached", "-q", "--ignore-unmatch", "--", target)
		}
		if err != nil {
			return err
		}
		out, err := run("", "write-tree")
		if err != nil {
			return err
		}
		tree := strings.TrimSpace(string(out))
		if tree == prevTree && parent != "" {
			return nil // file unchanged in this layer, skip it
		}
		prevTree = tree
		args := []string{"commit-tree", tree, "-m", id}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		out, err = run("", args...)
		if err != nil {
			return err
		}
		commit := strings.TrimSpace(string(out))
		if parent == "" {
			rootCommit = commit
		}
		if _, err := run("", "update-ref", "refs/heads/chain", commit); err != nil {
			return err
		}
		parent = commit
		return nil
	}

	// Commit the original directory
	if err := commitView("original", originalDir); err != nil {
		return err
	}

	// Each later checkpoint: mount the view made of the first i layers.
	// Mount is removed after the commit, so mountpoint is reused.
	// ckptIDs is ordered oldest to newest; overlayLowerDirs inverts that so the
	// newest layer has priority.
	var mountTime time.Duration
	var commitTime time.Duration
	for i := 1; i <= len(ckptIDs); i++ {
		lowers := overlayLowerDirs(ckptsDir, ckptIDs[:i], originalDir)
		options := fmt.Sprintf("lowerdir=%s", strings.Join(lowers, ":"))

		t0 := time.Now()
		if err := unix.Mount("overlay", mountPoint, "overlay", unix.MS_RDONLY, options); err != nil {
			return fmt.Errorf("mount overlay at %s failed: %w", mountPoint, err)
		}
		mountTime += time.Since(t0)

		t1 := time.Now()
		cerr := commitView(ckptIDs[i-1], mountPoint)
		commitTime += time.Since(t1)

		if uerr := unix.Unmount(mountPoint, unix.MNT_DETACH); uerr != nil {
			keepScratch = true // do not delete a tree that may still be mounted
			return fmt.Errorf("unmount %s failed: %w", mountPoint, uerr)
		}
		if cerr != nil {
			return cerr
		}
	}
	logTiming("total_mounting_time", mountTime)
	logTiming("total_commitView_time", commitTime)

	// The actual git log (baseline for waypoint blame)
	// git log options:
	//   --reverse          oldest first
	//   -p                 show each commit's diff
	//   --format=format:ckpt %s   one header line per commit: "ckpt <checkpoint ID>"
	//   refs/heads/chain   start from our chain, not HEAD (unborn in this repo)
	//   ^<rootCommit>      exclude the root commit from the listing (originalDir). 
	//   -- target         -- ends options; limit history to commits touching target
	t0 := time.Now()
	out, err := run("", "log", "--reverse", "-p", "--format=format:ckpt %s", "refs/heads/chain", "^"+rootCommit, "--", target)
	logTiming("log_time", time.Since(t0))
	if err != nil {
		return err
	}
	if _, err := os.Stdout.Write(out); err != nil {
		return fmt.Errorf("write git log to stdout: %w", err)
	}
	logInt("num_run_invocations", run_count)
	return nil
}

func logInt(name string, i int) {
	path := os.Getenv("WAYPOINT_TIMING_FILE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %d\n", name, i)
}


// fastState is the target path as it looks in one checkpoint's view.
type fastState struct {
	present bool
	mode    string // git file mode: 100644, 100755 or 120000
	data    []byte // file contents, or the link target for a symlink
}

// readTarget reads the target path from the view rooted at root. Only regular
// files and symlinks count as present; a missing path, a directory, or a
// special file counts as absent.
func readTarget(root, target string) (fastState, error) {
	full := filepath.Join(root, target)
	info, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			return fastState{}, nil
		}
		return fastState{}, err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		link, err := os.Readlink(full)
		if err != nil {
			return fastState{}, err
		}
		return fastState{true, "120000", []byte(link)}, nil
	case info.Mode().IsRegular():
		data, err := os.ReadFile(full)
		if err != nil {
			return fastState{}, err
		}
		mode := "100644"
		if info.Mode().Perm()&0o100 != 0 {
			mode = "100755"
		}
		return fastState{true, mode, data}, nil
	}
	return fastState{}, nil
}

// BenchGitLogFast is the batched variant of BenchGitLog (benchmark only).
//
// It builds the same history but through a single `git fast-import` process fed from Go, 
// instead of several git launches per. checkpoint. Reading the target happens in Go. 
// Total git launches: init, fast-import, log.
func (m *Manager) BenchGitLogFast(ckptID, path string) error {
	if err := validateCheckpointID(ckptID); err != nil {
		return fmt.Errorf("invalid checkpoint ID %s: %w", ckptID, err)
	}
	metadata, err := m.loadMetadata(ckptID)
	if err != nil {
		return fmt.Errorf("failed to read metadata for checkpoint %s: %w", ckptID, err)
	}
	if metadata.Status != CheckpointStatusReady {
		return fmt.Errorf("checkpoint %s is not ready (status: %s)", ckptID, metadata.Status)
	}
	normalizedTargetPath, err := normalizePath(path)
	if err != nil {
		return err
	}
	// normalizePath returns "/testdir/test.txt"; git and filepath.Join want it
	// relative to the view root.
	target := strings.TrimPrefix(normalizedTargetPath, "/")

	ckptIDs := append([]string(nil), metadata.LayerIDs...)
	originalDir := metadata.OriginalDir
	if originalDir == "" {
		originalDir = m.originalDir
	}
	ckptsDir := m.checkpointsDir()

	// Scratch space in the session's diffs dir: mount point and bare repo.
	base := m.diffsDir()
	if err := os.MkdirAll(base, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", base, err)
	}
	scratch, err := os.MkdirTemp(base, "gitlogfast-")
	if err != nil {
		return err
	}
	scratch, err = filepath.Abs(scratch)
	if err != nil {
		return err
	}
	mountPoint := filepath.Join(scratch, "mnt")
	gitDir := filepath.Join(scratch, "gitrepo")
	if err := os.Mkdir(mountPoint, 0o755); err != nil {
		os.RemoveAll(scratch)
		return err
	}
	// Never RemoveAll while something might still be mounted under scratch.
	keepScratch := false
	defer func() {
		if !keepScratch {
			os.RemoveAll(scratch)
		}
	}()

	// Config through the environment, so no `git config` launches are needed.
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=core.compression",
		"GIT_CONFIG_VALUE_0=0",
		"GIT_CONFIG_KEY_1=core.fsync",
		"GIT_CONFIG_VALUE_1=none",
		"LC_ALL=C",
	)

	// 1. git init (launch 1)
	initCmd := exec.Command("git", "init", "-q", "--bare", "--template=", gitDir)
	initCmd.Env = env
	ti := time.Now()
	if out, err := initCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git init: %w: %s", err, strings.TrimSpace(string(out)))
	}
	logTiming("init_time", time.Since(ti))

	var stream bytes.Buffer
	w := &stream

	// emit writes one commit to the stream. The first commit gets mark :1 and a
	// second ref, refs/heads/root, pointing at it so the log can exclude it.
	first := true
	emit := func(id string, cur fastState) {
		fmt.Fprintf(w, "commit refs/heads/chain\n")
		if first {
			fmt.Fprintf(w, "mark :1\n")
		}
		fmt.Fprintf(w, "committer bench <bench@localhost> 946684800 +0000\ndata %d\n%s\n", len(id), id)
		if cur.present {
			fmt.Fprintf(w, "M %s inline %s\ndata %d\n", cur.mode, target, len(cur.data))
			w.Write(cur.data)
			fmt.Fprintf(w, "\n")
		} else {
			fmt.Fprintf(w, "D %s\n", target)
		}
		if first {
			fmt.Fprintf(w, "reset refs/heads/root\nfrom :1\n")
			first = false
		}
		fmt.Fprintf(w, "\n")
	}

	// The original image is a plain directory: read it directly, always commit.
	var mountTime time.Duration
	cur, err := readTarget(originalDir, target)
	if err != nil {
		return err
	}
	emit("original", cur)

	// Each later checkpoint: mount the view of the first i layers, read target
	for i := 1; i <= len(ckptIDs); i++ {
		lowers := overlayLowerDirs(ckptsDir, ckptIDs[:i], originalDir)
		options := fmt.Sprintf("lowerdir=%s", strings.Join(lowers, ":"))

		t1 := time.Now()
		if err := unix.Mount("overlay", mountPoint, "overlay", unix.MS_RDONLY, options); err != nil {
			return fmt.Errorf("mount overlay at %s failed: %w", mountPoint, err)
		}
		mountTime += time.Since(t1)

		cur, rerr := readTarget(mountPoint, target)
		if rerr == nil {
			emit(ckptIDs[i-1], cur)
		}

		if uerr := unix.Unmount(mountPoint, unix.MNT_DETACH); uerr != nil {
			keepScratch = true // do not delete a tree that may still be mounted
			return fmt.Errorf("unmount %s failed: %w", mountPoint, uerr)
		}
		if rerr != nil {
			return rerr
		}
	}
	logTiming("fast_mount_total", mountTime)

	// git fast-import (launch 2): one process for the whole history, run once the stream is built.
	fi := exec.Command("git", "--git-dir="+gitDir, "fast-import", "--quiet")
	fi.Env = env
	fi.Dir = scratch
	fi.Stdin = &stream
	var fiErr bytes.Buffer
	fi.Stderr = &fiErr

	t3 := time.Now()
	if err := fi.Run(); err != nil {
		return fmt.Errorf("git fast-import: %w: %s", err, strings.TrimSpace(fiErr.String()))
	}
	logTiming("fast_import_time", time.Since(t3))

	// 3. git log (launch 3), same options as BenchGitLog.
	t4 := time.Now()
	logCmd := exec.Command("git", "--git-dir="+gitDir, "log",
		"--reverse", "-p", "--format=format:ckpt %s",
		"refs/heads/chain", "^refs/heads/root", "--", target)
	logCmd.Env = env
	logCmd.Dir = scratch
	var stdout, stderr bytes.Buffer
	logCmd.Stdout, logCmd.Stderr = &stdout, &stderr
	if err := logCmd.Run(); err != nil {
		return fmt.Errorf("git log: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	logTiming("fast_log_time", time.Since(t4))

	if _, err := os.Stdout.Write(stdout.Bytes()); err != nil {
		return fmt.Errorf("write git log to stdout: %w", err)
	}
	return nil
}