package waypoint

// File-level and line-level blame across a checkpoint's OverlayFS layer chain.
//
// LoadBlameChain resolves a checkpoint's base rootfs and ancestor layer chain
// once. Blame follows one path through each layer with O(1) per-layer component
// lookup (lookupLayer / advance) and builds unified-diff records concurrently.
// BlameLines reuses the same layer walk to collect versions, then traces line
// origins backward from the target version using matchLines, stopping early
// once all lines are attributed or a deletion/binary boundary is reached.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/aymanbagabas/go-udiff"
	"golang.org/x/sys/unix"
)

// blameOriginID names the base rootfs as the origin of a line or version.
const blameOriginID = "original"

type BlameResult struct {
	TargetPath   string            `json:"target_path"`
	TargetCkptID string            `json:"target_checkpoint_id"`
	Records      []BlameCkptRecord `json:"blamed_checkpoints"`
}

type BlameCkptRecord struct {
	CheckpointID string     `json:"checkpoint_id"`
	ChangeType   ChangeType `json:"change_type"`
	LineByLine   []string   `json:"line_by_line_diff"`
	// Binary is set when a version of the file is binary; the record then has no lines.
	Binary bool `json:"binary,omitempty"`
}

// BlameVersion is one change of the target path along the chain.
type BlameVersion struct {
	CheckpointID string     `json:"checkpoint_id"`
	ChangeType   ChangeType `json:"change_type"`
}

// BlameLineRun is a run of consecutive lines of the target version that one checkpoint introduced.
type BlameLineRun struct {
	CheckpointID string   `json:"checkpoint_id"`
	Start        int      `json:"start"` // 1-based number of the run's first line in the target version
	Text         []string `json:"text"`  // the lines without their "\n" terminators
}

// BlameLinesResult annotates each line of a path's version at a checkpoint with
// the checkpoint that introduced it.
type BlameLinesResult struct {
	TargetPath   string         `json:"target_path"`
	TargetCkptID string         `json:"target_checkpoint_id"`
	Versions     []BlameVersion `json:"versions"`
	// Exists is false when the path is absent at the target checkpoint.
	Exists   bool     `json:"exists"`
	FileType FileType `json:"file_type,omitempty"`
	// Binary is true when the target version counts as binary (NUL byte in the
	// first 8000 bytes or size over 512 MiB); it has no lines.
	Binary bool `json:"binary,omitempty"`
	// Approximate is true when a version pair used to trace surviving lines
	// exceeded the exact diff's budget and fell back to go-udiff's bounded diff,
	// which can date unchanged lines too late.
	Approximate bool           `json:"approximate,omitempty"`
	LineCount   int            `json:"line_count"`
	Origins     map[string]int `json:"origins"`
	Lines       []BlameLineRun `json:"lines"`
}

type state struct {
	visible      bool
	isDir        bool
	rootViewPath string
	ckptID       string
}

func isMissingOrUnsupportedXattr(err error) bool {
	return errors.Is(err, unix.ENODATA) ||
		errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOTSUP)
}

func isOpaque(dir string) (bool, error) {
	value := make([]byte, 10)
	n, err := unix.Getxattr(dir, "trusted.overlay.opaque", value)
	if err != nil {
		if isMissingOrUnsupportedXattr(err) {
			return false, nil // Xattr doesn't exist or unsupported; not opaque.
		}
		return false, fmt.Errorf("get opaque xattr for %s: %w", dir, err)
	}

	return string(value[:n]) == "y", nil
}

