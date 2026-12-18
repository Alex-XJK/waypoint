package waypoint

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// writeTestCheckpoint stores metadata and a checkpoint directory with a
// layer, images and a next/ image set.
func writeTestCheckpoint(t *testing.T, m *Manager, id string, status CheckpointStatus, layerIDs ...string) {
	t.Helper()
	metadata := Metadata{ID: id, LayerIDs: append(layerIDs, id), Status: status}
	if len(layerIDs) > 0 {
		metadata.ParentID = layerIDs[len(layerIDs)-1]
	}
	if err := m.saveMetadata(id, metadata); err != nil {
		t.Fatalf("saveMetadata(%s): %v", id, err)
	}
	for _, dir := range []string{m.checkpointUpperDir(id), m.checkpointCriuDir(id), filepath.Join(m.checkpointDir(id), "next", "f-1")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(m.checkpointCriuDir(id), "pages-1.img"), []byte("pages"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func writeTestFork(t *testing.T, m *Manager, id string, layerIDs ...string) {
	t.Helper()
	f := &Fork{ID: id, RootDir: m.forkDir(id), LayerIDs: layerIDs, Status: ForkStatusFailed}
	if err := m.saveFork(f); err != nil {
		t.Fatalf("saveFork(%s): %v", id, err)
	}
}

// writeTestDiff stores a diff result of a checkpoint pair and returns its
// directory.
func writeTestDiff(t *testing.T, m *Manager, left, right string) string {
	t.Helper()
	dir := m.diffDir(computeCkptsDiffID(left, right))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "result-v5-root.json"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return dir
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Lstat(%s) error = %v, want not exist", path, err)
	}
}

func assertExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("Lstat(%s) error = %v, want it to exist", path, err)
	}
}

func assertTrashEmpty(t *testing.T, m *Manager) {
	t.Helper()
	entries, err := os.ReadDir(m.trashDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadDir(trash): %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("trash holds %d entries, want none", len(entries))
	}
}

func TestDeleteCheckpointRemovesUnreferenced(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "b", CheckpointStatusReady, "a")
	writeTestCheckpoint(t, m, "c", CheckpointStatusFailed, "a")
	writeTestFork(t, m, "main", "a", "b")
	gone := []string{writeTestDiff(t, m, "a", "c"), writeTestDiff(t, m, "c", "b"), writeTestDiff(t, m, "c", "c")}
	kept := writeTestDiff(t, m, "a", "b")

	if err := m.DeleteCheckpoint("c"); err != nil {
		t.Fatalf("DeleteCheckpoint(c): %v", err)
	}
	assertMissing(t, m.checkpointDir("c"))
	assertMissing(t, filepath.Join(m.metadataDir, "c.json"))
	for _, dir := range gone {
		assertMissing(t, dir)
	}
	assertExists(t, kept)
	assertExists(t, m.checkpointDir("a"))
	assertExists(t, m.checkpointDir("b"))
	assertTrashEmpty(t, m)
	ids, err := m.ListCheckpoints()
	if err != nil {
		t.Fatalf("ListCheckpoints: %v", err)
	}
	for _, id := range ids {
		if id == "c" {
			t.Errorf("ListCheckpoints() = %v, still lists c", ids)
		}
	}

	// The ID is free again.
	writeTestCheckpoint(t, m, "c", CheckpointStatusReady, "a")
	if err := m.DeleteCheckpoint("c"); err != nil {
		t.Fatalf("DeleteCheckpoint(c) after reuse: %v", err)
	}
}

