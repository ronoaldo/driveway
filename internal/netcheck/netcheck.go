// Package netcheck provides helpers for classifying transient network errors
// and checking local network interface availability using only the Go standard library.
package netcheck

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"

	"github.com/ronoaldo/driveway/internal/model"
)

// IsTransientNetworkError reports whether err represents a transient transport,
// DNS, socket, or connection failure (as opposed to an application, auth, HTTP 4xx/5xx,
// or local filesystem error).
func IsTransientNetworkError(err error) bool {
	if err == nil {
		return false
	}
	// Context cancellation/deadline explicitly initiated by caller is not classified
	// unless wrapped inside a transport operation below; still, context.Canceled is never transient offline.
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		if IsTransientNetworkError(urlErr.Err) {
			return true
		}
		// Cross-host / untrusted redirects (e.g. captive portals) indicate connectivity
		// to the real provider is not established yet.
		msg := strings.ToLower(urlErr.Err.Error())
		if strings.Contains(msg, "cross-host redirect") || strings.Contains(msg, "protocol downgrade") {
			return true
		}
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}

	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ECONNREFUSED,
			syscall.ECONNRESET,
			syscall.ECONNABORTED,
			syscall.ENETUNREACH,
			syscall.ENETDOWN,
			syscall.ENETRESET,
			syscall.EHOSTUNREACH,
			syscall.EHOSTDOWN,
			syscall.ETIMEDOUT,
			syscall.EPIPE:
			return true
		}
	}

	return false
}

// HasActiveNetworkInterface reports whether the host has at least one non-loopback
// network interface that is UP and has a usable unicast IP address.
// When targetHost is a loopback address, it returns true so local test servers
// and emulators work regardless of external network interfaces.
func HasActiveNetworkInterface(targetHost string) bool {
	if targetHost != "" && model.IsLoopbackHost(targetHost) {
		return true
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		// Fail open on interface enumeration errors so the HTTP probe decides.
		return true
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, addrErr := iface.Addrs()
		if addrErr != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				continue
			}
			return true
		}
	}
	return false
}
