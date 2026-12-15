package model

import (
	"net"
	"strings"
)

// IsLoopbackHost returns true if the host is localhost or a loopback IP.
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
