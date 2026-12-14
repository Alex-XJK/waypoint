package waypoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func writeTestCharacterDeviceWhiteout(t *testing.T, path string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}

	// OverlayFS character-device whiteout: device number 0:0.
	dev := int(unix.Mkdev(0, 0))
	if err := unix.Mknod(path, unix.S_IFCHR|0600, dev); err != nil {
		if errors.Is(err, unix.EPERM) ||
			errors.Is(err, unix.EACCES) ||
			errors.Is(err, unix.ENOTSUP) ||
			errors.Is(err, unix.EOPNOTSUPP) {
			t.Skipf("cannot create character-device whiteout in this environment: %v", err)
		}
		t.Fatalf("creating character-device whiteout: %v", err)
	}
}

func writeTestOpaqueDirectory(t *testing.T, path string) {
	t.Helper()

	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}

	if err := unix.Setxattr(
		path,
		"trusted.overlay.opaque",
		[]byte("y"),
		0,
	); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			t.Skipf("cannot set trusted.overlay.opaque in this environment: %v", err)
		}
		t.Fatalf("setting trusted.overlay.opaque: %v", err)
	}
}

func writeTestXattrWhiteout(t *testing.T, path string) {
	t.Helper()
	writeTestFile(t, path, "")
	if err := unix.Setxattr(path, "trusted.overlay.whiteout", []byte("y"), 0); err != nil {
		t.Skipf("cannot set trusted.overlay.whiteout in this environment: %v", err)
	}
}

func assertChangeType(t *testing.T, records []BlameVersion, expected ...ChangeType) {
	t.Helper()

	if len(records) != len(expected) {
		t.Fatalf("expected %d blame records, got %d: %+v",
			len(expected), len(records), records)
	}

	for i, change := range expected {
		if records[i].ChangeType != change {
			t.Errorf("record %d: expected change type %v, got %v",
				i, change, records[i].ChangeType)
		}
	}
}

// checkDir applies one layer to prevState and records the change it makes:
// the call shape the TestCheckDir_* tests use.
func checkDir(rootViewDir, _, targetPath string, prevState *state, blamed *[]BlameVersion, ckptID string) (bool, error) {
	event, err := advance(prevState, rootViewDir, ckptID, targetPath)
	if err != nil || event == nil {
		return false, err
	}
	if blamed != nil {
		change, err := eventChangeType(event, newCompareBufs())
		if err != nil {
			return false, err
		}
		*blamed = append(*blamed, BlameVersion{CheckpointID: ckptID, ChangeType: change})
	}
	return true, nil
}

// newBlameTestChain makes a session directory with an original rootfs and one ready
// checkpoint per layer ID, each chained on the ones before it. It returns the
// manager, the original rootfs and a function giving a layer's upper directory.
func newBlameTestChain(t *testing.T, layerIDs ...string) (*Manager, string, func(string) string) {
	t.Helper()
	base := t.TempDir()
	m := &Manager{baseDir: base, metadataDir: filepath.Join(base, "metadata")}
	original := filepath.Join(base, "original")
	for _, dir := range []string{original, m.metadataDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range layerIDs {
		if err := os.MkdirAll(m.checkpointUpperDir(id), 0755); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(Metadata{
			ID: id, LayerIDs: layerIDs[:i+1], OriginalDir: original, Status: CheckpointStatusReady,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(m.metadataDir, id+".json"), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return m, original, func(id string) string { return m.checkpointUpperDir(id) }
}

func blameOf(t *testing.T, m *Manager, ckptID, path string) *BlameResult {
	t.Helper()
	chain, err := m.LoadBlameChain(ckptID)
	if err != nil {
		t.Fatal(err)
	}
	res, err := chain.Blame(path)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// blameOfVersions blames a file that checkpoints c0, c1, ... write with the
// given contents, at the last of them.
func blameOfVersions(t *testing.T, contents ...string) *BlameResult {
	t.Helper()
	ids := make([]string, len(contents))
	for i := range contents {
		ids[i] = fmt.Sprintf("c%d", i)
	}
	m, _, upper := newBlameTestChain(t, ids...)
	for i, content := range contents {
		writeTestFile(t, filepath.Join(upper(ids[i]), "app/file.txt"), content)
	}
	return blameOf(t, m, ids[len(ids)-1], "/app/file.txt")
}

// Diffs run together while their inputs fit the budget; one that does not fit
// waits, and one larger than the whole budget runs alone.
func TestDiffBudgetBoundsTheBytesInFlight(t *testing.T) {
	budget := newDiffBudget()
	waits := func(size int64) (acquired chan func(), waited bool) {
		acquired = make(chan func(), 1)
		go func() { acquired <- budget.acquire(size) }()
		select {
		case release := <-acquired:
			acquired <- release
			return acquired, false
		case <-time.After(50 * time.Millisecond):
			return acquired, true
		}
	}

	half := int64(blameDiffBudgetBytes / 2)
	first, waited := waits(half)
	if waited {
		t.Fatal("the first diff waited")
	}
	second, waited := waits(half)
	if waited {
		t.Fatal("a diff that fits the budget waited")
	}
	third, waited := waits(1)
	if !waited {
		t.Fatal("a diff entered over the budget")
	}
	(<-first)()
	(<-third)() // one half and one byte now fit
	(<-second)()

	huge, waited := waits(3 * blameDiffBudgetBytes)
	if waited {
		t.Fatal("a diff larger than the budget waited although nothing was running")
	}
	small, waited := waits(1)
	if !waited {
		t.Fatal("a diff entered beside one larger than the budget")
	}
	(<-huge)()
	(<-small)()
}

// As in git, only the first 8000 bytes are looked at.
func TestOpenAndSniffLooksAtTheFirst8000Bytes(t *testing.T) {
	withNULAt := func(index, size int) string {
		content := []byte(strings.Repeat("x", size))
		content[index] = 0
		return string(content)
	}
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{"empty", "", false},
		{"short text", "hello\n", false},
		{"short with a NUL", "a\x00b", true},
		{"NUL in the last byte looked at", withNULAt(blameBinarySniffBytes-1, 9000), true},
		{"NUL just after it", withNULAt(blameBinarySniffBytes, 9000), false},
		{"long text", strings.Repeat("line\n", 4000), false},
	}
	bufs := newCompareBufs()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "f")
			writeTestFile(t, path, tc.content)
			file, got, err := openAndSniff(path, int64(len(tc.content)), bufs.left)
			if err != nil {
				t.Fatal(err)
			}
			file.close()
			if got != tc.want {
				t.Fatalf("binary = %v, want %v", got, tc.want)
			}
		})
	}
}

