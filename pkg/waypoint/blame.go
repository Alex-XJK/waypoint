package waypoint

// File-level and line-level blame across a checkpoint's OverlayFS layer chain.
//
// LoadBlameChain resolves a checkpoint's base rootfs and ancestor layer chain
// once. Blame follows one path through each layer with O(1) per-layer component
// lookup (lookupLayer / advance) and builds unified-diff records concurrently.
// BlameLines reuses the same layer walk to collect versions and annotates every
// line of the target version with the checkpoint that introduced it ("original"
// for lines of the base rootfs).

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
	// Approximate is true when a version pair exceeded the exact diff's budget
	// and fell back to go-udiff's bounded diff, which can date unchanged lines
	// too late.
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
const blameDiffBudgetBytes = 64 << 20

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
// using O(1) per-layer component lookup.
func (c *BlameChain) walk(target string, onVersion func(state)) ([]*blameEvent, error) {
	st := &state{ckptID: blameOriginID}
	if _, err := advanceLayer(st, c.originalDir, blameOriginID, target, false); err != nil {
		return nil, err
	}
	if onVersion != nil && st.visible {
		onVersion(*st)
	}
	var events []*blameEvent
	for _, id := range c.layerIDs {
		event, err := advanceLayer(st, c.m.checkpointUpperDir(id), id, target, true)
		if err != nil {
			return nil, err
		}
		if event != nil {
			events = append(events, event)
			if onVersion != nil {
				onVersion(*st)
			}
		}
	}
	if len(events) == 0 && st.isDir {
		return nil, fmt.Errorf("path %s is a directory, blame does not support directory targets", target)
	}
	return events, nil
}

// Blame returns the file-level hunk blame for path at the chain's target checkpoint.
func (c *BlameChain) Blame(path string) (*BlameResult, error) {
	target, err := normalizePath(path)
	if err != nil {
		return nil, err
	}
	events, err := c.walk(target, nil)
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

// lineOrigin is a line of the current version and the checkpoint that introduced it.
type lineOrigin struct {
	text   string
	origin string
}

// readBlameText reads one version of the target without loading binary or
// oversized files into memory.
func readBlameText(path string, sniff []byte, budget *diffBudget) (text string, fileType FileType, binary bool, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", "", false, fmt.Errorf("lstat file %s: %w", path, err)
	}
	fileType = getFileType(info.Mode())
	if fileType != FileTypeRegular {
		return "", fileType, false, nil
	}
	sf, binary, err := openAndSniff(path, info.Size(), sniff)
	if err != nil || binary {
		return "", fileType, binary, err
	}
	release := budget.acquire(info.Size())
	text, err = sf.readString(path, info.Size())
	release()
	if err != nil {
		return "", "", false, err
	}
	return text, fileType, false, nil
}

// BlameLines annotates every line of path's version at the chain's target
// checkpoint with the checkpoint that introduced it ("original" for lines of
// the base rootfs).
func (c *BlameChain) BlameLines(path string) (*BlameLinesResult, error) {
	target, err := normalizePath(path)
	if err != nil {
		return nil, err
	}
	res := &BlameLinesResult{
		TargetPath:   target,
		TargetCkptID: c.targetCkptID,
		Versions:     []BlameVersion{},
		Origins:      map[string]int{},
		Lines:        []BlameLineRun{},
	}
	var (
		cur     []lineOrigin // lines of the latest text version; nil when the path is absent or not text
		curText string       // content of that version
		walkErr error
		present bool
	)
	bufs := newCompareBufs()
	lineBudget := lineMatchBudget
	onVersion := func(st state) {
		if walkErr != nil {
			return
		}
		present = st.visible
		res.Binary, res.FileType = false, ""
		if !st.visible {
			cur = nil
			return
		}
		text, fileType, binary, err := readBlameText(st.rootViewPath, bufs.left, c.budget)
		if err != nil {
			walkErr = err
			return
		}
		res.FileType, res.Binary = fileType, binary
		if fileType != FileTypeRegular || binary {
			cur = nil
			return
		}
		if cur != nil && text == curText {
			return // same content: every line keeps its origin
		}
		curText = text
		lines := splitLines(text)
		next := make([]lineOrigin, len(lines))
		if cur == nil {
			for i, line := range lines {
				next[i] = lineOrigin{text: line, origin: st.ckptID}
			}
		} else {
			prev := make([]string, len(cur))
			for i := range cur {
				prev[i] = cur[i].text
			}
			match, exact := matchLinesWithBudget(prev, lines, &lineBudget)
			if !exact {
				res.Approximate = true
			}
			for i, line := range lines {
				origin := st.ckptID
				if match[i] >= 0 {
					origin = cur[match[i]].origin
				}
				next[i] = lineOrigin{text: line, origin: origin}
			}
		}
		cur = next
	}
	events, err := c.walk(target, onVersion)
	if err != nil {
		return nil, err
	}
	if walkErr != nil {
		return nil, walkErr
	}
	for _, event := range events {
		change, err := eventChangeType(event, bufs)
		if err != nil {
			return nil, err
		}
		res.Versions = append(res.Versions, BlameVersion{CheckpointID: event.next.ckptID, ChangeType: change})
	}
	res.Exists = present
	res.LineCount = len(cur)
	for i, line := range cur {
		res.Origins[line.origin]++
		text := strings.TrimSuffix(line.text, "\n")
		if n := len(res.Lines); n > 0 && res.Lines[n-1].CheckpointID == line.origin {
			res.Lines[n-1].Text = append(res.Lines[n-1].Text, text)
			continue
		}
		res.Lines = append(res.Lines, BlameLineRun{CheckpointID: line.origin, Start: i + 1, Text: []string{text}})
	}
	return res, nil
}

// BlameBatch runs Blame or BlameLines across paths and invokes emit in input
// order. A per-path error is delivered to emit rather than aborting the batch;
// returning a non-nil error from emit stops the batch and returns that error.
func (c *BlameChain) BlameBatch(paths []string, lines bool, emit func(path string, result any, err error) error) error {
	for _, path := range paths {
		var res any
		var err error
		if lines {
			res, err = c.BlameLines(path)
		} else {
			res, err = c.Blame(path)
		}
		if err := emit(path, res, err); err != nil {
			return err
		}
	}
	return nil
}
