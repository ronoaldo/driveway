//go:build linux

package ipc

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPeerCredListenerVerification(t *testing.T) {
	t.Run("accepts matching UID", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "ipc-pc-*")
		if err != nil {
			t.Fatalf("mkdirtemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sockPath := filepath.Join(dir, "ok.sock")
		rawLn, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		ln := newPeerCredListener(rawLn, uint32(os.Getuid()))
		defer ln.Close()

		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		defer srv.Close()

		c := NewClient(sockPath)
		defer c.Close()
		resp, err := c.httpClient.Get(ipcBaseURL + "/ping")
		if err != nil {
			t.Fatalf("GET over peercred listener failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
	})

	t.Run("rejects mismatched UID without terminating listener", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "ipc-pc-*")
		if err != nil {
			t.Fatalf("mkdirtemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sockPath := filepath.Join(dir, "reject.sock")
		rawLn, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		ln := newPeerCredListener(rawLn, uint32(os.Getuid())+1)
		defer ln.Close()

		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}),
		}
		serveErrCh := make(chan error, 1)
		go func() {
			serveErrCh <- srv.Serve(ln)
		}()
		defer srv.Close()

		c := NewClient(sockPath)
		defer c.Close()
		if resp, err := c.httpClient.Get(ipcBaseURL + "/ping"); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected connection to be closed for mismatched UID, got status %d", resp.StatusCode)
		}

		select {
		case err := <-serveErrCh:
			t.Fatalf("Serve exited unexpectedly after rejected peer: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	})
}
