package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/ipc"
	"github.com/ronoaldo/driveway/internal/model"
)

type fakeController struct {
	mu               sync.Mutex
	status           model.StatusSnapshot
	cfg              model.Config
	remoteFolders    []model.RemoteFolderInfo
	selectedFolders  []model.SelectedFolder
	syncNowCalls     int
	pauseCalls       int
	resumeCalls      int
	logoutCalls      int
	shutdownCalls    int
	savedCreds       []byte
	authURL          string
	lastParentID     string
	lastShared       bool
	lastTrashUncheck bool
	autostartEnabled bool
}

func newFakeController(localRoot string) *fakeController {
	return &fakeController{
		status: model.StatusSnapshot{
			State:        model.StateIdle,
			AccountEmail: "usuario@example.com",
			LocalRoot:    localRoot,
			AutostartOn:  true,
			RecentActivity: []model.ActivityEntry{
				{
					ID:        1,
					Timestamp: time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC),
					Action:    "download",
					Path:      "Documentos/relatorio.odt",
					Detail:    "Baixado com sucesso",
				},
			},
		},
		cfg: model.Config{
			LocalRoot:           localRoot,
			CredentialsPath:     "/home/user/.config/driveway/credentials.json",
			PollIntervalSec:     60,
			FullScanIntervalMin: 30,
			WorkspaceMode:       model.WorkspaceBidirectional,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
			IgnorePatterns:      []string{"*.tmp"},
			DesktopNotify:       true,
		},
		remoteFolders: []model.RemoteFolderInfo{
			{DriveID: "f-work", Name: "Trabalho", ParentID: "root", HasKids: true},
			{DriveID: "f-shared", Name: "Projeto Equipe", IsShared: true, ShortcutID: "sc-1"},
		},
		selectedFolders: []model.SelectedFolder{
			{DriveID: "f-work", Name: "Trabalho", ParentID: "root", LocalSubdir: "Trabalho"},
		},
		authURL: "https://accounts.google.com/o/oauth2/v2/auth?state=test",
	}
}

func (f *fakeController) Status(_ context.Context) model.StatusSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeController) GetConfig(_ context.Context) model.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfg
}

func (f *fakeController) UpdateConfig(_ context.Context, cfg model.Config) (model.Config, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg = cfg
	f.status.LocalRoot = cfg.LocalRoot
	return f.cfg, nil
}

func (f *fakeController) SyncNow(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncNowCalls++
	return nil
}

func (f *fakeController) Pause(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pauseCalls++
	f.status.State = model.StatePaused
	return nil
}

func (f *fakeController) Resume(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumeCalls++
	f.status.State = model.StateIdle
	return nil
}

func (f *fakeController) SaveCredentials(_ context.Context, raw []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.savedCreds = append([]byte(nil), raw...)
	return nil
}

func (f *fakeController) StartAuth(_ context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.authURL, nil
}

func (f *fakeController) Logout(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logoutCalls++
	f.status.State = model.StateUnauth
	f.status.AccountEmail = ""
	return nil
}

func (f *fakeController) ListRemoteFolders(_ context.Context, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastParentID = parentID
	f.lastShared = shared
	out := make([]model.RemoteFolderInfo, 0, len(f.remoteFolders))
	for _, item := range f.remoteFolders {
		if item.IsShared == shared {
			out = append(out, item)
		}
	}
	return out, nil
}

func (f *fakeController) GetSelectedFolders(_ context.Context) ([]model.SelectedFolder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.SelectedFolder(nil), f.selectedFolders...), nil
}

func (f *fakeController) SetSelectedFolders(_ context.Context, folders []model.SelectedFolder, trashUnselected bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.selectedFolders = append([]model.SelectedFolder(nil), folders...)
	f.lastTrashUncheck = trashUnselected
	return nil
}

func (f *fakeController) SetAutostart(_ context.Context, enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.autostartEnabled = enabled
	f.status.AutostartOn = enabled
	return nil
}

func (f *fakeController) Shutdown(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shutdownCalls++
	return nil
}

func startTestServer(t *testing.T, ctrl *fakeController, hub *ipc.Broadcaster) (*Server, string) {
	t.Helper()
	srv, err := NewServer(ctrl, hub)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	authURL, err := srv.Start(ctx)
	if err != nil {
		cancel()
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
	})
	return srv, authURL
}

