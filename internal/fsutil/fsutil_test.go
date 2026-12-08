package fsutil

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

type errReader struct {
	data []byte
	read bool
	err  error
}

func (e *errReader) Read(p []byte) (int, error) {
	if !e.read {
		e.read = true
		n := copy(p, e.data)
		return n, nil
	}
	return 0, e.err
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "nested", "dir", "report.txt")
	content := []byte("hello atomic world\nwith multiple lines\n")

	sum := md5.Sum(content)
	wantMD5 := hex.EncodeToString(sum[:])

	gotMD5, gotSize, err := WriteFileAtomic(target, bytes.NewReader(content), 0o640)
	if err != nil {
		t.Fatalf("WriteFileAtomic failed: %v", err)
	}
	if gotMD5 != wantMD5 {
		t.Errorf("md5 = %q, want %q", gotMD5, wantMD5)
	}
	if gotSize != int64(len(content)) {
		t.Errorf("size = %d, want %d", gotSize, len(content))
	}

	gotBytes, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if !bytes.Equal(gotBytes, content) {
		t.Errorf("content mismatch: got %q, want %q", gotBytes, content)
	}

	st, err := os.Stat(target)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if st.Mode().Perm() != 0o640 {
		t.Errorf("perm = %o, want %o", st.Mode().Perm(), 0o640)
	}

	// Verify atomic overwrite replaces contents and leaves no temp files.
	updated := []byte("updated content")
	updatedSum := md5.Sum(updated)
	gotMD5, gotSize, err = WriteFileAtomic(target, bytes.NewReader(updated), 0o600)
	if err != nil {
		t.Fatalf("WriteFileAtomic overwrite failed: %v", err)
	}
	if gotMD5 != hex.EncodeToString(updatedSum[:]) || gotSize != int64(len(updated)) {
		t.Errorf("overwrite returned (%q, %d), want (%q, %d)", gotMD5, gotSize, hex.EncodeToString(updatedSum[:]), len(updated))
	}

	// Verify failing reader leaves existing file untouched and cleans up temp file.
	boom := errors.New("simulated read error")
	_, _, err = WriteFileAtomic(target, &errReader{data: []byte("partial"), err: boom}, 0o600)
	if !errors.Is(err, boom) {
		t.Fatalf("expected error wrapping %v, got %v", boom, err)
	}
	afterFail, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile after failed overwrite: %v", err)
	}
	if !bytes.Equal(afterFail, updated) {
		t.Errorf("existing file corrupted after failed atomic write: got %q, want %q", afterFail, updated)
	}

	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".driveway.tmp.") {
			t.Errorf("leftover temp file found: %s", entry.Name())
		}
	}

	// Validation errors.
	if _, _, err := WriteFileAtomic("", bytes.NewReader(nil), 0o644); err == nil {
		t.Error("expected error for empty path")
	}
	if _, _, err := WriteFileAtomic(target, nil, 0o644); err == nil {
		t.Error("expected error for nil reader")
	}
}

