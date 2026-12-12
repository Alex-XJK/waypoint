package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Alex-XJK/waypoint/pkg/waypoint"
)

func TestParseBlameArgs(t *testing.T) {
	for _, tc := range []struct {
		in      []string
		want    blameArgs
		wantErr string
	}{
		{in: []string{"/app/a"}, want: blameArgs{paths: []string{"/app/a"}}},
		{in: []string{"/a", "--lines", "/b"}, want: blameArgs{paths: []string{"/a", "/b"}, lines: true}},
		{in: []string{"--paths-from", "-"}, want: blameArgs{pathsFrom: "-"}},
		{in: []string{"--paths-from=list.txt", "--lines"}, want: blameArgs{pathsFrom: "list.txt", lines: true}},
		{in: []string{"--lines", "--paths-from", "list.txt", "/c"}, want: blameArgs{paths: []string{"/c"}, lines: true, pathsFrom: "list.txt"}},
		{in: []string{"--lines", "--", "--literal"}, want: blameArgs{paths: []string{"--literal"}, lines: true}},
		{in: []string{"--lines"}, wantErr: "no path"},
		{in: []string{"/a", "--paths-from"}, wantErr: "requires a value"},
		{in: []string{"/a", "--paths-from="}, wantErr: "requires a value"},
		{in: []string{"/a", "--paths-from", ""}, wantErr: "requires a value"},
		{in: []string{"--paths-from", "x", "--paths-from", "y"}, wantErr: "twice"},
		{in: []string{"--paths-from=x", "--paths-from=y"}, wantErr: "twice"},
		{in: []string{"/a", "--dir"}, wantErr: "unknown flag"},
	} {
		got, err := parseBlameArgs(tc.in)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("parseBlameArgs(%q) error = %v, want %q", tc.in, err, tc.wantErr)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseBlameArgs(%q) = %+v, %v; want %+v", tc.in, got, err, tc.want)
		}
	}
}

func TestReadBlamePaths(t *testing.T) {
	got, err := readBlamePaths(strings.NewReader("/a\n\n  \n/b c\r\n/d"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/a", "/b c", "/d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("readBlamePaths = %q, want %q", got, want)
	}
}

func TestWriteBlameSingleAndMany(t *testing.T) {
	sessionsDir := t.TempDir()
	infoDir := t.TempDir()
	t.Setenv("WAYPOINT_SESSIONS_DIR", sessionsDir)
	t.Setenv("WAYPOINT_SESSION_INFO_DIR", infoDir)

	sessionID := "blame-cli-test"
	base := filepath.Join(sessionsDir, sessionID)
	original := filepath.Join(base, "original")
	upper := filepath.Join(base, "checkpoints", "c1", "upper")
	metaDir := filepath.Join(base, "metadata")
	for _, d := range []string{original, upper, metaDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(original, "a"), []byte("1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "a"), []byte("1\n2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "b"), []byte("new\n"), 0644); err != nil {
		t.Fatal(err)
	}

	metaBytes, err := json.Marshal(waypoint.Metadata{
		ID:          "c1",
		LayerIDs:    []string{"c1"},
		OriginalDir: original,
		SessionID:   sessionID,
		Status:      waypoint.CheckpointStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, "c1.json"), metaBytes, 0644); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := json.Marshal(waypoint.SessionInfo{
		SessionID:   sessionID,
		BaseDir:     base,
		OriginalDir: original,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(infoDir, sessionID+".json"), infoBytes, 0644); err != nil {
		t.Fatal(err)
	}

	manager, err := waypoint.LoadManager(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := manager.LoadBlameChain("c1")
	if err != nil {
		t.Fatal(err)
	}

	var single bytes.Buffer
	if err := writeBlameSingle(chain, "/a", true, &single); err != nil {
		t.Fatal(err)
	}
	var singleRes waypoint.BlameLinesResult
	if err := json.Unmarshal(single.Bytes(), &singleRes); err != nil {
		t.Fatalf("single JSON decode failed: %v\n%s", err, single.String())
	}
	if singleRes.TargetPath != "/a" || singleRes.LineCount != 2 {
		t.Errorf("single result = %+v", singleRes)
	}

	var many bytes.Buffer
	if err := writeBlameMany(chain, []string{"/a", "b", "/"}, true, &many); err != nil {
		t.Fatal(err)
	}
	var items []map[string]any
	if err := json.Unmarshal(many.Bytes(), &items); err != nil {
		t.Fatalf("many JSON decode failed: %v\n%s", err, many.String())
	}
	if len(items) != 3 {
		t.Fatalf("got %d items, want 3", len(items))
	}
	if items[0]["target_path"] != "/a" || items[0]["line_count"] != 2.0 {
		t.Errorf("first item: %v", items[0])
	}
	if items[1]["target_path"] != "/b" || items[1]["origins"].(map[string]any)["c1"] != 1.0 {
		t.Errorf("second item: %v", items[1])
	}
	if items[2]["target_path"] != "/" || items[2]["error"] == nil {
		t.Errorf("root path should be an error entry: %v", items[2])
	}

	many.Reset()
	if err := writeBlameMany(chain, nil, true, &many); err != nil {
		t.Fatal(err)
	}
	if many.String() != "[]\n" {
		t.Errorf("empty batch = %q, want %q", many.String(), "[]\n")
	}
}
