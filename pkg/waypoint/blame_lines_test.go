package waypoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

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

func blameLinesOf(t *testing.T, m *Manager, ckptID, path string) *BlameLinesResult {
	t.Helper()
	chain, err := m.LoadBlameChain(ckptID)
	if err != nil {
		t.Fatal(err)
	}
	res, err := chain.BlameLines(path)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestBlameLines_CarriesOriginsThroughEdits(t *testing.T) {
	m, original, upper := newBlameTestChain(t, "c1", "c2")
	writeTestFile(t, filepath.Join(original, "app/main.py"), "a\nb\nc\n")
	writeTestFile(t, filepath.Join(upper("c1"), "app/main.py"), "a\nB\nc\nd\n")
	writeTestFile(t, filepath.Join(upper("c2"), "app/main.py"), "x\na\nB\nc\nd\n")

	res := blameLinesOf(t, m, "c2", "app/main.py")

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

func TestBlameLines_TargetIsAnEarlierCheckpoint(t *testing.T) {
	m, _, upper := newBlameTestChain(t, "c1", "c2")
	writeTestFile(t, filepath.Join(upper("c1"), "f"), "one\n")
	writeTestFile(t, filepath.Join(upper("c2"), "f"), "one\ntwo\n")

	res := blameLinesOf(t, m, "c1", "/f")
	if want := map[string]int{"c1": 1}; !reflect.DeepEqual(res.Origins, want) || len(res.Versions) != 1 {
		t.Errorf("blame at c1 saw a later layer: %+v", res)
	}
}

func TestBlameLines_OriginalOnlyFile(t *testing.T) {
	m, original, _ := newBlameTestChain(t, "c1")
	writeTestFile(t, filepath.Join(original, "base.txt"), "hello\nworld\n")

	res := blameLinesOf(t, m, "c1", "/base.txt")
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

func TestBlameLines_SameContentCopyIsMetadata(t *testing.T) {
	m, original, upper := newBlameTestChain(t, "c1", "c2", "c3")
	writeTestFile(t, filepath.Join(original, "app/run.sh"), "line1\nline2\n")
	writeTestFile(t, filepath.Join(upper("c1"), "app/run.sh"), "line1\nline2\n")
	if err := os.Chmod(filepath.Join(upper("c1"), "app/run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(upper("c2"), "app/run.sh"), "line1\nLINE2\n")
	writeTestFile(t, filepath.Join(upper("c3"), "app/run.sh"), "line1\nLINE2\n")

	res := blameLinesOf(t, m, "c3", "/app/run.sh")
	wantVersions := []BlameVersion{
		{CheckpointID: "c1", ChangeType: ChangeTypeMetadata},
		{CheckpointID: "c2", ChangeType: ChangeTypeModified},
		{CheckpointID: "c3", ChangeType: ChangeTypeMetadata},
	}
	if !reflect.DeepEqual(res.Versions, wantVersions) {
		t.Errorf("versions = %+v, want %+v", res.Versions, wantVersions)
	}
	wantLines := []BlameLineRun{
		{CheckpointID: "original", Start: 1, Text: []string{"line1"}},
		{CheckpointID: "c2", Start: 2, Text: []string{"LINE2"}},
	}
	if !reflect.DeepEqual(res.Lines, wantLines) {
		t.Errorf("lines = %+v, want %+v", res.Lines, wantLines)
	}
}

func TestBlameLines_RecreatedFileStartsOverAndClearsApproximate(t *testing.T) {
	saved := lineMatchBudget
	lineMatchBudget = 5
	defer func() { lineMatchBudget = saved }()

	m, original, upper := newBlameTestChain(t, "c1", "c2", "c3")
	r := rand.New(rand.NewSource(7))
	writeTestFile(t, filepath.Join(original, "f"), strings.Join(randomLines(r, 200, 4), "\n")+"\n")
	writeTestFile(t, filepath.Join(upper("c1"), "f"), strings.Join(randomLines(r, 200, 4), "\n")+"\n")
	writeTestCharacterDeviceWhiteout(t, filepath.Join(upper("c2"), "f"))
	writeTestFile(t, filepath.Join(upper("c3"), "f"), "fresh\n")

	// Before deletion, c1 exceeds the tiny budget and is approximate.
	beforeDelete := blameLinesOf(t, m, "c1", "/f")
	if !beforeDelete.Approximate {
		t.Fatalf("expected c1 to exceed tiny budget and report Approximate=true")
	}

	// After deletion and recreation, backward tracing stops at c3 (Added) and is exact.
	res := blameLinesOf(t, m, "c3", "/f")
	if res.Approximate {
		t.Errorf("recreated file inherited Approximate=true from pre-deletion history: %+v", res)
	}
	if want := map[string]int{"c3": 1}; !reflect.DeepEqual(res.Origins, want) {
		t.Errorf("origins = %v, want %v (a deletion ends the history)", res.Origins, want)
	}
	wantVersions := []BlameVersion{{"c1", ChangeTypeModified}, {"c2", ChangeTypeDeleted}, {"c3", ChangeTypeAdded}}
	if !reflect.DeepEqual(res.Versions, wantVersions) {
		t.Errorf("versions = %+v, want %+v", res.Versions, wantVersions)
	}

	gone := blameLinesOf(t, m, "c2", "/f")
	if gone.Exists || gone.Approximate || gone.LineCount != 0 || len(gone.Lines) != 0 {
		t.Errorf("deleted file reported lines or approximate: %+v", gone)
	}
}

func TestBlameLines_EarlyStopSkipsOverwrittenHistory(t *testing.T) {
	saved := lineMatchBudget
	lineMatchBudget = 10
	defer func() { lineMatchBudget = saved }()

	m, original, upper := newBlameTestChain(t, "c1", "c2")
	r := rand.New(rand.NewSource(9))
	// original -> c1 is a big noisy diff that would exceed budget=10 if evaluated.
	writeTestFile(t, filepath.Join(original, "f"), strings.Join(randomLines(r, 200, 4), "\n")+"\n")
	writeTestFile(t, filepath.Join(upper("c1"), "f"), strings.Join(randomLines(r, 200, 4), "\n")+"\n")
	// c2 replaces the entire file with a single brand-new line.
	writeTestFile(t, filepath.Join(upper("c2"), "f"), "completely-new-line\n")

	res := blameLinesOf(t, m, "c2", "/f")
	if res.Approximate {
		t.Errorf("expected early stop at c2 without diffing original->c1, got Approximate=true")
	}
	if want := map[string]int{"c2": 1}; !reflect.DeepEqual(res.Origins, want) {
		t.Errorf("origins = %v, want %v", res.Origins, want)
	}
}

func TestBlameLines_BinaryBigFileAndSymlinkHaveNoLines(t *testing.T) {
	m, _, upper := newBlameTestChain(t, "c1", "c2")
	writeTestFile(t, filepath.Join(upper("c1"), "model.bin"), "head\x00tail\n")
	writeTestFile(t, filepath.Join(upper("c1"), "target"), "t\n")
	if err := os.Symlink("target", filepath.Join(upper("c1"), "link")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(upper("c2"), "model.bin"), "now text\n")

	bin := blameLinesOf(t, m, "c1", "/model.bin")
	if !bin.Exists || !bin.Binary || bin.LineCount != 0 || len(bin.Lines) != 0 {
		t.Errorf("binary version: %+v", bin)
	}
	text := blameLinesOf(t, m, "c2", "/model.bin")
	if text.Binary || !reflect.DeepEqual(text.Origins, map[string]int{"c2": 1}) {
		t.Errorf("text after binary: %+v", text)
	}
	link := blameLinesOf(t, m, "c1", "/link")
	if !link.Exists || link.FileType != FileTypeSymlink || link.LineCount != 0 {
		t.Errorf("symlink: %+v", link)
	}

	// Oversized regular files count as binary just like hunk blame.
	saved := blameBigFileBytes
	blameBigFileBytes = 32
	defer func() { blameBigFileBytes = saved }()
	writeTestFile(t, filepath.Join(upper("c1"), "huge.log"), strings.Repeat("text line\n", 10))
	huge := blameLinesOf(t, m, "c1", "/huge.log")
	if !huge.Exists || !huge.Binary || huge.LineCount != 0 || len(huge.Lines) != 0 {
		t.Errorf("oversized file should be reported binary with no lines: %+v", huge)
	}
}

func TestBlameLines_AbsentPath(t *testing.T) {
	m, _, _ := newBlameTestChain(t, "c1")
	res := blameLinesOf(t, m, "c1", "/nowhere")
	if res.Exists || len(res.Versions) != 0 || len(res.Lines) != 0 || len(res.Origins) != 0 {
		t.Errorf("absent path: %+v", res)
	}
}

func TestBlame_DirectoryTargetErrors(t *testing.T) {
	m, original, upper := newBlameTestChain(t, "c1", "c2")
	writeTestFile(t, filepath.Join(original, "app/sub/a.txt"), "a\n")
	writeTestFile(t, filepath.Join(original, "wasfile"), "old\n")
	// Replace wasfile with a directory in c1.
	writeTestFile(t, filepath.Join(upper("c1"), "wasfile/inner"), "in\n")
	// Delete directory /app/sub via whiteout in c2.
	writeTestCharacterDeviceWhiteout(t, filepath.Join(upper("c2"), "app/sub"))

	chainC1, err := m.LoadBlameChain("c1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chainC1.Blame("/app"); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("Blame(/app) = %v, want directory error", err)
	}
	if _, err := chainC1.BlameLines("/app"); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("BlameLines(/app) = %v, want directory error", err)
	}

	// A file that was replaced by a directory keeps its file history (Deleted).
	wasFileLines, err := chainC1.BlameLines("/wasfile")
	if err != nil {
		t.Fatalf("BlameLines(/wasfile) unexpected error: %v", err)
	}
	if wasFileLines.Exists || len(wasFileLines.Versions) != 1 || wasFileLines.Versions[0].ChangeType != ChangeTypeDeleted {
		t.Errorf("replaced-by-directory file = %+v, want deleted and Exists=false", wasFileLines)
	}

	// A directory deleted by whiteout is absent at c2 (not an error).
	chainC2, err := m.LoadBlameChain("c2")
	if err != nil {
		t.Fatal(err)
	}
	deletedDir, err := chainC2.BlameLines("/app/sub")
	if err != nil {
		t.Fatalf("BlameLines(/app/sub) after whiteout: %v", err)
	}
	if deletedDir.Exists {
		t.Errorf("whiteout-deleted directory reported Exists=true: %+v", deletedDir)
	}
}

func TestBlameLines_FinalNewlineIsAChange(t *testing.T) {
	m, original, upper := newBlameTestChain(t, "c1")
	writeTestFile(t, filepath.Join(original, "f"), "a\nb")
	writeTestFile(t, filepath.Join(upper("c1"), "f"), "a\nb\n")

	res := blameLinesOf(t, m, "c1", "/f")
	want := []BlameLineRun{
		{CheckpointID: "original", Start: 1, Text: []string{"a"}},
		{CheckpointID: "c1", Start: 2, Text: []string{"b"}},
	}
	if !reflect.DeepEqual(res.Lines, want) {
		t.Errorf("lines = %+v, want %+v (git also dates a line whose newline was added)", res.Lines, want)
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
	// Mix in a root error, a directory error, and an absent file.
	paths = append(paths, "/", "/dir", "/absent.txt")

	chain, err := m.LoadBlameChain("c1")
	if err != nil {
		t.Fatal(err)
	}

	saved := compareWorkers
	defer func() { compareWorkers = saved }()
	for _, workers := range []int{1, 3, 8} {
		compareWorkers = workers
		for _, lines := range []bool{false, true} {
			var gotPaths []string
			err := chain.BlameBatch(paths, lines, func(path string, res any, itemErr error) error {
				gotPaths = append(gotPaths, path)
				switch path {
				case "/", "/dir":
					if itemErr == nil {
						t.Errorf("workers=%d lines=%v path=%s: expected error", workers, lines, path)
					}
				case "/absent.txt":
					if itemErr != nil {
						t.Errorf("workers=%d lines=%v path=%s: unexpected err %v", workers, lines, path, itemErr)
					}
				default:
					if itemErr != nil {
						t.Errorf("workers=%d lines=%v path=%s: unexpected err %v", workers, lines, path, itemErr)
					}
					if lines {
						lr := res.(*BlameLinesResult)
						if lr.LineCount != 2 || lr.Origins["original"] != 1 || lr.Origins["c1"] != 1 {
							t.Errorf("workers=%d path=%s: unexpected lines result %+v", workers, path, lr)
						}
					} else {
						hr := res.(*BlameResult)
						if len(hr.Records) != 1 || hr.Records[0].ChangeType != ChangeTypeModified {
							t.Errorf("workers=%d path=%s: unexpected hunk result %+v", workers, path, hr)
						}
					}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("workers=%d lines=%v: BlameBatch err = %v", workers, lines, err)
			}
			if !reflect.DeepEqual(gotPaths, paths) {
				t.Fatalf("workers=%d lines=%v: emitted order %v, want %v", workers, lines, gotPaths, paths)
			}
		}

		// Returning an error from emit stops the batch cleanly and returns that error.
		sentinel := errors.New("stop")
		seen := 0
		err := chain.BlameBatch(paths, true, func(path string, res any, itemErr error) error {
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