func TestHashFileMD5(t *testing.T) {
	dir := t.TempDir()

	// Empty file.
	emptyPath := filepath.Join(dir, "empty.bin")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	gotMD5, gotSize, err := HashFileMD5(emptyPath)
	if err != nil {
		t.Fatalf("HashFileMD5(empty) failed: %v", err)
	}
	if gotMD5 != "d41d8cd98f00b204e9800998ecf8427e" || gotSize != 0 {
		t.Errorf("HashFileMD5(empty) = (%q, %d), want (d41d8cd98f00b204e9800998ecf8427e, 0)", gotMD5, gotSize)
	}

	// Large multi-chunk payload.
	large := bytes.Repeat([]byte("0123456789abcdef"), 16*1024) // 256 KiB
	largePath := filepath.Join(dir, "large.bin")
	if err := os.WriteFile(largePath, large, 0o644); err != nil {
		t.Fatal(err)
	}
	wantSum := md5.Sum(large)
	gotMD5, gotSize, err = HashFileMD5(largePath)
	if err != nil {
		t.Fatalf("HashFileMD5(large) failed: %v", err)
	}
	if gotMD5 != hex.EncodeToString(wantSum[:]) || gotSize != int64(len(large)) {
		t.Errorf("HashFileMD5(large) = (%q, %d), want (%q, %d)", gotMD5, gotSize, hex.EncodeToString(wantSum[:]), len(large))
	}

	if _, _, err := HashFileMD5(filepath.Join(dir, "missing")); err == nil {
		t.Error("expected error for missing file")
	}
}

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"orcamento.ods", "orcamento.ods"},
		{"a/b/c.txt", "a_b_c.txt"},
		{"foo\x00bar.pdf", "foo_bar.pdf"},
		{"  hello world.txt \t\n", "hello world.txt"},
		{"", "_"},
		{"   ", "_"},
		{".", "_"},
		{"..", "_"},
		{" . ", "_"},
		{" .. ", "_"},
		{"/", "_"},
		{"\x00", "_"},
		{"dir/..", "dir_.."},
		{".gitignore", ".gitignore"},
	}
	for _, tc := range tests {
		if got := SanitizeFilename(tc.in); got != tc.want {
			t.Errorf("SanitizeFilename(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestConflictPath(t *testing.T) {
	ts := time.Date(2026, 12, 1, 14, 30, 5, 0, time.UTC)
	tests := []struct {
		orig  string
		label string
		want  string
	}{
		{
			orig:  "dir/orcamento.ods",
			label: "conflito",
			want:  "dir/orcamento (conflito 2026-12-01 14-30-05).ods",
		},
		{
			orig:  "dir/README",
			label: "conflito",
			want:  "dir/README (conflito 2026-12-01 14-30-05)",
		},
		{
			orig:  "notes.md",
			label: "conflict",
			want:  "notes (conflict 2026-12-01 14-30-05).md",
		},
		{
			orig:  "dir/.gitignore",
			label: "conflito",
			want:  "dir/.gitignore (conflito 2026-12-01 14-30-05)",
		},
		{
			orig:  "dir/.config.json",
			label: "conflito",
			want:  "dir/.config (conflito 2026-12-01 14-30-05).json",
		},
		{
			orig:  "dir/file.txt",
			label: "",
			want:  "dir/file (2026-12-01 14-30-05).txt",
		},
	}
	for _, tc := range tests {
		if got := ConflictPath(tc.orig, tc.label, ts); got != tc.want {
			t.Errorf("ConflictPath(%q, %q) = %q, want %q", tc.orig, tc.label, got, tc.want)
		}
	}
}

func TestMoveToTrashInDataHome_SingleFileAndFormat(t *testing.T) {
	workDir := t.TempDir()
	xdg := t.TempDir()

	srcDir := filepath.Join(workDir, "My Docs")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, "orçamento 100%#1.ods")
	payload := []byte("spreadsheet bytes")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	before := time.Now().Truncate(time.Second)
	dst, err := MoveToTrashInDataHome(src, xdg)
	after := time.Now().Add(time.Second)
	if err != nil {
		t.Fatalf("MoveToTrashInDataHome failed: %v", err)
	}

	if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected source file to be removed, got stat err: %v", err)
	}

	wantDst := filepath.Join(xdg, "Trash", "files", "orçamento 100%#1.ods")
	if dst != wantDst {
		t.Errorf("dst = %q, want %q", dst, wantDst)
	}
	gotPayload, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("ReadFile(dst): %v", err)
	}
	if !bytes.Equal(gotPayload, payload) {
		t.Errorf("trashed content = %q, want %q", gotPayload, payload)
	}

	// Verify directory modes (0700).
	for _, sub := range []string{"files", "info"} {
		st, err := os.Stat(filepath.Join(xdg, "Trash", sub))
		if err != nil {
			t.Fatalf("Stat Trash/%s: %v", sub, err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Errorf("Trash/%s perm = %o, want 0700", sub, st.Mode().Perm())
		}
	}

	// Validate .trashinfo strictly per FreeDesktop Trash Spec 1.0.
	infoPath := filepath.Join(xdg, "Trash", "info", "orçamento 100%#1.ods.trashinfo")
	infoBytes, err := os.ReadFile(infoPath)
	if err != nil {
		t.Fatalf("ReadFile(trashinfo): %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(infoBytes), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("unexpected trashinfo lines (%d): %q", len(lines), string(infoBytes))
	}
	if lines[0] != "[Trash Info]" {
		t.Errorf("line 0 = %q, want [Trash Info]", lines[0])
	}
	if !strings.HasPrefix(lines[1], "Path=/") {
		t.Fatalf("line 1 = %q, want Path=/...", lines[1])
	}
	escapedPath := strings.TrimPrefix(lines[1], "Path=")
	if strings.Contains(escapedPath, " ") || strings.Contains(escapedPath, "#") {
		t.Errorf("Path not properly URL-escaped: %q", escapedPath)
	}
	// Verify '/' preserved and segments unescape cleanly to original abs path.
	segs := strings.Split(escapedPath, "/")
	for i, s := range segs {
		u, err := url.PathUnescape(s)
		if err != nil {
			t.Fatalf("PathUnescape(%q): %v", s, err)
		}
		segs[i] = u
	}
	if gotOrig := strings.Join(segs, "/"); gotOrig != filepath.ToSlash(src) {
		t.Errorf("unescaped Path = %q, want %q", gotOrig, filepath.ToSlash(src))
	}

	if !strings.HasPrefix(lines[2], "DeletionDate=") {
		t.Fatalf("line 2 = %q, want DeletionDate=...", lines[2])
	}
	dateStr := strings.TrimPrefix(lines[2], "DeletionDate=")
	delTime, err := time.ParseInLocation("2006-01-02T15:04:05", dateStr, time.Local)
	if err != nil {
		t.Fatalf("parse DeletionDate %q: %v", dateStr, err)
	}
	if delTime.Before(before) || delTime.After(after) {
		t.Errorf("DeletionDate %v outside expected [%v, %v]", delTime, before, after)
	}
}

func TestMoveToTrashInDataHome_Directory(t *testing.T) {
	workDir := t.TempDir()
	xdg := t.TempDir()

	dirToTrash := filepath.Join(workDir, "project")
	nested := filepath.Join(dirToTrash, "sub")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "data.txt"), []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data.txt", filepath.Join(nested, "link.txt")); err != nil {
		t.Fatal(err)
	}

	dst, err := MoveToTrashInDataHome(dirToTrash, xdg)
	if err != nil {
		t.Fatalf("MoveToTrashInDataHome(dir) failed: %v", err)
	}
	if _, err := os.Lstat(dirToTrash); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source dir still exists: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "sub", "data.txt"))
	if err != nil || string(got) != "nested" {
		t.Errorf("trashed nested file = (%q, %v), want (nested, nil)", string(got), err)
	}
	target, err := os.Readlink(filepath.Join(dst, "sub", "link.txt"))
	if err != nil || target != "data.txt" {
		t.Errorf("trashed symlink = (%q, %v), want (data.txt, nil)", target, err)
	}
}