func TestNewServerValidation(t *testing.T) {
	if _, err := NewServer(nil, nil); err == nil {
		t.Fatal("expected error for nil controller")
	}

	srv, err := NewServer(newFakeController(t.TempDir()), nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if len(srv.Token()) != 64 {
		t.Fatalf("expected 64-char hex token, got %d chars (%q)", len(srv.Token()), srv.Token())
	}
	if srv.BaseURL() != "" || srv.AuthURL() != "" {
		t.Fatalf("expected empty URLs before Start, got base=%q auth=%q", srv.BaseURL(), srv.AuthURL())
	}
}

func TestAuthFlowAndCookieAttributes(t *testing.T) {
	ctrl := newFakeController(t.TempDir())
	srv, authURL := startTestServer(t, ctrl, nil)

	if !strings.HasPrefix(srv.BaseURL(), "http://127.0.0.1:") {
		t.Fatalf("expected loopback BaseURL, got %q", srv.BaseURL())
	}
	if authURL != srv.AuthURL() || !strings.Contains(authURL, "/auth?token="+srv.Token()) {
		t.Fatalf("unexpected AuthURL: %q", authURL)
	}

	// Unauthenticated / returns 401 with clean PT-BR HTML and zero inline styles.
	resp, err := http.Get(srv.BaseURL() + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /, got %d", resp.StatusCode)
	}
	htmlBody := string(body)
	if !strings.Contains(htmlBody, "Sessão inválida") || !strings.Contains(htmlBody, "bandeja") || !strings.Contains(htmlBody, "driveway") {
		t.Fatalf("expected PT-BR unauthorized message with driveway branding, got: %s", htmlBody)
	}
	if strings.Contains(strings.ToLower(htmlBody), "style=") {
		t.Fatalf("unauthorized page must not contain inline style= attributes")
	}

	// Unauthenticated /api/v1/status returns 401.
	resp, err = http.Get(srv.BaseURL() + "/api/v1/status")
	if err != nil {
		t.Fatalf("GET /api/v1/status failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated API, got %d", resp.StatusCode)
	}

	// Wrong token on /auth returns 403 and no cookie.
	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err = noRedirectClient.Get(srv.BaseURL() + "/auth?token=wrong-token")
	if err != nil {
		t.Fatalf("GET /auth?token=wrong failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for invalid token, got %d", resp.StatusCode)
	}
	if len(resp.Cookies()) != 0 {
		t.Fatalf("expected no session cookie on invalid token, got %v", resp.Cookies())
	}

	// Valid /auth?token=... sets HttpOnly SameSite=Strict cookie and redirects 303 to /.
	resp, err = noRedirectClient.Get(authURL)
	if err != nil {
		t.Fatalf("GET valid authURL failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 See Other, got %d", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Fatalf("expected Location=/, got %q", loc)
	}

	if sessionCookieName != "driveway_session" {
		t.Fatalf("expected sessionCookieName to be driveway_session, got %q", sessionCookieName)
	}

	var sessionCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "driveway_session" {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil {
		t.Fatalf("expected %s cookie to be set", sessionCookieName)
	}
	if !sessionCookie.HttpOnly {
		t.Fatalf("expected HttpOnly cookie")
	}
	if sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected SameSite=Strict, got %v", sessionCookie.SameSite)
	}
	if sessionCookie.Path != "/" {
		t.Fatalf("expected Path=/, got %q", sessionCookie.Path)
	}
	if sessionCookie.Value != srv.Token() {
		t.Fatalf("cookie value mismatch")
	}

	// Following the redirect with a cookie jar serves authenticated / and /api/v1/status.
	jar, _ := cookiejar.New(nil)
	authedClient := &http.Client{Jar: jar}
	resp, err = authedClient.Get(authURL)
	if err != nil {
		t.Fatalf("GET authURL with jar failed: %v", err)
	}
	indexBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after redirect to /, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(indexBytes), "driveway") {
		t.Fatalf("expected index.html content with driveway branding after auth")
	}

	resp, err = authedClient.Get(srv.BaseURL() + "/api/v1/status")
	if err != nil {
		t.Fatalf("GET /api/v1/status with cookie failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with session cookie, got %d", resp.StatusCode)
	}
}

func TestOriginValidation(t *testing.T) {
	ctrl := newFakeController(t.TempDir())
	srv, _ := startTestServer(t, ctrl, nil)

	parsedBase, err := url.Parse(srv.BaseURL())
	if err != nil {
		t.Fatalf("parse BaseURL: %v", err)
	}
	port := parsedBase.Port()

	cases := []struct {
		name       string
		method     string
		path       string
		body       string
		origin     string
		wantStatus int
	}{
		{
			name:       "reject evil origin on POST",
			method:     http.MethodPost,
			path:       "/api/v1/sync/now",
			origin:     "https://evil.example",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "reject evil origin on PUT",
			method:     http.MethodPut,
			path:       "/api/v1/config",
			body:       `{"local_root":"/tmp"}`,
			origin:     "https://evil.example",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "reject wrong loopback port",
			method:     http.MethodPost,
			path:       "/api/v1/sync/now",
			origin:     "http://127.0.0.1:9999",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "reject null origin",
			method:     http.MethodPost,
			path:       "/api/v1/sync/now",
			origin:     "null",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "allow matching 127.0.0.1 origin",
			method:     http.MethodPost,
			path:       "/api/v1/sync/now",
			origin:     "http://127.0.0.1:" + port,
			wantStatus: http.StatusOK,
		},
		{
			name:       "allow matching localhost origin",
			method:     http.MethodPost,
			path:       "/api/v1/sync/now",
			origin:     "http://localhost:" + port,
			wantStatus: http.StatusOK,
		},
		{
			name:       "allow empty origin",
			method:     http.MethodPost,
			path:       "/api/v1/sync/now",
			origin:     "",
			wantStatus: http.StatusOK,
		},
	}

	client := &http.Client{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv.BaseURL()+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set(sessionHeaderName, srv.Token())
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("got status %d, want %d", resp.StatusCode, tc.wantStatus)
			}
		})
	}
}