// A file is read whole after its first bytes were looked at, whatever size
// the caller expected.
func TestSniffedFileReadsTheWholeFile(t *testing.T) {
	for _, content := range []string{"", "short\n", strings.Repeat("0123456789\n", 20000)} {
		path := filepath.Join(t.TempDir(), "f")
		writeTestFile(t, path, content)
		for _, size := range []int64{0, 10, int64(len(content))} { // the size is only a hint
			file, binary, err := openAndSniff(path, size, newCompareBufs().left)
			if err != nil || binary {
				t.Fatalf("openAndSniff: binary=%v, error %v", binary, err)
			}
			got, err := file.readString(path, size)
			if err != nil {
				t.Fatal(err)
			}
			if got != content {
				t.Fatalf("read %d bytes with size hint %d, want %d", len(got), size, len(content))
			}
		}
	}
}

func TestLookupLayer(t *testing.T) {
	const target = "/app/src/main.py"
	cases := []struct {
		name  string
		build func(t *testing.T, layer string)
		want  layerEntry
	}{
		{"empty layer", func(t *testing.T, layer string) {}, layerUntouched},
		{"only directories above the target", func(t *testing.T, layer string) {
			writeTestFile(t, filepath.Join(layer, "app/src/other.py"), "x\n")
		}, layerUntouched},
		{"file at the target", func(t *testing.T, layer string) {
			writeTestFile(t, filepath.Join(layer, "app/src/main.py"), "x\n")
		}, layerPresent},
		{"empty file at the target", func(t *testing.T, layer string) {
			writeTestFile(t, filepath.Join(layer, "app/src/main.py"), "")
		}, layerPresent},
		{"symlink at the target", func(t *testing.T, layer string) {
			writeTestFile(t, filepath.Join(layer, "app/src/other.py"), "x\n")
			if err := os.Symlink("other.py", filepath.Join(layer, "app/src/main.py")); err != nil {
				t.Fatal(err)
			}
		}, layerPresent},
		{"directory at the target", func(t *testing.T, layer string) {
			writeTestFile(t, filepath.Join(layer, "app/src/main.py/inner"), "x\n")
		}, layerDir},
		{"file above the target", func(t *testing.T, layer string) {
			writeTestFile(t, filepath.Join(layer, "app/src"), "x\n")
		}, layerHidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layer := t.TempDir()
			tc.build(t, layer)
			got, hostPath, err := lookupLayer(layer, target)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("lookupLayer = %d, want %d", got, tc.want)
			}
			if wantPath := filepath.Join(layer, target); got == layerPresent && hostPath != wantPath {
				t.Fatalf("host path = %q, want %q", hostPath, wantPath)
			}
		})
	}
}

// A symlink above the target hides it. The lookup must not walk through the
// link, which may point outside the layer.
func TestLookupLayerDoesNotFollowSymlinks(t *testing.T) {
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "src/main.py"), "outside\n")
	layer := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(layer, "app")); err != nil {
		t.Fatal(err)
	}

	got, hostPath, err := lookupLayer(layer, "/app/src/main.py")
	if err != nil {
		t.Fatal(err)
	}
	if got != layerHidden || hostPath != "" {
		t.Fatalf("lookupLayer = %d %q, want hidden and no path", got, hostPath)
	}
}

