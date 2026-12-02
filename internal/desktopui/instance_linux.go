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

// acquireSingleInstance checks whether another desktop UI window is already
// listening on socketPath. If so, it sends a "present" command and returns
// alreadyRunning=true. Otherwise it binds socketPath and invokes onPresent
// whenever a subsequent instance signals it.
func acquireSingleInstance(socketPath string, onPresent func()) (cleanup func(), alreadyRunning bool, err error) {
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
			if strings.TrimSpace(line) == "" || strings.TrimSpace(line) == "present" {
				if onPresent != nil {
					onPresent()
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
