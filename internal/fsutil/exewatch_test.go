package fsutil

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestBinaryWatcherDetectsAtomicReplacement(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	binPath := filepath.Join(dir, "driveway")
	if err := os.WriteFile(binPath, []byte("v1-binary"), 0o755); err != nil {
		t.Fatalf("write v1: %v", err)
	}

	w, err := NewBinaryWatcher(binPath)
	if err != nil {
		t.Fatalf("NewBinaryWatcher() error = %v", err)
	}
	if w.Changed() {
		t.Fatal("Changed() = true immediately after creation, want false")
	}

	// Simulate dpkg/install atomic replacement (write temp + rename over target).
	tmpNew := filepath.Join(dir, "driveway.new")
	if err := os.WriteFile(tmpNew, []byte("v2-binary-updated"), 0o755); err != nil {
		t.Fatalf("write v2: %v", err)
	}
	if err := os.Rename(tmpNew, binPath); err != nil {
		t.Fatalf("rename v2 over v1: %v", err)
	}

	if !w.Changed() {
		t.Fatal("Changed() = false after atomic replacement, want true")
	}
}

func TestBinaryWatcherWatchCallsOnChangedOnce(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	binPath := filepath.Join(dir, "driveway")
	if err := os.WriteFile(binPath, []byte("v1"), 0o755); err != nil {
		t.Fatalf("write v1: %v", err)
	}

	w, err := NewBinaryWatcher(binPath)
	if err != nil {
		t.Fatalf("NewBinaryWatcher() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Watch(ctx, 15*time.Millisecond, func() {
			calls.Add(1)
		})
	}()

	time.Sleep(35 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("onChanged called %d times before update, want 0", calls.Load())
	}

	tmpNew := filepath.Join(dir, "driveway.new")
	if err := os.WriteFile(tmpNew, []byte("v2-updated"), 0o755); err != nil {
		t.Fatalf("write v2: %v", err)
	}
	if err := os.Rename(tmpNew, binPath); err != nil {
		t.Fatalf("rename v2: %v", err)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Watch to detect binary update")
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("onChanged called %d times, want 1", got)
	}
}

func TestResolveExecutablePathStripsDeletedSuffix(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	binPath := filepath.Join(dir, "driveway")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatalf("write bin: %v", err)
	}

	got, err := ResolveExecutablePath(binPath + " (deleted)")
	if err != nil {
		t.Fatalf("ResolveExecutablePath() error = %v", err)
	}
	if got != binPath {
		t.Fatalf("ResolveExecutablePath() = %q, want %q", got, binPath)
	}
}