func TestLookupLayerWhiteoutsAndOpaqueDirectories(t *testing.T) {
	const target = "/app/src/main.py"
	cases := []struct {
		name  string
		build func(t *testing.T, layer string)
		want  layerEntry
	}{
		{"whiteout at the target", func(t *testing.T, layer string) {
			writeTestCharacterDeviceWhiteout(t, filepath.Join(layer, "app/src/main.py"))
		}, layerHidden},
		{"whiteout above the target", func(t *testing.T, layer string) {
			writeTestCharacterDeviceWhiteout(t, filepath.Join(layer, "app/src"))
		}, layerHidden},
		{"xattr whiteout at the target", func(t *testing.T, layer string) {
			writeTestXattrWhiteout(t, filepath.Join(layer, "app/src/main.py"))
		}, layerHidden},
		{"opaque directory without the target", func(t *testing.T, layer string) {
			writeTestOpaqueDirectory(t, filepath.Join(layer, "app"))
		}, layerHidden},
		{"opaque directory two levels above the missing entry", func(t *testing.T, layer string) {
			writeTestOpaqueDirectory(t, filepath.Join(layer, "app"))
			writeTestFile(t, filepath.Join(layer, "app/src/other.py"), "x\n")
		}, layerHidden},
		{"opaque directory with the target", func(t *testing.T, layer string) {
			writeTestOpaqueDirectory(t, filepath.Join(layer, "app"))
			writeTestFile(t, filepath.Join(layer, "app/src/main.py"), "x\n")
		}, layerPresent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layer := t.TempDir()
			tc.build(t, layer)
			got, _, err := lookupLayer(layer, target)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("lookupLayer = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestCheckDir_AddFile(t *testing.T) {
	root := t.TempDir()
	target := "/app/file.txt"

	writeTestFile(t, filepath.Join(root, "app/file.txt"), "hello\n")

	prev := &state{
		visible: false,
		ckptID:  "previous",
	}
	var records []BlameVersion

	found, err := checkDir(root, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("expected target to be found")
	}
	if !prev.visible {
		t.Fatal("expected target to be visible")
	}
	if prev.ckptID != "checkpoint-1" {
		t.Errorf("expected checkpoint-1, got %s", prev.ckptID)
	}

	assertChangeType(t, records, ChangeTypeAdded)
}

func TestCheckDir_ModifyFile(t *testing.T) {
	root := t.TempDir()
	target := "/app/file.txt"

	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "file.txt")
	writeTestFile(t, oldFile, "old content\n")

	newFile := filepath.Join(root, "app/file.txt")
	writeTestFile(t, newFile, "new content\n")

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "previous",
	}
	var records []BlameVersion

	found, err := checkDir(root, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("expected target to be found")
	}

	assertChangeType(t, records, ChangeTypeModified)
}

// A layer that copied the file up without changing its content, as chmod,
// chown or touch do, is blamed with change type metadata.
func TestCheckDir_SameContentCopyIsMetadata(t *testing.T) {
	root := t.TempDir()
	target := "/app/file.txt"

	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "file.txt")
	writeTestFile(t, oldFile, "same content\n")

	newFile := filepath.Join(root, "app/file.txt")
	writeTestFile(t, newFile, "same content\n")
	if err := os.Chmod(newFile, 0o600); err != nil {
		t.Fatal(err)
	}

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "previous",
	}
	var records []BlameVersion

	found, err := checkDir(root, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("expected target to be found")
	}
	assertChangeType(t, records, ChangeTypeMetadata)

	// A later layer with new content is a modification again.
	nextRoot := t.TempDir()
	writeTestFile(t, filepath.Join(nextRoot, "app/file.txt"), "new content\n")
	if _, err := checkDir(nextRoot, "/", target, prev, &records, "checkpoint-2"); err != nil {
		t.Fatal(err)
	}
	assertChangeType(t, records, ChangeTypeMetadata, ChangeTypeModified)
}

// A symlink that is created again stays a modification.
func TestCheckDir_RecreatedSymlinkIsModified(t *testing.T) {
	root := t.TempDir()
	target := "/app/link"

	oldRoot := t.TempDir()
	oldLink := filepath.Join(oldRoot, "link")
	if err := os.Symlink("a", oldLink); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b", filepath.Join(root, "app/link")); err != nil {
		t.Fatal(err)
	}

	prev := &state{visible: true, rootViewPath: oldLink, ckptID: "previous"}
	var records []BlameVersion
	if _, err := checkDir(root, "/", target, prev, &records, "checkpoint-1"); err != nil {
		t.Fatal(err)
	}
	assertChangeType(t, records, ChangeTypeModified)
}

func TestCheckDir_ReplaceAncestorWithRegularFile(t *testing.T) {
	root := t.TempDir()
	target := "/app/repl/inner.txt"

	// Previous checkpoint: the target exists as a regular file.
	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "app", "repl", "inner.txt")
	writeTestFile(t, oldFile, "original content\n")

	prev := state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "checkpoint-1",
	}

	// Current checkpoint: /app/repl is replaced by a regular file.
	writeTestFile(t, filepath.Join(root, "app", "repl"), "replacement\n")

	var records []BlameVersion

	found, err := checkDir(root, "/", target, &prev, &records, "checkpoint-2")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("expected ancestor replacement to hide target")
	}
	if prev.visible {
		t.Fatal("expected target to become invisible")
	}
	if prev.ckptID != "checkpoint-2" {
		t.Errorf("expected ckptID checkpoint-2, got %q", prev.ckptID)
	}

	assertChangeType(t, records, ChangeTypeDeleted)
}

func TestCheckDir_ReplaceAncestorWithSymlink(t *testing.T) {
	root := t.TempDir()
	target := "/app/repl/inner.txt"

	// Previous checkpoint: the target exists as a regular file.
	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "app", "repl", "inner.txt")
	writeTestFile(t, oldFile, "original content\n")

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "previous",
	}

	// Current checkpoint: /app/repl is replaced by a symlink.
	if err := os.MkdirAll(filepath.Join(root, "app"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/somewhere/else", filepath.Join(root, "app", "repl")); err != nil {
		t.Fatal(err)
	}

	var records []BlameVersion

	found, err := checkDir(root, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("expected symlink ancestor to hide target")
	}
	if prev.visible {
		t.Fatal("expected target to become invisible")
	}
	if prev.ckptID != "checkpoint-1" {
		t.Errorf("expected ckptID checkpoint-1, got %q", prev.ckptID)
	}

	assertChangeType(t, records, ChangeTypeDeleted)
}

func TestCheckDir_ReplaceFileWithDirectory(t *testing.T) {
	root := t.TempDir()
	target := "/app/file.txt"

	// Previous checkpoint: the target exists as a regular file.
	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "app", "file.txt")
	writeTestFile(t, oldFile, "original content\n")

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "previous",
	}

	// Current checkpoint: /app/file.txt is replaced by a directory.
	writeTestFile(t, filepath.Join(root, "app", "file.txt", "inner.txt"), "inner\n")

	var records []BlameVersion

	found, err := checkDir(root, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("expected directory at the target path to hide target")
	}
	if prev.visible {
		t.Fatal("expected target to become invisible")
	}
	if prev.ckptID != "checkpoint-1" {
		t.Errorf("expected ckptID checkpoint-1, got %q", prev.ckptID)
	}

	assertChangeType(t, records, ChangeTypeDeleted)
}

