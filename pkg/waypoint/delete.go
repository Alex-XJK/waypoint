package waypoint

// Deleting checkpoints. A deleted checkpoint is first marked, with the status
// deleted. Its filesystem layer and its memory images are removed together,
// once no fork record and no checkpoint that is not itself deleted lists it in
// LayerIDs: by the delete itself, or at the end of a later delete, destroy,
// suspend or diff.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// CheckpointReferences lists the checkpoints and fork records that keep a
// deleted checkpoint's files on disk.
type CheckpointReferences struct {
	Checkpoints []string
	Forks       []string
}

func (r *CheckpointReferences) String() string {
	var by []string
	if len(r.Checkpoints) > 0 {
		by = append(by, "checkpoints "+strings.Join(r.Checkpoints, ", "))
	}
	if len(r.Forks) > 0 {
		by = append(by, "forks "+strings.Join(r.Forks, ", "))
	}
	if len(by) == 0 {
		return "a running diff"
	}
	return strings.Join(by, " and ")
}

// DeleteCheckpoint marks a checkpoint as deleted and removes every deleted
// checkpoint that nothing uses any more. It returns nil if checkpointID itself
// was removed, and otherwise the checkpoints and forks that use it; both lists
// are empty if only a running diff does. The ID can be used again once the
// checkpoint is removed. Deleting a marked checkpoint again repeats the
// removal.
func (m *Manager) DeleteCheckpoint(checkpointID string) (*CheckpointReferences, error) {
	if err := validateCheckpointID(checkpointID); err != nil {
		return nil, err
	}
	if err := m.withSessionLock(func() error { return m.markDeleted(checkpointID) }); err != nil {
		return nil, err
	}
	var refs *CheckpointReferences
	err := m.reclaimCheckpoints()
	if err == nil {
		if !m.isDeleted(checkpointID) {
			return nil, nil
		}
		err = m.withSessionLock(func() error {
			var err error
			refs, err = m.checkpointReferences(checkpointID)
			return err
		})
	}
	if err != nil {
		return nil, fmt.Errorf("checkpoint %s is marked as deleted, but its files may remain: %w", checkpointID, err)
	}
	return refs, nil
}

// markDeleted sets the status of checkpointID to deleted. The caller holds
// the session lock.
func (m *Manager) markDeleted(checkpointID string) error {
	metadata, err := m.loadMetadata(checkpointID)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("checkpoint %s not found", checkpointID)
	} else if err != nil {
		return fmt.Errorf("read metadata of checkpoint %s: %w", checkpointID, err)
	}
	if metadata.Status == CheckpointStatusCreating && !m.snapshotEnded(metadata.CreatedFromForkID) {
		return fmt.Errorf("checkpoint %s is being created", checkpointID)
	}

	// A marker without the status is ignored; the status without a marker
	// would never be reclaimed.
	if err := os.MkdirAll(m.deletedDir(), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(m.deletedMarkerPath(checkpointID), nil, 0o644); err != nil {
		return err
	}
	if metadata.Status == CheckpointStatusDeleted {
		return nil
	}
	metadata.Status = CheckpointStatusDeleted
	return m.saveMetadata(checkpointID, *metadata)
}

// reclaimOrWarn runs reclaimCheckpoints at the end of a command that has
// otherwise succeeded.
func (m *Manager) reclaimOrWarn() {
	if err := m.reclaimCheckpoints(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: deleted checkpoints not removed: %v\n", err)
	}
}