func TestDeleteCheckpointRefusesReferenced(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "b", CheckpointStatusReady, "a")
	writeTestCheckpoint(t, m, "c", CheckpointStatusFailed, "a", "b")
	writeTestCheckpoint(t, m, "d", CheckpointStatusReady, "a")
	writeTestFork(t, m, "main", "a", "b")
	writeTestFork(t, m, "f1", "a", "d")
	diff := writeTestDiff(t, m, "a", "d")

	cases := map[string]*CheckpointReferencedError{
		"a": {ID: "a", Checkpoints: []string{"b", "c", "d"}, Forks: []string{"f1", "main"}},
		"b": {ID: "b", Checkpoints: []string{"c"}, Forks: []string{"main"}},
		"d": {ID: "d", Forks: []string{"f1"}},
	}
	for id, want := range cases {
		err := m.DeleteCheckpoint(id)
		var refs *CheckpointReferencedError
		if !errors.As(err, &refs) {
			t.Fatalf("DeleteCheckpoint(%s) = %v, want CheckpointReferencedError", id, err)
		}
		if !reflect.DeepEqual(refs, want) {
			t.Errorf("DeleteCheckpoint(%s) references = %+v, want %+v", id, refs, want)
		}
		assertExists(t, m.checkpointDir(id))
		assertExists(t, filepath.Join(m.metadataDir, id+".json"))
	}
	assertExists(t, diff)
	assertTrashEmpty(t, m)

	err := m.DeleteCheckpoint("a")
	if want := "checkpoint a is referenced by checkpoints b, c, d and forks f1, main"; err == nil || err.Error() != want {
		t.Errorf("DeleteCheckpoint(a) = %v, want %q", err, want)
	}

	// A failed fork's record counts until destroy removes it.
	if err := os.RemoveAll(m.forkDir("f1")); err != nil {
		t.Fatalf("RemoveAll(f1): %v", err)
	}
	if err := m.DeleteCheckpoint("d"); err != nil {
		t.Fatalf("DeleteCheckpoint(d) after f1 is gone: %v", err)
	}
	assertMissing(t, diff)
}

