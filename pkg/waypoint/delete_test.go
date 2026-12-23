package waypoint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

// mustRemove deletes a checkpoint and expects its files to go at once.
func mustRemove(t *testing.T, m *Manager, id string) {
	t.Helper()
	refs, err := m.DeleteCheckpoint(id)
	if err != nil || refs != nil {
		t.Fatalf("DeleteCheckpoint(%s) = %+v, %v; want removed", id, refs, err)
	}
	assertRemoved(t, m, id)
}

// mustMark deletes a checkpoint and expects it to stay, marked, because of
// the given checkpoints and forks.
func mustMark(t *testing.T, m *Manager, id string, want CheckpointReferences) {
	t.Helper()
	refs, err := m.DeleteCheckpoint(id)
	if err != nil {
		t.Fatalf("DeleteCheckpoint(%s): %v", id, err)
	}
	if !reflect.DeepEqual(refs, &want) {
		t.Fatalf("DeleteCheckpoint(%s) references = %+v, want %+v", id, refs, &want)
	}
	assertMarked(t, m, id)
}

func assertRemoved(t *testing.T, m *Manager, ids ...string) {
	t.Helper()
	for _, id := range ids {
		assertMissing(t, m.checkpointDir(id))
		assertMissing(t, filepath.Join(m.metadataDir, id+".json"))
		assertMissing(t, m.deletedMarkerPath(id))
	}
}

func assertMarked(t *testing.T, m *Manager, ids ...string) {
	t.Helper()
	for _, id := range ids {
		assertExists(t, m.checkpointDir(id))
		assertExists(t, m.deletedMarkerPath(id))
		md, err := m.loadMetadata(id)
		if err != nil || md.Status != CheckpointStatusDeleted {
			t.Errorf("metadata of %s = %+v, %v; want status deleted", id, md, err)
		}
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

	mustRemove(t, m, "c")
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
	mustRemove(t, m, "c")
}

func TestDeleteCheckpointMarksReferenced(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "b", CheckpointStatusReady, "a")
	writeTestCheckpoint(t, m, "c", CheckpointStatusFailed, "a", "b")
	writeTestCheckpoint(t, m, "d", CheckpointStatusReady, "a")
	writeTestFork(t, m, "main", "a", "b")
	writeTestFork(t, m, "f1", "a", "d")
	diff := writeTestDiff(t, m, "a", "d")

	want := CheckpointReferences{Checkpoints: []string{"b", "c", "d"}, Forks: []string{"f1", "main"}}
	if got := want.String(); got != "checkpoints b, c, d and forks f1, main" {
		t.Errorf("String() = %q", got)
	}
	mustMark(t, m, "a", want)
	mustMark(t, m, "a", want) // again: nothing changes
	mustMark(t, m, "d", CheckpointReferences{Forks: []string{"f1"}})
	// A deleted checkpoint does not count as a user of its ancestors.
	mustMark(t, m, "a", CheckpointReferences{Checkpoints: []string{"b", "c"}, Forks: []string{"f1", "main"}})
	assertExists(t, diff)
	assertTrashEmpty(t, m)

	listing, err := m.ListSession()
	if err != nil {
		t.Fatalf("ListSession: %v", err)
	}
	status := map[string]CheckpointStatus{}
	for _, md := range listing.Checkpoints {
		status[md.ID] = md.Status
	}
	if want := map[string]CheckpointStatus{"a": "deleted", "b": "ready", "c": "failed", "d": "deleted"}; !reflect.DeepEqual(status, want) {
		t.Errorf("listed status = %v, want %v", status, want)
	}

	// The end of f1 frees d; a stays in use through b, c and main.
	if err := m.DestroyFork("f1"); err != nil {
		t.Fatalf("DestroyFork(f1): %v", err)
	}
	assertRemoved(t, m, "d")
	assertMissing(t, diff)
	assertMarked(t, m, "a")
	assertTrashEmpty(t, m)
}

// Removing the last user of a chain of deleted checkpoints removes them all,
// and stops at the first one that is still used.
func TestReclaimGoesUpward(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "root", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady, "root")
	writeTestCheckpoint(t, m, "b", CheckpointStatusReady, "root", "a")
	writeTestCheckpoint(t, m, "c", CheckpointStatusReady, "root", "a", "b")
	writeTestCheckpoint(t, m, "side", CheckpointStatusReady, "root")
	pair := writeTestDiff(t, m, "a", "b")
	mustMark(t, m, "root", CheckpointReferences{Checkpoints: []string{"a", "b", "c", "side"}})
	mustMark(t, m, "a", CheckpointReferences{Checkpoints: []string{"b", "c"}})
	mustMark(t, m, "b", CheckpointReferences{Checkpoints: []string{"c"}})

	mustRemove(t, m, "c")
	assertRemoved(t, m, "a", "b", "c")
	assertMissing(t, pair)
	assertMarked(t, m, "root")
	assertExists(t, m.checkpointDir("side"))
	assertTrashEmpty(t, m)

	mustRemove(t, m, "side")
	assertRemoved(t, m, "root")
}

