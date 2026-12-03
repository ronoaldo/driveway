package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/ronoaldo/driveway/internal/assets"
	"github.com/ronoaldo/driveway/internal/ipc"
)

const (
	sessionCookieName = "driveway_session"
	sessionHeaderName = "X-Session-Token"
	tokenByteLength   = 32
	shutdownTimeout   = 5 * time.Second
)

//go:embed all:static
var staticFS embed.FS

// Options configures the local Web UI server.
type Options struct {
	ListenAddr   string // defaults to "127.0.0.1:0"
	SessionToken string // if empty, generates random 32-byte hex token
}

// Server serves the local-only authenticated Web UI and proxies IPC routes under /api/v1/.
type Server struct {
	ctrl       ipc.Controller
	hub        *ipc.Broadcaster
	ipcSrv     *ipc.Server
	listenAddr string
	token      string
	handler    http.Handler

	// OpenFolderFn opens the local sync directory in the desktop file manager.
	// Defaults to launching xdg-open; tests may override this before handling requests.
	OpenFolderFn func(dir string) error

	mu         sync.RWMutex
	baseURL    string
	authURL    string
	port       string
	listener   net.Listener
	httpServer *http.Server
	started    bool
	closed     bool
	closeCh    chan struct{}
	serveDone  chan struct{}
}

// NewServer creates a new Web UI Server backed by ctrl and hub with a random 32-byte hex session token.
func NewServer(ctrl ipc.Controller, hub *ipc.Broadcaster) (*Server, error) {
	return NewServerWithOptions(ctrl, hub, Options{})
}

// NewServerWithOptions creates a new Web UI Server configured with opts.
func NewServerWithOptions(ctrl ipc.Controller, hub *ipc.Broadcaster, opts Options) (*Server, error) {
	if ctrl == nil {
		return nil, errors.New("webui: nil controller")
	}
	if hub == nil {
		hub = ipc.NewBroadcaster()
	}

	listenAddr := strings.TrimSpace(opts.ListenAddr)
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}

	token := strings.TrimSpace(opts.SessionToken)
	if token == "" {
		var err error
		token, err = generateSessionToken()
		if err != nil {
			return nil, fmt.Errorf("webui: generate session token: %w", err)
		}
	}

	s := &Server{
		ctrl:         ctrl,
		hub:          hub,
		ipcSrv:       ipc.NewServer("", ctrl, hub),
		listenAddr:   listenAddr,
		token:        token,
		OpenFolderFn: defaultOpenFolder,
		closeCh:      make(chan struct{}),
	}
	s.handler = s.buildHandler()
	return s, nil
}

// Start binds the configured TCP address (defaulting to 127.0.0.1:0), begins serving HTTP
// requests in the background, and returns the authenticated entry URL.
// Canceling ctx triggers a graceful shutdown.
func (s *Server) Start(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", errors.New("webui: server is closed")
	}
	if s.started {
		s.mu.Unlock()
		return "", errors.New("webui: server already started")
	}

	listenAddr := s.listenAddr
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		s.mu.Unlock()
		return "", fmt.Errorf("webui: listen %s: %w", listenAddr, err)
	}

	addr := ln.Addr().String()
	host, port, splitErr := net.SplitHostPort(addr)
	advertiseHost := host
	if splitErr != nil || advertiseHost == "" || advertiseHost == "0.0.0.0" || advertiseHost == "::" {
		advertiseHost = "127.0.0.1"
	}
	baseURL := "http://" + net.JoinHostPort(advertiseHost, port)
	authURL := baseURL + "/auth?token=" + s.token

	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveDone := make(chan struct{})
	s.listener = ln
	s.httpServer = httpSrv
	s.baseURL = baseURL
	s.authURL = authURL
	s.port = port
	s.started = true
	s.serveDone = serveDone
	closeCh := s.closeCh
	s.mu.Unlock()

	go func() {
		defer close(serveDone)
		_ = httpSrv.Serve(ln)
	}()

	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-closeCh:
		case <-serveDone:
		}
	}()

	return authURL, nil
}

// AuthURL returns the full authenticated entry URL (http://127.0.0.1:<port>/auth?token=<token>),
// or an empty string before Start is called.
func (s *Server) AuthURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.authURL
}

// BaseURL returns the server base URL (http://127.0.0.1:<port>), or an empty string before Start is called.
func (s *Server) BaseURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.baseURL
}

// Token returns the server's hex-encoded session token.
func (s *Server) Token() string {
	return s.token
}