// isWhiteoutInfo reports whether path, with the given Lstat result, is an
// OverlayFS whiteout.
func isWhiteoutInfo(path string, info os.FileInfo) (bool, error) {
	// Whiteout represented as a character device with major/minor 0/0.
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		if info.Mode()&os.ModeCharDevice != 0 &&
			int(unix.Major(uint64(stat.Rdev))) == 0 &&
			int(unix.Minor(uint64(stat.Rdev))) == 0 {
			return true, nil
		}
	}
	// Whiteout represented as a zero-size regular file with xattr.
	if info.Mode().IsRegular() && info.Size() == 0 {
		_, err := unix.Getxattr(path, "trusted.overlay.whiteout", nil)
		if err != nil {
			if isMissingOrUnsupportedXattr(err) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// blameDiffBudgetBytes bounds the file content that diffs running at the same
// time hold in memory.
const blameDiffBudgetBytes = 96 << 20

// diffBudget admits diffs while their inputs fit in blameDiffBudgetBytes. A
// diff larger than the budget runs alone.
type diffBudget struct {
	mu     sync.Mutex
	freed  *sync.Cond
	inUse  int64
	active int
}

func newDiffBudget() *diffBudget {
	b := &diffBudget{}
	b.freed = sync.NewCond(&b.mu)
	return b
}

// acquire waits until a diff reading size bytes may run and returns the
// function that ends it.
func (b *diffBudget) acquire(size int64) (release func()) {
	b.mu.Lock()
	for b.active > 0 && b.inUse+size > blameDiffBudgetBytes {
		b.freed.Wait()
	}
	b.inUse += size
	b.active++
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		b.inUse -= size
		b.active--
		b.mu.Unlock()
		b.freed.Broadcast()
	}
}

// What counts as binary follows git: a NUL byte in the first 8000 bytes, or a
// size over core.bigFileThreshold's default.
const blameBinarySniffBytes = 8000

var blameBigFileBytes int64 = 512 << 20

// isBinaryFile reports whether the regular file at path, of the given size,
// counts as binary. buf holds the bytes it looks at.
func isBinaryFile(path string, size int64, buf []byte) (bool, error) {
	if size > blameBigFileBytes {
		return true, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("read file %s: %w", path, err)
	}
	defer file.Close()
	sniffLen := min(len(buf), blameBinarySniffBytes)
	n, err := io.ReadFull(file, buf[:sniffLen])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false, fmt.Errorf("read file %s: %w", path, err)
	}
	return bytes.IndexByte(buf[:n], 0) >= 0, nil
}

// sniffedFile holds an open regular file whose first blameBinarySniffBytes
// bytes have already been checked for NUL. If eof is true, the entire file is
// in prefix and file is nil (already closed).
type sniffedFile struct {
	file   *os.File
	prefix []byte
	eof    bool
}

func (s *sniffedFile) close() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}

func (s *sniffedFile) readString(path string, size int64) (string, error) {
	defer s.close()
	if s.eof {
		return string(s.prefix), nil
	}
	var content strings.Builder
	grow := max(int(size), len(s.prefix))
	content.Grow(grow)
	content.Write(s.prefix)
	if _, err := io.Copy(&content, s.file); err != nil {
		return "", fmt.Errorf("read file %s: %w", path, err)
	}
	return content.String(), nil
}

// openAndSniff opens a regular file once, sniffs its first blameBinarySniffBytes
// bytes for NUL, and either marks it binary (closing the file) or returns the
// sniffed handle ready to finish reading without a second open.
func openAndSniff(path string, size int64, buf []byte) (sniffedFile, bool, error) {
	if size > blameBigFileBytes {
		return sniffedFile{}, true, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return sniffedFile{}, false, fmt.Errorf("read file %s: %w", path, err)
	}
	sniffLen := min(len(buf), blameBinarySniffBytes)
	n, err := io.ReadFull(file, buf[:sniffLen])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		_ = file.Close()
		return sniffedFile{}, false, fmt.Errorf("read file %s: %w", path, err)
	}
	if bytes.IndexByte(buf[:n], 0) >= 0 {
		_ = file.Close()
		return sniffedFile{}, true, nil
	}
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		_ = file.Close()
		return sniffedFile{prefix: buf[:n], eof: true}, false, nil
	}
	return sniffedFile{file: file, prefix: buf[:n]}, false, nil
}

// regularSize returns the size of path and whether it is a regular file.
func regularSize(path string) (int64, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, false, fmt.Errorf("lstat file %s: %w", path, err)
	}
	return info.Size(), info.Mode().IsRegular(), nil
}

