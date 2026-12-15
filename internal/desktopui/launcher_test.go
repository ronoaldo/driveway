package desktopui

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsLocalWebUIURL(t *testing.T) {
	allowed := "http://127.0.0.1:43210/auth?token=secret"

	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"same origin root", "http://127.0.0.1:43210/", true},
		{"same origin path and query", "http://127.0.0.1:43210/api/v1/status?x=1", true},
		{"localhost same port", "http://localhost:43210/settings", true},
		{"uppercase localhost same port", "http://LOCALHOST:43210/settings", true},
		{"ipv6 loopback same port", "http://[::1]:43210/settings", true},
		{"userinfo rejected", "http://user@127.0.0.1:43210/", false},
		{"different port", "http://127.0.0.1:8080/", false},
		{"different scheme", "https://127.0.0.1:43210/", false},
		{"external domain same port", "http://example.com:43210/", false},
		{"google oauth", "https://accounts.google.com/o/oauth2/v2/auth", false},
		{"about blank", "about:blank", false},
		{"javascript scheme", "javascript:alert(1)", false},
		{"empty", "", false},
		{"malformed", "://bad-url", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsLocalWebUIURL(tc.raw, allowed); got != tc.want {
				t.Fatalf("IsLocalWebUIURL(%q, %q) = %v, want %v", tc.raw, allowed, got, tc.want)
			}
		})
	}
	if IsLocalWebUIURL("http://127.0.0.1:43210/", "http://user@127.0.0.1:43210/auth") {
		t.Fatal("expected IsLocalWebUIURL to reject allowedOrigin with userinfo")
	}
}

func TestAllowedExternalURIAndOpenWithXDG(t *testing.T) {
	allowed := []string{
		"https://accounts.google.com/o/oauth2/v2/auth",
		"http://127.0.0.1:43210/auth?token=qa",
		"HTTPS://EXAMPLE.COM/path",
	}
	for _, u := range allowed {
		if !isAllowedExternalURI(u) {
			t.Errorf("isAllowedExternalURI(%q) = false, want true", u)
		}
	}

	disallowed := []string{
		"",
		"   ",
		"file:///etc/passwd",
		"smb://server/share",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"-flag",
		"http:///missing-host",
		"https://example.com/\nfoo",
	}
	for _, u := range disallowed {
		if isAllowedExternalURI(u) {
			t.Errorf("isAllowedExternalURI(%q) = true, want false", u)
		}
		if err := openWithXDG(u); err == nil {
			t.Errorf("openWithXDG(%q) expected error, got nil", u)
		}
	}
}

func TestNormalizeOptionsBounds(t *testing.T) {
	defaults := normalizeOptions(Options{})
	if defaults.Width != 900 || defaults.Height != 1060 {
		t.Fatalf("defaults = %dx%d, want 900x1060", defaults.Width, defaults.Height)
	}
	opts := normalizeOptions(Options{Width: 999999, Height: 999999})
	if opts.Width != maxWidth || opts.Height != maxHeight {
		t.Fatalf("got %dx%d, want %dx%d", opts.Width, opts.Height, maxWidth, maxHeight)
	}
}