// reclaimCheckpoints removes the deleted checkpoints that nothing uses any
// more, and what earlier calls left in trash/. A session with neither costs
// two directory reads. It waits for a running image flush of a checkpoint it
// removes. One that a running diff reads stays; the diff calls this again when
// it ends.
func (m *Manager) reclaimCheckpoints() error {
	for {
		pending := false
		for _, dir := range []string{m.deletedDir(), m.trashDir()} {
			entries, err := os.ReadDir(dir)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			pending = pending || len(entries) > 0
		}
		if !pending {
			return nil
		}
		var trash *os.File
		var flushing string
		err := m.withSessionLock(func() error {
			var err error
			trash, flushing, err = m.detachUnused()
			return err
		})
		if trash != nil {
			if rmErr := os.RemoveAll(trash.Name()); rmErr != nil {
				fmt.Fprintf(os.Stderr, "warning: %s left behind: %v\n", trash.Name(), rmErr)
			}
			trash.Close()
		}
		if err != nil || flushing == "" {
			return err
		}
		// The flush lock is only tried under the session lock; wait for it here.
		unlock, err := lockFlush(m.flushLockPath(flushing))
		if errors.Is(err, fs.ErrNotExist) {
			return nil // the session is gone
		} else if err != nil {
			return fmt.Errorf("flush lock of checkpoint %s: %w", flushing, err)
		}
		unlock()
	}
}

// detachUnused moves the files of every deleted checkpoint that nothing uses,
// and what earlier calls left in trash/, into a new locked directory under
// trash/, which it returns for the caller to remove outside the session lock.
// trash is nil if there is nothing to remove. flushing names a checkpoint it
// kept because its images are being flushed. The caller holds the session lock.
func (m *Manager) detachUnused() (trash *os.File, flushing string, err error) {
	if trash, err = m.collectTrash(); err != nil {
		return trash, "", err
	}
	unused, err := m.unusedDeleted()
	if err != nil || len(unused) == 0 {
		return trash, "", err
	}
	pairs, err := m.storedDiffs()
	if err != nil {
		return trash, "", err
	}
	ids, err := m.metadataIDs()
	if err != nil {
		return trash, "", err
	}

	// Descendants come first: a checkpoint that has to stay keeps its ancestors.
	kept := map[string]bool{}
	for _, md := range unused {
		if kept[md.ID] {
			continue
		}
		diffDirs, busy, err := m.diffDirsNaming(md.ID, ids, pairs)
		if err != nil {
			return trash, "", err
		}
		var unlock func()
		if !busy {
			if unlock, busy, err = tryLockFlush(m.flushLockPath(md.ID)); err != nil {
				return trash, "", err
			} else if busy {
				flushing = md.ID
			}
		}
		if busy {
			for _, id := range md.LayerIDs {
				kept[id] = true
			}
			continue
		}
		if trash == nil {
			trash, err = m.newTrash()
		}
		if err == nil {
			err = m.detachCheckpoint(md.ID, filepath.Join(trash.Name(), md.ID), diffDirs)
		}
		unlock()
		if err != nil {
			return trash, "", fmt.Errorf("remove checkpoint %s: %w", md.ID, err)
		}
	}
	return trash, flushing, nil
}

// unusedDeleted returns the deleted checkpoints that no fork record and no
// checkpoint with another status lists in LayerIDs, descendants before their
// ancestors. LayerIDs holds every ancestor, so a deleted checkpoint below a
// used one is found directly. It stops reading once every deleted checkpoint
// is known to be in use.
func (m *Manager) unusedDeleted() ([]*Metadata, error) {
	markers, err := os.ReadDir(m.deletedDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	deleted := map[string]*Metadata{}
	for _, e := range markers {
		md, err := m.loadMetadata(e.Name())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read metadata of checkpoint %s: %w", e.Name(), err)
		}
		if err != nil || md.Status != CheckpointStatusDeleted {
			// Left by a delete that failed or stopped half-way.
			if err := os.Remove(m.deletedMarkerPath(e.Name())); err != nil {
				return nil, err
			}
			continue
		}
		deleted[e.Name()] = md
	}
	unused := maps.Clone(deleted)
	drop := func(_ string, layerIDs []string) bool {
		for _, id := range layerIDs {
			delete(unused, id)
		}
		return len(unused) > 0
	}
	if len(unused) == 0 {
		return nil, nil
	}
	if err := m.eachForkLayers(drop); err != nil {
		return nil, err
	}
	if len(unused) == 0 {
		return nil, nil
	}
	if err := m.eachCheckpointLayers(deleted, drop); err != nil {
		return nil, err
	}
	return slices.SortedFunc(maps.Values(unused), func(a, b *Metadata) int {
		return cmp.Or(cmp.Compare(len(b.LayerIDs), len(a.LayerIDs)), cmp.Compare(a.ID, b.ID))
	}), nil
}

