package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

const (
	maxRequestBodyBytes = 4 << 20 // 4 MiB
	socketDialTimeout   = 500 * time.Millisecond
	shutdownTimeout     = 5 * time.Second
)

// Server exposes a Controller over a Unix domain socket using HTTP and Server-Sent Events.
type Server struct {
	sockPath string
	ctrl     Controller
	hub      *Broadcaster
	handler  http.Handler

	mu         sync.Mutex
	httpServer *http.Server
	listener   net.Listener
	started    bool
	closed     bool
	shutdownCh chan struct{}
	readyCh    chan struct{}
	readyOnce  sync.Once
}

// NewServer constructs a new IPC Server bound to sockPath and backed by ctrl and hub.
// If hub is nil, an internal Broadcaster is created.
func NewServer(sockPath string, ctrl Controller, hub *Broadcaster) *Server {
	if hub == nil {
		hub = NewBroadcaster()
	}
	s := &Server{
		sockPath:   sockPath,
		ctrl:       ctrl,
		hub:        hub,
		shutdownCh: make(chan struct{}),
		readyCh:    make(chan struct{}),
	}
	s.handler = s.buildMux()
	return s
}

// Handler returns the HTTP handler serving all /v1 IPC routes.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Ready returns a channel that is closed once the Unix socket listener is active and accepting connections.
func (s *Server) Ready() <-chan struct{} {
	return s.readyCh
}

// Start binds the Unix domain socket at sockPath, sets permissions to 0600, and serves HTTP requests
// until ctx is canceled or Close is called. If another live daemon is already listening on sockPath,
// Start returns an error wrapping ErrAlreadyRunning.
func (s *Server) Start(ctx context.Context) error {
	if s.sockPath == "" {
		return errors.New("ipc: empty socket path")
	}
	if s.ctrl == nil {
		return errors.New("ipc: nil controller")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := prepareSocketPath(s.sockPath); err != nil {
		return err
	}

	ln, err := net.Listen("unix", s.sockPath)
	if err != nil {
		return fmt.Errorf("ipc: listen unix %s: %w", s.sockPath, err)
	}
	if err := os.Chmod(s.sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.sockPath)
		return fmt.Errorf("ipc: chmod socket %s: %w", s.sockPath, err)
	}

	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		_ = os.Remove(s.sockPath)
		return nil
	}
	s.listener = ln
	s.httpServer = httpSrv
	s.started = true
	s.mu.Unlock()

	s.readyOnce.Do(func() { close(s.readyCh) })

	serveDone := make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-serveDone:
		}
	}()

	err = httpSrv.Serve(ln)
	close(serveDone)
	<-shutdownDone

	_ = os.Remove(s.sockPath)

	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close gracefully shuts down the server, closes active SSE streams, and removes the socket file.
func (s *Server) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.shutdownCh)
	}
	srv := s.httpServer
	ln := s.listener
	started := s.started
	s.mu.Unlock()

	var err error
	if srv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		err = srv.Shutdown(shutdownCtx)
		if err != nil {
			_ = srv.Close()
		}
	} else if ln != nil {
		err = ln.Close()
	}

	if started && s.sockPath != "" {
		if rmErr := os.Remove(s.sockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && err == nil {
			err = rmErr
		}
	}
	return err
}

