//go:build !linux

package ipc

import (
	"net"
	"os"
)

func wrapPeerCredListener(ln net.Listener) net.Listener {
	return ln
}

func checkSocketDirOwnerAndPerms(_ string, _ os.FileInfo) error {
	return nil
}