// newTrash creates a directory under trash/ and locks it. The lock tells other
// calls that its owner is still removing it.
func (m *Manager) newTrash() (*os.File, error) {
	if err := os.MkdirAll(m.trashDir(), 0o755); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(m.trashDir(), "")
	if err != nil {
		return nil, err
	}
	trash, _, err := tryLockDir(dir) // never busy: created under the session lock
	return trash, err
}

// collectTrash moves what calls that failed or were killed left in trash/ into
// a new trash directory. It returns nil if there is nothing.
func (m *Manager) collectTrash() (trash *os.File, err error) {
	entries, err := os.ReadDir(m.trashDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		dir := filepath.Join(m.trashDir(), e.Name())
		old, busy, err := tryLockDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return trash, err
		}
		if !busy {
			if trash == nil {
				trash, err = m.newTrash()
			}
			if err == nil {
				// A leading dot keeps the name apart from checkpoint IDs.
				err = os.Rename(dir, filepath.Join(trash.Name(), ".old-"+e.Name()))
			}
		}
		old.Close()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return trash, err
		}
	}
	return trash, nil
}

// detachCheckpoint moves a checkpoint's directory and the stored diffs in
// diffDirs into dst and removes its tmpfs images, its metadata and its marker.
// The caller holds the session lock and the checkpoint's flush lock. The
// metadata goes after the files, so a removal that stops half-way is repeated
// by the next one.
func (m *Manager) detachCheckpoint(checkpointID, dst string, diffDirs []string) error {
	if err := os.Mkdir(dst, 0o755); err != nil {
		return err
	}
	for i, dir := range diffDirs {
		workspaces, err := filepath.Glob(filepath.Join(dir, "temp-*"))
		if err != nil {
			return err
		}
		for _, ws := range workspaces {
			if err := removeDiffWorkspace(ws); err != nil {
				return fmt.Errorf("remove diff workspace %s: %w", ws, err)
			}
		}
		// A pair of two removed checkpoints is in both lists.
		if err := os.Rename(dir, filepath.Join(dst, fmt.Sprintf("diff-%d", i))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	if err := m.detachCheckpointDir(checkpointID, filepath.Join(dst, "checkpoint")); err != nil {
		return err
	}
	if m.sessionID != "" {
		if err := os.RemoveAll(m.checkpointTmpfsDir(checkpointID)); err != nil {
			return err
		}
		_ = os.Remove(m.sessionTmpfsDir()) // rmdir if this was the last checkpoint on tmpfs
	}
	if err := os.Remove(filepath.Join(m.metadataDir, checkpointID+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Remove(m.deletedMarkerPath(checkpointID))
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

// metadataIDs returns the ID of every metadata file.
func (m *Manager) metadataIDs() ([]string, error) {
	entries, err := os.ReadDir(m.metadataDir)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok && !e.IsDir() {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// eachCheckpointLayers calls fn with the ID and LayerIDs of every metadata
// file not in skip until fn returns false.
func (m *Manager) eachCheckpointLayers(skip map[string]*Metadata, fn func(id string, layerIDs []string) bool) error {
	ids, err := m.metadataIDs()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if skip[id] != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.metadataDir, id+".json"))
		if err != nil {
			return fmt.Errorf("read metadata of checkpoint %s: %w", id, err)
		}
		var md struct {
			LayerIDs []string `json:"layer_ids"`
		}
		if err := json.Unmarshal(data, &md); err != nil {
			if id == "environment" {
				continue // an early draft's environment record
			}
			return fmt.Errorf("read metadata of checkpoint %s: %w", id, err)
		}
		if !fn(id, md.LayerIDs) {
			return nil
		}
	}
	return nil
}

// eachForkLayers calls fn with the ID and LayerIDs of every fork record until
// fn returns false. A fork directory without a record belongs to a fork being
// destroyed and is skipped.
func (m *Manager) eachForkLayers(fn func(id string, layerIDs []string) bool) error {
	entries, err := os.ReadDir(m.forksDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		f, err := m.loadFork(entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return fmt.Errorf("read record of fork %s: %w", entry.Name(), err)
		}
		if !fn(f.ID, f.LayerIDs) {
			return nil
		}
	}
	return nil
}

// checkpointReferences returns the fork records and the checkpoints not
// themselves deleted that list checkpointID in LayerIDs.
func (m *Manager) checkpointReferences(checkpointID string) (*CheckpointReferences, error) {
	refs := &CheckpointReferences{}
	if err := m.eachCheckpointLayers(nil, func(id string, layerIDs []string) bool {
		if id != checkpointID && slices.Contains(layerIDs, checkpointID) && !m.isDeleted(id) {
			refs.Checkpoints = append(refs.Checkpoints, id)
		}
		return true
	}); err != nil {
		return nil, err
	}
	if err := m.eachForkLayers(func(id string, layerIDs []string) bool {
		if slices.Contains(layerIDs, checkpointID) {
			refs.Forks = append(refs.Forks, id)
		}
		return true
	}); err != nil {
		return nil, err
	}
	slices.Sort(refs.Checkpoints)
	slices.Sort(refs.Forks)
	return refs, nil
}

// isDeleted reports whether a checkpoint is marked as deleted.
func (m *Manager) isDeleted(checkpointID string) bool {
	if _, err := os.Lstat(m.deletedMarkerPath(checkpointID)); err != nil {
		return false
	}
	metadata, err := m.loadMetadata(checkpointID)
	return err == nil && metadata.Status == CheckpointStatusDeleted
}

// storedDiffs returns the names of the pair directories under diffs/.
func (m *Manager) storedDiffs() (map[string]bool, error) {
	entries, err := os.ReadDir(m.diffsDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	pairs := make(map[string]bool, len(entries))
	for _, e := range entries {
		pairs[e.Name()] = true
	}
	return pairs, nil
}

// diffDirsNaming returns the directories in pairs of checkpointID with one of
// ids, and whether a diff in one of them is running.
func (m *Manager) diffDirsNaming(checkpointID string, ids []string, pairs map[string]bool) (dirs []string, running bool, err error) {
	// A pair name holds the start of both IDs; see computeCkptsDiffID.
	start := fmt.Sprintf("%.5s-", checkpointID)
	if !slices.ContainsFunc(slices.Collect(maps.Keys(pairs)), func(pair string) bool { return strings.Contains(pair, start) }) {
		return nil, false, nil
	}
	found := map[string]bool{}
	for _, id := range ids {
		for _, pair := range []string{computeCkptsDiffID(checkpointID, id), computeCkptsDiffID(id, checkpointID)} {
			if pairs[pair] {
				found[m.diffDir(pair)] = true
			}
		}
	}
	dirs = slices.Sorted(maps.Keys(found))
	for _, dir := range dirs {
		workspaces, err := filepath.Glob(filepath.Join(dir, "temp-*"))
		if err != nil {
			return nil, false, err
		}
		for _, ws := range workspaces {
			lock, busy, err := tryLockDir(ws)
			if errors.Is(err, fs.ErrNotExist) {
				continue // the diff ended and removed it
			} else if err != nil {
				return nil, false, err
			}
			lock.Close()
			if busy {
				return nil, true, nil
			}
		}
	}
	return dirs, false, nil
}
