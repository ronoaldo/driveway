package fsutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const defaultBinaryWatchInterval = 5 * time.Second

type binarySignature struct {
	dev   uint64
	ino   uint64
	size  int64
	mtime int64
}

func statBinarySignature(path string) (binarySignature, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return binarySignature{}, false
	}
	sig := binarySignature{
		size:  info.Size(),
		mtime: info.ModTime().UnixNano(),
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		sig.dev = uint64(st.Dev)
		sig.ino = uint64(st.Ino)
	}
	return sig, true
}

// ResolveExecutablePath returns the clean path to the executable to monitor or re-exec.
// If override is non-empty, it is cleaned and returned; otherwise os.Executable() is used
// with any Linux " (deleted)" suffix stripped.
func ResolveExecutablePath(override string) (string, error) {
	p := strings.TrimSpace(override)
	if p == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("fsutil: resolve executable path: %w", err)
		}
		p = exe
	}
	p = strings.TrimSuffix(p, " (deleted)")
	if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != "" {
		p = resolved
	}
	return filepath.Clean(p), nil
}

// BinaryWatcher monitors an executable file on disk to detect when a package manager
// or installer replaces it with a newer version while the process is running.
type BinaryWatcher struct {
	path    string
	initial binarySignature
}

// NewBinaryWatcher snapshots the current file metadata for exePath (or the running
// executable when exePath is empty).
func NewBinaryWatcher(exePath string) (*BinaryWatcher, error) {
	resolved, err := ResolveExecutablePath(exePath)
	if err != nil {
		return nil, err
	}
	sig, ok := statBinarySignature(resolved)
	if !ok {
		return nil, fmt.Errorf("fsutil: stat executable %q failed", resolved)
	}
	return &BinaryWatcher{
		path:    resolved,
		initial: sig,
	}, nil
}

// Path returns the resolved executable path being monitored.
func (w *BinaryWatcher) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}

// Changed reports whether the executable at Path() has been replaced or modified on disk
// since NewBinaryWatcher was called.
func (w *BinaryWatcher) Changed() bool {
	if w == nil || w.path == "" {
		return false
	}
	cur, ok := statBinarySignature(w.path)
	if !ok {
		return false
	}
	return cur != w.initial
}

// Watch polls Path() at interval until ctx is canceled or a binary change is detected,
// invoking onChanged at most once.
func (w *BinaryWatcher) Watch(ctx context.Context, interval time.Duration, onChanged func()) {
	if w == nil || onChanged == nil {
		return
	}
	if interval <= 0 {
		interval = defaultBinaryWatchInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if w.Changed() {
				onChanged()
				return
			}
		}
	}
}

// ReexecSelf replaces the current process image in-place with the binary at exePath
// (or the current executable path when exePath is empty) using syscall.Exec.
func ReexecSelf(exePath string, args, env []string) error {
	resolved, err := ResolveExecutablePath(exePath)
	if err != nil {
		return err
	}
	if _, ok := statBinarySignature(resolved); !ok {
		return fmt.Errorf("fsutil: re-exec target %q is not a regular file", resolved)
	}
	if len(args) == 0 {
		args = []string{resolved}
	}
	return syscall.Exec(resolved, args, env)
}
