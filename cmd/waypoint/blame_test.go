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

func TestReadBlamePaths(t *testing.T) {
	got, err := readBlamePaths(strings.NewReader("/a\n\n  \n/b c\r\n/d"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/a", "/b c", "/d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("readBlamePaths = %q, want %q", got, want)
	}
}

func TestWriteBlame(t *testing.T) {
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

	write := func(paths ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := writeBlame(chain, paths, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	decode := func(output string) []map[string]any {
		t.Helper()
		var items []map[string]any
		if err := json.Unmarshal([]byte(output), &items); err != nil {
			t.Fatalf("JSON decode failed: %v\n%s", err, output)
		}
		return items
	}

	// One path is an array of one entry.
	one := write("/a")
	if !strings.HasPrefix(one, "[\n  {\n") || !strings.HasSuffix(one, "\n  }\n]\n") {
		t.Errorf("one path is not written as an indented array:\n%s", one)
	}
	if items := decode(one); len(items) != 1 || items[0]["target_path"] != "/a" || items[0]["line_count"] != 2.0 {
		t.Errorf("one path: %v", items)
	}

	// A path that fails is an error entry, also when it is the only path.
	if items := decode(write("/")); len(items) != 1 || items[0]["target_path"] != "/" || items[0]["error"] == nil {
		t.Errorf("root path alone should be one error entry: %v", items)
	}

	items := decode(write("/a", "b", "/"))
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

	if empty := write(); empty != "[]\n" {
		t.Errorf("no paths = %q, want %q", empty, "[]\n")
	}
}