func TestCheckDir_RecreatedDirectoryAddsFile(t *testing.T) {
	target := "/app/repl/inner.txt"

	// Previous checkpoint: the target exists as a regular file.
	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "app", "repl", "inner.txt")
	writeTestFile(t, oldFile, "original content\n")

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "previous",
	}
	var records []BlameVersion

	// First checkpoint: replace the directory with a regular file.
	firstLayer := t.TempDir()
	writeTestFile(t, filepath.Join(firstLayer, "app", "repl"), "replacement\n")

	found, err := checkDir(firstLayer, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("expected ancestor replacement to hide target")
	}
	if prev.visible {
		t.Fatal("expected target to become invisible")
	}

	// Second checkpoint: recreate the directory and its original file.
	secondLayer := t.TempDir()
	newFile := filepath.Join(secondLayer, "app", "repl", "inner.txt")
	writeTestFile(t, newFile, "original content\n")

	found, err = checkDir(secondLayer, "/", target, prev, &records, "checkpoint-2")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("expected recreated target to be found")
	}
	if !prev.visible {
		t.Fatal("expected recreated target to become visible")
	}
	if prev.ckptID != "checkpoint-2" {
		t.Errorf("expected checkpoint-2, got %s", prev.ckptID)
	}

	assertChangeType(t, records,
		ChangeTypeDeleted,
		ChangeTypeAdded,
	)
}

func TestCheckDir_ReplaceAncestorThenModifyRecreatedFile(t *testing.T) {
	target := "/app/repl/inner.txt"

	// Previous checkpoint: the target exists as a regular file.
	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "app", "repl", "inner.txt")
	writeTestFile(t, oldFile, "original content\n")

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "previous",
	}
	var records []BlameVersion

	// First checkpoint: replace ancestor with a regular file.
	firstLayer := t.TempDir()
	writeTestFile(t, filepath.Join(firstLayer, "app", "repl"), "replacement\n")

	found, err := checkDir(firstLayer, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("expected ancestor replacement to hide target")
	}
	if prev.visible {
		t.Fatal("expected target to become invisible")
	}

	// Second checkpoint: recreate the target with new content.
	secondLayer := t.TempDir()
	secondFile := filepath.Join(secondLayer, "app", "repl", "inner.txt")
	writeTestFile(t, secondFile, "new content\n")

	found, err = checkDir(secondLayer, "/", target, prev, &records, "checkpoint-2")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("expected recreated target to be found")
	}
	if !prev.visible {
		t.Fatal("expected recreated target to become visible")
	}

	// Third checkpoint: modify the recreated file.
	thirdLayer := t.TempDir()
	thirdFile := filepath.Join(thirdLayer, "app", "repl", "inner.txt")
	writeTestFile(t, thirdFile, "modified content\n")

	found, err = checkDir(thirdLayer, "/", target, prev, &records, "checkpoint-3")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("expected modified target to be found")
	}

	if prev.ckptID != "checkpoint-3" {
		t.Errorf("expected checkpoint-3, got %s", prev.ckptID)
	}

	assertChangeType(t, records,
		ChangeTypeDeleted,
		ChangeTypeAdded,
		ChangeTypeModified,
	)
}

func TestCheckDir_DeleteFileWithCharacterDeviceWhiteout(t *testing.T) {
	target := "/app/repl/inner.txt"

	// Previous checkpoint: target exists.
	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "app", "repl", "inner.txt")
	writeTestFile(t, oldFile, "original content\n")

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "previous",
	}
	var records []BlameVersion

	// Current checkpoint: target is replaced by a 0:0 character device.
	root := t.TempDir()
	writeTestCharacterDeviceWhiteout(
		t,
		filepath.Join(root, "app", "repl", "inner.txt"),
	)

	found, err := checkDir(root, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("expected character-device whiteout to hide target")
	}
	if prev.visible {
		t.Fatal("expected target to become invisible")
	}
	if prev.ckptID != "checkpoint-1" {
		t.Errorf("expected checkpoint-1, got %s", prev.ckptID)
	}

	assertChangeType(t, records, ChangeTypeDeleted)
}

func TestCheckDir_DeleteDirectoryWithCharacterDeviceWhiteout(t *testing.T) {
	target := "/app/repl/inner.txt"

	// Previous checkpoint: target exists inside the directory.
	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "app", "repl", "inner.txt")
	writeTestFile(t, oldFile, "original content\n")

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "previous",
	}
	var records []BlameVersion

	// Current checkpoint: directory is replaced by a 0:0 character device.
	root := t.TempDir()
	writeTestCharacterDeviceWhiteout(
		t,
		filepath.Join(root, "app", "repl"),
	)

	found, err := checkDir(root, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("expected character-device whiteout to hide target")
	}
	if prev.visible {
		t.Fatal("expected target to become invisible")
	}
	if prev.ckptID != "checkpoint-1" {
		t.Errorf("expected checkpoint-1, got %s", prev.ckptID)
	}

	assertChangeType(t, records, ChangeTypeDeleted)
}

func TestCheckDir_UnrelatedFileModified_NoBlame(t *testing.T) {
	target := "/app/repl/inner.txt"

	// Previous state: target is visible from an earlier checkpoint.
	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "app", "repl", "inner.txt")
	writeTestFile(t, oldFile, "target content\n")

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "checkpoint-1",
	}
	var records []BlameVersion

	// Current layer only modifies an unrelated file. The target does not
	// appear in this layer.
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "app", "other.txt"), "new unrelated content\n")

	found, err := checkDir(root, "/", target, prev, &records, "checkpoint-2")
	if err != nil {
		t.Fatal(err)
	}

	if found {
		t.Fatal("expected no change to be found for the target")
	}

	if !prev.visible {
		t.Fatal("expected target to remain visible")
	}
	if prev.ckptID != "checkpoint-1" {
		t.Errorf("expected checkpoint-1 to remain unchanged, got %s", prev.ckptID)
	}
	if prev.rootViewPath != oldFile {
		t.Errorf("expected rootViewPath to remain %q, got %q", oldFile, prev.rootViewPath)
	}
	if len(records) != 0 {
		t.Fatalf("expected no blame records, got %d: %+v", len(records), records)
	}
}

