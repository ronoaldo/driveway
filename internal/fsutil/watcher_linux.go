//go:build linux

package fsutil

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// WatchOp is a bitmask describing filesystem operations observed by Watcher.
type WatchOp uint32

const (
	OpCreate WatchOp = 1 << iota
	OpWrite
	OpRemove
	OpRename
	OpOverflow
)

// String returns a human-readable representation of the WatchOp flags.
func (op WatchOp) String() string {
	if op == 0 {
		return "NONE"
	}
	var parts []string
	if op&OpCreate != 0 {
		parts = append(parts, "CREATE")
	}
	if op&OpWrite != 0 {
		parts = append(parts, "WRITE")
	}
	if op&OpRemove != 0 {
		parts = append(parts, "REMOVE")
	}
	if op&OpRename != 0 {
		parts = append(parts, "RENAME")
	}
	if op&OpOverflow != 0 {
		parts = append(parts, "OVERFLOW")
	}
	return strings.Join(parts, "|")
}

// WatchEvent represents a debounced filesystem event relative to the watched root.
type WatchEvent struct {
	RelPath string
	Op      WatchOp
	IsDir   bool
}

const inotifyWatchMask uint32 = syscall.IN_CLOSE_WRITE |
	syscall.IN_MOVED_FROM |
	syscall.IN_MOVED_TO |
	syscall.IN_CREATE |
	syscall.IN_DELETE |
	syscall.IN_DELETE_SELF |
	syscall.IN_ONLYDIR

type pendingEvent struct {
	event WatchEvent
	due   time.Time
}

// Watcher monitors a directory tree recursively using Linux inotify,
// debouncing rapid per-path events and supporting temporary echo suppression.
type Watcher struct {
	root     string
	debounce time.Duration
	ignoreFn func(relPath string, isDir bool) bool

	file    *os.File
	rawConn syscall.RawConn

	watchMu  sync.Mutex
	wdToPath map[int32]string
	pathToWd map[string]int32

	suppressMu sync.Mutex
	suppressed map[string]time.Time

	rawCh  chan WatchEvent
	events chan WatchEvent

	stopCh    chan struct{}
	closeOnce sync.Once
	closeErr  error
	wg        sync.WaitGroup
}

// NewWatcher creates and starts a recursive Linux inotify Watcher rooted at root.
// Rapid events for the same relative path are coalesced over the debounce window
// before being delivered on Events(). If ignoreFn is non-nil and returns true for
// a path, that file or directory (including its subtree) is not watched or reported.
//
// Call Close() or Run(ctx) to shut down the watcher cleanly.
func NewWatcher(root string, debounce time.Duration, ignoreFn func(relPath string, isDir bool) bool) (*Watcher, error) {
	if root == "" {
		return nil, errors.New("fsutil: watcher root must not be empty")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("fsutil: resolve watcher root %q: %w", root, err)
	}
	st, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("fsutil: stat watcher root %q: %w", absRoot, err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("fsutil: watcher root %q is not a directory", absRoot)
	}

	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("fsutil: inotify_init1: %w", err)
	}
	f := os.NewFile(uintptr(fd), "inotify")
	if f == nil {
		_ = syscall.Close(fd)
		return nil, errors.New("fsutil: failed to wrap inotify fd")
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("fsutil: inotify SyscallConn: %w", err)
	}

	w := &Watcher{
		root:       absRoot,
		debounce:   debounce,
		ignoreFn:   ignoreFn,
		file:       f,
		rawConn:    rawConn,
		wdToPath:   make(map[int32]string),
		pathToWd:   make(map[string]int32),
		suppressed: make(map[string]time.Time),
		rawCh:      make(chan WatchEvent, 256),
		events:     make(chan WatchEvent, 256),
		stopCh:     make(chan struct{}),
	}

	if err := w.addWatchRecursive("", false); err != nil {
		_ = f.Close()
		return nil, err
	}

	w.wg.Add(2)
	go w.readLoop()
	go w.debounceLoop()

	return w, nil
}

