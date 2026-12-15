package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Alex-XJK/waypoint/pkg/waypoint"
)

// blameError is the JSON entry of a path that failed.
type blameError struct {
	TargetPath string `json:"target_path"`
	Error      string `json:"error"`
}

// readBlamePaths reads one path per line; blank lines are skipped.
func readBlamePaths(r io.Reader) ([]string, error) {
	var paths []string
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		if line := strings.TrimRight(scanner.Text(), "\r"); strings.TrimSpace(line) != "" {
			paths = append(paths, line)
		}
	}
	return paths, scanner.Err()
}

// writeBlame writes a JSON array with one entry per path in input order, each
// entry as soon as it is ready. A path that fails gets a blameError entry.
func writeBlame(chain *waypoint.BlameChain, paths []string, out io.Writer) error {
	wrote := 0
	err := chain.BlameBatch(paths, func(path string, res *waypoint.BlameResult, err error) error {
		var item any = res
		if err != nil {
			item = blameError{TargetPath: path, Error: err.Error()}
		}
		data, err := json.MarshalIndent(item, "  ", "  ")
		if err != nil {
			return fmt.Errorf("encode blame of %s: %w", path, err)
		}
		sep := ",\n  "
		if wrote == 0 {
			sep = "[\n  "
		}
		wrote++
		if _, err := io.WriteString(out, sep); err != nil {
			return err
		}
		_, err = out.Write(data)
		return err
	})
	if err != nil {
		return err
	}
	tail := "\n]\n"
	if wrote == 0 {
		tail = "[]\n"
	}
	_, err = io.WriteString(out, tail)
	return err
}

// runBlame blames paths and then the paths listed in pathsFrom, a file with
// one path per line or "-" for stdin, and prints a JSON array with one entry
// per path in order.
func runBlame(sessionID, ckptID string, paths []string, pathsFrom string) error {
	if pathsFrom != "" {
		in := os.Stdin
		if pathsFrom != "-" {
			f, err := os.Open(pathsFrom)
			if err != nil {
				return fmt.Errorf("open paths file: %w", err)
			}
			defer f.Close()
			in = f
		}
		more, err := readBlamePaths(in)
		if err != nil {
			return fmt.Errorf("read paths: %w", err)
		}
		paths = append(paths, more...)
	}
	manager, err := waypoint.LoadManager(sessionID)
	if err != nil {
		return fmt.Errorf("loading session: %w", err)
	}
	chain, err := manager.LoadBlameChain(ckptID)
	if err != nil {
		return err
	}
	return writeBlame(chain, paths, os.Stdout)
}