// Handler returns the root HTTP handler including authentication and origin-validation middleware.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Close gracefully shuts down the HTTP server and active SSE connections.
func (s *Server) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.closeCh)
	}
	httpSrv := s.httpServer
	ln := s.listener
	serveDone := s.serveDone
	s.mu.Unlock()

	// Close the embedded IPC server first so any active SSE /api/v1/events streams terminate promptly.
	ipcErr := s.ipcSrv.Close()

	var srvErr error
	if httpSrv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		srvErr = httpSrv.Shutdown(shutdownCtx)
		if srvErr != nil {
			_ = httpSrv.Close()
		}
	} else if ln != nil {
		srvErr = ln.Close()
	}

	if serveDone != nil {
		<-serveDone
	}

	if srvErr != nil {
		return srvErr
	}
	return ipcErr
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /auth", s.handleAuth)
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /driveway.svg", s.handleLogoSVG)
	mux.HandleFunc("GET /styles.css", s.handleStaticAsset("static/styles.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /js/{path...}", s.handleStaticJS)

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /api/local-dirs", s.handleBrowseLocalDirs)
	apiMux.HandleFunc("POST /api/local-dirs/open", s.handleOpenLocalDir)
	apiMux.Handle("/api/v1/", http.StripPrefix("/api", s.ipcSrv.Handler()))

	mux.Handle("/api/", s.requireAPIAuth(apiMux))

	return withSecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/js/") && (strings.Contains(r.URL.Path, "..") || strings.Contains(r.URL.RawPath, "..")) {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	provided := r.URL.Query().Get("token")
	if !s.validToken(provided) {
		renderUnauthorizedHTML(w, http.StatusForbidden)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    s.token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		renderUnauthorizedHTML(w, http.StatusUnauthorized)
		return
	}

	data, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		http.Error(w, "erro interno ao carregar interface", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleStaticAsset(assetPath, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := staticFS.ReadFile(assetPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

func (s *Server) handleStaticJS(w http.ResponseWriter, r *http.Request) {
	subPath := r.PathValue("path")
	if subPath == "" || strings.Contains(subPath, "..") || strings.Contains(subPath, "\\") || strings.Contains(r.URL.Path, "..") {
		http.NotFound(w, r)
		return
	}

	cleaned := path.Clean("static/js/" + subPath)
	if !strings.HasPrefix(cleaned, "static/js/") {
		http.NotFound(w, r)
		return
	}

	data, err := staticFS.ReadFile(cleaned)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) requireAPIAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthenticated(r) {
			writeJSON(w, http.StatusUnauthorized, ipc.ErrorResponse{
				Error: "sessão inválida ou expirada",
			})
			return
		}

		if isMutatingMethod(r.Method) && !s.isAllowedOrigin(r) {
			writeJSON(w, http.StatusForbidden, ipc.ErrorResponse{
				Error: "origem não permitida",
			})
			return
		}

		if r.URL.Path != "/api/v1/events" {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleBrowseLocalDirs(w http.ResponseWriter, r *http.Request) {
	resp, err := BrowseLocalDirs(r.URL.Query().Get("path"))
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			status = http.StatusNotFound
		} else if errors.Is(err, os.ErrPermission) {
			status = http.StatusForbidden
		}
		writeJSON(w, status, ipc.ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleOpenLocalDir(w http.ResponseWriter, r *http.Request) {
	localRoot := strings.TrimSpace(s.ctrl.GetConfig(r.Context()).LocalRoot)
	if localRoot == "" {
		localRoot = strings.TrimSpace(s.ctrl.Status(r.Context()).LocalRoot)
	}
	if localRoot == "" {
		writeJSON(w, http.StatusBadRequest, ipc.ErrorResponse{
			Error: "pasta local não configurada",
		})
		return
	}

	resolved, err := resolveLocalPath(localRoot)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ipc.ErrorResponse{Error: err.Error()})
		return
	}

	openFn := s.OpenFolderFn
	if openFn == nil {
		openFn = defaultOpenFolder
	}
	if err := openFn(resolved); err != nil {
		writeJSON(w, http.StatusInternalServerError, ipc.ErrorResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, ipc.OKResponse{OK: true})
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if c, err := r.Cookie(sessionCookieName); err == nil && s.validToken(c.Value) {
		return true
	}
	if hdr := r.Header.Get(sessionHeaderName); hdr != "" && s.validToken(hdr) {
		return true
	}
	return false
}

func (s *Server) validToken(candidate string) bool {
	if len(candidate) != len(s.token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.token)) == 1
}

func (s *Server) isAllowedOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}

	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if parsed.Scheme != "http" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}

	host := parsed.Hostname()
	if host != "127.0.0.1" && host != "localhost" {
		return false
	}

	s.mu.RLock()
	expectedPort := s.port
	s.mu.RUnlock()

	if expectedPort == "" {
		if _, reqPort, splitErr := net.SplitHostPort(r.Host); splitErr == nil {
			expectedPort = reqPort
		}
	}

	return parsed.Port() == expectedPort
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		return true
	default:
		return false
	}
}

func generateSessionToken() (string, error) {
	buf := make([]byte, tokenByteLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func defaultOpenFolder(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("pasta local inacessível (%s): %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("caminho local não é uma pasta: %s", dir)
	}
	cmd := exec.Command("xdg-open", dir)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("falha ao executar xdg-open: %w", err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleLogoSVG(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(assets.DrivewayLogoBytes)
}

func renderUnauthorizedHTML(w http.ResponseWriter, statusCode int) {
	const page = `<!DOCTYPE html>
<html lang="pt-BR">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Sessão inválida — driveway</title>
  <link rel="icon" type="image/svg+xml" href="/driveway.svg">
  <link rel="stylesheet" href="/styles.css">
</head>
<body class="unauth-body">
  <main class="unauth-card" role="main">
    <h1>Sessão inválida ou expirada</h1>
    <p>Por segurança, o painel local do driveway requer um token de sessão ativo.</p>
    <p>Abra o painel novamente pelo <strong>ícone na bandeja do sistema</strong> ou execute <code>driveway ui</code> no terminal.</p>
  </main>
</body>
</html>
`
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(statusCode)
	_, _ = w.Write([]byte(page))
}
