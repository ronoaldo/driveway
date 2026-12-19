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
	"strings"
	"sync"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

const (
	maxRequestBodyBytes = 4 << 20 // 4 MiB
	maxActivityLimit    = 1000
	maxActivityOffset   = 100000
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
	starting   bool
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

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	if s.started || s.starting {
		s.mu.Unlock()
		return errors.New("ipc: server already started")
	}
	s.starting = true
	s.mu.Unlock()

	clearStarting := func() {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
	}

	if err := prepareSocketPath(s.sockPath); err != nil {
		clearStarting()
		return err
	}

	rawLn, err := net.Listen("unix", s.sockPath)
	if err != nil {
		clearStarting()
		return fmt.Errorf("ipc: listen unix %s: %w", s.sockPath, err)
	}
	if err := os.Chmod(s.sockPath, 0o600); err != nil {
		_ = rawLn.Close()
		_ = os.Remove(s.sockPath)
		clearStarting()
		return fmt.Errorf("ipc: chmod socket %s: %w", s.sockPath, err)
	}
	ln := wrapPeerCredListener(rawLn)

	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	s.mu.Lock()
	s.starting = false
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
	dir := filepath.Dir(sockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("ipc: create socket dir %s: %w", dir, err)
	}
	if err := validateSocketDir(dir); err != nil {
		return err
	}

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

	return nil
}

func validateSocketDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("ipc: stat socket dir %s: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("ipc: socket dir %s must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("ipc: socket dir %s is not a directory", dir)
	}
	return checkSocketDirOwnerAndPerms(dir, info)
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
	mux.HandleFunc("GET /v1/accounts", s.handleListAccounts)
	mux.HandleFunc("POST /v1/accounts/auth/start", s.handleStartAuth)
	mux.HandleFunc("DELETE /v1/accounts/{id}", s.handleRemoveAccount)
	mux.HandleFunc("POST /v1/accounts/{id}/sync", s.handleSyncAccount)
	mux.HandleFunc("POST /v1/accounts/{id}/pause", s.handlePauseAccount)
	mux.HandleFunc("POST /v1/accounts/{id}/resume", s.handleResumeAccount)
	mux.HandleFunc("POST /v1/accounts/{id}/reconnect", s.handleReconnectAccount)
	mux.HandleFunc("PUT /v1/accounts/{id}/sync-settings", s.handleUpdateAccountSyncSettings)
	mux.HandleFunc("GET /v1/folders/remote", s.handleListRemoteFolders)
	mux.HandleFunc("GET /v1/folders/selected", s.handleGetSelectedFolders)
	mux.HandleFunc("PUT /v1/folders/selected", s.handleSetSelectedFolders)
	mux.HandleFunc("POST /v1/folder-conflicts/{id}/resolve", s.handleResolveFolderConflict)
	mux.HandleFunc("POST /v1/accounts/{accountId}/folder-conflicts/{id}/resolve", s.handleResolveFolderConflict)
	mux.HandleFunc("POST /v1/import", s.handleImport)
	mux.HandleFunc("GET /v1/activity", s.handleListActivity)
	mux.HandleFunc("POST /v1/autostart", s.handleSetAutostart)
	mux.HandleFunc("POST /v1/restart", s.handleRestart)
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
	if err := decodeJSON(w, r, &cfg); err != nil {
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
	if isFullSyncQuery(r) {
		if fc, ok := s.ctrl.(FullSyncController); ok {
			account := strings.TrimSpace(r.URL.Query().Get("account"))
			if err := fc.FullSyncAccount(r.Context(), account); err != nil {
				writeControllerError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
	}
	s.handleAccountOrGlobalAction(w, r, s.ctrl.SyncNow, AccountController.SyncAccount)
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	s.handleAccountOrGlobalAction(w, r, s.ctrl.Pause, AccountController.PauseAccount)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	s.handleAccountOrGlobalAction(w, r, s.ctrl.Resume, AccountController.ResumeAccount)
}

func (s *Server) handleAccountOrGlobalAction(
	w http.ResponseWriter,
	r *http.Request,
	globalFn func(context.Context) error,
	acctFn func(AccountController, context.Context, string) error,
) {
	if account := r.URL.Query().Get("account"); account != "" {
		s.withAccountController(w, func(ac AccountController) error {
			return acctFn(ac, r.Context(), account)
		})
		return
	}
	if err := globalFn(r.Context()); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) withAccountController(w http.ResponseWriter, fn func(AccountController) error) {
	ac, ok := s.ctrl.(AccountController)
	if !ok {
		writeError(w, http.StatusNotImplemented, errors.New("multi-account not supported"))
		return
	}
	if err := fn(ac); err != nil {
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

func (s *Server) handleReconnectAccount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, errors.New("account id is required"))
		return
	}
	var (
		authURL string
		err     error
	)
	if rc, ok := s.ctrl.(ReconnectController); ok {
		authURL, err = rc.ReconnectAccount(r.Context(), id)
	} else {
		authURL, err = s.ctrl.StartAuth(r.Context())
	}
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

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	if ac, ok := s.ctrl.(AccountController); ok {
		accounts := ac.ListAccounts(r.Context())
		if accounts == nil {
			accounts = []model.AccountStatus{}
		}
		writeJSON(w, http.StatusOK, accounts)
		return
	}
	snap := s.ctrl.Status(r.Context())
	if len(snap.Accounts) > 0 {
		writeJSON(w, http.StatusOK, snap.Accounts)
		return
	}
	writeJSON(w, http.StatusOK, []model.AccountStatus{})
}

func (s *Server) handleRemoveAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.withAccountController(w, func(ac AccountController) error {
		return ac.RemoveAccount(r.Context(), id)
	})
}

