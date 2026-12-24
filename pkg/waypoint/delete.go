package waypoint

// Deleting a checkpoint. Its filesystem layer and its memory images are
// removed together, and only while no other checkpoint and no fork record
// lists the checkpoint in LayerIDs.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// CheckpointReferencedError lists the checkpoints and fork records that keep
// a checkpoint from being deleted.
type CheckpointReferencedError struct {
	ID          string
	Checkpoints []string
	Forks       []string
}

func (e *CheckpointReferencedError) Error() string {
	var by []string
	if len(e.Checkpoints) > 0 {
		by = append(by, "checkpoints "+strings.Join(e.Checkpoints, ", "))
	}
	if len(e.Forks) > 0 {
		by = append(by, "forks "+strings.Join(e.Forks, ", "))
	}
	return fmt.Sprintf("checkpoint %s is referenced by %s", e.ID, strings.Join(by, " and "))
}

// DeleteCheckpoint removes a checkpoint that nothing references: its
// directory, its tmpfs images, its metadata, and the stored diffs of every
// pair that names it. The ID can be used again afterwards. It waits for a
// running image flush of the checkpoint first.
func (m *Manager) DeleteCheckpoint(checkpointID string) error {
	if err := validateCheckpointID(checkpointID); err != nil {
		return err
	}
	var trash string
	err := withFileLock(m.flushLockPath(checkpointID), func() error {
		return m.withSessionLock(func() error {
			var err error
			trash, err = m.detachCheckpoint(checkpointID)
			return err
		})
	})
	if trash != "" {
		if rmErr := os.RemoveAll(trash); rmErr != nil {
			fmt.Fprintf(os.Stderr, "warning: %s left behind: %v\n", trash, rmErr)
		}
	}
	return err
}

// detachCheckpoint checks that checkpointID can be deleted and moves its
// files, and whatever earlier deletes left in trash/, into a new directory
// under trash/, which it returns for the caller to remove outside the lock.
// The caller holds the session lock. The metadata goes last, so a delete
// that stops half-way can be run again.
func (m *Manager) detachCheckpoint(checkpointID string) (string, error) {
	metadata, err := m.loadMetadata(checkpointID)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("checkpoint %s not found", checkpointID)
	} else if err != nil {
		return "", fmt.Errorf("read metadata of checkpoint %s: %w", checkpointID, err)
	}
	if metadata.Status == CheckpointStatusCreating && !m.snapshotEnded(metadata.CreatedFromForkID) {
		return "", fmt.Errorf("checkpoint %s is being created", checkpointID)
	}

	layers, err := m.allLayerIDs()
	if err != nil {
		return "", err
	}
	refs, err := m.checkpointReferences(checkpointID, layers)
	if err != nil {
		return "", err
	}
	if refs != nil {
		return "", refs
	}
	diffDirs, err := m.diffDirsNaming(checkpointID, layers)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(m.trashDir(), 0o755); err != nil {
		return "", err
	}
	leftovers, err := os.ReadDir(m.trashDir())
	if err != nil {
		return "", err
	}
	trash, err := os.MkdirTemp(m.trashDir(), checkpointID+"-")
	if err != nil {
		return "", err
	}
	for _, e := range leftovers {
		if err := os.Rename(filepath.Join(m.trashDir(), e.Name()), filepath.Join(trash, "old-"+e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return trash, err
		}
	}

	for i, dir := range diffDirs {
		workspaces, err := filepath.Glob(filepath.Join(dir, "temp-*"))
		if err != nil {
			return trash, err
		}
		for _, ws := range workspaces {
			if err := removeDiffWorkspace(ws); err != nil {
				return trash, fmt.Errorf("remove diff workspace %s: %w", ws, err)
			}
		}
		if err := os.Rename(dir, filepath.Join(trash, fmt.Sprintf("diff-%d", i))); err != nil {
			return trash, err
		}
	}

	if err := m.detachCheckpointDir(checkpointID, filepath.Join(trash, "checkpoint")); err != nil {
		return trash, err
	}
	if m.sessionID != "" {
		if err := os.RemoveAll(m.checkpointTmpfsDir(checkpointID)); err != nil {
			return trash, err
		}
		_ = os.Remove(m.sessionTmpfsDir()) // rmdir if this was the last checkpoint on tmpfs
	}

	metadataPath := filepath.Join(m.metadataDir, checkpointID+".json")
	if err := os.Remove(metadataPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return trash, err
	}
	return trash, nil
}

