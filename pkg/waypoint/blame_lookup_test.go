package waypoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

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

func writeTestXattrWhiteout(t *testing.T, path string) {
	t.Helper()
	writeTestFile(t, path, "")
	if err := unix.Setxattr(path, "trusted.overlay.whiteout", []byte("y"), 0); err != nil {
		t.Skipf("cannot set trusted.overlay.whiteout in this environment: %v", err)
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