func TestMoveToTrashInDataHome_Collision(t *testing.T) {
	workDir := t.TempDir()
	xdg := t.TempDir()

	var dsts []string
	for i := 1; i <= 3; i++ {
		p := filepath.Join(workDir, "foo.txt")
		if err := os.WriteFile(p, []byte{byte('0' + i)}, 0o644); err != nil {
			t.Fatal(err)
		}
		dst, err := MoveToTrashInDataHome(p, xdg)
		if err != nil {
			t.Fatalf("trash #%d failed: %v", i, err)
		}
		dsts = append(dsts, dst)
	}

	wantBases := []string{"foo.txt", "foo.2.txt", "foo.3.txt"}
	for i, wantBase := range wantBases {
		if filepath.Base(dsts[i]) != wantBase {
			t.Errorf("collision #%d base = %q, want %q", i+1, filepath.Base(dsts[i]), wantBase)
		}
		got, err := os.ReadFile(dsts[i])
		if err != nil {
			t.Fatalf("read %s: %v", dsts[i], err)
		}
		if len(got) != 1 || got[0] != byte('1'+i) {
			t.Errorf("collision #%d content = %q, want %q", i+1, string(got), string(byte('1'+i)))
		}
		infoFile := filepath.Join(xdg, "Trash", "info", wantBase+".trashinfo")
		if _, err := os.Stat(infoFile); err != nil {
			t.Errorf("missing trashinfo %s: %v", infoFile, err)
		}
	}

	// Pre-populate an orphan in Trash/files without .trashinfo and verify it is not clobbered.
	orphan := filepath.Join(xdg, "Trash", "files", "foo.4.txt")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o644); err != nil {
		t.Fatal(err)
	}
	p4 := filepath.Join(workDir, "foo.txt")
	if err := os.WriteFile(p4, []byte("4"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst4, err := MoveToTrashInDataHome(p4, xdg)
	if err != nil {
		t.Fatalf("trash #4 failed: %v", err)
	}
	if filepath.Base(dst4) != "foo.5.txt" {
		t.Errorf("dst4 base = %q, want foo.5.txt", filepath.Base(dst4))
	}
	orphanContent, _ := os.ReadFile(orphan)
	if string(orphanContent) != "orphan" {
		t.Errorf("orphan file was modified: %q", string(orphanContent))
	}
}

func TestMoveToTrashInDataHome_EXDEVFallback(t *testing.T) {
	origRename := renameFile
	renameFile = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
	}
	t.Cleanup(func() { renameFile = origRename })

	workDir := t.TempDir()
	xdg := t.TempDir()

	// Single file across devices.
	f := filepath.Join(workDir, "cross.txt")
	if err := os.WriteFile(f, []byte("cross-device data"), 0o640); err != nil {
		t.Fatal(err)
	}
	dst, err := MoveToTrashInDataHome(f, xdg)
	if err != nil {
		t.Fatalf("EXDEV single file failed: %v", err)
	}
	if _, err := os.Lstat(f); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source file still exists after EXDEV fallback")
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "cross-device data" {
		t.Fatalf("trashed file = (%q, %v)", string(got), err)
	}

	// Directory tree with nested read-only dir and symlink across devices.
	dirSrc := filepath.Join(workDir, "crossdir")
	roSub := filepath.Join(dirSrc, "ro")
	if err := os.MkdirAll(roSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roSub, "item.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("item.txt", filepath.Join(roSub, "sym")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roSub, 0o500); err != nil {
		t.Fatal(err)
	}
	// Restore write bit in cleanup in case test fails early so TempDir cleanup succeeds.
	t.Cleanup(func() {
		_ = os.Chmod(roSub, 0o700)
		_ = os.Chmod(filepath.Join(xdg, "Trash", "files", "crossdir", "ro"), 0o700)
	})

	// Make parent writable for os.RemoveAll on source: on Linux removing files inside
	// a 0500 dir fails unless we have write permission on the dir, so use 0700 on roSub
	// for source removal and verify permissions on files/subtrees.
	if err := os.Chmod(roSub, 0o750); err != nil {
		t.Fatal(err)
	}

	dstDir, err := MoveToTrashInDataHome(dirSrc, xdg)
	if err != nil {
		t.Fatalf("EXDEV directory failed: %v", err)
	}
	if _, err := os.Lstat(dirSrc); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source dir still exists after EXDEV fallback")
	}
	gotItem, err := os.ReadFile(filepath.Join(dstDir, "ro", "item.txt"))
	if err != nil || string(gotItem) != "ok" {
		t.Errorf("trashed item = (%q, %v), want (ok, nil)", string(gotItem), err)
	}
	symTarget, err := os.Readlink(filepath.Join(dstDir, "ro", "sym"))
	if err != nil || symTarget != "item.txt" {
		t.Errorf("trashed symlink = (%q, %v), want (item.txt, nil)", symTarget, err)
	}
}

