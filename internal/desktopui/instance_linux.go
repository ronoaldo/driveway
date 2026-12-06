//go:build linux

package desktopui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ronoaldo/driveway/internal/config"
)

const (
	instanceDialTimeout  = 300 * time.Millisecond
	maxInstanceLineBytes = 64
)

func instanceSocketPath() string {
	if runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); runtimeDir != "" && filepath.IsAbs(runtimeDir) {
		return filepath.Join(runtimeDir, "driveway-ui.sock")
	}
	return fallbackInstanceSocketPath()
}

func fallbackInstanceSocketPath() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("driveway-%d", os.Getuid()), "ui.sock")
}

func ensureSocketParentDir(socketPath string) error {
	dir := filepath.Dir(socketPath)
	if filepath.Clean(socketPath) == filepath.Clean(fallbackInstanceSocketPath()) {
		return config.EnsurePrivateDir(dir)
	}
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("desktopui: socket directory must be absolute: %q", dir)
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return mkErr
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("desktopui: socket directory %q must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("desktopui: socket directory %q is not a directory", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		if int(st.Uid) != os.Getuid() {
			return fmt.Errorf("desktopui: socket directory %q owned by uid %d, expected %d", dir, st.Uid, os.Getuid())
		}
	}
	return nil
}

// CloseRunningWindow signals an active native desktop UI window (if any) to close
// via the single-instance Unix socket. It reports whether a running window was reached.
func CloseRunningWindow() bool {
	return closeInstance(instanceSocketPath())
}

func closeInstance(socketPath string) bool {
	if err := ensureSocketParentDir(socketPath); err != nil {
		return false
	}
	conn, err := net.DialTimeout("unix", socketPath, instanceDialTimeout)
	if err != nil {
		return false
	}
	_ = conn.SetWriteDeadline(time.Now().Add(instanceDialTimeout))
	_, _ = conn.Write([]byte("quit\n"))
	_ = conn.Close()
	return true
}

// acquireSingleInstance checks whether another desktop UI window is already
// listening on socketPath. If so, it sends a "present" command and returns
// alreadyRunning=true. Otherwise it binds socketPath and invokes onPresent or
// onQuit whenever a subsequent caller signals it.
func acquireSingleInstance(socketPath string, onPresent, onQuit func()) (cleanup func(), alreadyRunning bool, err error) {
	if err := ensureSocketParentDir(socketPath); err != nil {
		return nil, false, err
	}

	conn, dialErr := net.DialTimeout("unix", socketPath, instanceDialTimeout)
	if dialErr == nil {
		_ = conn.SetWriteDeadline(time.Now().Add(instanceDialTimeout))
		_, _ = conn.Write([]byte("present\n"))
		_ = conn.Close()
		return nil, true, nil
	}

	// Remove stale socket if a previous process exited uncleanly.
	_ = os.Remove(socketPath)

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, false, err
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(socketPath)
		return nil, false, err
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = c.SetReadDeadline(time.Now().Add(instanceDialTimeout))
			line, readErr := bufio.NewReader(io.LimitReader(c, maxInstanceLineBytes)).ReadString('\n')
			_ = c.Close()
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				continue
			}
			switch strings.TrimSpace(line) {
			case "present":
				if onPresent != nil {
					onPresent()
				}
			case "quit":
				if onQuit != nil {
					onQuit()
				}
			}
		}
	}()

	cleanup = func() {
		_ = ln.Close()
		<-done
		_ = os.Remove(socketPath)
	}
	return cleanup, false, nil
}
