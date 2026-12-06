// Package audit implements an append-only, size-rotated, tab-separated audit log
// for synchronization activity entries.
package audit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

const (
	// DefaultMaxBytes is the default maximum audit log file size before rotation (10 MiB).
	DefaultMaxBytes int64 = 10 * 1024 * 1024
	// DefaultMaxBackups is the default number of rotated backup files retained (.1 .. .3).
	DefaultMaxBackups = 3
)

var (
	// ErrClosed is returned when Log is called on a closed Logger.
	ErrClosed = errors.New("audit: logger is closed")

	fieldEscaper = strings.NewReplacer(
		`\`, `\\`,
		"\t", `\t`,
		"\r", `\r`,
		"\n", `\n`,
	)
)

// Logger writes append-only, single-line audit entries to a rotated log file.
// All methods are safe for concurrent use by multiple goroutines.
type Logger struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	size       int64
	closed     bool
}

// NewLogger opens or creates an audit log at path using DefaultMaxBytes (10 MiB)
// and DefaultMaxBackups (3).
func NewLogger(path string) (*Logger, error) {
	return NewLoggerWithLimits(path, DefaultMaxBytes, DefaultMaxBackups)
}

// NewLoggerWithLimits opens or creates an audit log at path with custom rotation limits.
// Parent directories are created with mode 0700 and the log file with mode 0600.
// If maxBytes <= 0, DefaultMaxBytes is used. Negative maxBackups is treated as 0.
func NewLoggerWithLimits(path string, maxBytes int64, maxBackups int) (*Logger, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("audit: log path must not be empty")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if maxBackups < 0 {
		maxBackups = 0
	}

	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("audit: create log directory %q: %w", dir, err)
		}
	}

	f, size, err := openLogFile(path)
	if err != nil {
		return nil, err
	}

	return &Logger{
		path:       path,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
		file:       f,
		size:       size,
	}, nil
}

// Path returns the configured audit log file path.
func (l *Logger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Log formats entry as a single tab-separated UTC line and appends it to the audit log,
// rotating the file beforehand if appending the line would exceed maxBytes.
func (l *Logger) Log(entry model.ActivityEntry) error {
	if l == nil {
		return nil
	}

	ts := entry.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}

	line := fmt.Sprintf(
		"%s\t%s\t%s\t%s\n",
		ts.Format(time.RFC3339),
		escapeField(entry.Action),
		escapeField(entry.Path),
		escapeField(entry.Detail),
	)

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return ErrClosed
	}
	if l.file == nil {
		f, size, err := openLogFile(l.path)
		if err != nil {
			return err
		}
		l.file = f
		l.size = size
	}

	if l.maxBytes > 0 && l.size > 0 && l.size+int64(len(line)) > l.maxBytes {
		if err := l.rotateLocked(); err != nil {
			return err
		}
	}

	n, err := l.file.WriteString(line)
	l.size += int64(n)
	if err != nil {
		return fmt.Errorf("audit: write entry: %w", err)
	}
	return nil
}

// Close flushes and closes the underlying audit log file. Calling Close multiple times is safe.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return nil
	}
	l.closed = true
	if l.file != nil {
		err := l.file.Close()
		l.file = nil
		if err != nil {
			return fmt.Errorf("audit: close log file: %w", err)
		}
	}
	return nil
}

func (l *Logger) rotateLocked() error {
	if l.file != nil {
		if err := l.file.Close(); err != nil {
			l.file = nil
			return fmt.Errorf("audit: close log before rotation: %w", err)
		}
		l.file = nil
	}

	if l.maxBackups > 0 {
		oldest := backupPath(l.path, l.maxBackups)
		if err := os.Remove(oldest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("audit: remove oldest backup %q: %w", oldest, err)
		}
		for i := l.maxBackups - 1; i >= 1; i-- {
			src := backupPath(l.path, i)
			dst := backupPath(l.path, i+1)
			if err := os.Rename(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("audit: rotate backup %q -> %q: %w", src, dst, err)
			}
		}
		dst := backupPath(l.path, 1)
		if err := os.Rename(l.path, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("audit: rotate active log %q -> %q: %w", l.path, dst, err)
		}
	} else {
		if err := os.Remove(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("audit: truncate log %q: %w", l.path, err)
		}
	}

	f, size, err := openLogFile(l.path)
	if err != nil {
		return err
	}
	l.file = f
	l.size = size
	return nil
}

func openLogFile(path string) (*os.File, int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, 0, fmt.Errorf("audit: open log file %q: %w", path, err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("audit: chmod log file %q: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("audit: stat log file %q: %w", path, err)
	}
	return f, info.Size(), nil
}

func backupPath(base string, index int) string {
	return fmt.Sprintf("%s.%d", base, index)
}

func escapeField(s string) string {
	return fieldEscaper.Replace(s)
}