func TestProxiedAPIRoutesAndSSE(t *testing.T) {
	localRoot := t.TempDir()
	ctrl := newFakeController(localRoot)
	hub := ipc.NewBroadcaster()
	srv, _ := startTestServer(t, ctrl, hub)

	doJSON := func(method, path string, body any) *http.Response {
		t.Helper()
		var reader io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, srv.BaseURL()+path, reader)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set(sessionHeaderName, srv.Token())
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		return resp
	}

	// GET /api/v1/status
	resp := doJSON(http.MethodGet, "/api/v1/status", nil)
	var snap model.StatusSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || snap.AccountEmail != "usuario@example.com" {
		t.Fatalf("unexpected status response: code=%d snap=%+v", resp.StatusCode, snap)
	}

	// GET /api/v1/config & PUT /api/v1/config
	resp = doJSON(http.MethodGet, "/api/v1/config", nil)
	var cfg model.Config
	if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	_ = resp.Body.Close()
	cfg.ExportFormat = model.FormatOOXML
	cfg.PollIntervalSec = 120

	resp = doJSON(http.MethodPut, "/api/v1/config", cfg)
	var updated model.Config
	if err := json.NewDecoder(resp.Body).Decode(&updated); err != nil {
		t.Fatalf("decode updated config: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || updated.ExportFormat != model.FormatOOXML || updated.PollIntervalSec != 120 {
		t.Fatalf("unexpected updated config: %+v", updated)
	}

	// POST /api/v1/sync/now, /pause, /resume
	for _, p := range []string{"/api/v1/sync/now", "/api/v1/sync/pause", "/api/v1/sync/resume"} {
		r := doJSON(http.MethodPost, p, nil)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("POST %s returned %d", p, r.StatusCode)
		}
	}
	if ctrl.syncNowCalls != 1 || ctrl.pauseCalls != 1 || ctrl.resumeCalls != 1 {
		t.Fatalf("unexpected sync call counts: now=%d pause=%d resume=%d", ctrl.syncNowCalls, ctrl.pauseCalls, ctrl.resumeCalls)
	}

	// GET /api/v1/folders/remote & PUT /api/v1/folders/selected
	resp = doJSON(http.MethodGet, "/api/v1/folders/remote?parent_id=root&shared=false", nil)
	var remote []model.RemoteFolderInfo
	if err := json.NewDecoder(resp.Body).Decode(&remote); err != nil {
		t.Fatalf("decode remote folders: %v", err)
	}
	_ = resp.Body.Close()
	if len(remote) != 1 || remote[0].DriveID != "f-work" {
		t.Fatalf("unexpected remote folders: %+v", remote)
	}

	resp = doJSON(http.MethodPut, "/api/v1/folders/selected", ipc.SetSelectedFoldersRequest{
		Folders: []model.SelectedFolder{
			{DriveID: "f-shared", Name: "Projeto Equipe", IsShared: true},
		},
		TrashUnselected: true,
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !ctrl.lastTrashUncheck {
		t.Fatalf("unexpected set selected folders result: status=%d trash=%v", resp.StatusCode, ctrl.lastTrashUncheck)
	}

	// SSE /api/v1/events
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.BaseURL()+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("NewRequest SSE: %v", err)
	}
	sseReq.Header.Set(sessionHeaderName, srv.Token())

	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE connect failed: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE expected 200, got %d", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected SSE Content-Type: %q", ct)
	}

	scanner := bufio.NewScanner(sseResp.Body)
	readEvent := func() ipc.Event {
		t.Helper()
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data: ") {
				var ev ipc.Event
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
					t.Fatalf("unmarshal SSE event: %v", err)
				}
				return ev
			}
		}
		t.Fatalf("SSE stream ended prematurely: %v", scanner.Err())
		return ipc.Event{}
	}

	initialEv := readEvent()
	if initialEv.Type != ipc.EventTypeStatus || initialEv.Status == nil {
		t.Fatalf("expected initial status event, got %+v", initialEv)
	}

	hub.Publish(ipc.Event{
		Type: ipc.EventTypeActivity,
		Activity: &model.ActivityEntry{
			ID:     42,
			Action: "upload",
			Path:   "planilha.ods",
			Detail: "Enviado",
		},
	})

	liveEv := readEvent()
	if liveEv.Type != ipc.EventTypeActivity || liveEv.Activity == nil || liveEv.Activity.Path != "planilha.ods" {
		t.Fatalf("expected live activity event, got %+v", liveEv)
	}
}