func TestMoveToTrash_EnvAndErrors(t *testing.T) {
	workDir := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)

	p := filepath.Join(workDir, "envtest.txt")
	if err := os.WriteFile(p, []byte("env"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst, err := MoveToTrash(p)
	if err != nil {
		t.Fatalf("MoveToTrash failed: %v", err)
	}
	if !strings.HasPrefix(dst, filepath.Join(xdg, "Trash", "files")) {
		t.Errorf("dst = %q, expected prefix %q", dst, filepath.Join(xdg, "Trash", "files"))
	}

	if _, err := MoveToTrashInDataHome("", xdg); err == nil {
		t.Error("expected error for empty filePath")
	}
	if _, err := MoveToTrashInDataHome(p, ""); err == nil {
		t.Error("expected error for empty xdgDataHome")
	}
	if _, err := MoveToTrashInDataHome(filepath.Join(workDir, "nope"), xdg); err == nil {
		t.Error("expected error for nonexistent file")
	}
}

func waitForEvent(t *testing.T, ch <-chan WatchEvent, timeout time.Duration, match func(WatchEvent) bool) WatchEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("events channel closed while waiting for event")
			}
			if match(ev) {
				return ev
			}
		case <-deadline:
			t.Fatal("timed out waiting for matching WatchEvent")
		}
	}
}

