//go:build linux

package ipc

import (
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
)

type peerCredListener struct {
	net.Listener
	expectedUID uint32
}

func wrapPeerCredListener(ln net.Listener) net.Listener {
	return newPeerCredListener(ln, uint32(os.Getuid()))
}

func newPeerCredListener(ln net.Listener, expectedUID uint32) net.Listener {
	return &peerCredListener{
		Listener:    ln,
		expectedUID: expectedUID,
	}
}

func (l *peerCredListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := verifyPeerCred(conn, l.expectedUID); err != nil {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}

func verifyPeerCred(conn net.Conn, expectedUID uint32) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("ipc: expected unix socket connection")
	}
	rawConn, err := uc.SyscallConn()
	if err != nil {
		return fmt.Errorf("ipc: acquire raw socket conn: %w", err)
	}

	var (
		cred    *syscall.Ucred
		credErr error
	)
	if err := rawConn.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return fmt.Errorf("ipc: inspect peer credentials: %w", err)
	}
	if credErr != nil {
		return fmt.Errorf("ipc: getsockopt SO_PEERCRED: %w", credErr)
	}
	if cred == nil || cred.Uid != expectedUID {
		return errors.New("ipc: unauthorized peer uid")
	}
	return nil
}

func checkSocketDirOwnerAndPerms(dir string, info os.FileInfo) error {
	if info.Mode()&os.ModeSticky != 0 {
		return fmt.Errorf("ipc: socket dir %s must not be a shared sticky directory", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("ipc: socket dir %s is owned by uid %d, want %d", dir, st.Uid, os.Getuid())
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("ipc: chmod socket dir %s: %w", dir, err)
		}
	}
	return nil
}
