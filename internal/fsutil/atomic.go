// Package fsutil provides filesystem helpers for atomic writes, MD5 hashing,
// FreeDesktop.org trash management, and Linux inotify directory watching.
package fsutil

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var filenameReplacer = strings.NewReplacer(
	"/", "_",
	"\x00", "_",
)

// WriteFileAtomic streams r into a temporary file in the same directory as path,
// computes its MD5 hex digest, fsyncs, sets permissions, and atomically renames
// it over path. Parent directories are created with mode 0755 if needed.
// On any error, the temporary file is removed and path is left untouched.
func WriteFileAtomic(path string, r io.Reader, perm os.FileMode) (md5Hex string, size int64, err error) {
	if path == "" {
		return "", 0, errors.New("fsutil: path must not be empty")
	}
	if r == nil {
		return "", 0, errors.New("fsutil: reader must not be nil")
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, fmt.Errorf("fsutil: create parent dir %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".driveway.tmp.*")
	if err != nil {
		return "", 0, fmt.Errorf("fsutil: create temp file in %q: %w", dir, err)
	}
	tmpPath := tmp.Name()
	closed := false
	renamed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	h := md5.New()
	written, err := io.Copy(io.MultiWriter(tmp, h), r)
	if err != nil {
		return "", 0, fmt.Errorf("fsutil: write temp file for %q: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		return "", 0, fmt.Errorf("fsutil: sync temp file for %q: %w", path, err)
	}
	targetPerm := perm & os.ModePerm
	if targetPerm == 0o644 {
		targetPerm &^= currentUmask()
	}
	if err := tmp.Chmod(targetPerm); err != nil {
		return "", 0, fmt.Errorf("fsutil: chmod temp file for %q: %w", path, err)
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return "", 0, fmt.Errorf("fsutil: close temp file for %q: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return "", 0, fmt.Errorf("fsutil: rename temp file to %q: %w", path, err)
	}
	renamed = true

	return hex.EncodeToString(h.Sum(nil)), written, nil
}

// OpenRegularNoFollow opens path read-only without following a trailing symlink
// and verifies via fstat that the opened descriptor refers to a regular file.
func OpenRegularNoFollow(path string) (*os.File, error) {
	if path == "" {
		return nil, errors.New("fsutil: path must not be empty")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("fsutil: %q is not a regular file (mode %s)", path, info.Mode().Type())
	}
	return f, nil
}

// HashFileMD5 computes the streaming MD5 hex digest and byte size of the regular file at path.
func HashFileMD5(path string) (md5Hex string, size int64, err error) {
	f, err := OpenRegularNoFollow(path)
	if err != nil {
		return "", 0, fmt.Errorf("fsutil: open %q for hashing: %w", path, err)
	}
	defer f.Close()

	h := md5.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, fmt.Errorf("fsutil: hash %q: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func currentUmask() os.FileMode {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0o022
	}
	for _, line := range strings.Split(string(data), "\n") {
		if after, ok := strings.CutPrefix(line, "Umask:"); ok {
			val, err := strconv.ParseUint(strings.TrimSpace(after), 8, 32)
			if err == nil {
				return os.FileMode(val) & os.ModePerm
			}
		}
	}
	return 0o022
}

// SanitizeFilename replaces '/' and NUL bytes with '_', trims leading and
// trailing whitespace, and avoids empty, ".", or ".." names by returning "_".
func SanitizeFilename(name string) string {
	s := filenameReplacer.Replace(name)
	s = strings.TrimSpace(s)
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	return s
}

// ConflictPath builds a conflict filename by inserting " (<label> YYYY-MM-DD HH-MM-SS)"
// before the file extension. Files without an extension (including dotfiles such as
// ".gitignore") have the suffix appended to the end of the basename.
func ConflictPath(origPath, label string, t time.Time) string {
	dir := filepath.Dir(origPath)
	base := filepath.Base(origPath)
	ext := splitExt(base)
	stem := strings.TrimSuffix(base, ext)
	ts := t.Format("2006-01-02 15-04-05")

	var newBase string
	if label != "" {
		newBase = fmt.Sprintf("%s (%s %s)%s", stem, label, ts, ext)
	} else {
		newBase = fmt.Sprintf("%s (%s)%s", stem, ts, ext)
	}
	return filepath.Join(dir, newBase)
}

// MoveFileAtomic moves a regular file from src to dst. On the same filesystem
// it uses os.Rename; on EXDEV (cross-filesystem) it streams src through
// WriteFileAtomic (.driveway.tmp.*), preserves mtime, and removes src only after
// dst is safely committed.
func MoveFileAtomic(src, dst string) error {
	if src == "" || dst == "" {
		return errors.New("fsutil: src and dst must not be empty")
	}
	if src == dst {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("fsutil: create destination dir for %q: %w", dst, err)
	}
	err := renameFile(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return fmt.Errorf("fsutil: move %q -> %q: %w", src, dst, err)
	}

	f, openErr := OpenRegularNoFollow(src)
	if openErr != nil {
		return fmt.Errorf("fsutil: open source %q for cross-device move: %w", src, openErr)
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return fmt.Errorf("fsutil: stat source %q: %w", src, statErr)
	}
	_, _, writeErr := WriteFileAtomic(dst, f, info.Mode().Perm())
	_ = f.Close()
	if writeErr != nil {
		return fmt.Errorf("fsutil: write destination %q: %w", dst, writeErr)
	}
	_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
	if rmErr := os.Remove(src); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return fmt.Errorf("fsutil: remove moved source %q: %w", src, rmErr)
	}
	return nil
}

// splitExt returns the file extension of base, treating dotfiles with no
// additional dot (such as ".gitignore") as having no extension.
func splitExt(base string) string {
	ext := filepath.Ext(base)
	if ext == base {
		return ""
	}
	return ext
}