func TestCheckDir_OpaqueDirectoryDeletesTarget(t *testing.T) {
	target := "/app/repl/inner.txt"

	// Previous checkpoint: the target exists inside the directory.
	oldRoot := t.TempDir()
	oldFile := filepath.Join(oldRoot, "app", "repl", "inner.txt")
	writeTestFile(t, oldFile, "original content\n")

	prev := &state{
		visible:      true,
		rootViewPath: oldFile,
		ckptID:       "previous",
	}
	var records []BlameVersion

	// Current checkpoint: /app/repl is opaque and does not contain the
	// target, so the lower-layer target is hidden.
	root := t.TempDir()
	writeTestOpaqueDirectory(t, filepath.Join(root, "app", "repl"))

	found, err := checkDir(root, "/", target, prev, &records, "checkpoint-1")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("expected opaque directory to hide target")
	}
	if prev.visible {
		t.Fatal("expected target to become invisible")
	}
	if prev.ckptID != "checkpoint-1" {
		t.Errorf("expected checkpoint-1, got %q", prev.ckptID)
	}

	assertChangeType(t, records, ChangeTypeDeleted)
}

func TestBlame_CarriesOriginsThroughEdits(t *testing.T) {
	m, original, upper := newBlameTestChain(t, "c1", "c2")
	writeTestFile(t, filepath.Join(original, "app/main.py"), "a\nb\nc\n")
	writeTestFile(t, filepath.Join(upper("c1"), "app/main.py"), "a\nB\nc\nd\n")
	writeTestFile(t, filepath.Join(upper("c2"), "app/main.py"), "x\na\nB\nc\nd\n")

	res := blameOf(t, m, "c2", "app/main.py")

	wantLines := []BlameLineRun{
		{CheckpointID: "c2", Start: 1, Text: []string{"x"}},
		{CheckpointID: "original", Start: 2, Text: []string{"a"}},
		{CheckpointID: "c1", Start: 3, Text: []string{"B"}},
		{CheckpointID: "original", Start: 4, Text: []string{"c"}},
		{CheckpointID: "c1", Start: 5, Text: []string{"d"}},
	}
	if !reflect.DeepEqual(res.Lines, wantLines) {
		t.Errorf("lines = %+v\nwant   %+v", res.Lines, wantLines)
	}
	if want := map[string]int{"original": 2, "c1": 2, "c2": 1}; !reflect.DeepEqual(res.Origins, want) {
		t.Errorf("origins = %v, want %v", res.Origins, want)
	}
	wantVersions := []BlameVersion{{"c1", ChangeTypeModified}, {"c2", ChangeTypeModified}}
	if !reflect.DeepEqual(res.Versions, wantVersions) {
		t.Errorf("versions = %+v, want %+v", res.Versions, wantVersions)
	}
	if !res.Exists || res.FileType != FileTypeRegular || res.Binary || res.Approximate || res.LineCount != 5 {
		t.Errorf("unexpected flags: %+v", res)
	}
	if res.TargetPath != "/app/main.py" || res.TargetCkptID != "c2" {
		t.Errorf("target = %s at %s", res.TargetPath, res.TargetCkptID)
	}
}

func TestBlame_TargetIsAnEarlierCheckpoint(t *testing.T) {
	m, _, upper := newBlameTestChain(t, "c1", "c2")
	writeTestFile(t, filepath.Join(upper("c1"), "f"), "one\n")
	writeTestFile(t, filepath.Join(upper("c2"), "f"), "one\ntwo\n")

	res := blameOf(t, m, "c1", "/f")
	if want := map[string]int{"c1": 1}; !reflect.DeepEqual(res.Origins, want) || len(res.Versions) != 1 {
		t.Errorf("blame at c1 saw a later layer: %+v", res)
	}
}

func TestBlame_OriginalOnlyFile(t *testing.T) {
	m, original, _ := newBlameTestChain(t, "c1")
	writeTestFile(t, filepath.Join(original, "base.txt"), "hello\nworld\n")

	res := blameOf(t, m, "c1", "/base.txt")
	if !res.Exists || res.FileType != FileTypeRegular || res.LineCount != 2 || len(res.Versions) != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	wantLines := []BlameLineRun{{CheckpointID: "original", Start: 1, Text: []string{"hello", "world"}}}
	if !reflect.DeepEqual(res.Lines, wantLines) {
		t.Errorf("lines = %+v, want %+v", res.Lines, wantLines)
	}
	if want := map[string]int{"original": 2}; !reflect.DeepEqual(res.Origins, want) {
		t.Errorf("origins = %v, want %v", res.Origins, want)
	}
}

func TestBlame_RecreatedFileStartsOver(t *testing.T) {
	m, _, upper := newBlameTestChain(t, "c1", "c2", "c3")
	writeTestFile(t, filepath.Join(upper("c1"), "f"), "kept\n")
	writeTestCharacterDeviceWhiteout(t, filepath.Join(upper("c2"), "f"))
	writeTestFile(t, filepath.Join(upper("c3"), "f"), "kept\n")

	res := blameOf(t, m, "c3", "/f")
	if want := map[string]int{"c3": 1}; !reflect.DeepEqual(res.Origins, want) {
		t.Errorf("origins = %v, want %v (a deletion ends the history)", res.Origins, want)
	}
	wantVersions := []BlameVersion{{"c1", ChangeTypeAdded}, {"c2", ChangeTypeDeleted}, {"c3", ChangeTypeAdded}}
	if !reflect.DeepEqual(res.Versions, wantVersions) {
		t.Errorf("versions = %+v, want %+v", res.Versions, wantVersions)
	}

	gone := blameOf(t, m, "c2", "/f")
	if gone.Exists || gone.LineCount != 0 || len(gone.Lines) != 0 {
		t.Errorf("deleted file reported lines: %+v", gone)
	}
}

