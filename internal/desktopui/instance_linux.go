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
	if err := config.EnsurePrivateDir(dir); err != nil {
		return fmt.Errorf("desktopui: socket directory error: %w", err)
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
			if uc, ok := c.(*net.UnixConn); ok {
				var cred *syscall.Ucred
				var credErr error
				if raw, err := uc.SyscallConn(); err == nil {
					_ = raw.Control(func(fd uintptr) {
						cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
					})
				}
				if credErr != nil || cred == nil || int(cred.Uid) != os.Getuid() {
					_ = c.Close()
					continue
				}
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