// snapshotEnded reports whether the snapshot that writes a checkpoint still
// marked creating has ended: it holds its fork's lock until it finishes. A
// lock held by another command on that fork counts as still running.
func (m *Manager) snapshotEnded(forkID string) bool {
	if validateForkID(forkID) != nil {
		return false
	}
	f, err := os.OpenFile(m.forkLockPath(forkID), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return false
	}
	defer f.Close()
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return false
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return true
}

// detachCheckpointDir renames the checkpoint directory to dst under the
// exclusive images lock.
func (m *Manager) detachCheckpointDir(checkpointID, dst string) error {
	ckptDir := m.checkpointDir(checkpointID)
	unlock, err := lockImages(ckptDir, true)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("images lock of checkpoint %s: %w", checkpointID, err)
	}
	defer unlock()
	return os.Rename(ckptDir, dst)
}

// allLayerIDs reads LayerIDs from every metadata file, by checkpoint ID.
func (m *Manager) allLayerIDs() (map[string][]string, error) {
	entries, err := os.ReadDir(m.metadataDir)
	if err != nil {
		return nil, err
	}
	layers := make(map[string][]string, len(entries))
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.metadataDir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read metadata of checkpoint %s: %w", id, err)
		}
		var md struct {
			LayerIDs []string `json:"layer_ids"`
		}
		if err := json.Unmarshal(data, &md); err != nil {
			if id == "environment" {
				continue // an early draft's environment record
			}
			return nil, fmt.Errorf("read metadata of checkpoint %s: %w", id, err)
		}
		layers[id] = md.LayerIDs
	}
	return layers, nil
}

// checkpointReferences returns the checkpoints in layers and the fork
// records that list checkpointID in LayerIDs, or nil if there are none. A
// fork directory without a record belongs to a fork being destroyed and is
// skipped.
func (m *Manager) checkpointReferences(checkpointID string, layers map[string][]string) (*CheckpointReferencedError, error) {
	refs := &CheckpointReferencedError{ID: checkpointID}
	for id, layerIDs := range layers {
		if id != checkpointID && slices.Contains(layerIDs, checkpointID) {
			refs.Checkpoints = append(refs.Checkpoints, id)
		}
	}

	entries, err := os.ReadDir(m.forksDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		f, err := m.loadFork(entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("read record of fork %s: %w", entry.Name(), err)
		}
		if slices.Contains(f.LayerIDs, checkpointID) {
			refs.Forks = append(refs.Forks, f.ID)
		}
	}

	if len(refs.Checkpoints) == 0 && len(refs.Forks) == 0 {
		return nil, nil
	}
	slices.Sort(refs.Checkpoints)
	slices.Sort(refs.Forks)
	return refs, nil
}

// diffDirsNaming returns the existing diff directories of every pair of
// checkpointID with a checkpoint in layers or with itself. It fails if a
// diff in one of them is running.
func (m *Manager) diffDirsNaming(checkpointID string, layers map[string][]string) ([]string, error) {
	entries, err := os.ReadDir(m.diffsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	stored := make(map[string]bool, len(entries))
	for _, e := range entries {
		stored[e.Name()] = true
	}

	var dirs []string
	add := func(pair string) error {
		if !stored[pair] {
			return nil
		}
		stored[pair] = false
		dir := m.diffDir(pair)
		workspaces, err := filepath.Glob(filepath.Join(dir, "temp-*"))
		if err != nil {
			return err
		}
		for _, ws := range workspaces {
			lock, busy, err := lockDiffWorkspace(ws)
			if errors.Is(err, fs.ErrNotExist) {
				continue // the diff ended and removed it
			} else if err != nil {
				return err
			}
			lock.Close()
			if busy {
				return fmt.Errorf("a diff of checkpoint %s is running", checkpointID)
			}
		}
		dirs = append(dirs, dir)
		return nil
	}
	if err := add(computeCkptsDiffID(checkpointID, checkpointID)); err != nil {
		return nil, err
	}
	for id := range layers {
		for _, pair := range []string{computeCkptsDiffID(checkpointID, id), computeCkptsDiffID(id, checkpointID)} {
			if err := add(pair); err != nil {
				return nil, err
			}
		}
	}
	slices.Sort(dirs)
	return dirs, nil
}