// Events returns the read-only channel of debounced filesystem events.
// The channel is closed when the watcher stops.
func (w *Watcher) Events() <-chan WatchEvent {
	return w.events
}

// Suppress suppresses events for relPath until time.Now().Add(ttl) so that
// writes performed by the sync daemon itself do not trigger feedback loops.
func (w *Watcher) Suppress(relPath string, ttl time.Duration) {
	norm := normalizeRelPath(relPath)
	if norm == "" || ttl <= 0 {
		return
	}
	now := time.Now()
	exp := now.Add(ttl)
	w.suppressMu.Lock()
	w.sweepSuppressedLocked(now)
	if existing, ok := w.suppressed[norm]; !ok || exp.After(existing) {
		w.suppressed[norm] = exp
	}
	w.suppressMu.Unlock()
}

// Run blocks until ctx is cancelled or Close is called. When ctx is cancelled,
// Run closes the watcher cleanly and returns ctx.Err(). If Close was called
// directly, Run waits for all background goroutines to finish and returns nil.
func (w *Watcher) Run(ctx context.Context) error {
	if ctx == nil {
		<-w.stopCh
		w.wg.Wait()
		return nil
	}
	select {
	case <-ctx.Done():
		_ = w.Close()
		return ctx.Err()
	case <-w.stopCh:
		w.wg.Wait()
		return nil
	}
}

// Close stops the watcher, closes the underlying inotify descriptor, waits for
// all background goroutines to exit, and ensures Events() is closed.
// Close is safe to call multiple times.
func (w *Watcher) Close() error {
	w.closeOnce.Do(func() {
		close(w.stopCh)
		w.closeErr = w.file.Close()
	})
	w.wg.Wait()
	return w.closeErr
}

func (w *Watcher) readLoop() {
	defer w.wg.Done()

	buf := make([]byte, 64*1024)
	for {
		n, err := w.file.Read(buf)
		if err != nil {
			if errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EBADF) {
				return
			}
			select {
			case <-w.stopCh:
				return
			default:
			}
			if errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) {
				continue
			}
			return
		}
		if n > 0 {
			w.parseAndDispatch(buf[:n])
		}
	}
}

func (w *Watcher) parseAndDispatch(buf []byte) {
	const headerSize = syscall.SizeofInotifyEvent
	for offset := 0; offset+headerSize <= len(buf); {
		wd := int32(binary.NativeEndian.Uint32(buf[offset : offset+4]))
		mask := binary.NativeEndian.Uint32(buf[offset+4 : offset+8])
		// cookie := binary.NativeEndian.Uint32(buf[offset+8 : offset+12])
		nameLen := binary.NativeEndian.Uint32(buf[offset+12 : offset+16])
		offset += headerSize

		if nameLen > uint32(len(buf)-offset) {
			break
		}
		var name string
		if nameLen > 0 {
			rawName := buf[offset : offset+int(nameLen)]
			if nul := bytes.IndexByte(rawName, 0); nul >= 0 {
				rawName = rawName[:nul]
			}
			name = string(rawName)
		}
		offset += int(nameLen)

		w.handleEvent(wd, mask, name)
	}
}

func (w *Watcher) handleEvent(wd int32, mask uint32, name string) {
	if mask&syscall.IN_Q_OVERFLOW != 0 {
		w.enqueueRaw(WatchEvent{Op: OpOverflow})
		if wd < 0 {
			return
		}
	}

	if mask&syscall.IN_IGNORED != 0 {
		w.forgetWd(wd)
		return
	}

	dirRel, ok := w.lookupWd(wd)
	if !ok {
		return
	}

	if mask&syscall.IN_DELETE_SELF != 0 {
		w.forgetWd(wd)
		return
	}

	if name == "" {
		return
	}

	relPath := name
	if dirRel != "" {
		relPath = dirRel + "/" + name
	}
	isDir := mask&syscall.IN_ISDIR != 0

	if w.isIgnored(relPath, isDir) {
		return
	}

	// Keep the watch tree synchronized even if the event itself is suppressed,
	// so future user modifications inside newly created directories are observed.
	if isDir {
		if mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO) != 0 {
			_ = w.addWatchRecursive(relPath, true)
		}
		if mask&(syscall.IN_DELETE|syscall.IN_MOVED_FROM) != 0 {
			w.removeWatchTree(relPath)
		}
	}

	var op WatchOp
	if mask&syscall.IN_CREATE != 0 {
		op |= OpCreate
	}
	if mask&syscall.IN_CLOSE_WRITE != 0 {
		op |= OpWrite
	}
	if mask&syscall.IN_DELETE != 0 {
		op |= OpRemove
	}
	if mask&syscall.IN_MOVED_FROM != 0 {
		op |= OpRename
	}
	if mask&syscall.IN_MOVED_TO != 0 {
		op |= OpCreate | OpRename
	}
	if op == 0 {
		return
	}

	if w.isSuppressed(relPath) {
		return
	}

	w.enqueueRaw(WatchEvent{
		RelPath: relPath,
		Op:      op,
		IsDir:   isDir,
	})
}