// pathsDiffer reports whether two regular files differ in content.
func pathsDiffer(prevPath, nextPath string, bufs *compareBufs) (bool, error) {
	prevFile, err := os.Open(prevPath)
	if err != nil {
		return false, fmt.Errorf("open file %s: %w", prevPath, err)
	}
	defer prevFile.Close()
	nextFile, err := os.Open(nextPath)
	if err != nil {
		return false, fmt.Errorf("open file %s: %w", nextPath, err)
	}
	defer nextFile.Close()
	return openFilesDiffer(prevFile, nextFile, nextPath, bufs)
}

// readFileString reads a file into a string without a second copy.
func readFileString(path string, size int64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read file %s: %w", path, err)
	}
	defer file.Close()
	var content strings.Builder
	content.Grow(int(size))
	if _, err := io.Copy(&content, file); err != nil {
		return "", fmt.Errorf("read file %s: %w", path, err)
	}
	return content.String(), nil
}

// modifiedChangeType is the change type of an event that replaces one version
// of the target with another. A layer that holds a regular file with
// unchanged content changed only its metadata.
func modifiedChangeType(event *blameEvent, prevSize, nextSize int64, prevRegular, nextRegular bool, bufs *compareBufs) (ChangeType, error) {
	if !prevRegular || !nextRegular || prevSize != nextSize {
		return ChangeTypeModified, nil
	}
	differ, err := pathsDiffer(event.prev.rootViewPath, event.next.rootViewPath, bufs)
	if err != nil {
		return "", err
	}
	if !differ {
		return ChangeTypeMetadata, nil
	}
	return ChangeTypeModified, nil
}

// eventChangeType is the change type that blame reports for event.
func eventChangeType(event *blameEvent, bufs *compareBufs) (ChangeType, error) {
	if event.change != ChangeTypeModified {
		return event.change, nil
	}
	prevSize, prevRegular, err := regularSize(event.prev.rootViewPath)
	if err != nil {
		return "", err
	}
	nextSize, nextRegular, err := regularSize(event.next.rootViewPath)
	if err != nil {
		return "", err
	}
	return modifiedChangeType(event, prevSize, nextSize, prevRegular, nextRegular, bufs)
}

// buildBlameRecord turns an event into its record, with the change as
// unified-diff lines. A change to or from a binary version is reported
// without lines, as git log -p does.
func buildBlameRecord(event *blameEvent, bufs *compareBufs, budget *diffBudget) (BlameCkptRecord, error) {
	record := BlameCkptRecord{CheckpointID: event.next.ckptID, ChangeType: event.change, LineByLine: []string{}}
	fail := func(err error) (BlameCkptRecord, error) {
		return BlameCkptRecord{}, fmt.Errorf("construct diff for checkpoints %s, %s: %w", event.prev.ckptID, event.next.ckptID, err)
	}

	var prevSize, nextSize int64
	var prevRegular, nextRegular bool
	var err error
	if event.change != ChangeTypeAdded {
		if prevSize, prevRegular, err = regularSize(event.prev.rootViewPath); err != nil {
			return fail(err)
		}
	}
	if event.change != ChangeTypeDeleted {
		if nextSize, nextRegular, err = regularSize(event.next.rootViewPath); err != nil {
			return fail(err)
		}
	}
	switch event.change {
	case ChangeTypeAdded:
		if !nextRegular {
			return record, nil
		}
	case ChangeTypeDeleted:
		if !prevRegular {
			return record, nil
		}
	default:
		if record.ChangeType, err = modifiedChangeType(event, prevSize, nextSize, prevRegular, nextRegular, bufs); err != nil {
			return fail(err)
		}
		if !prevRegular || !nextRegular || record.ChangeType == ChangeTypeMetadata {
			return record, nil
		}
	}

	if (prevRegular && prevSize > blameBigFileBytes) || (nextRegular && nextSize > blameBigFileBytes) {
		record.Binary = true
		return record, nil
	}

	var prevSniff, nextSniff sniffedFile
	if prevRegular {
		var binary bool
		prevSniff, binary, err = openAndSniff(event.prev.rootViewPath, prevSize, bufs.left)
		if err != nil {
			return fail(err)
		}
		if binary {
			record.Binary = true
			return record, nil
		}
		defer prevSniff.close()
	}
	if nextRegular {
		var binary bool
		nextSniff, binary, err = openAndSniff(event.next.rootViewPath, nextSize, bufs.right)
		if err != nil {
			return fail(err)
		}
		if binary {
			record.Binary = true
			return record, nil
		}
		defer nextSniff.close()
	}

	defer budget.acquire(prevSize + nextSize)()
	var prevText, nextText string
	if prevRegular {
		if prevText, err = prevSniff.readString(event.prev.rootViewPath, prevSize); err != nil {
			return fail(err)
		}
	}
	if nextRegular {
		if nextText, err = nextSniff.readString(event.next.rootViewPath, nextSize); err != nil {
			return fail(err)
		}
	}
	if diff := udiff.Unified(event.prev.ckptID, event.next.ckptID, prevText, nextText); diff != "" {
		record.LineByLine = strings.Split(strings.TrimSuffix(diff, "\n"), "\n")
	}
	return record, nil
}