func TestBrowseLocalDirsAndOpenFolder(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"Zeta", "alpha", "Beta", ".hidden", ".git"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "readme.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	// Test BrowseLocalDirs directly.
	res, err := BrowseLocalDirs(root)
	if err != nil {
		t.Fatalf("BrowseLocalDirs() error = %v", err)
	}
	if res.Current != root {
		t.Fatalf("Current = %q, want %q", res.Current, root)
	}
	if res.Parent != filepath.Dir(root) {
		t.Fatalf("Parent = %q, want %q", res.Parent, filepath.Dir(root))
	}
	if len(res.Dirs) != 3 {
		t.Fatalf("expected 3 non-hidden dirs, got %+v", res.Dirs)
	}
	wantNames := []string{"alpha", "Beta", "Zeta"}
	for i, want := range wantNames {
		if res.Dirs[i].Name != want {
			t.Fatalf("Dirs[%d].Name = %q, want %q (all=%+v)", i, res.Dirs[i].Name, want, res.Dirs)
		}
		if res.Dirs[i].Path != filepath.Join(root, want) {
			t.Fatalf("Dirs[%d].Path = %q, want %q", i, res.Dirs[i].Path, filepath.Join(root, want))
		}
	}

	// Test default empty path falls back to user home dir.
	homeRes, err := BrowseLocalDirs("")
	if err != nil {
		t.Fatalf("BrowseLocalDirs(\"\") error = %v", err)
	}
	wantHome, _ := os.UserHomeDir()
	if homeRes.Current != filepath.Clean(wantHome) {
		t.Fatalf("empty path Current = %q, want %q", homeRes.Current, wantHome)
	}

	// Test HTTP endpoints /api/local-dirs and /api/local-dirs/open.
	ctrl := newFakeController(root)
	srv, _ := startTestServer(t, ctrl, nil)

	var openedDir string
	srv.OpenFolderFn = func(dir string) error {
		openedDir = dir
		return nil
	}

	req, _ := http.NewRequest(http.MethodGet, srv.BaseURL()+"/api/local-dirs?path="+url.QueryEscape(root), nil)
	req.Header.Set(sessionHeaderName, srv.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/local-dirs failed: %v", err)
	}
	var httpRes LocalBrowseResponse
	if err := json.NewDecoder(resp.Body).Decode(&httpRes); err != nil {
		t.Fatalf("decode local-dirs: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(httpRes.Dirs) != 3 {
		t.Fatalf("unexpected /api/local-dirs response: code=%d res=%+v", resp.StatusCode, httpRes)
	}

	// Non-existent dir returns 404.
	req404, _ := http.NewRequest(http.MethodGet, srv.BaseURL()+"/api/local-dirs?path="+url.QueryEscape(filepath.Join(root, "nope")), nil)
	req404.Header.Set(sessionHeaderName, srv.Token())
	resp404, err := http.DefaultClient.Do(req404)
	if err != nil {
		t.Fatalf("GET missing local-dirs failed: %v", err)
	}
	_ = resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent dir, got %d", resp404.StatusCode)
	}

	// POST /api/local-dirs/open invokes injected OpenFolderFn.
	openReq, _ := http.NewRequest(http.MethodPost, srv.BaseURL()+"/api/local-dirs/open", nil)
	openReq.Header.Set(sessionHeaderName, srv.Token())
	openResp, err := http.DefaultClient.Do(openReq)
	if err != nil {
		t.Fatalf("POST /api/local-dirs/open failed: %v", err)
	}
	_ = openResp.Body.Close()
	if openResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on open folder, got %d", openResp.StatusCode)
	}
	if openedDir != root {
		t.Fatalf("OpenFolderFn called with %q, want %q", openedDir, root)
	}
}