func prepareSocketPath(sockPath string) error {
	if _, err := os.Lstat(sockPath); err == nil {
		conn, dialErr := net.DialTimeout("unix", sockPath, socketDialTimeout)
		if dialErr == nil {
			_ = conn.Close()
			return fmt.Errorf("%w: %s", ErrAlreadyRunning, sockPath)
		}
		if rmErr := os.Remove(sockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("ipc: remove stale socket %s: %w", sockPath, rmErr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("ipc: stat socket %s: %w", sockPath, err)
	}

	dir := filepath.Dir(sockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("ipc: create socket dir %s: %w", dir, err)
	}
	return nil
}

func (s *Server) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", s.handleStatus)
	mux.HandleFunc("GET /v1/events", s.handleEvents)
	mux.HandleFunc("GET /v1/config", s.handleGetConfig)
	mux.HandleFunc("PUT /v1/config", s.handleUpdateConfig)
	mux.HandleFunc("POST /v1/sync/now", s.handleSyncNow)
	mux.HandleFunc("POST /v1/sync/pause", s.handlePause)
	mux.HandleFunc("POST /v1/sync/resume", s.handleResume)
	mux.HandleFunc("POST /v1/auth/credentials", s.handleSaveCredentials)
	mux.HandleFunc("POST /v1/auth/start", s.handleStartAuth)
	mux.HandleFunc("POST /v1/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /v1/folders/remote", s.handleListRemoteFolders)
	mux.HandleFunc("GET /v1/folders/selected", s.handleGetSelectedFolders)
	mux.HandleFunc("PUT /v1/folders/selected", s.handleSetSelectedFolders)
	mux.HandleFunc("POST /v1/autostart", s.handleSetAutostart)
	mux.HandleFunc("POST /v1/shutdown", s.handleShutdown)
	return mux
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	status := s.ctrl.Status(r.Context())
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}

	ch, cancel := s.hub.Subscribe()
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	status := s.ctrl.Status(r.Context())
	initial := Event{
		Type:   EventTypeStatus,
		Status: &status,
	}
	if err := writeSSEEvent(w, flusher, initial); err != nil {
		return
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if err := writeSSEEvent(w, flusher, ev); err != nil {
				return
			}
		}
	}
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.ctrl.GetConfig(r.Context())
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var cfg model.Config
	if err := decodeJSON(r, &cfg); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	updated, err := s.ctrl.UpdateConfig(r.Context(), cfg)
	if err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleSyncNow(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.SyncNow(r.Context()); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.Pause(r.Context()); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.Resume(r.Context()); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) handleSaveCredentials(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("read credentials body: %w", err))
		return
	}
	if len(raw) > maxRequestBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, errors.New("credentials payload too large"))
		return
	}
	if err := s.ctrl.SaveCredentials(r.Context(), raw); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) handleStartAuth(w http.ResponseWriter, r *http.Request) {
	authURL, err := s.ctrl.StartAuth(r.Context())
	if err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, AuthStartResponse{AuthURL: authURL})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.Logout(r.Context()); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) handleListRemoteFolders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	parentID := q.Get("parent_id")
	shared := false
	if sharedParam := q.Get("shared"); sharedParam != "" {
		parsed, err := strconv.ParseBool(sharedParam)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid shared parameter %q: %w", sharedParam, err))
			return
		}
		shared = parsed
	}
	folders, err := s.ctrl.ListRemoteFolders(r.Context(), parentID, shared)
	if err != nil {
		writeControllerError(w, err)
		return
	}
	if folders == nil {
		folders = []model.RemoteFolderInfo{}
	}
	writeJSON(w, http.StatusOK, folders)
}

func (s *Server) handleGetSelectedFolders(w http.ResponseWriter, r *http.Request) {
	folders, err := s.ctrl.GetSelectedFolders(r.Context())
	if err != nil {
		writeControllerError(w, err)
		return
	}
	if folders == nil {
		folders = []model.SelectedFolder{}
	}
	writeJSON(w, http.StatusOK, folders)
}

func (s *Server) handleSetSelectedFolders(w http.ResponseWriter, r *http.Request) {
	var req SetSelectedFoldersRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.ctrl.SetSelectedFolders(r.Context(), req.Folders, req.TrashUnselected); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) handleSetAutostart(w http.ResponseWriter, r *http.Request) {
	var req AutostartRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.ctrl.SetAutostart(r.Context(), req.Enabled); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.Shutdown(r.Context()); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBodyBytes))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	msg := http.StatusText(code)
	if err != nil {
		msg = err.Error()
	}
	writeJSON(w, code, ErrorResponse{Error: msg})
}

func writeControllerError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 600 {
		writeError(w, apiErr.StatusCode, apiErr)
		return
	}
	writeError(w, http.StatusInternalServerError, err)
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, ev Event) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}