// buildBlameRecords builds the records of events, in order, on up to
// compareWorkers goroutines.
func buildBlameRecords(events []*blameEvent) ([]BlameCkptRecord, error) {
	return buildBlameRecordsWithBudget(events, newDiffBudget())
}

func buildBlameRecordsWithBudget(events []*blameEvent, budget *diffBudget) ([]BlameCkptRecord, error) {
	records := make([]BlameCkptRecord, len(events))
	errs := make([]error, len(events))
	var next atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	for range min(compareWorkers, len(events)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bufs := newCompareBufs()
			for !failed.Load() {
				i := int(next.Add(1)) - 1
				if i >= len(events) {
					return
				}
				if records[i], errs[i] = buildBlameRecord(events[i], bufs, budget); errs[i] != nil {
					failed.Store(true)
				}
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return records, nil
}

// layerEntry is what one layer holds at the target path.
type layerEntry int

const (
	layerUntouched layerEntry = iota // nothing at the target path
	layerHidden                      // a whiteout, an opaque directory, or a non-directory on an ancestor
	layerDir                         // a directory at the target path
	layerPresent                     // a file, symlink or other non-directory at the target path
)

// lookupLayer reports what the OverlayFS layer rooted at layerRoot holds at
// targetPath, and the entry's host path for layerPresent. It walks the path one
// component at a time and stops at the first that is not a directory, so it
// follows no symlink.
func lookupLayer(layerRoot, targetPath string) (layerEntry, string, error) {
	return lookupLayerWithOverlay(layerRoot, targetPath, true)
}

func lookupLayerWithOverlay(layerRoot, targetPath string, overlay bool) (layerEntry, string, error) {
	components := strings.Split(strings.TrimPrefix(targetPath, "/"), "/")
	path := layerRoot
	var ancestors []string // the layer's directories above the target, outermost first
	for i, name := range components {
		path = filepath.Join(path, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			if !overlay {
				return layerUntouched, "", nil
			}
			// An opaque directory above the missing entry hides the lower layers.
			for j := len(ancestors) - 1; j >= 0; j-- {
				opaque, err := isOpaque(ancestors[j])
				if err != nil {
					return layerUntouched, "", fmt.Errorf("check opacity %s: %w", ancestors[j], err)
				}
				if opaque {
					return layerHidden, "", nil
				}
			}
			return layerUntouched, "", nil
		}
		if err != nil {
			return layerUntouched, "", fmt.Errorf("lstat %s: %w", path, err)
		}

		last := i == len(components)-1
		if info.IsDir() {
			if last {
				return layerDir, "", nil
			}
			ancestors = append(ancestors, path)
			continue
		}
		if !last {
			return layerHidden, "", nil
		}
		if overlay {
			whiteout, err := isWhiteoutInfo(path, info)
			if err != nil {
				return layerUntouched, "", fmt.Errorf("check whiteout %s: %w", path, err)
			}
			if whiteout {
				return layerHidden, "", nil
			}
		}
		return layerPresent, path, nil
	}
	return layerUntouched, "", nil
}

// blameEvent is a change that one layer makes to the target path.
type blameEvent struct {
	prev, next state
	change     ChangeType
}

// advance applies the OverlayFS layer rooted at layerRoot to st, the target's
// state below that layer, and returns the change the layer makes, or nil.
func advance(st *state, layerRoot, ckptID, targetPath string) (*blameEvent, error) {
	return advanceLayer(st, layerRoot, ckptID, targetPath, true)
}

func advanceLayer(st *state, layerRoot, ckptID, targetPath string, overlay bool) (*blameEvent, error) {
	entry, hostPath, err := lookupLayerWithOverlay(layerRoot, targetPath, overlay)
	if err != nil {
		return nil, err
	}
	var next state
	var change ChangeType
	switch {
	case entry == layerPresent && st.visible:
		next, change = state{visible: true, rootViewPath: hostPath, ckptID: ckptID}, ChangeTypeModified
	case entry == layerPresent:
		next, change = state{visible: true, rootViewPath: hostPath, ckptID: ckptID}, ChangeTypeAdded
	case (entry == layerHidden || entry == layerDir) && st.visible:
		next, change = state{isDir: entry == layerDir, ckptID: ckptID}, ChangeTypeDeleted
	case entry == layerDir:
		st.isDir = true
		return nil, nil
	case entry == layerHidden:
		st.isDir = false
		return nil, nil
	default:
		return nil, nil
	}
	event := &blameEvent{prev: *st, next: next, change: change}
	*st = next
	return event, nil
}

// very similar to diff.go normalizeTargetDir, refactor?
func normalizePath(targetDir string) (string, error) {
	targetDir = strings.TrimLeft(targetDir, "/")
	clean := filepath.Clean(targetDir)

	if clean == "." {
		return "", fmt.Errorf("path is for root directory, blame does not support directory targets") // only diff to normalizeTargetDir
	}
	if clean == ".." ||
		strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path must not escape the filesystem root")
	}
	return "/" + clean, nil
}

// BlameChain is the resolved layer chain of a ready checkpoint, reusable across
// multiple path lookups and safe for concurrent Blame / BlameLines calls.
type BlameChain struct {
	m            *Manager
	targetCkptID string
	originalDir  string
	layerIDs     []string
	budget       *diffBudget
}

// LoadBlameChain validates ckptID, reads its metadata once, and returns a
// BlameChain ready to blame one or many paths.
func (m *Manager) LoadBlameChain(ckptID string) (*BlameChain, error) {
	if err := validateCheckpointID(ckptID); err != nil {
		return nil, fmt.Errorf("invalid checkpoint ID %s: %w", ckptID, err)
	}
	metadata, err := m.loadMetadata(ckptID)
	if err != nil {
		return nil, fmt.Errorf("failed to read metadata for checkpoint %s: %w", ckptID, err)
	}
	if metadata.Status != CheckpointStatusReady {
		return nil, fmt.Errorf("checkpoint %s is not ready (status: %s)", ckptID, metadata.Status)
	}
	return &BlameChain{
		m:            m,
		targetCkptID: ckptID,
		originalDir:  metadata.OriginalDir,
		layerIDs:     append([]string(nil), metadata.LayerIDs...),
		budget:       newDiffBudget(),
	}, nil
}

// walk follows target (normalized) from the original rootfs through each layer
// using O(1) per-layer component lookup. It returns the state after the base
// rootfs, the final state at the target checkpoint, and the layer events.
func (c *BlameChain) walk(target string) (initial state, final state, events []*blameEvent, err error) {
	st := &state{ckptID: blameOriginID}
	if _, err := advanceLayer(st, c.originalDir, blameOriginID, target, false); err != nil {
		return state{}, state{}, nil, err
	}
	initial = *st
	for _, id := range c.layerIDs {
		event, err := advanceLayer(st, c.m.checkpointUpperDir(id), id, target, true)
		if err != nil {
			return state{}, state{}, nil, err
		}
		if event != nil {
			events = append(events, event)
		}
	}
	if len(events) == 0 && st.isDir {
		return state{}, state{}, nil, fmt.Errorf("path %s is a directory, blame does not support directory targets", target)
	}
	return initial, *st, events, nil
}

// Blame returns the file-level hunk blame for path at the chain's target checkpoint.
func (c *BlameChain) Blame(path string) (*BlameResult, error) {
	target, err := normalizePath(path)
	if err != nil {
		return nil, err
	}
	_, _, events, err := c.walk(target)
	if err != nil {
		return nil, err
	}
	records, err := buildBlameRecordsWithBudget(events, c.budget)
	if err != nil {
		return nil, err
	}
	return &BlameResult{
		TargetPath:   target,
		TargetCkptID: c.targetCkptID,
		Records:      records,
	}, nil
}

// BlameLines annotates every line of path's version at the chain's target
// checkpoint with the checkpoint that introduced it ("original" for lines of
// the base rootfs).
//
// Versions are collected from the cheap O(1) layer walk; line origins are then
// traced backward from the target version so deleted, binary, symlink, or
// overwritten history is skipped without reading or diffing dead versions.
func (c *BlameChain) BlameLines(path string) (*BlameLinesResult, error) {
	target, err := normalizePath(path)
	if err != nil {
		return nil, err
	}
	_, finalSt, events, err := c.walk(target)
	if err != nil {
		return nil, err
	}

	res := &BlameLinesResult{
		TargetPath:   target,
		TargetCkptID: c.targetCkptID,
		Versions:     make([]BlameVersion, len(events)),
		Exists:       finalSt.visible,
		Origins:      map[string]int{},
		Lines:        []BlameLineRun{},
	}

	bufs := newCompareBufs()
	for i, ev := range events {
		change, err := eventChangeType(ev, bufs)
		if err != nil {
			return nil, err
		}
		res.Versions[i] = BlameVersion{CheckpointID: ev.next.ckptID, ChangeType: change}
	}

	if !finalSt.visible {
		return res, nil
	}

	finalInfo, err := os.Lstat(finalSt.rootViewPath)
	if err != nil {
		return nil, fmt.Errorf("lstat file %s: %w", finalSt.rootViewPath, err)
	}
	res.FileType = getFileType(finalInfo.Mode())
	if res.FileType != FileTypeRegular {
		return res, nil
	}

	curSize := finalInfo.Size()
	curSniff, binary, err := openAndSniff(finalSt.rootViewPath, curSize, bufs.left)
	if err != nil {
		return nil, err
	}
	if binary {
		res.Binary = true
		return res, nil
	}
	// The walk holds the target and the two versions of a step at once. One
	// reservation for all three lasts until the walk ends.
	largest := curSize
	for _, ev := range events {
		if !ev.prev.visible {
			continue
		}
		size, regular, err := regularSize(ev.prev.rootViewPath)
		if err != nil {
			curSniff.close()
			return nil, err
		}
		if regular && size <= blameBigFileBytes {
			largest = max(largest, size)
		}
	}
	defer c.budget.acquire(curSize + 2*largest)()
	curText, err := curSniff.readString(finalSt.rootViewPath, curSize)
	if err != nil {
		return nil, err
	}

	targetLines := splitLines(curText)
	res.LineCount = len(targetLines)
	if len(targetLines) == 0 {
		return res, nil
	}

	// Trace origins backward from the target version so we stop as soon as every
	// surviving line is attributed or a deletion / non-text boundary is hit.
	curLines := targetLines
	origins := make([]string, len(targetLines))
	pos := make([]int, len(targetLines))
	for t := range pos {
		pos[t] = t
	}
	unresolved := len(targetLines)
	assignRemaining := func(ckptID string) {
		for t, o := range origins {
			if o == "" {
				origins[t] = ckptID
			}
		}
		unresolved = 0
	}

	lineBudget := lineMatchBudget
	for i := len(events) - 1; i >= 0 && unresolved > 0; i-- {
		ev := events[i]
		ver := res.Versions[i]
		ckpt := ev.next.ckptID

		switch ver.ChangeType {
		case ChangeTypeMetadata:
			continue
		case ChangeTypeAdded, ChangeTypeDeleted:
			assignRemaining(ckpt)
		default: // ChangeTypeModified
			prevInfo, err := os.Lstat(ev.prev.rootViewPath)
			if err != nil {
				return nil, fmt.Errorf("lstat file %s: %w", ev.prev.rootViewPath, err)
			}
			if getFileType(prevInfo.Mode()) != FileTypeRegular {
				assignRemaining(ckpt)
				break
			}
			prevSize := prevInfo.Size()
			prevSniff, prevBinary, err := openAndSniff(ev.prev.rootViewPath, prevSize, bufs.right)
			if err != nil {
				return nil, err
			}
			if prevBinary {
				assignRemaining(ckpt)
				break
			}
			prevText, err := prevSniff.readString(ev.prev.rootViewPath, prevSize)
			if err != nil {
				return nil, err
			}
			prevLines := splitLines(prevText)
			match, exact := matchLinesWithBudget(prevLines, curLines, &lineBudget)
			if !exact {
				res.Approximate = true
			}
			for t, o := range origins {
				if o != "" {
					continue
				}
				if p := match[pos[t]]; p >= 0 {
					pos[t] = p
				} else {
					origins[t] = ckpt
					unresolved--
				}
			}
			curLines = prevLines
		}
	}
	if unresolved > 0 {
		assignRemaining(blameOriginID)
	}

	for i, raw := range targetLines {
		origin := origins[i]
		res.Origins[origin]++
		text := strings.TrimSuffix(raw, "\n")
		if n := len(res.Lines); n > 0 && res.Lines[n-1].CheckpointID == origin {
			res.Lines[n-1].Text = append(res.Lines[n-1].Text, text)
			continue
		}
		res.Lines = append(res.Lines, BlameLineRun{CheckpointID: origin, Start: i + 1, Text: []string{text}})
	}
	return res, nil
}

// BlameBatch runs Blame or BlameLines across paths using up to compareWorkers
// goroutines with a bounded in-flight window and calls emit strictly in input
// order on the caller's goroutine. A per-path error is delivered to emit rather
// than aborting the batch; returning a non-nil error from emit stops the batch
// and returns that error.
func (c *BlameChain) BlameBatch(paths []string, lines bool, emit func(path string, result any, err error) error) error {
	if len(paths) == 0 {
		return nil
	}
	runOne := func(path string) (any, error) {
		if lines {
			return c.BlameLines(path)
		}
		return c.Blame(path)
	}
	if len(paths) == 1 || compareWorkers <= 1 {
		for _, path := range paths {
			res, err := runOne(path)
			if err := emit(path, res, err); err != nil {
				return err
			}
		}
		return nil
	}

	type batchItem struct {
		index  int
		path   string
		result any
		err    error
	}
	workers := min(compareWorkers, len(paths))
	window := min(len(paths), workers*2)
	slots := make(chan struct{}, window)
	jobs := make(chan int, window)
	done := make(chan batchItem, window)
	stop := make(chan struct{})
	var stopOnce sync.Once
	cancel := func() { stopOnce.Do(func() { close(stop) }) }

	go func() {
		defer close(jobs)
		for i := range paths {
			select {
			case slots <- struct{}{}:
			case <-stop:
				return
			}
			select {
			case jobs <- i:
			case <-stop:
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				select {
				case <-stop:
					continue
				default:
				}
				res, err := runOne(paths[i])
				done <- batchItem{index: i, path: paths[i], result: res, err: err}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()

	pending := make(map[int]batchItem, window)
	next := 0
	var emitErr error
	for item := range done {
		if emitErr != nil {
			continue
		}
		pending[item.index] = item
		for {
			it, ok := pending[next]
			if !ok {
				break
			}
			delete(pending, next)
			next++
			<-slots
			if emitErr == nil {
				if err := emit(it.path, it.result, it.err); err != nil {
					emitErr = err
					cancel()
				}
			}
		}
	}
	return emitErr
}
