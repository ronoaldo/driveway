package audit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

func TestNewLogger_PermissionsAndFormatting(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "nested", "data")
	logPath := filepath.Join(dir, "audit.log")

	l, err := NewLogger(logPath)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	defer l.Close()

	if l.Path() != logPath {
		t.Fatalf("Path() = %q, want %q", l.Path(), logPath)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("dir perm = %#o, want 0700", perm)
	}

	fileInfo, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("stat file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("file perm = %#o, want 0600", perm)
	}

	loc := time.FixedZone("BRT", -3*3600)
	ts := time.Date(2026, 12, 1, 19, 30, 45, 0, loc)
	if err := l.Log(model.ActivityEntry{
		Timestamp: ts,
		Action:    "upload",
		Path:      "docs/my\tfile\nname.odt",
		Detail:    "line1\nline2\r\n\ttabbed",
	}); err != nil {
		t.Fatalf("Log() error = %v", err)
	}

	// Zero timestamp defaults to UTC now.
	if err := l.Log(model.ActivityEntry{
		Action: "sync",
		Path:   "ok.txt",
		Detail: "done",
	}); err != nil {
		t.Fatalf("Log() second error = %v", err)
	}

	if err := l.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	// Double close is safe.
	if err := l.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	// Logging after close returns ErrClosed.
	if err := l.Log(model.ActivityEntry{Action: "upload"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Log() after Close() err = %v, want ErrClosed", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2:\n%s", len(lines), string(raw))
	}

	wantLine0 := `2026-12-01T22:30:45Z	upload	docs/my\tfile\nname.odt	line1\nline2\r\n\ttabbed`
	if lines[0] != wantLine0 {
		t.Errorf("line[0] = %q, want %q", lines[0], wantLine0)
	}

	parts := strings.Split(lines[1], "\t")
	if len(parts) != 4 {
		t.Fatalf("line[1] field count = %d, want 4: %q", len(parts), lines[1])
	}
	parsedTS, err := time.Parse(time.RFC3339, parts[0])
	if err != nil {
		t.Errorf("line[1] timestamp %q not valid RFC3339: %v", parts[0], err)
	}
	if parsedTS.Location() != time.UTC && !strings.HasSuffix(parts[0], "Z") {
		t.Errorf("line[1] timestamp %q should be UTC", parts[0])
	}
	if parts[1] != "sync" || parts[2] != "ok.txt" || parts[3] != "done" {
		t.Errorf("line[1] fields = %v, want [sync ok.txt done]", parts[1:])
	}
}

func TestLogger_InvalidAndNilSafety(t *testing.T) {
	if _, err := NewLogger(""); err == nil {
		t.Fatal("expected error for empty path")
	}
	if _, err := NewLogger("   "); err == nil {
		t.Fatal("expected error for whitespace path")
	}

	var nilLogger *Logger
	if nilLogger.Path() != "" {
		t.Errorf("nil Logger.Path() = %q, want empty", nilLogger.Path())
	}
	if err := nilLogger.Log(model.ActivityEntry{Action: "sync"}); err != nil {
		t.Errorf("nil Logger.Log() error = %v", err)
	}
	if err := nilLogger.Close(); err != nil {
		t.Errorf("nil Logger.Close() error = %v", err)
	}
}

func TestLogger_Rotation(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "audit.log")
	ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// Each entry is ~48 bytes; with maxBytes=70, each 2nd entry triggers rotation.
	l, err := NewLoggerWithLimits(logPath, 70, 3)
	if err != nil {
		t.Fatalf("NewLoggerWithLimits() error = %v", err)
	}
	defer l.Close()

	for i := 1; i <= 6; i++ {
		if err := l.Log(model.ActivityEntry{
			Timestamp: ts.Add(time.Duration(i) * time.Second),
			Action:    "upload",
			Path:      fmt.Sprintf("file-%02d.txt", i),
			Detail:    fmt.Sprintf("item-%02d", i),
		}); err != nil {
			t.Fatalf("Log %d error = %v", i, err)
		}
	}

	readContent := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	active := readContent(logPath)
	b1 := readContent(logPath + ".1")
	b2 := readContent(logPath + ".2")
	b3 := readContent(logPath + ".3")

	if !strings.Contains(active, "file-06.txt") {
		t.Errorf("active log should contain file-06.txt, got:\n%s", active)
	}
	if !strings.Contains(b1, "file-05.txt") {
		t.Errorf("backup .1 should contain file-05.txt, got:\n%s", b1)
	}
	if !strings.Contains(b2, "file-04.txt") {
		t.Errorf("backup .2 should contain file-04.txt, got:\n%s", b2)
	}
	if !strings.Contains(b3, "file-03.txt") {
		t.Errorf("backup .3 should contain file-03.txt, got:\n%s", b3)
	}
	if _, err := os.Stat(logPath + ".4"); !os.IsNotExist(err) {
		t.Errorf("backup .4 should not exist when maxBackups=3, err=%v", err)
	}

	for _, p := range []string{logPath, logPath + ".1", logPath + ".2", logPath + ".3"} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s perm = %#o, want 0600", p, perm)
		}
	}
}