func TestOpenFallbacks(t *testing.T) {
	const target = "http://127.0.0.1:43210/auth?token=qa"

	t.Run("empty target returns error", func(t *testing.T) {
		err := openWithBackend(context.Background(), "   ", Options{}, func(context.Context, string, Options) error {
			t.Fatal("native backend should not be called for empty URL")
			return nil
		})
		if err == nil {
			t.Fatal("expected error for empty target URL")
		}
	})

	t.Run("force browser skips native backend", func(t *testing.T) {
		t.Setenv("DISPLAY", ":0")
		t.Setenv("WAYLAND_DISPLAY", "")

		var fallbackCalled string
		nativeCalled := false

		err := openWithBackend(context.Background(), target, Options{
			ForceBrowser: true,
			FallbackOpen: func(u string) error {
				fallbackCalled = u
				return nil
			},
		}, func(context.Context, string, Options) error {
			nativeCalled = true
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if nativeCalled {
			t.Fatal("expected native backend not to be called when ForceBrowser=true")
		}
		if fallbackCalled != target {
			t.Fatalf("fallbackCalled = %q, want %q", fallbackCalled, target)
		}
	})

	t.Run("headless environment falls back to browser", func(t *testing.T) {
		t.Setenv("DISPLAY", "")
		t.Setenv("WAYLAND_DISPLAY", "")

		var fallbackCalled string
		nativeCalled := false

		err := openWithBackend(context.Background(), target, Options{
			FallbackOpen: func(u string) error {
				fallbackCalled = u
				return nil
			},
		}, func(context.Context, string, Options) error {
			nativeCalled = true
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if nativeCalled {
			t.Fatal("expected native backend not to be called when DISPLAY and WAYLAND_DISPLAY are empty")
		}
		if fallbackCalled != target {
			t.Fatalf("fallbackCalled = %q, want %q", fallbackCalled, target)
		}
	})

	t.Run("native backend unavailable falls back to browser", func(t *testing.T) {
		t.Setenv("DISPLAY", ":0")
		t.Setenv("WAYLAND_DISPLAY", "")

		var fallbackCalled string
		var gotOpts Options

		err := openWithBackend(context.Background(), target, Options{
			FallbackOpen: func(u string) error {
				fallbackCalled = u
				return nil
			},
		}, func(_ context.Context, _ string, opts Options) error {
			gotOpts = opts
			return fmt.Errorf("%w: libwebkit2gtk missing", errNativeUnavailable)
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotOpts.Title != defaultTitle || gotOpts.Width != defaultWidth || gotOpts.Height != defaultHeight {
			t.Fatalf("unexpected normalized opts: %+v", gotOpts)
		}
		if fallbackCalled != target {
			t.Fatalf("fallbackCalled = %q, want %q", fallbackCalled, target)
		}
	})

	t.Run("native non-unavailable error does not trigger fallback", func(t *testing.T) {
		t.Setenv("DISPLAY", ":0")
		fallbackCalled := false
		wantErr := errors.New("context canceled")

		err := openWithBackend(context.Background(), target, Options{
			FallbackOpen: func(string) error {
				fallbackCalled = true
				return nil
			},
		}, func(context.Context, string, Options) error {
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if fallbackCalled {
			t.Fatal("fallback should not be called on non-unavailable error")
		}
	})
}

func TestSingleInstanceSocket(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	sock := instanceSocketPath()
	wantSock := filepath.Join(runtimeDir, "driveway-ui.sock")
	if sock != wantSock {
		t.Fatalf("instanceSocketPath() = %q, want %q", sock, wantSock)
	}

	presentCh := make(chan struct{}, 2)
	quitCh := make(chan struct{}, 2)
	cleanup, alreadyRunning, err := acquireSingleInstance(sock, func() {
		presentCh <- struct{}{}
	}, func() {
		quitCh <- struct{}{}
	})
	if err != nil {
		t.Fatalf("first acquireSingleInstance failed: %v", err)
	}
	if alreadyRunning {
		t.Fatal("expected alreadyRunning=false for first instance")
	}
	defer cleanup()

	// Second instance should detect the running one and signal present.
	cleanup2, alreadyRunning2, err := acquireSingleInstance(sock, nil, nil)
	if err != nil {
		t.Fatalf("second acquireSingleInstance failed: %v", err)
	}
	if !alreadyRunning2 {
		if cleanup2 != nil {
			cleanup2()
		}
		t.Fatal("expected alreadyRunning=true for second instance")
	}

	select {
	case <-presentCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for present callback on first instance")
	}

	// closeInstance should signal the quit callback on the running instance.
	if !closeInstance(sock) {
		t.Fatal("closeInstance(sock) = false, want true")
	}
	select {
	case <-quitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for quit callback on first instance")
	}

	// Verify cleanup removes socket and stale socket is recovered.
	cleanup()
	if _, statErr := os.Stat(sock); !os.IsNotExist(statErr) {
		t.Fatalf("expected socket to be removed after cleanup, statErr=%v", statErr)
	}

	// Create a stale file at sock path and verify acquireSingleInstance replaces it.
	if err := os.WriteFile(sock, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale socket file: %v", err)
	}
	cleanup3, alreadyRunning3, err := acquireSingleInstance(sock, nil, nil)
	if err != nil {
		t.Fatalf("acquireSingleInstance over stale file failed: %v", err)
	}
	if alreadyRunning3 {
		t.Fatal("expected alreadyRunning=false over stale file")
	}
	cleanup3()

	// Fallback path when XDG_RUNTIME_DIR is empty or relative.
	t.Setenv("XDG_RUNTIME_DIR", "")
	fallbackSock := instanceSocketPath()
	wantSuffix := filepath.Join(fmt.Sprintf("driveway-%d", os.Getuid()), "ui.sock")
	if !strings.HasSuffix(fallbackSock, wantSuffix) {
		t.Fatalf("unexpected fallback socket path: %q (want suffix %q)", fallbackSock, wantSuffix)
	}
	t.Setenv("XDG_RUNTIME_DIR", "relative/runtime/dir")
	if got := instanceSocketPath(); !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("relative XDG_RUNTIME_DIR should fall back to private subdir, got %q", got)
	}

	// Empty EOF, oversized line, and unknown commands must not invoke onPresent/onQuit.
	edgeSock := filepath.Join(t.TempDir(), "edge.sock")
	var edgePresent, edgeQuit int
	edgeCh := make(chan struct{}, 1)
	edgeCleanup, edgeRunning, err := acquireSingleInstance(edgeSock, func() {
		edgePresent++
		edgeCh <- struct{}{}
	}, func() {
		edgeQuit++
		edgeCh <- struct{}{}
	})
	if err != nil || edgeRunning {
		t.Fatalf("acquireSingleInstance edge: running=%v err=%v", edgeRunning, err)
	}
	defer edgeCleanup()

	for _, payload := range []string{"", "unknown\n", strings.Repeat("a", 128) + "\n"} {
		c, err := net.DialTimeout("unix", edgeSock, time.Second)
		if err != nil {
			t.Fatalf("dial edgeSock: %v", err)
		}
		if payload != "" {
			_, _ = c.Write([]byte(payload))
		}
		_ = c.Close()
	}
	// Send explicit present afterwards to ensure prior commands were processed without triggering.
	c, err := net.DialTimeout("unix", edgeSock, time.Second)
	if err != nil {
		t.Fatalf("dial edgeSock present: %v", err)
	}
	_, _ = c.Write([]byte("present\n"))
	_ = c.Close()

	select {
	case <-edgeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for explicit present")
	}
	if edgePresent != 1 || edgeQuit != 0 {
		t.Fatalf("unexpected counts: present=%d quit=%d, want 1, 0", edgePresent, edgeQuit)
	}

	// Symlink or wrong-permission socket parent directory must be rejected.
	badBase := t.TempDir()
	realDir := filepath.Join(badBase, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(badBase, "sym")
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := acquireSingleInstance(filepath.Join(symDir, "ui.sock"), nil, nil); err == nil {
		t.Fatal("expected acquireSingleInstance to reject symlink parent directory")
	}

	// Fallback private subdir enforces strict 0700 mode.
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)
	t.Setenv("XDG_RUNTIME_DIR", "")
	fbSock := instanceSocketPath()
	fbDir := filepath.Dir(fbSock)
	if err := os.Mkdir(fbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(fbDir, 0o755)
	cleanup, _, err = acquireSingleInstance(fbSock, nil, nil)
	if err != nil {
		t.Fatalf("expected acquireSingleInstance to fix and accept 0755 fallback directory, got error: %v", err)
	}
	cleanup()
	_ = os.Remove(fbSock)
	_ = os.Chmod(fbDir, 0o700)
	fbCleanup, fbRunning, err := acquireSingleInstance(fbSock, nil, nil)
	if err != nil || fbRunning {
		t.Fatalf("acquireSingleInstance fallback 0700 failed: running=%v err=%v", fbRunning, err)
	}
	fbCleanup()
}
