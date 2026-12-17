package netcheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
)

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

func TestIsTransientNetworkError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "context canceled", err: context.Canceled, want: false},
		{name: "plain error", err: errors.New("network failure on file"), want: false},
		{name: "path error", err: &os.PathError{Op: "open", Path: "/tmp/a", Err: os.ErrPermission}, want: false},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: true},
		{name: "dns error", err: &net.DNSError{Err: "no such host", Name: "www.googleapis.com"}, want: true},
		{name: "op error", err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, want: true},
		{name: "net timeout", err: timeoutNetErr{}, want: true},
		{name: "url error wrapping op error", err: &url.Error{Op: "Get", URL: "https://www.googleapis.com", Err: &net.OpError{Op: "dial", Err: syscall.ENETUNREACH}}, want: true},
		{name: "captive portal cross-host redirect", err: &url.Error{Op: "Head", URL: "https://www.googleapis.com", Err: errors.New(`untrusted cross-host redirect to "portal.wifi"`)}, want: true},
		{name: "unexpected eof", err: fmt.Errorf("wrapped: %w", io.ErrUnexpectedEOF), want: true},
		{name: "eof", err: io.EOF, want: true},
		{name: "errno econnreset", err: fmt.Errorf("socket: %w", syscall.ECONNRESET), want: true},
		{name: "errno ehostunreach", err: syscall.EHOSTUNREACH, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransientNetworkError(tc.err); got != tc.want {
				t.Fatalf("IsTransientNetworkError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestHasActiveNetworkInterface_LoopbackAllowed(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "::1"} {
		if !HasActiveNetworkInterface(host) {
			t.Fatalf("expected HasActiveNetworkInterface(%q) = true", host)
		}
	}
}