func (s *Server) handleSyncAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if isFullSyncQuery(r) {
		if fc, ok := s.ctrl.(FullSyncController); ok {
			if err := fc.FullSyncAccount(r.Context(), id); err != nil {
				writeControllerError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
	}
	s.withAccountController(w, func(ac AccountController) error {
		return ac.SyncAccount(r.Context(), id)
	})
}

func isFullSyncQuery(r *http.Request) bool {
	v := strings.TrimSpace(r.URL.Query().Get("full"))
	return v == "true" || v == "1"
}

func (s *Server) handlePauseAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.withAccountController(w, func(ac AccountController) error {
		return ac.PauseAccount(r.Context(), id)
	})
}

func (s *Server) handleResumeAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.withAccountController(w, func(ac AccountController) error {
		return ac.ResumeAccount(r.Context(), id)
	})
}

func (s *Server) handleUpdateAccountSyncSettings(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.ctrl.(AccountController)
	if !ok {
		writeError(w, http.StatusNotImplemented, errors.New("multi-account not supported"))
		return
	}
	id := r.PathValue("id")
	var req AccountSyncSettingsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	updated, err := ac.UpdateAccountSyncSettings(r.Context(), id, req.SyncAllMyDrive, req.SyncRootFiles)
	if err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleListRemoteFolders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	account := q.Get("account")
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
	var (
		folders []model.RemoteFolderInfo
		err     error
	)
	if account != "" {
		ac, ok := s.ctrl.(AccountController)
		if !ok {
			writeError(w, http.StatusNotImplemented, errors.New("multi-account not supported"))
			return
		}
		folders, err = ac.ListAccountRemoteFolders(r.Context(), account, parentID, shared)
	} else {
		folders, err = s.ctrl.ListRemoteFolders(r.Context(), parentID, shared)
	}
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
	account := r.URL.Query().Get("account")
	var (
		folders []model.SelectedFolder
		err     error
	)
	if account != "" {
		ac, ok := s.ctrl.(AccountController)
		if !ok {
			writeError(w, http.StatusNotImplemented, errors.New("multi-account not supported"))
			return
		}
		folders, err = ac.GetAccountSelectedFolders(r.Context(), account)
	} else {
		folders, err = s.ctrl.GetSelectedFolders(r.Context())
	}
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
	account := r.URL.Query().Get("account")
	var req SetSelectedFoldersRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var err error
	if account != "" {
		ac, ok := s.ctrl.(AccountController)
		if !ok {
			writeError(w, http.StatusNotImplemented, errors.New("multi-account not supported"))
			return
		}
		err = ac.SetAccountSelectedFolders(r.Context(), account, req.Folders, req.TrashUnselected)
	} else {
		err = s.ctrl.SetSelectedFolders(r.Context(), req.Folders, req.TrashUnselected)
	}
	if err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	ic, ok := s.ctrl.(ImportController)
	if !ok {
		writeError(w, http.StatusNotImplemented, errors.New("ipc: import unsupported"))
		return
	}
	account := r.URL.Query().Get("account")
	var req model.ImportRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	report, err := ic.ImportAccountLocal(r.Context(), account, req)
	if err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleListActivity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	account := q.Get("account")
	action := q.Get("action")
	query := q.Get("q")
	date := q.Get("date")

	limit := 0
	if limitParam := q.Get("limit"); limitParam != "" {
		parsed, err := strconv.Atoi(limitParam)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid limit parameter %q: %w", limitParam, err))
			return
		}
		if parsed < 0 {
			writeError(w, http.StatusBadRequest, errors.New("limit must not be negative"))
			return
		}
		if parsed > maxActivityLimit {
			parsed = maxActivityLimit
		}
		limit = parsed
	}

	offset := 0
	if offsetParam := q.Get("offset"); offsetParam != "" {
		parsed, err := strconv.Atoi(offsetParam)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid offset parameter %q: %w", offsetParam, err))
			return
		}
		if parsed < 0 {
			writeError(w, http.StatusBadRequest, errors.New("offset must not be negative"))
			return
		}
		if parsed > maxActivityOffset {
			parsed = maxActivityOffset
		}
		offset = parsed
	}

	var (
		resp ActivityListResponse
		err  error
	)
	if date != "" {
		dc, ok := s.ctrl.(DateActivityController)
		if !ok {
			writeError(w, http.StatusNotImplemented, errors.New("date filter not supported"))
			return
		}
		resp, err = dc.ListAccountActivityByDate(r.Context(), account, action, query, date, limit, offset)
	} else if account != "" {
		ac, ok := s.ctrl.(AccountController)
		if !ok {
			writeError(w, http.StatusNotImplemented, errors.New("multi-account not supported"))
			return
		}
		resp, err = ac.ListAccountActivity(r.Context(), account, action, query, limit, offset)
	} else {
		resp, err = s.ctrl.ListActivity(r.Context(), action, query, limit, offset)
	}
	if err != nil {
		writeControllerError(w, err)
		return
	}
	if resp.Entries == nil {
		resp.Entries = []model.ActivityEntry{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSetAutostart(w http.ResponseWriter, r *http.Request) {
	var req AutostartRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.ctrl.SetAutostart(r.Context(), req.Enabled); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	rc, ok := s.ctrl.(RestartController)
	if !ok {
		writeError(w, http.StatusNotImplemented, errors.New("ipc: restart unsupported"))
		return
	}
	if err := rc.Restart(r.Context()); err != nil {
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

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("invalid JSON body: unexpected trailing data")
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

func (s *Server) handleResolveFolderConflict(w http.ResponseWriter, r *http.Request) {
	fc, ok := s.ctrl.(FolderConflictController)
	if !ok {
		writeError(w, http.StatusNotImplemented, errors.New("resolução de conflitos de pasta não suportada"))
		return
	}
	conflictID := strings.TrimSpace(r.PathValue("id"))
	if conflictID == "" {
		writeError(w, http.StatusBadRequest, errors.New("identificador do conflito ausente"))
		return
	}
	accountID := strings.TrimSpace(r.PathValue("accountId"))
	if accountID == "" {
		accountID = strings.TrimSpace(r.URL.Query().Get("account"))
	}
	var req ResolveFolderConflictRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := fc.ResolveAccountFolderConflict(r.Context(), accountID, conflictID, req.Action, req.NewName); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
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