func TestBlame_BinaryAndSymlinkHaveNoLines(t *testing.T) {
	m, _, upper := newBlameTestChain(t, "c1", "c2")
	writeTestFile(t, filepath.Join(upper("c1"), "model.bin"), "head\x00tail\n")
	writeTestFile(t, filepath.Join(upper("c1"), "target"), "t\n")
	if err := os.Symlink("target", filepath.Join(upper("c1"), "link")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(upper("c2"), "model.bin"), "now text\n")

	bin := blameOf(t, m, "c1", "/model.bin")
	if !bin.Exists || !bin.Binary || bin.LineCount != 0 || len(bin.Lines) != 0 {
		t.Errorf("binary version: %+v", bin)
	}
	text := blameOf(t, m, "c2", "/model.bin")
	if text.Binary || !reflect.DeepEqual(text.Origins, map[string]int{"c2": 1}) {
		t.Errorf("text after binary: %+v", text)
	}
	link := blameOf(t, m, "c1", "/link")
	if !link.Exists || link.FileType != FileTypeSymlink || link.LineCount != 0 {
		t.Errorf("symlink: %+v", link)
	}
}

func TestBlame_AbsentPath(t *testing.T) {
	m, _, _ := newBlameTestChain(t, "c1")
	res := blameOf(t, m, "c1", "/nowhere")
	if res.Exists || len(res.Versions) != 0 || len(res.Lines) != 0 || len(res.Origins) != 0 {
		t.Errorf("absent path: %+v", res)
	}
}

func TestBlame_DirectoryTargetErrors(t *testing.T) {
	m, original, upper := newBlameTestChain(t, "c1", "c2")
	writeTestFile(t, filepath.Join(original, "app/sub/a.txt"), "a\n")
	writeTestFile(t, filepath.Join(original, "wasfile"), "old\n")
	writeTestFile(t, filepath.Join(upper("c1"), "wasfile/inner"), "in\n")
	writeTestCharacterDeviceWhiteout(t, filepath.Join(upper("c2"), "app/sub"))

	chainC1, err := m.LoadBlameChain("c1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chainC1.Blame("/app"); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("Blame(/app) = %v, want directory error", err)
	}

	wasFileLines, err := chainC1.Blame("/wasfile")
	if err != nil {
		t.Fatalf("Blame(/wasfile) unexpected error: %v", err)
	}
	if wasFileLines.Exists || len(wasFileLines.Versions) != 1 || wasFileLines.Versions[0].ChangeType != ChangeTypeDeleted {
		t.Errorf("replaced-by-directory file = %+v, want deleted and Exists=false", wasFileLines)
	}

	chainC2, err := m.LoadBlameChain("c2")
	if err != nil {
		t.Fatal(err)
	}
	deletedDir, err := chainC2.Blame("/app/sub")
	if err != nil {
		t.Fatalf("Blame(/app/sub) after whiteout: %v", err)
	}
	if deletedDir.Exists {
		t.Errorf("whiteout-deleted directory reported Exists=true: %+v", deletedDir)
	}
}

func TestBlame_FinalNewlineIsAChange(t *testing.T) {
	m, original, upper := newBlameTestChain(t, "c1")
	writeTestFile(t, filepath.Join(original, "f"), "a\nb")
	writeTestFile(t, filepath.Join(upper("c1"), "f"), "a\nb\n")

	res := blameOf(t, m, "c1", "/f")
	want := []BlameLineRun{
		{CheckpointID: "original", Start: 1, Text: []string{"a"}},
		{CheckpointID: "c1", Start: 2, Text: []string{"b"}},
	}
	if !reflect.DeepEqual(res.Lines, want) {
		t.Errorf("lines = %+v, want %+v (git also dates a line whose newline was added)", res.Lines, want)
	}
}

