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
	"strings"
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
	if err := tmp.Chmod(perm); err != nil {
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

// HashFileMD5 computes the streaming MD5 hex digest and byte size of the file at path.
func HashFileMD5(path string) (md5Hex string, size int64, err error) {
	f, err := os.Open(path)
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

// splitExt returns the file extension of base, treating dotfiles with no
// additional dot (such as ".gitignore") as having no extension.
func splitExt(base string) string {
	ext := filepath.Ext(base)
	if ext == base {
		return ""
	}
	return ext
}
