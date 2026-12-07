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
)

func (m *Manager) BenchDiffBaselines(ckptIDFirst, ckptIDSecond, targetDir, backend string) error {
	if backend != "git" && backend != "gnu" && backend != "rsync" {
		return fmt.Errorf("unsupported backend: %s", backend)
	}
	// begin code copy from diff.go to set up mounted merged views of each checkpoint
	normalizedTargetDir, err := normalizeTargetDir(targetDir)
	if err != nil {
		return err
	}
	if err := validateCheckpointID(ckptIDFirst); err != nil {
		return fmt.Errorf("invalid checkpoint ID %s: %w", ckptIDFirst, err)
	}
	if err := validateCheckpointID(ckptIDSecond); err != nil {
		return fmt.Errorf("invalid checkpoint ID %s: %w", ckptIDSecond, err)
	}

	// removed check if checkpoints are same because not used in benchmark

	t0 := time.Now()
	d, cachedData, err := m.setupDiffFS(ckptIDFirst, ckptIDSecond, normalizedTargetDir)
	logTiming("setupDiffFS", time.Since(t0))
	if err != nil {
		return err
	}
	if cachedData != nil {
		if _, err := os.Stdout.Write(append(cachedData, '\n')); err != nil {
			return fmt.Errorf("write cached diff result to stdout: %w", err)
		}
		return nil
	}

	defer d.close()
	// end code copy from diff.go

	// CALL THE BACKEND
	var data []byte
	switch backend {
	case "git":
		data, err = gitTreeDiff(d)
		if err != nil {
			return fmt.Errorf("git tree diff: %w", err)
		}
	case "gnu":
		data, err = gnuDiff(d)
		if err != nil {
			return fmt.Errorf("gnu diff: %w", err)
		}
	case "rsync":
		data, err = rsyncDiff(d)
		if err != nil {
			return fmt.Errorf("rsync diff: %w", err)
		}
	default:
		return fmt.Errorf("unsupported backend: %s", backend)
	}

	// save and print outout
	ckptsDiffID := computeCkptsDiffID(ckptIDFirst, ckptIDSecond)
	ckptsDiffDir := m.diffDir(ckptsDiffID)
	resultPath, err := computeResultPath(ckptsDiffDir, normalizedTargetDir)
	if err != nil {
		return err
	}
	if err := m.withSessionLock(func() error {
		return writeDiffResult(resultPath, data)
	}); err != nil {
		return err
	}
	d.close()
	if _, err := os.Stdout.Write(data); err != nil {
		return fmt.Errorf("write diff result to stdout: %w", err)
	}
	return nil
}

func rsyncDiff(d *DiffFS) ([]byte, error) {
	// rsync -rlnDi --delete [-c -p] right/ left/
	//   -r  recurse
	//   -l  copy symlinks as links (don't follow)
	//   -n  dry run
	//   -D  handle devices/specials (no "skipping" noise)
	//   -i  itemize changes
	//   --delete  report paths only in the old tree
	//   -c  compare content checksums
	//   -p  compare permissions
	//   semantics are rsync <SOURCE> <DEST> answering how to get from DEST to SOURCE
	args := []string{"-rlnDicp", "--delete"}
	args = append(args, d.rightMountPoint+"/", d.leftMountPoint+"/")
	cmd := exec.Command("rsync", args...)
	cmd.Dir = d.overlayDir // relative paths, same as the diff helper
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("rsync: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func gnuDiff(d *DiffFS) ([]byte, error) {
	// diff -r -q --no-dereference left right
	// -r recurse
	// -q report only that files differ
	// --no-dereference compare symlinks as links
	cmd := exec.Command("diff", "-r", "-q", "--no-dereference", diffLeftMount, diffRightMount)
	cmd.Dir = d.overlayDir // relative names keep the output short
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !(errors.As(err, &ee) && ee.ExitCode() == 1) {
			return nil, fmt.Errorf("diff: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
	}
	return stdout.Bytes(), nil
}

// gitTreeDiff snapshots the left and right mounts into git trees and returns the name-status diff between them.
// The scratch repo lives next to the mounts, in targetTempDir, so the normal workspace cleanup removes it.
func gitTreeDiff(d *DiffFS) ([]byte, error) {
	// Git resolves paths after changing directory, so everything must be absolute.
	targetTempDir := d.overlayDir
	gitDir, err := filepath.Abs(filepath.Join(targetTempDir, "gitrepo"))
	if err != nil {
		return nil, err
	}
	left, err := filepath.Abs(d.leftMountPoint)
	if err != nil {
		return nil, err
	}
	right, err := filepath.Abs(d.rightMountPoint)
	if err != nil {
		return nil, err
	}

	// run executes git and returns its raw stdout.
	run := func(dir string, env []string, args ...string) ([]byte, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("git %s: %w: %s",
				strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return stdout.Bytes(), nil // safe: the buffer is local to this call
	}

	// 1. Initialize the scratch repo.
	if _, err := run(targetTempDir, nil, "init", "-q", "--bare", "--template=", gitDir); err != nil {
		return nil, err
	}
	baseEnv := []string{
		"GIT_DIR=" + gitDir,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_0=core.bare", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=core.compression", "GIT_CONFIG_VALUE_1=0",
		"GIT_CONFIG_KEY_2=core.fsync", "GIT_CONFIG_VALUE_2=none",
		"GIT_CONFIG_KEY_3=core.excludesFile", "GIT_CONFIG_VALUE_3=/dev/null",
		"LC_ALL=C",
	}

	// 2. Build one tree per mount, each with its own index file in the same repo.
	snapshot := func(mountDir, label string) (string, error) {
		env := append(append([]string(nil), baseEnv...),
			"GIT_WORK_TREE="+mountDir,
			"GIT_INDEX_FILE="+filepath.Join(gitDir, "index-"+label),
		)
		// add -A: read and hash every file, write blobs, fill this side's index.
		// cmd.Dir = mountDir so the work-tree root is the current directory.
		if _, err := run(mountDir, env, "add", "-A"); err != nil {
			return "", err
		}
		// write-tree: turn the index into tree objects, get the root tree hash.
		tree, err := run(mountDir, env, "write-tree")
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(tree)), nil
	}

	leftTree, err := snapshot(left, "left")
	if err != nil {
		return nil, fmt.Errorf("snapshot left: %w", err)
	}

	rightTree, err := snapshot(right, "right")
	if err != nil {
		return nil, fmt.Errorf("snapshot right: %w", err)
	}

	// 3. Compare the two trees. --name-status gives a status letter plus path,
	// with no line-level changes; -r recurses into subtrees.
	return run(targetTempDir, baseEnv, "diff-tree", "-r", "--name-status", leftTree, rightTree)
}