// A layer that copies a file up without changing its content is a metadata
// change; a directory at the path deletes the file, and a symlink replaces it.
func TestBlame_ChangeTypes(t *testing.T) {
	m, original, upper := newBlameTestChain(t, "c1", "c2", "c3", "c4", "c5", "c6")
	writeTestFile(t, filepath.Join(original, "app/main.py"), "a\nb\n")
	writeTestFile(t, filepath.Join(upper("c1"), "app/main.py"), "a\nb\n")
	if err := os.Chmod(filepath.Join(upper("c1"), "app/main.py"), 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(upper("c2"), "app/main.py"), "a\nB\n")
	// a directory at the path hides the file
	if err := os.MkdirAll(filepath.Join(upper("c3"), "app/main.py"), 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(upper("c4"), "app/main.py"), "new\n")
	if err := os.MkdirAll(filepath.Join(upper("c5"), "app"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other.py", filepath.Join(upper("c5"), "app/main.py")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(upper("c6"), "app/main.py"), "new\n")

	res := blameOf(t, m, "c6", "app/main.py")
	want := []BlameVersion{
		{CheckpointID: "c1", ChangeType: ChangeTypeMetadata},
		{CheckpointID: "c2", ChangeType: ChangeTypeModified},
		{CheckpointID: "c3", ChangeType: ChangeTypeDeleted},
		{CheckpointID: "c4", ChangeType: ChangeTypeAdded},
		{CheckpointID: "c5", ChangeType: ChangeTypeModified},
		{CheckpointID: "c6", ChangeType: ChangeTypeModified},
	}
	if !reflect.DeepEqual(res.Versions, want) {
		t.Errorf("versions = %+v\nwant       %+v", res.Versions, want)
	}

	// The copy in c1 does not take the original lines over.
	early := blameOf(t, m, "c2", "app/main.py")
	if want := map[string]int{"original": 1, "c2": 1}; !reflect.DeepEqual(early.Origins, want) {
		t.Errorf("origins at c2 = %v, want %v", early.Origins, want)
	}
}

func TestBlame_FileOverTheSizeLimitIsBinary(t *testing.T) {
	saved := blameBigFileBytes
	blameBigFileBytes = 64
	defer func() { blameBigFileBytes = saved }()

	m, _, upper := newBlameTestChain(t, "c1", "c2", "c3")
	writeTestFile(t, filepath.Join(upper("c1"), "log.txt"), "short\n")
	writeTestFile(t, filepath.Join(upper("c2"), "log.txt"), strings.Repeat("a long line of text\n", 8))
	writeTestFile(t, filepath.Join(upper("c3"), "log.txt"), "short\nagain\n")

	res := blameOf(t, m, "c2", "log.txt")
	if !res.Exists || !res.Binary || res.FileType != FileTypeRegular || res.LineCount != 0 || len(res.Lines) != 0 {
		t.Errorf("over the limit: exists=%v binary=%v type=%q lines=%d runs=%d, want a binary regular file without lines",
			res.Exists, res.Binary, res.FileType, res.LineCount, len(res.Lines))
	}
	if under := blameOf(t, m, "c1", "log.txt"); under.Binary || under.LineCount != 1 {
		t.Errorf("under the limit: binary=%v lines=%d, want one text line", under.Binary, under.LineCount)
	}
	// The version over the limit is not read, so no line is traced through it.
	after := blameOf(t, m, "c3", "log.txt")
	if want := map[string]int{"c3": 2}; after.Binary || !reflect.DeepEqual(after.Origins, want) {
		t.Errorf("after the version over the limit: binary=%v origins=%v, want text with %v", after.Binary, after.Origins, want)
	}
}

// A binary version is recognized from its first bytes, not read whole.
func TestBlame_BinaryIsNotReadWhole(t *testing.T) {
	const size = 64 << 20
	m, _, upper := newBlameTestChain(t, "c1")
	path := filepath.Join(upper("c1"), "blob")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	// A sparse file: all NUL bytes.
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	chain, err := m.LoadBlameChain("c1")
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	res, err := chain.Blame("/blob")
	runtime.ReadMemStats(&after)

	if err != nil || !res.Exists || !res.Binary || res.FileType != FileTypeRegular || res.LineCount != 0 {
		t.Fatalf("Blame(/blob) = %+v, %v; want a binary regular file without lines", res, err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > size/8 {
		t.Errorf("Blame allocated %d bytes for a %d-byte binary file", allocated, size)
	}
}

func TestBlame_RecreatedFileClearsApproximate(t *testing.T) {
	saved := lineMatchBudget
	lineMatchBudget = 5
	defer func() { lineMatchBudget = saved }()

	m, original, upper := newBlameTestChain(t, "c1", "c2", "c3")
	r := rand.New(rand.NewSource(7))
	writeTestFile(t, filepath.Join(original, "f"), strings.Join(randomLines(r, 200, 4), "\n")+"\n")
	writeTestFile(t, filepath.Join(upper("c1"), "f"), strings.Join(randomLines(r, 200, 4), "\n")+"\n")
	writeTestCharacterDeviceWhiteout(t, filepath.Join(upper("c2"), "f"))
	writeTestFile(t, filepath.Join(upper("c3"), "f"), "fresh\n")

	beforeDelete := blameOf(t, m, "c1", "/f")
	if !beforeDelete.Approximate {
		t.Fatalf("expected c1 to exceed tiny budget and report Approximate=true")
	}

	res := blameOf(t, m, "c3", "/f")
	if res.Approximate {
		t.Errorf("recreated file inherited Approximate=true from pre-deletion history: %+v", res)
	}
	if want := map[string]int{"c3": 1}; !reflect.DeepEqual(res.Origins, want) {
		t.Errorf("origins = %v, want %v", res.Origins, want)
	}

	gone := blameOf(t, m, "c2", "/f")
	if gone.Exists || gone.Approximate || gone.LineCount != 0 || len(gone.Lines) != 0 {
		t.Errorf("deleted file reported lines or approximate: %+v", gone)
	}
}

func TestBlame_EarlyStopSkipsOverwrittenHistory(t *testing.T) {
	saved := lineMatchBudget
	lineMatchBudget = 10
	defer func() { lineMatchBudget = saved }()

	m, original, upper := newBlameTestChain(t, "c1", "c2")
	r := rand.New(rand.NewSource(9))
	writeTestFile(t, filepath.Join(original, "f"), strings.Join(randomLines(r, 200, 4), "\n")+"\n")
	writeTestFile(t, filepath.Join(upper("c1"), "f"), strings.Join(randomLines(r, 200, 4), "\n")+"\n")
	writeTestFile(t, filepath.Join(upper("c2"), "f"), "completely-new-line\n")

	res := blameOf(t, m, "c2", "/f")
	if res.Approximate {
		t.Errorf("expected early stop at c2 without diffing original->c1, got Approximate=true")
	}
	if want := map[string]int{"c2": 1}; !reflect.DeepEqual(res.Origins, want) {
		t.Errorf("origins = %v, want %v", res.Origins, want)
	}
}

// A binary target has no lines, and no line is traced through a binary version.
func TestBlameBinaryVersionsHaveNoLines(t *testing.T) {
	const text, otherText = "one\ntwo\n", "one\n2\n"
	const binary, otherBinary = "\x7fELF\x00\x01\x02\n", "\x7fELF\x00\x03\x04\n"
	cases := []struct {
		name       string
		prev, next string
		change     ChangeType
		binary     bool
		origins    map[string]int
	}{
		{"text to text", text, otherText, ChangeTypeModified, false, map[string]int{"c0": 1, "c1": 1}},
		{"text to binary", text, binary, ChangeTypeModified, true, map[string]int{}},
		{"binary to text", binary, text, ChangeTypeModified, false, map[string]int{"c1": 2}},
		{"binary to other binary", binary, otherBinary, ChangeTypeModified, true, map[string]int{}},
		{"same binary content", binary, binary, ChangeTypeMetadata, true, map[string]int{}},
		{"same text content", text, text, ChangeTypeMetadata, false, map[string]int{"c0": 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := blameOfVersions(t, tc.prev, tc.next)
			if got := res.Versions[1].ChangeType; got != tc.change {
				t.Errorf("change type = %s, want %s", got, tc.change)
			}
			if res.Binary != tc.binary || !reflect.DeepEqual(res.Origins, tc.origins) || (len(res.Lines) > 0) != (len(tc.origins) > 0) {
				t.Errorf("binary=%v origins=%v with %d runs, want binary=%v origins=%v",
					res.Binary, res.Origins, len(res.Lines), tc.binary, tc.origins)
			}
		})
	}
}

func TestBlameAddedThenDeletedFile(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		binary        bool
		lines         int
	}{
		{"binary", "\x00\x01\x02", true, 0},
		{"text", "one\n", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, upper := newBlameTestChain(t, "c0", "c1")
			writeTestFile(t, filepath.Join(upper("c0"), "f"), tc.content)
			// a directory at the path hides the file
			if err := os.MkdirAll(filepath.Join(upper("c1"), "f"), 0755); err != nil {
				t.Fatal(err)
			}

			added := blameOf(t, m, "c0", "/f")
			if !added.Exists || added.Binary != tc.binary || added.LineCount != tc.lines {
				t.Errorf("added: exists=%v binary=%v lines=%d, want binary=%v lines=%d",
					added.Exists, added.Binary, added.LineCount, tc.binary, tc.lines)
			}
			gone := blameOf(t, m, "c1", "/f")
			want := []BlameVersion{{"c0", ChangeTypeAdded}, {"c1", ChangeTypeDeleted}}
			if gone.Exists || gone.Binary || len(gone.Lines) != 0 || !reflect.DeepEqual(gone.Versions, want) {
				t.Errorf("deleted: exists=%v binary=%v runs=%d versions=%+v, want absent with %+v",
					gone.Exists, gone.Binary, len(gone.Lines), gone.Versions, want)
			}
		})
	}
}

// The JSON of a result: binary appears only when set, and empty lists stay lists.
func TestBlameResultJSON(t *testing.T) {
	encode := func(res *BlameResult) string {
		t.Helper()
		data, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	const versions = `"versions":[{"checkpoint_id":"c0","change_type":"added"},{"checkpoint_id":"c1","change_type":"modified"}]`

	text := encode(blameOfVersions(t, "one\n", "one\ntwo\n"))
	if want := `{"target_path":"/app/file.txt","target_checkpoint_id":"c1",` + versions +
		`,"exists":true,"file_type":"regular","line_count":2,"origins":{"c0":1,"c1":1},` +
		`"lines":[{"checkpoint_id":"c0","start":1,"text":["one"]},{"checkpoint_id":"c1","start":2,"text":["two"]}]}`; text != want {
		t.Errorf("text result = %s\nwant          %s", text, want)
	}

	binary := encode(blameOfVersions(t, "one\n", "\x00\x01"))
	if want := `{"target_path":"/app/file.txt","target_checkpoint_id":"c1",` + versions +
		`,"exists":true,"file_type":"regular","binary":true,"line_count":0,"origins":{},"lines":[]}`; binary != want {
		t.Errorf("binary result = %s\nwant            %s", binary, want)
	}

	m, _, _ := newBlameTestChain(t, "c1")
	absent := encode(blameOf(t, m, "c1", "/nowhere"))
	if want := `{"target_path":"/nowhere","target_checkpoint_id":"c1","versions":[],"exists":false,"line_count":0,"origins":{},"lines":[]}`; absent != want {
		t.Errorf("absent result = %s\nwant            %s", absent, want)
	}
}

func TestBlameBatch_ConcurrentPreservesOrderAndErrors(t *testing.T) {
	m, original, upper := newBlameTestChain(t, "c1")
	var paths []string
	for i := 0; i < 16; i++ {
		name := fmt.Sprintf("dir/f%02d.txt", i)
		writeTestFile(t, filepath.Join(original, name), fmt.Sprintf("orig %d\n", i))
		writeTestFile(t, filepath.Join(upper("c1"), name), fmt.Sprintf("orig %d\nnew %d\n", i, i))
		paths = append(paths, "/"+name)
	}
	paths = append(paths, "/", "/dir", "/absent.txt")

	chain, err := m.LoadBlameChain("c1")
	if err != nil {
		t.Fatal(err)
	}

	saved := compareWorkers
	defer func() { compareWorkers = saved }()
	for _, workers := range []int{1, 3, 8} {
		compareWorkers = workers
		var gotPaths []string
		err := chain.BlameBatch(paths, func(path string, res *BlameResult, itemErr error) error {
			gotPaths = append(gotPaths, path)
			switch path {
			case "/", "/dir":
				if itemErr == nil {
					t.Errorf("workers=%d path=%s: expected error", workers, path)
				}
			case "/absent.txt":
				if itemErr != nil {
					t.Errorf("workers=%d path=%s: unexpected err %v", workers, path, itemErr)
				}
			default:
				if itemErr != nil {
					t.Errorf("workers=%d path=%s: unexpected err %v", workers, path, itemErr)
				} else if res.LineCount != 2 || res.Origins["original"] != 1 || res.Origins["c1"] != 1 {
					t.Errorf("workers=%d path=%s: unexpected result %+v", workers, path, res)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("workers=%d: BlameBatch err = %v", workers, err)
		}
		if !reflect.DeepEqual(gotPaths, paths) {
			t.Fatalf("workers=%d: emitted order %v, want %v", workers, gotPaths, paths)
		}

		sentinel := errors.New("stop")
		seen := 0
		err = chain.BlameBatch(paths, func(path string, res *BlameResult, itemErr error) error {
			seen++
			if seen == 3 {
				return sentinel
			}
			return nil
		})
		if !errors.Is(err, sentinel) || seen != 3 {
			t.Fatalf("workers=%d: emit stop returned (%v, seen=%d), want (sentinel, 3)", workers, err, seen)
		}
	}

	if _, err := m.LoadBlameChain("missing"); err == nil {
		t.Errorf("LoadBlameChain(missing) should fail")
	}
}