func TestStaticAssetsPTBRAndZeroInlineStyles(t *testing.T) {
	ctrl := newFakeController(t.TempDir())
	srv, err := NewServer(ctrl, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}

	// GET / (index.html)
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	req.Header.Set(sessionHeaderName, srv.Token())
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	indexHTML := rec.Body.String()
	if strings.Contains(strings.ToLower(indexHTML), "style=") {
		t.Fatal("index.html must contain ZERO inline style= attributes")
	}
	if !strings.Contains(indexHTML, "driveway") {
		t.Fatal("index.html must include driveway branding")
	}
	if !strings.Contains(indexHTML, ".drivewayignore") {
		t.Fatal("index.html must reference .drivewayignore in ignore-patterns hint")
	}
	if !strings.Contains(indexHTML, "<svg") {
		t.Fatal("index.html must embed minimalist geometric SVG logo")
	}

	requiredPTBR := []string{
		"Status e Atividade",
		"Conta e Pasta Local",
		"Pastas (Sync Seletivo)",
		"Preferências",
		"Sincronizar Agora",
		"Abrir Pasta Local",
		"Entrar com Google",
		"Sair da Conta",
		"Iniciar automaticamente com o sistema",
		"Sincronizar todo o Meu Drive",
		"Compartilhados comigo",
		"Recarregar Lista",
		"Aplicar Seleção",
		"Manter arquivos locais (Recomendado)",
		"Mover cópia local para a Lixeira",
		"Converter e sincronizar bidirecionalmente",
		"Converter somente download (backup seguro)",
		"Não converter — criar atalho .desktop",
		"Ignorar arquivos Google Workspace",
		"OpenDocument (.odt, .ods, .odp) — Padrão",
		"Microsoft Office (.docx, .xlsx, .pptx)",
		"PDF (somente download)",
		"Salvar Preferências",
	}
	for _, label := range requiredPTBR {
		if !strings.Contains(indexHTML, label) {
			t.Errorf("index.html missing expected PT-BR label %q", label)
		}
	}

	// GET /styles.css
	reqCSS := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/styles.css", nil)
	recCSS := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recCSS, reqCSS)
	if recCSS.Code != http.StatusOK {
		t.Fatalf("GET /styles.css status = %d, want 200", recCSS.Code)
	}
	css := recCSS.Body.String()
	for _, token := range []string{
		"@media (prefers-color-scheme: dark)",
		"--bg:", "--surface:", "--border:", "--text:", "--muted:",
		"--accent:", "--success:", "--neutral:", "--warning:", "--danger:",
		"#1D99F3", "#00ADD8", "#27AE60", "#7F8C8D", "#F39C12", "#E74C3C",
	} {
		if !strings.Contains(css, token) {
			t.Errorf("styles.css missing expected token %q", token)
		}
	}

	// GET /app.js
	reqJS := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/app.js", nil)
	recJS := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recJS, reqJS)
	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /app.js status = %d, want 200", recJS.Code)
	}
	js := recJS.Body.String()
	if !strings.Contains(js, `new EventSource("/api/v1/events")`) {
		t.Errorf("app.js missing EventSource('/api/v1/events')")
	}
	if strings.Contains(js, ".style.") {
		t.Errorf("app.js should use CSS classes rather than inline .style. assignments")
	}
}
