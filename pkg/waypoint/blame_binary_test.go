package waypoint

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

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
