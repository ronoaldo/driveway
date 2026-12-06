//go:build linux

package desktopui

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const instanceDialTimeout = 300 * time.Millisecond

func instanceSocketPath() string {
	if runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
		return filepath.Join(runtimeDir, "driveway-ui.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("driveway-ui-%d.sock", os.Getuid()))
}

// CloseRunningWindow signals an active native desktop UI window (if any) to close
// via the single-instance Unix socket. It reports whether a running window was reached.
func CloseRunningWindow() bool {
	return closeInstance(instanceSocketPath())
}

func closeInstance(socketPath string) bool {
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
	conn, dialErr := net.DialTimeout("unix", socketPath, instanceDialTimeout)
	if dialErr == nil {
		_ = conn.SetWriteDeadline(time.Now().Add(instanceDialTimeout))
		_, _ = conn.Write([]byte("present\n"))
		_ = conn.Close()
		return nil, true, nil
	}

	// Remove stale socket if a previous process exited uncleanly.
	_ = os.Remove(socketPath)
	if mkErr := os.MkdirAll(filepath.Dir(socketPath), 0o700); mkErr != nil {
		return nil, false, mkErr
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, false, err
	}
	_ = os.Chmod(socketPath, 0o600)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = c.SetReadDeadline(time.Now().Add(instanceDialTimeout))
			line, _ := bufio.NewReader(c).ReadString('\n')
			_ = c.Close()
			cmd := strings.TrimSpace(line)
			switch cmd {
			case "", "present":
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