func (w *Watcher) enqueueRaw(ev WatchEvent) {
	select {
	case w.rawCh <- ev:
	case <-w.stopCh:
	}
}

func (w *Watcher) emit(ev WatchEvent) bool {
	select {
	case w.events <- ev:
		return true
	case <-w.stopCh:
		return false
	}
}

func (w *Watcher) debounceLoop() {
	defer w.wg.Done()
	defer close(w.events)

	if w.debounce <= 0 {
		for {
			select {
			case <-w.stopCh:
				return
			case ev := <-w.rawCh:
				if !w.emit(ev) {
					return
				}
			}
		}
	}

	pending := make(map[string]*pendingEvent)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()

	var timerCh <-chan time.Time

	resetTimer := func() {
		if len(pending) == 0 {
			timer.Stop()
			timerCh = nil
			return
		}
		var earliest time.Time
		for _, p := range pending {
			if earliest.IsZero() || p.due.Before(earliest) {
				earliest = p.due
			}
		}
		d := time.Until(earliest)
		if d < 0 {
			d = 0
		}
		timer.Reset(d)
		timerCh = timer.C
	}

	for {
		select {
		case <-w.stopCh:
			return
		case ev := <-w.rawCh:
			if ev.Op == OpOverflow {
				if !w.emit(ev) {
					return
				}
				continue
			}
			due := time.Now().Add(w.debounce)
			if p, ok := pending[ev.RelPath]; ok {
				p.event.Op |= ev.Op
				p.event.IsDir = ev.IsDir
				p.due = due
			} else {
				pending[ev.RelPath] = &pendingEvent{
					event: ev,
					due:   due,
				}
			}
			resetTimer()
		case <-timerCh:
			now := time.Now()
			var ready []pendingEvent
			for path, p := range pending {
				if !p.due.After(now) {
					ready = append(ready, *p)
					delete(pending, path)
				}
			}
			sort.Slice(ready, func(i, j int) bool {
				if !ready[i].due.Equal(ready[j].due) {
					return ready[i].due.Before(ready[j].due)
				}
				return ready[i].event.RelPath < ready[j].event.RelPath
			})
			resetTimer()
			for _, p := range ready {
				if !w.emit(p.event) {
					return
				}
			}
		}
	}
}

func (w *Watcher) addWatchRecursive(startRel string, emitNew bool) error {
	startAbs := w.root
	if startRel != "" {
		startAbs = filepath.Join(w.root, filepath.FromSlash(startRel))
	}

	return filepath.WalkDir(startAbs, func(absPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if startRel == "" && absPath == w.root {
				return walkErr
			}
			if errors.Is(walkErr, os.ErrNotExist) || errors.Is(walkErr, syscall.ENOENT) {
				return nil
			}
			if !emitNew {
				return walkErr
			}
			return nil
		}

		rel, err := filepath.Rel(w.root, absPath)
		if err != nil {
			return nil
		}
		rel = normalizeRelPath(rel)
		isDir := d.IsDir()

		if rel != "" && w.isIgnored(rel, isDir) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}

		if isDir {
			if err := w.addWatch(rel, absPath); err != nil {
				if rel == "" {
					return err
				}
				if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
					return filepath.SkipDir
				}
				if !emitNew {
					return err
				}
				if errors.Is(err, syscall.ENOSPC) {
					w.enqueueRaw(WatchEvent{Op: OpOverflow})
				}
				return filepath.SkipDir
			}
		}

		if emitNew && rel != startRel && rel != "" {
			if !w.isSuppressed(rel) {
				w.enqueueRaw(WatchEvent{
					RelPath: rel,
					Op:      OpCreate,
					IsDir:   isDir,
				})
			}
		}
		return nil
	})
}

