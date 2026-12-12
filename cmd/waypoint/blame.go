package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Alex-XJK/waypoint/pkg/waypoint"
)

const blameUsage = "Usage: blame <session> <checkpoint-id> <path>... [--lines] [--paths-from FILE|-]"

// blameArgs is the parsed tail of `blame <session> <checkpoint-id> ...`.
type blameArgs struct {
	paths     []string
	lines     bool
	pathsFrom string // file with one path per line, or "-" for stdin
}

// blameError is the JSON entry of a many-path blame for a path that failed.
type blameError struct {
	TargetPath string `json:"target_path"`
	Error      string `json:"error"`
}

// parseBlameArgs parses the arguments after the checkpoint ID. Before "--",
// arguments starting with "--" are flags and the rest are paths; after "--",
// every remaining argument is treated as a path.
func parseBlameArgs(rest []string) (blameArgs, error) {
	var a blameArgs
	flagsDone := false
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if flagsDone {
			a.paths = append(a.paths, arg)
			continue
		}
		switch {
		case arg == "--":
			flagsDone = true
		case arg == "--lines":
			a.lines = true
		case arg == "--paths-from":
			if i+1 >= len(rest) || rest[i+1] == "" {
				return a, errors.New("--paths-from requires a value")
			}
			if a.pathsFrom != "" {
				return a, errors.New("--paths-from given twice")
			}
			a.pathsFrom = rest[i+1]
			i++
		case strings.HasPrefix(arg, "--paths-from="):
			val := strings.TrimPrefix(arg, "--paths-from=")
			if val == "" {
				return a, errors.New("--paths-from requires a value")
			}
			if a.pathsFrom != "" {
				return a, errors.New("--paths-from given twice")
			}
			a.pathsFrom = val
		case strings.HasPrefix(arg, "--"):
			return a, fmt.Errorf("unknown flag: %s", arg)
		default:
			a.paths = append(a.paths, arg)
		}
	}
	if len(a.paths) == 0 && a.pathsFrom == "" {
		return a, errors.New("no path given")
	}
	return a, nil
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

func writeBlameSingle(chain *waypoint.BlameChain, path string, lines bool, out io.Writer) error {
	var res any
	var err error
	if lines {
		res, err = chain.BlameLines(path)
	} else {
		res, err = chain.Blame(path)
	}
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
func writeBlameMany(chain *waypoint.BlameChain, paths []string, lines bool, out io.Writer) error {
	if _, err := io.WriteString(out, "["); err != nil {
		return err
	}
	wrote := 0
	err := chain.BlameBatch(paths, lines, func(path string, res any, err error) error {
		item := res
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

// runBlame prints one JSON object for a single path given as an argument (the
// original output), and a JSON array, one entry per path in order, otherwise.
func runBlame(sessionID, ckptID string, a blameArgs) error {
	paths := append([]string(nil), a.paths...)
	if a.pathsFrom != "" {
		in := os.Stdin
		if a.pathsFrom != "-" {
			f, err := os.Open(a.pathsFrom)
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
	if len(a.paths) == 1 && a.pathsFrom == "" {
		return writeBlameSingle(chain, paths[0], a.lines, os.Stdout)
	}
	out := bufio.NewWriter(os.Stdout)
	if err := writeBlameMany(chain, paths, a.lines, out); err != nil {
		return err
	}
	return out.Flush()
}
