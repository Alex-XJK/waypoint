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

// blameError is the JSON entry of a many-path blame for a path that failed.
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

func writeBlameSingle(chain *waypoint.BlameChain, path string, out io.Writer) error {
	res, err := chain.Blame(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(res); err != nil {
		return fmt.Errorf("encode JSON to stdout: %w", err)
	}
	return nil
}

// writeBlameMany streams a JSON array with one entry per path in input order.
// A path that fails gets a blameError entry instead of failing the whole batch.
func writeBlameMany(chain *waypoint.BlameChain, paths []string, out io.Writer) error {
	if _, err := io.WriteString(out, "["); err != nil {
		return err
	}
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
			sep = "\n  "
		}
		if _, err := io.WriteString(out, sep); err != nil {
			return err
		}
		if _, err := out.Write(data); err != nil {
			return err
		}
		wrote++
		return nil
	})
	if err != nil {
		return err
	}
	tail := "]\n"
	if wrote > 0 {
		tail = "\n]\n"
	}
	_, err = io.WriteString(out, tail)
	return err
}

// runBlame prints one JSON object for a single path given as an argument, and
// a JSON array, one entry per path in order, otherwise.
func runBlame(sessionID, ckptID string, paths []string, pathsFrom string) error {
	single := len(paths) == 1 && pathsFrom == ""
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
	if single {
		return writeBlameSingle(chain, paths[0], os.Stdout)
	}
	out := bufio.NewWriter(os.Stdout)
	if err := writeBlameMany(chain, paths, out); err != nil {
		return err
	}
	return out.Flush()
}