// A fork uses every checkpoint in its LayerIDs, also through deleted ones.
func TestReclaimKeepsAncestorsOfUsed(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "b", CheckpointStatusReady, "a")
	writeTestCheckpoint(t, m, "c", CheckpointStatusReady, "a", "b")
	writeTestFork(t, m, "f1", "a", "b")
	mustMark(t, m, "a", CheckpointReferences{Checkpoints: []string{"b", "c"}, Forks: []string{"f1"}})
	mustMark(t, m, "b", CheckpointReferences{Checkpoints: []string{"c"}, Forks: []string{"f1"}})
	mustRemove(t, m, "c")
	assertMarked(t, m, "a", "b")

	if err := m.DestroyFork("f1"); err != nil {
		t.Fatalf("DestroyFork(f1): %v", err)
	}
	assertRemoved(t, m, "a", "b")
}

// Deleted checkpoints cannot be forked, diffed or blamed; blame of a
// descendant still names them.
func TestDeletedCheckpointIsRefused(t *testing.T) {
	m := newManager(t.TempDir())
	original := t.TempDir()
	for _, md := range []Metadata{
		{ID: "a", LayerIDs: []string{"a"}, OriginalDir: original, Status: CheckpointStatusReady},
		{ID: "b", ParentID: "a", LayerIDs: []string{"a", "b"}, OriginalDir: original, Status: CheckpointStatusReady},
	} {
		if err := m.saveMetadata(md.ID, md); err != nil {
			t.Fatalf("saveMetadata(%s): %v", md.ID, err)
		}
		for _, dir := range []string{m.checkpointUpperDir(md.ID), m.checkpointCriuDir(md.ID)} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(m.checkpointUpperDir("a"), "f.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// A stored result of the pair must not be served either.
	target, err := normalizeTargetDir("/")
	if err != nil {
		t.Fatalf("normalizeTargetDir: %v", err)
	}
	result, err := computeResultPath(m.diffDir(computeCkptsDiffID("a", "b")), target)
	if err != nil {
		t.Fatalf("computeResultPath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(result), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(result, []byte("{}"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, cached, err := m.setupDiffFS("a", "b", target); err != nil || cached == nil {
		t.Fatalf("setupDiffFS before the delete = %q, %v; want the stored result", cached, err)
	}

	mustMark(t, m, "a", CheckpointReferences{Checkpoints: []string{"b"}})

	_, forkErr := m.ForkCheckpoint("a", ForkSpec{ID: "f1"})
	_, blameErr := m.LoadBlameChain("a")
	for name, err := range map[string]error{
		"fork":        forkErr,
		"blame":       blameErr,
		"diff a b":    m.PrintDiff("a", "b", "/"),
		"diff b a":    m.PrintDiff("b", "a", "/"),
		"diff a a":    m.PrintDiff("a", "a", "/"),
		"diff --dir ": m.PrintDiff("a", "b", "/data"),
	} {
		if err == nil || err.Error() != "checkpoint a is deleted" {
			t.Errorf("%s of a deleted checkpoint = %v, want %q", name, err, "checkpoint a is deleted")
		}
	}
	assertMissing(t, m.forkDir("f1"))

	chain, err := m.LoadBlameChain("b")
	if err != nil {
		t.Fatalf("LoadBlameChain(b): %v", err)
	}
	res, err := chain.Blame("/f.txt")
	if err != nil {
		t.Fatalf("Blame(/f.txt): %v", err)
	}
	if res.Origins["a"] != 1 {
		t.Errorf("Blame(/f.txt) origins = %v, want one line from a", res.Origins)
	}
}

// What a delete that stopped half-way leaves behind is cleared by the next
// one.
func TestReclaimAfterInterruptedDelete(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "b", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "c", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "d", CheckpointStatusReady)
	if err := os.MkdirAll(m.deletedDir(), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// b: marked in both places, nothing removed yet. c: a marker without the
	// status. gone: a marker without a checkpoint. d: marked, and its
	// directory is already gone.
	for _, id := range []string{"b", "c", "d", "gone"} {
		if err := os.WriteFile(m.deletedMarkerPath(id), nil, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	for _, id := range []string{"b", "d"} {
		if err := m.saveMetadata(id, Metadata{ID: id, LayerIDs: []string{id}, Status: CheckpointStatusDeleted}); err != nil {
			t.Fatalf("saveMetadata: %v", err)
		}
	}
	if err := os.RemoveAll(m.checkpointDir("d")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	if err := m.reclaimCheckpoints(); err != nil {
		t.Fatalf("reclaimCheckpoints: %v", err)
	}
	assertRemoved(t, m, "b", "d")
	assertExists(t, m.checkpointDir("a"))
	assertExists(t, m.checkpointDir("c"))
	entries, err := os.ReadDir(m.deletedDir())
	if err != nil || len(entries) != 0 {
		t.Errorf("deleted/ holds %v, %v; want nothing", entries, err)
	}
}

// Nothing is read or locked in a session without deleted checkpoints.
func TestReclaimWithoutDeleted(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	if err := os.WriteFile(filepath.Join(m.metadataDir, "bad.json"), []byte("{"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := m.reclaimCheckpoints(); err != nil {
		t.Fatalf("reclaimCheckpoints: %v", err)
	}
	assertMissing(t, m.sessionLockPath())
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
	if _, err := m.DeleteCheckpoint("a"); err == nil || !strings.Contains(err.Error(), "a is marked as deleted") || !strings.Contains(err.Error(), "record of fork f2") {
		t.Fatalf("DeleteCheckpoint(a) = %v, want an error naming fork f2", err)
	}
	assertExists(t, m.checkpointDir("a"))

	if err := os.RemoveAll(m.forkDir("f2")); err != nil {
		t.Fatalf("RemoveAll(f2): %v", err)
	}
	mustRemove(t, m, "a")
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
		if _, err := m.DeleteCheckpoint(id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("DeleteCheckpoint(%q) = %v, want an error containing %q", id, err, want)
		}
	}
	assertExists(t, m.checkpointDir("creating"))

	// Metadata whose directory is already gone, as a delete stopped
	// half-way leaves it, is removed.
	if err := m.saveMetadata("orphan", Metadata{ID: "orphan", LayerIDs: []string{"orphan"}, Status: CheckpointStatusReady}); err != nil {
		t.Fatalf("saveMetadata: %v", err)
	}
	mustRemove(t, m, "orphan")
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

	lock, busy, err := tryLockDir(workspace)
	if err != nil || busy {
		t.Fatalf("tryLockDir = busy %v, err %v", busy, err)
	}
	mustMark(t, m, "b", CheckpointReferences{})
	assertExists(t, workspace)
	assertTrashEmpty(t, m)
	lock.Close()

	if os.Geteuid() != 0 {
		t.Skip("removing a diff workspace unmounts its views, which requires root")
	}
	// The workspace of an interrupted diff is removed with the pair.
	mustRemove(t, m, "b")
	assertMissing(t, dir)
}

// A deleted checkpoint that a running diff reads keeps its deleted ancestors.
func TestReclaimKeepsAncestorsOfRunningDiff(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "b", CheckpointStatusReady, "a")
	writeTestCheckpoint(t, m, "x", CheckpointStatusReady)
	workspace := filepath.Join(writeTestDiff(t, m, "x", "b"), "temp-root")
	if err := os.Mkdir(workspace, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	lock, busy, err := tryLockDir(workspace)
	if err != nil || busy {
		t.Fatalf("tryLockDir = busy %v, err %v", busy, err)
	}
	mustMark(t, m, "a", CheckpointReferences{Checkpoints: []string{"b"}})
	mustMark(t, m, "b", CheckpointReferences{})
	assertMarked(t, m, "a", "b")
	if got := (&CheckpointReferences{}).String(); got != "a running diff" {
		t.Errorf("String() = %q", got)
	}

	// The diff removes its workspace, then reclaims.
	if err := os.Remove(workspace); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	lock.Close()
	if err := m.reclaimCheckpoints(); err != nil {
		t.Fatalf("reclaimCheckpoints: %v", err)
	}
	assertRemoved(t, m, "a", "b")
	assertExists(t, m.checkpointDir("x"))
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

	mustRemove(t, m, "a")
	assertMissing(t, m.checkpointTmpfsDir("a"))
	assertExists(t, m.checkpointTmpfsDir("b"))
	// A flush that starts after the delete finds nothing to flush.
	if err := m.FlushCheckpointImages("a"); err != nil {
		t.Fatalf("FlushCheckpointImages(a): %v", err)
	}
	assertMissing(t, m.checkpointDir("a"))

	mustRemove(t, m, "b")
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
	go func() {
		_, err := m.DeleteCheckpoint("a")
		done <- err
	}()

	time.Sleep(200 * time.Millisecond)
	assertMarked(t, m, "a")
	// The session lock is free while the delete waits.
	if err := m.withSessionLock(func() error { return nil }); err != nil {
		t.Fatalf("withSessionLock: %v", err)
	}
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
	if _, err := m.DeleteCheckpoint("a"); err == nil || !strings.Contains(err.Error(), "is being created") {
		t.Fatalf("DeleteCheckpoint(a) while f1 is locked = %v, want a being-created error", err)
	}
	unlock()
	mustRemove(t, m, "a")
	assertMissing(t, filepath.Join(m.metadataDir, "a.json"))
}

// ListCheckpoints leaves out a checkpoint named environment; delete does not.
func TestDeleteCheckpointSeesEnvironmentID(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	writeTestCheckpoint(t, m, "environment", CheckpointStatusReady, "a")
	mustMark(t, m, "a", CheckpointReferences{Checkpoints: []string{"environment"}})

	// A record of another shape under that name is skipped.
	if err := os.WriteFile(filepath.Join(m.metadataDir, "environment.json"), []byte(`{"layer_ids": 1}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	mustRemove(t, m, "a")
}

// A delete removes what earlier deletes left in trash/.
func TestDeleteCheckpointRemovesOldTrash(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	old := filepath.Join(m.trashDir(), "b-123", "checkpoint", "upper")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	mustRemove(t, m, "a")
	assertTrashEmpty(t, m)
}

// Materialize checks the checkpoint again under the session lock.
// Any later call removes what a killed one left in trash/, but not a directory
// whose owner is still removing it.
func TestReclaimCollectsTrash(t *testing.T) {
	m := newManager(t.TempDir())
	writeTestCheckpoint(t, m, "a", CheckpointStatusReady)
	left := filepath.Join(m.trashDir(), "123")
	owned := filepath.Join(m.trashDir(), "456")
	for _, dir := range []string{left, owned} {
		if err := os.MkdirAll(filepath.Join(dir, "x", "checkpoint", "upper"), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}
	lock, busy, err := tryLockDir(owned)
	if err != nil || busy {
		t.Fatalf("tryLockDir = busy %v, err %v", busy, err)
	}
	if err := m.reclaimCheckpoints(); err != nil {
		t.Fatalf("reclaimCheckpoints: %v", err)
	}
	entries, err := os.ReadDir(m.trashDir())
	if err != nil || len(entries) != 1 || entries[0].Name() != "456" {
		t.Errorf("trash holds %v, %v; want only 456", entries, err)
	}
	assertExists(t, filepath.Join(owned, "x", "checkpoint", "upper"))

	lock.Close()
	if err := m.reclaimCheckpoints(); err != nil {
		t.Fatalf("reclaimCheckpoints: %v", err)
	}
	assertTrashEmpty(t, m)
	assertExists(t, m.checkpointDir("a"))
}

// Many checkpoints go in one call without holding a file open for each.
func TestReclaimManyCheckpoints(t *testing.T) {
	m := newManager(t.TempDir())
	var layers []string
	for i := range 300 {
		id := fmt.Sprintf("c%03d", i)
		writeTestCheckpoint(t, m, id, CheckpointStatusReady, layers...)
		layers = append(layers, id)
	}
	last := layers[len(layers)-1]
	pair := writeTestDiff(t, m, layers[0], last)
	for _, id := range layers[:len(layers)-1] {
		if err := m.withSessionLock(func() error { return m.markDeleted(id) }); err != nil {
			t.Fatalf("markDeleted(%s): %v", id, err)
		}
	}
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatalf("Getrlimit: %v", err)
	}
	low := limit
	low.Cur = 100
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &low); err != nil {
		t.Fatalf("Setrlimit: %v", err)
	}
	defer unix.Setrlimit(unix.RLIMIT_NOFILE, &limit)
	mustRemove(t, m, last)
	assertRemoved(t, m, layers...)
	assertMissing(t, pair)
	assertTrashEmpty(t, m)
}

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

	if err := m.saveMetadata("a", Metadata{ID: "a", LayerIDs: []string{"a"}, Status: CheckpointStatusDeleted}); err != nil {
		t.Fatalf("saveMetadata: %v", err)
	}
	if _, err := NewCRIUMaterializer(m).Materialize(ckpt, ForkSpec{ID: "f1"}); err == nil || err.Error() != "checkpoint a is deleted" {
		t.Fatalf("Materialize of a deleted checkpoint = %v, want a deleted error", err)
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