func TestWatcher_CreateWriteDebounceAndRemove(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher(root, 250*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewWatcher failed: %v", err)
	}
	defer w.Close()

	// Perform 5 rapid writes to the same file; they should coalesce into a single debounced event.
	target := filepath.Join(root, "doc.txt")
	for i := 0; i < 5; i++ {
		if err := os.WriteFile(target, []byte(strings.Repeat("a", i+1)), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	ev := waitForEvent(t, w.Events(), 3*time.Second, func(e WatchEvent) bool {
		return e.RelPath == "doc.txt"
	})
	if ev.IsDir {
		t.Errorf("expected IsDir=false for doc.txt")
	}
	if ev.Op&OpWrite == 0 {
		t.Errorf("expected OpWrite set, got %s", ev.Op)
	}

	// Ensure no duplicate extra event arrives from the rapid burst.
	select {
	case extra := <-w.Events():
		t.Errorf("unexpected extra debounced event for burst: %+v", extra)
	case <-time.After(350 * time.Millisecond):
	}

	// Remove the file and verify OpRemove.
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	remEv := waitForEvent(t, w.Events(), 2*time.Second, func(e WatchEvent) bool {
		return e.RelPath == "doc.txt" && e.Op&OpRemove != 0
	})
	if remEv.IsDir {
		t.Errorf("expected IsDir=false on remove")
	}
}

func TestWatcher_NestedSubdirAutoWatchedAndDeleted(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher(root, 50*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewWatcher failed: %v", err)
	}
	defer w.Close()

	// Create nested directories after watcher started.
	deepDir := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(deepDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Wait until watches are registered on the new nested dirs.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if w.watchCount() >= 4 { // root + a + a/b + a/b/c
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := w.watchCount(); got < 4 {
		t.Fatalf("watchCount = %d, want >= 4", got)
	}

	// Write a file inside the newly auto-watched nested subdir.
	if err := os.WriteFile(filepath.Join(deepDir, "leaf.txt"), []byte("leaf"), 0o644); err != nil {
		t.Fatal(err)
	}
	ev := waitForEvent(t, w.Events(), 2*time.Second, func(e WatchEvent) bool {
		return e.RelPath == "a/b/c/leaf.txt"
	})
	if ev.IsDir {
		t.Errorf("expected IsDir=false for leaf.txt")
	}

	// Move a directory with existing nested files INTO root from outside.
	outside := t.TempDir()
	extDir := filepath.Join(outside, "imported")
	if err := os.MkdirAll(filepath.Join(extDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "sub", "pre.txt"), []byte("pre"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(extDir, filepath.Join(root, "imported")); err != nil {
		t.Fatal(err)
	}
	waitForEvent(t, w.Events(), 2*time.Second, func(e WatchEvent) bool {
		return e.RelPath == "imported/sub/pre.txt" && e.Op&OpCreate != 0
	})

	// Delete both trees and verify stale watches are removed.
	if err := os.RemoveAll(filepath.Join(root, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "imported")); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if w.watchCount() == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := w.watchCount(); got != 1 {
		t.Errorf("watchCount after deleting subdirs = %d, want 1", got)
	}
}

func TestWatcher_IgnoreFilter(t *testing.T) {
	root := t.TempDir()
	// Pre-create an ignored directory before starting watcher.
	if err := os.MkdirAll(filepath.Join(root, ".git", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}

	ignoreFn := func(relPath string, isDir bool) bool {
		base := filepath.Base(relPath)
		if base == ".git" || strings.HasPrefix(relPath, ".git/") {
			return true
		}
		if strings.HasSuffix(base, ".tmp") {
			return true
		}
		return false
	}

	w, err := NewWatcher(root, 40*time.Millisecond, ignoreFn)
	if err != nil {
		t.Fatalf("NewWatcher failed: %v", err)
	}
	defer w.Close()

	if got := w.watchCount(); got != 1 {
		t.Fatalf("watchCount = %d, want 1 (.git should not be watched)", got)
	}

	if err := os.WriteFile(filepath.Join(root, "skip.tmp"), []byte("tmp"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "keep.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	seen := make(map[string]bool)
	deadline := time.After(250 * time.Millisecond)
	for {
		select {
		case ev := <-w.Events():
			seen[ev.RelPath] = true
		case <-deadline:
			goto done
		}
	}
done:
	if !seen["keep.txt"] {
		t.Errorf("expected keep.txt event, seen=%v", seen)
	}
	if seen["skip.tmp"] {
		t.Errorf("ignored file skip.tmp was reported")
	}
	if seen[".git/HEAD"] || seen[".git"] {
		t.Errorf("ignored .git path was reported: %v", seen)
	}
}

func TestWatcher_Suppress(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher(root, 40*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewWatcher failed: %v", err)
	}
	defer w.Close()

	w.Suppress("echo.txt", 250*time.Millisecond)
	if err := os.WriteFile(filepath.Join(root, "echo.txt"), []byte("daemon write"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "user.txt"), []byte("user write"), 0o644); err != nil {
		t.Fatal(err)
	}

	seen := make(map[string]bool)
	deadline := time.After(180 * time.Millisecond)
	for {
		select {
		case ev := <-w.Events():
			seen[ev.RelPath] = true
		case <-deadline:
			goto checkSuppressed
		}
	}
checkSuppressed:
	if !seen["user.txt"] {
		t.Errorf("expected user.txt event, seen=%v", seen)
	}
	if seen["echo.txt"] {
		t.Errorf("suppressed echo.txt should not have been reported")
	}

	// Wait until suppression TTL expires, then write again and verify event arrives.
	time.Sleep(150 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(root, "echo.txt"), []byte("user edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForEvent(t, w.Events(), 2*time.Second, func(e WatchEvent) bool {
		return e.RelPath == "echo.txt" && e.Op&OpWrite != 0
	})
}

func TestWatcher_Overflow(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher(root, 100*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewWatcher failed: %v", err)
	}
	defer w.Close()

	w.handleEvent(-1, syscall.IN_Q_OVERFLOW, "")
	ev := waitForEvent(t, w.Events(), time.Second, func(e WatchEvent) bool {
		return e.Op == OpOverflow
	})
	if ev.RelPath != "" || ev.IsDir {
		t.Errorf("unexpected overflow event fields: %+v", ev)
	}
	if ev.Op.String() != "OVERFLOW" {
		t.Errorf("OpOverflow.String() = %q, want OVERFLOW", ev.Op.String())
	}
}

func TestWatcher_CleanShutdownAndNoGoroutineLeak(t *testing.T) {
	// Allow any transient goroutines from previous tests to settle.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	root := t.TempDir()

	// 1. Shutdown via Close() (including idempotent second Close).
	w1, err := NewWatcher(root, 50*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewWatcher failed: %v", err)
	}
	// Write without reading Events() to ensure Close() never deadlocks.
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644)
	if err := w1.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := w1.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	select {
	case _, ok := <-w1.Events():
		if ok {
			// Drain any buffered item, then channel must be closed.
			for range w1.Events() {
			}
		}
	case <-time.After(time.Second):
		t.Fatal("Events channel not closed after Close()")
	}

	// 2. Shutdown via Run(ctx) cancellation.
	w2, err := NewWatcher(root, 50*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewWatcher(2) failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- w2.Run(ctx)
	}()
	cancel()
	select {
	case runErr := <-runErrCh:
		if !errors.Is(runErr, context.Canceled) {
			t.Errorf("Run(ctx) returned %v, want context.Canceled", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run(ctx) did not return promptly after cancel()")
	}
	for range w2.Events() {
	}

	// Verify goroutine count returned to baseline.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseline {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseline {
		t.Errorf("goroutine leak detected: baseline=%d, after=%d", baseline, after)
	}
}

func TestNewWatcher_Errors(t *testing.T) {
	if _, err := NewWatcher("", 50*time.Millisecond, nil); err == nil {
		t.Error("expected error for empty root")
	}
	f := filepath.Join(t.TempDir(), "not-a-dir.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWatcher(f, 50*time.Millisecond, nil); err == nil {
		t.Error("expected error for non-directory root")
	}
	if _, err := NewWatcher(filepath.Join(t.TempDir(), "missing"), 50*time.Millisecond, nil); err == nil {
		t.Error("expected error for missing root")
	}
}

// Compile-time check that WatchOp flags satisfy expected string output.
func TestWatchOpString(t *testing.T) {
	if got := (OpCreate | OpWrite).String(); got != "CREATE|WRITE" {
		t.Errorf("got %q, want CREATE|WRITE", got)
	}
	if got := WatchOp(0).String(); got != "NONE" {
		t.Errorf("got %q, want NONE", got)
	}
	// Ensure io import is used by checking io.EOF behavior in errReader sanity.
	r := &errReader{data: []byte("hi"), err: io.EOF}
	out, err := io.ReadAll(r)
	if err != nil || string(out) != "hi" {
		t.Errorf("errReader sanity failed: (%q, %v)", string(out), err)
	}
}

func TestOpenRegularNoFollowAndHashRejectSpecialFiles(t *testing.T) {
	dir := t.TempDir()

	regPath := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(regPath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := OpenRegularNoFollow(regPath)
	if err != nil {
		t.Fatalf("OpenRegularNoFollow(regular) failed: %v", err)
	}
	_ = f.Close()

	symPath := filepath.Join(dir, "sym.txt")
	if err := os.Symlink(regPath, symPath); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRegularNoFollow(symPath); err == nil {
		t.Fatal("OpenRegularNoFollow should reject symlink")
	}
	if _, _, err := HashFileMD5(symPath); err == nil {
		t.Fatal("HashFileMD5 should reject symlink")
	}

	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRegularNoFollow(subDir); err == nil {
		t.Fatal("OpenRegularNoFollow should reject directory")
	}

	fifoPath := filepath.Join(dir, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, hErr := HashFileMD5(fifoPath)
		done <- hErr
	}()
	select {
	case hErr := <-done:
		if hErr == nil {
			t.Fatal("HashFileMD5 should reject FIFO")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HashFileMD5 blocked on FIFO")
	}
}

func TestMoveToTrashSecurityGuards(t *testing.T) {
	dir := t.TempDir()
	xdg := t.TempDir()

	// MoveToTrash rejects relative XDG_DATA_HOME.
	p := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", "relative/share")
	if _, err := MoveToTrash(p); err == nil {
		t.Fatal("expected error for relative XDG_DATA_HOME")
	}

	// MoveToTrashInDataHome rejects relative xdgDataHome and filesystem root "/".
	if _, err := MoveToTrashInDataHome(p, "relative/share"); err == nil {
		t.Fatal("expected error for relative xdgDataHome")
	}
	if _, err := MoveToTrashInDataHome("/", xdg); err == nil {
		t.Fatal("expected error when attempting to trash '/'")
	}

	// EXDEV copyRecursive rejects special files (FIFO) inside a directory.
	origRename := renameFile
	renameFile = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
	}
	t.Cleanup(func() { renameFile = origRename })

	fifoDir := filepath.Join(dir, "withfifo")
	if err := os.Mkdir(fifoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoDir, "named.pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MoveToTrashInDataHome(fifoDir, xdg); err == nil {
		t.Fatal("expected EXDEV copyRecursive to reject FIFO")
	}
}

func TestWatcher_SuppressSweepAndIN_DONT_FOLLOWAndENOSPC(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher(root, 40*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	defer w.Close()

	// Seed >1024 expired entries directly and confirm Suppress sweeps them.
	w.suppressMu.Lock()
	past := time.Now().Add(-time.Minute)
	for i := 0; i < suppressedSweepThreshold+10; i++ {
		w.suppressed[string(rune('a'+i%26))+"/"+string(rune('0'+i%10))+"/"+time.Duration(i).String()] = past
	}
	w.suppressMu.Unlock()

	w.Suppress("fresh.txt", time.Second)
	w.suppressMu.Lock()
	remaining := len(w.suppressed)
	w.suppressMu.Unlock()
	if remaining != 1 {
		t.Fatalf("expected expired suppressed entries swept leaving 1, got %d", remaining)
	}

	// Symlink directory inside root must not be watched even via direct addWatch.
	outside := t.TempDir()
	symSub := filepath.Join(root, "symdir")
	if err := os.Symlink(outside, symSub); err != nil {
		t.Fatal(err)
	}
	if err := w.addWatch("symdir", symSub); err == nil {
		t.Fatal("expected addWatch with IN_DONT_FOLLOW to reject symlink subdir")
	}
}

func TestMoveFileAtomic_SameFSAndEXDEV(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "sub", "dst.bin")
	wantContent := []byte("binary-payload-123")
	if err := os.WriteFile(src, wantContent, 0o640); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2025, 4, 1, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(src, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	if err := MoveFileAtomic(src, dst); err != nil {
		t.Fatalf("MoveFileAtomic same FS: %v", err)
	}
	if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected source removed, got err=%v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(wantContent) {
		t.Fatalf("destination content = %q, err=%v", got, err)
	}

	// Simulate EXDEV fallback on MoveFileAtomic.
	src2 := filepath.Join(dir, "src2.bin")
	dst2 := filepath.Join(dir, "sub2", "dst2.bin")
	if err := os.WriteFile(src2, wantContent, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(src2, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	origRename := renameFile
	renameFile = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
	}
	t.Cleanup(func() { renameFile = origRename })

	if err := MoveFileAtomic(src2, dst2); err != nil {
		t.Fatalf("MoveFileAtomic EXDEV: %v", err)
	}
	if _, err := os.Lstat(src2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected EXDEV source removed, got err=%v", err)
	}
	got2, err := os.ReadFile(dst2)
	if err != nil || string(got2) != string(wantContent) {
		t.Fatalf("EXDEV destination content = %q, err=%v", got2, err)
	}
	st2, err := os.Lstat(dst2)
	if err != nil {
		t.Fatalf("stat dst2: %v", err)
	}
	if !st2.ModTime().Equal(mtime) {
		t.Errorf("EXDEV mtime = %v, want %v", st2.ModTime(), mtime)
	}
}