func TestLogger_ReopenTracksExistingSizeAndZeroBackups(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "audit.log")
	ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	l1, err := NewLoggerWithLimits(logPath, 65, 0)
	if err != nil {
		t.Fatalf("NewLoggerWithLimits 1: %v", err)
	}
	if err := l1.Log(model.ActivityEntry{Timestamp: ts, Action: "upload", Path: "first.txt", Detail: "one"}); err != nil {
		t.Fatalf("Log 1: %v", err)
	}
	_ = l1.Close()

	// Reopening should measure existing file size and rotate before exceeding maxBytes.
	l2, err := NewLoggerWithLimits(logPath, 65, 0)
	if err != nil {
		t.Fatalf("NewLoggerWithLimits 2: %v", err)
	}
	defer l2.Close()

	if err := l2.Log(model.ActivityEntry{Timestamp: ts, Action: "upload", Path: "second.txt", Detail: "two"}); err != nil {
		t.Fatalf("Log 2: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if strings.Contains(string(data), "first.txt") || !strings.Contains(string(data), "second.txt") {
		t.Errorf("expected rotation with 0 backups to retain only second.txt, got:\n%s", string(data))
	}
	if _, err := os.Stat(logPath + ".1"); !os.IsNotExist(err) {
		t.Errorf("expected no .1 backup when maxBackups=0, err=%v", err)
	}
}

func TestLogger_ConcurrentWritesAndRotation(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "audit.log")
	l, err := NewLoggerWithLimits(logPath, 512, 3)
	if err != nil {
		t.Fatalf("NewLoggerWithLimits: %v", err)
	}
	defer l.Close()

	const workers = 8
	const perWorker = 25

	var wg sync.WaitGroup
	errCh := make(chan error, workers*perWorker)

	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if err := l.Log(model.ActivityEntry{
					Action: "sync",
					Path:   fmt.Sprintf("w%d/item-%d.txt", w, i),
					Detail: "concurrent",
				}); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent Log error: %v", err)
	}

	// Every line in the active file must have exactly 4 tab-separated columns.
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read active log: %v", err)
	}
	trimmed := strings.TrimSuffix(string(raw), "\n")
	if trimmed == "" {
		t.Fatal("active log is unexpectedly empty")
	}
	for idx, line := range strings.Split(trimmed, "\n") {
		if cols := strings.Split(line, "\t"); len(cols) != 4 {
			t.Fatalf("line %d malformed (%d cols): %q", idx, len(cols), line)
		}
	}
}

func TestLogger_EscapesBackslashesAndRecoversAfterRotationFailure(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "audit.log")
	ts := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	l, err := NewLoggerWithLimits(logPath, 70, 2)
	if err != nil {
		t.Fatalf("NewLoggerWithLimits() error = %v", err)
	}
	defer l.Close()

	// Backslashes must be escaped as \\ so literal \t cannot forge a column.
	if err := l.Log(model.ActivityEntry{
		Timestamp: ts,
		Action:    "sync",
		Path:      `dir\with\slash\tname`,
		Detail:    `ok\\done`,
	}); err != nil {
		t.Fatalf("Log 1 error = %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	line := strings.TrimSuffix(string(raw), "\n")
	if cols := strings.Split(line, "\t"); len(cols) != 4 {
		t.Fatalf("expected 4 columns, got %d: %q", len(cols), line)
	}
	if !strings.Contains(line, `dir\\with\\slash\\tname`) {
		t.Fatalf("backslash was not escaped in %q", line)
	}

	// Block rotation by creating a non-empty directory at the oldest backup (logPath+".2")
	// so os.Remove(oldest) inside rotateLocked fails transiently after closing l.file.
	blocker := logPath + ".2"
	if err := os.MkdirAll(filepath.Join(blocker, "keep"), 0o700); err != nil {
		t.Fatal(err)
	}
	rotErr := l.Log(model.ActivityEntry{
		Timestamp: ts.Add(time.Second),
		Action:    "upload",
		Path:      "trigger-rotate.txt",
		Detail:    "should fail rotation transiently",
	})
	if rotErr == nil || errors.Is(rotErr, ErrClosed) {
		t.Fatalf("expected non-ErrClosed rotation error, got %v", rotErr)
	}

	// Remove blocker; subsequent Log must reopen and recover instead of returning ErrClosed.
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	if err := l.Log(model.ActivityEntry{
		Timestamp: ts.Add(2 * time.Second),
		Action:    "upload",
		Path:      "recovered.txt",
		Detail:    "ok",
	}); err != nil {
		t.Fatalf("expected recovery after transient rotation failure, got %v", err)
	}
	after, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read recovered log: %v", err)
	}
	if !strings.Contains(string(after), "recovered.txt") {
		t.Fatalf("expected recovered.txt in active log, got %q", string(after))
	}
}