func TestDeleteCheckpointForkRecords(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)

	// A fork directory without a record belongs to a fork being destroyed.
	if err := os.MkdirAll(filepath.Join(m.forkDir("f1"), "upper"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// A record that does not parse is not taken as no reference.
	if err := os.MkdirAll(m.forkDir("f2"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.forkDir("f2"), ForkStateFile), []byte("{"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := m.DeleteCheckpoint("a"); err == nil || !strings.Contains(err.Error(), "record of fork f2") {
		t.Fatalf("DeleteCheckpoint(a) = %v, want an error naming fork f2", err)
	}
	assertExists(t, m.checkpointDir("a"))

	if err := os.RemoveAll(m.forkDir("f2")); err != nil {
		t.Fatalf("RemoveAll(f2): %v", err)
	}
	if err := m.DeleteCheckpoint("a"); err != nil {
		t.Fatalf("DeleteCheckpoint(a): %v", err)
	}
	assertMissing(t, m.checkpointDir("a"))
}

func TestDeleteCheckpointRefusals(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "creating", CheckpointStatusCreating)

	for id, want := range map[string]string{
		"creating": "checkpoint creating is being created",
		"missing":  "checkpoint missing not found",
		"current":  "reserved",
		"../a":     "invalid checkpoint ID",
	} {
		if err := m.DeleteCheckpoint(id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("DeleteCheckpoint(%q) = %v, want an error containing %q", id, err, want)
		}
	}
	assertExists(t, m.checkpointDir("creating"))

	// Metadata whose directory is already gone, as a delete stopped
	// half-way leaves it, is removed.
	if err := m.saveMetadata("orphan", Metadata{ID: "orphan", LayerIDs: []string{"orphan"}, Status: CheckpointStatusReady}); err != nil {
		t.Fatalf("saveMetadata: %v", err)
	}
	if err := m.DeleteCheckpoint("orphan"); err != nil {
		t.Fatalf("DeleteCheckpoint(orphan): %v", err)
	}
	assertMissing(t, filepath.Join(m.metadataDir, "orphan.json"))
}

func TestDeleteCheckpointRunningDiff(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "b", CheckpointStatusReady)
	dir := writeTestDiff(t, m, "a", "b")
	workspace := filepath.Join(dir, "temp-root")
	if err := os.MkdirAll(filepath.Join(workspace, diffLeftMount), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	lock, busy, err := lockDiffWorkspace(workspace)
	if err != nil || busy {
		t.Fatalf("lockDiffWorkspace = busy %v, err %v", busy, err)
	}
	err = m.DeleteCheckpoint("b")
	if err == nil || !strings.Contains(err.Error(), "a diff of checkpoint b is running") {
		t.Fatalf("DeleteCheckpoint(b) during a diff = %v, want a running-diff error", err)
	}
	assertExists(t, m.checkpointDir("b"))
	assertExists(t, workspace)
	assertTrashEmpty(t, m)
	lock.Close()

	if os.Geteuid() != 0 {
		t.Skip("removing a diff workspace unmounts its views, which requires root")
	}
	// The workspace of an interrupted diff is removed with the pair.
	if err := m.DeleteCheckpoint("b"); err != nil {
		t.Fatalf("DeleteCheckpoint(b): %v", err)
	}
	assertMissing(t, dir)
	assertMissing(t, m.checkpointDir("b"))
}

func TestDeleteCheckpointTmpfsImages(t *testing.T) {
	savedDir := TmpfsImagesDir
	TmpfsImagesDir = t.TempDir()
	t.Cleanup(func() { TmpfsImagesDir = savedDir })

	m := newManager(t.TempDir())
	m.sessionID = "s1"
	for _, id := range []string{"a", "b"} {
		if err := m.saveMetadata(id, Metadata{ID: id, LayerIDs: []string{id}, Status: CheckpointStatusReady}); err != nil {
			t.Fatalf("saveMetadata(%s): %v", id, err)
		}
		if err := os.MkdirAll(m.checkpointUpperDir(id), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.MkdirAll(m.checkpointTmpfsDir(id), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.Symlink(m.checkpointTmpfsDir(id), m.checkpointCriuDir(id)); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
	}

	if err := m.DeleteCheckpoint("a"); err != nil {
		t.Fatalf("DeleteCheckpoint(a): %v", err)
	}
	assertMissing(t, m.checkpointTmpfsDir("a"))
	assertExists(t, m.checkpointTmpfsDir("b"))
	// A flush that starts after the delete finds nothing to flush.
	if err := m.FlushCheckpointImages("a"); err != nil {
		t.Fatalf("FlushCheckpointImages(a): %v", err)
	}
	assertMissing(t, m.checkpointDir("a"))

	if err := m.DeleteCheckpoint("b"); err != nil {
		t.Fatalf("DeleteCheckpoint(b): %v", err)
	}
	assertMissing(t, m.sessionTmpfsDir())
	assertTrashEmpty(t, m)
}

// A delete waits for a running image flush of the checkpoint.
func TestDeleteCheckpointWaitsForFlush(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	unlock, err := lockFlush(m.flushLockPath("a"))
	if err != nil {
		t.Fatalf("lockFlush: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- m.DeleteCheckpoint("a") }()

	time.Sleep(200 * time.Millisecond)
	assertExists(t, m.checkpointDir("a"))
	unlock()
	if err := <-done; err != nil {
		t.Fatalf("DeleteCheckpoint(a): %v", err)
	}
	assertMissing(t, m.checkpointDir("a"))
}

// A checkpoint left creating by a snapshot that ended can be deleted.
func TestDeleteCheckpointCreatingAfterSnapshotEnded(t *testing.T) {
	m := newManager(t.TempDir())
	if err := m.saveMetadata("a", Metadata{ID: "a", LayerIDs: []string{"a"}, Status: CheckpointStatusCreating, CreatedFromForkID: "f1"}); err != nil {
		t.Fatalf("saveMetadata: %v", err)
	}
	unlock, err := lockFlush(m.forkLockPath("f1"))
	if err != nil {
		t.Fatalf("lock fork f1: %v", err)
	}
	if err := m.DeleteCheckpoint("a"); err == nil || !strings.Contains(err.Error(), "is being created") {
		t.Fatalf("DeleteCheckpoint(a) while f1 is locked = %v, want a being-created error", err)
	}
	unlock()
	if err := m.DeleteCheckpoint("a"); err != nil {
		t.Fatalf("DeleteCheckpoint(a) after the snapshot ended: %v", err)
	}
	assertMissing(t, filepath.Join(m.metadataDir, "a.json"))
}

// ListCheckpoints leaves out a checkpoint named environment; delete does not.
func TestDeleteCheckpointSeesEnvironmentID(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "environment", CheckpointStatusReady, "a")
	err := m.DeleteCheckpoint("a")
	if want := "checkpoint a is referenced by checkpoints environment"; err == nil || err.Error() != want {
		t.Fatalf("DeleteCheckpoint(a) = %v, want %q", err, want)
	}

	// A record of another shape under that name is skipped.
	if err := os.WriteFile(filepath.Join(m.metadataDir, "environment.json"), []byte(`{"layer_ids": 1}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := m.DeleteCheckpoint("a"); err != nil {
		t.Fatalf("DeleteCheckpoint(a): %v", err)
	}
}

// A delete removes what earlier deletes left in trash/.
func TestDeleteCheckpointRemovesOldTrash(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	old := filepath.Join(m.trashDir(), "b-123", "checkpoint", "upper")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := m.DeleteCheckpoint("a"); err != nil {
		t.Fatalf("DeleteCheckpoint(a): %v", err)
	}
	assertTrashEmpty(t, m)
}

// Materialize checks the checkpoint again under the session lock.
func TestMaterializeRechecksCheckpoint(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	ckpt, err := m.LoadCheckpoint("a")
	if err != nil {
		t.Fatalf("LoadCheckpoint: %v", err)
	}

	if err := os.Remove(filepath.Join(m.metadataDir, "a.json")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := NewCRIUMaterializer(m).Materialize(ckpt, ForkSpec{ID: "f1"}); err == nil || err.Error() != "checkpoint a not found" {
		t.Fatalf("Materialize of a deleted checkpoint = %v, want not found", err)
	}
	assertMissing(t, m.forkDir("f1"))

	if err := m.saveMetadata("a", Metadata{ID: "a", LayerIDs: []string{"a"}, Status: CheckpointStatusCreating}); err != nil {
		t.Fatalf("saveMetadata: %v", err)
	}
	if _, err := NewCRIUMaterializer(m).Materialize(ckpt, ForkSpec{ID: "f1"}); err == nil || err.Error() != "checkpoint a is being created" {
		t.Fatalf("Materialize of a checkpoint being created = %v, want a being-created error", err)
	}
	assertMissing(t, m.forkDir("f1"))
}

// Blame fails, instead of skipping the layer, when a layer of its chain is
// gone.
func TestBlameFailsOnMissingLayer(t *testing.T) {
	m := newManager(t.TempDir())
	original := t.TempDir()
	if err := os.WriteFile(filepath.Join(original, "f.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	for _, md := range []Metadata{
		{ID: "a", LayerIDs: []string{"a"}, OriginalDir: original, Status: CheckpointStatusReady},
		{ID: "b", ParentID: "a", LayerIDs: []string{"a", "b"}, OriginalDir: original, Status: CheckpointStatusReady},
	} {
		if err := m.saveMetadata(md.ID, md); err != nil {
			t.Fatalf("saveMetadata(%s): %v", md.ID, err)
		}
		if err := os.MkdirAll(m.checkpointUpperDir(md.ID), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}
	chain, err := m.LoadBlameChain("b")
	if err != nil {
		t.Fatalf("LoadBlameChain(b): %v", err)
	}
	if _, err := chain.Blame("/f.txt"); err != nil {
		t.Fatalf("Blame(/f.txt): %v", err)
	}
	if err := os.RemoveAll(m.checkpointDir("a")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if _, err := chain.Blame("/f.txt"); err == nil || !strings.Contains(err.Error(), "layer ") {
		t.Fatalf("Blame(/f.txt) with layer a gone = %v, want a missing-layer error", err)
	}
}