func (w *Watcher) addWatch(rel, absPath string) error {
	mask := inotifyWatchMask
	if rel != "" {
		mask |= syscall.IN_DONT_FOLLOW
	}
	var (
		wd     int
		sysErr error
	)
	ctrlErr := w.rawConn.Control(func(fd uintptr) {
		wd, sysErr = syscall.InotifyAddWatch(int(fd), absPath, mask)
	})
	if ctrlErr != nil {
		return ctrlErr
	}
	if sysErr != nil {
		return fmt.Errorf("fsutil: inotify_add_watch %q: %w", absPath, sysErr)
	}

	wd32 := int32(wd)
	w.watchMu.Lock()
	if oldPath, exists := w.wdToPath[wd32]; exists && oldPath != rel {
		if w.pathToWd[oldPath] == wd32 {
			delete(w.pathToWd, oldPath)
		}
	}
	w.wdToPath[wd32] = rel
	w.pathToWd[rel] = wd32
	w.watchMu.Unlock()
	return nil
}

func (w *Watcher) removeWatchTree(relPrefix string) {
	if relPrefix == "" {
		return
	}
	prefixSlash := relPrefix + "/"
	var toRemove []int32

	w.watchMu.Lock()
	for wd, p := range w.wdToPath {
		if p == relPrefix || strings.HasPrefix(p, prefixSlash) {
			toRemove = append(toRemove, wd)
			delete(w.wdToPath, wd)
			if w.pathToWd[p] == wd {
				delete(w.pathToWd, p)
			}
		}
	}
	w.watchMu.Unlock()

	for _, wd := range toRemove {
		_ = w.rawConn.Control(func(fd uintptr) {
			_, _ = syscall.InotifyRmWatch(int(fd), uint32(wd))
		})
	}
}

func (w *Watcher) lookupWd(wd int32) (string, bool) {
	w.watchMu.Lock()
	p, ok := w.wdToPath[wd]
	w.watchMu.Unlock()
	return p, ok
}

func (w *Watcher) forgetWd(wd int32) {
	w.watchMu.Lock()
	if p, ok := w.wdToPath[wd]; ok {
		delete(w.wdToPath, wd)
		if w.pathToWd[p] == wd {
			delete(w.pathToWd, p)
		}
	}
	w.watchMu.Unlock()
}

func (w *Watcher) watchCount() int {
	w.watchMu.Lock()
	n := len(w.wdToPath)
	w.watchMu.Unlock()
	return n
}

func (w *Watcher) isIgnored(relPath string, isDir bool) bool {
	if w.ignoreFn == nil || relPath == "" {
		return false
	}
	return w.ignoreFn(relPath, isDir)
}

func (w *Watcher) isSuppressed(relPath string) bool {
	now := time.Now()
	w.suppressMu.Lock()
	defer w.suppressMu.Unlock()

	w.sweepSuppressedLocked(now)
	exp, ok := w.suppressed[relPath]
	if !ok {
		return false
	}
	if now.Before(exp) {
		return true
	}
	delete(w.suppressed, relPath)
	return false
}

const suppressedSweepThreshold = 1024

func (w *Watcher) sweepSuppressedLocked(now time.Time) {
	if len(w.suppressed) < suppressedSweepThreshold {
		return
	}
	for k, exp := range w.suppressed {
		if !now.Before(exp) {
			delete(w.suppressed, k)
		}
	}
}

func normalizeRelPath(p string) string {
	p = filepath.ToSlash(filepath.Clean(p))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	if p == "." {
		return ""
	}
	return p
}
