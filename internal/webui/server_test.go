package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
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
	accounts         []model.AccountStatus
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
	lastAccountID    string
	removedAccountID string
	syncedAccountID  string
	pausedAccountID  string
	resumedAccountID string
	autostartEnabled bool
	activityResp     ipc.ActivityListResponse
	lastActAction    string
	lastActQuery     string
	lastActLimit     int
	lastActOffset    int
}

var _ ipc.AccountController = (*fakeController)(nil)

func newFakeController(localRoot string) *fakeController {
	acct := model.AccountStatus{
		ID:             "acc-1",
		Email:          "usuario@example.com",
		State:          model.StateIdle,
		SyncAllMyDrive: true,
		SyncRootFiles:  false,
	}
	return &fakeController{
		accounts: []model.AccountStatus{acct},
		status: model.StatusSnapshot{
			State:          model.StateIdle,
			AccountEmail:   "usuario@example.com",
			LocalRoot:      localRoot,
			HasCredentials: true,
			AutostartOn:    true,
			Accounts:       []model.AccountStatus{acct},
			RecentActivity: []model.ActivityEntry{
				{
					ID:           1,
					Timestamp:    time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC),
					AccountEmail: "usuario@example.com",
					Action:       "download",
					Path:         "Documentos/relatorio.odt",
					Detail:       "Baixado com sucesso",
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
		activityResp: ipc.ActivityListResponse{
			Entries: []model.ActivityEntry{
				{
					ID:        1,
					Timestamp: time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC),
					Action:    "download",
					Path:      "Documentos/relatorio.odt",
					Detail:    "Baixado com sucesso",
				},
			},
			Total:        1,
			AuditLogPath: "/tmp/driveway/audit.log",
		},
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

func (f *fakeController) ListActivity(_ context.Context, action, query string, limit, offset int) (ipc.ActivityListResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastActAction = action
	f.lastActQuery = query
	f.lastActLimit = limit
	f.lastActOffset = offset
	entries := append([]model.ActivityEntry(nil), f.activityResp.Entries...)
	if entries == nil {
		entries = []model.ActivityEntry{}
	}
	return ipc.ActivityListResponse{
		Entries:      entries,
		Total:        f.activityResp.Total,
		AuditLogPath: f.activityResp.AuditLogPath,
	}, nil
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

func (f *fakeController) ListAccounts(_ context.Context) []model.AccountStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.AccountStatus(nil), f.accounts...)
}

func (f *fakeController) RemoveAccount(_ context.Context, accountID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedAccountID = accountID
	out := make([]model.AccountStatus, 0, len(f.accounts))
	for _, acc := range f.accounts {
		if acc.ID != accountID {
			out = append(out, acc)
		}
	}
	f.accounts = out
	f.status.Accounts = append([]model.AccountStatus(nil), out...)
	return nil
}

func (f *fakeController) SyncAccount(_ context.Context, accountID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncedAccountID = accountID
	return nil
}

func (f *fakeController) PauseAccount(_ context.Context, accountID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pausedAccountID = accountID
	for i := range f.accounts {
		if f.accounts[i].ID == accountID {
			f.accounts[i].State = model.StatePaused
		}
	}
	f.status.Accounts = append([]model.AccountStatus(nil), f.accounts...)
	return nil
}

func (f *fakeController) ResumeAccount(_ context.Context, accountID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumedAccountID = accountID
	for i := range f.accounts {
		if f.accounts[i].ID == accountID {
			f.accounts[i].State = model.StateIdle
		}
	}
	f.status.Accounts = append([]model.AccountStatus(nil), f.accounts...)
	return nil
}

func (f *fakeController) ListAccountRemoteFolders(ctx context.Context, accountID, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	f.mu.Lock()
	f.lastAccountID = accountID
	f.mu.Unlock()
	return f.ListRemoteFolders(ctx, parentID, shared)
}

func (f *fakeController) GetAccountSelectedFolders(ctx context.Context, accountID string) ([]model.SelectedFolder, error) {
	f.mu.Lock()
	f.lastAccountID = accountID
	f.mu.Unlock()
	return f.GetSelectedFolders(ctx)
}

func (f *fakeController) SetAccountSelectedFolders(ctx context.Context, accountID string, folders []model.SelectedFolder, trashUnselected bool) error {
	f.mu.Lock()
	f.lastAccountID = accountID
	f.mu.Unlock()
	return f.SetSelectedFolders(ctx, folders, trashUnselected)
}

func (f *fakeController) UpdateAccountSyncSettings(_ context.Context, accountID string, syncAllMyDrive, syncRootFiles bool) (model.AccountStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastAccountID = accountID
	for i := range f.accounts {
		if f.accounts[i].ID == accountID {
			f.accounts[i].SyncAllMyDrive = syncAllMyDrive
			f.accounts[i].SyncRootFiles = syncRootFiles
			f.status.Accounts = append([]model.AccountStatus(nil), f.accounts...)
			return f.accounts[i], nil
		}
	}
	return model.AccountStatus{
		ID:             accountID,
		SyncAllMyDrive: syncAllMyDrive,
		SyncRootFiles:  syncRootFiles,
	}, nil
}

func (f *fakeController) ListAccountActivity(ctx context.Context, accountID, action, query string, limit, offset int) (ipc.ActivityListResponse, error) {
	f.mu.Lock()
	f.lastAccountID = accountID
	f.mu.Unlock()
	return f.ListActivity(ctx, action, query, limit, offset)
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

	// Valid /auth?token=... sets HttpOnly SameSite=Strict cookie, no-store cache, and redirects 303 to /.
	resp, err = noRedirectClient.Get(authURL)
	if err != nil {
		t.Fatalf("GET valid authURL failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 See Other, got %d", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control=no-store on /auth redirect, got %q", cc)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("missing strict Content-Security-Policy header: %q", csp)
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
			name:       "allow matching ::1 origin",
			method:     http.MethodPost,
			path:       "/api/v1/sync/now",
			origin:     "http://[::1]:" + port,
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

	// Reject Sec-Fetch-Site: cross-site on mutating requests.
	reqCross, err := http.NewRequest(http.MethodPost, srv.BaseURL()+"/api/v1/sync/now", nil)
	if err != nil {
		t.Fatalf("NewRequest cross-site: %v", err)
	}
	reqCross.Header.Set(sessionHeaderName, srv.Token())
	reqCross.Header.Set("Sec-Fetch-Site", "cross-site")
	respCross, err := client.Do(reqCross)
	if err != nil {
		t.Fatalf("Do cross-site: %v", err)
	}
	_ = respCross.Body.Close()
	if respCross.StatusCode != http.StatusForbidden {
		t.Fatalf("Sec-Fetch-Site: cross-site status = %d, want 403", respCross.StatusCode)
	}

	// Reject invalid Host header (DNS rebinding protection) and allow [::1]:<port>.
	for _, tc := range []struct {
		name       string
		host       string
		wantStatus int
	}{
		{"reject evil host", "evil.example:" + port, http.StatusForbidden},
		{"reject wrong port", "127.0.0.1:9999", http.StatusForbidden},
		{"allow localhost", "localhost:" + port, http.StatusOK},
		{"allow ipv6 loopback", "[::1]:" + port, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, srv.BaseURL()+"/api/v1/status", nil)
			req.Host = tc.host
			req.Header.Set(sessionHeaderName, srv.Token())
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Do Host=%s: %v", tc.host, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("Host=%s status = %d, want %d", tc.host, resp.StatusCode, tc.wantStatus)
			}
		})
	}
}

func TestProxiedAPIRoutesAndSSE(t *testing.T) {
	localRoot := t.TempDir()
	ctrl := newFakeController(localRoot)
	hub := ipc.NewBroadcaster()
	srv, authURL := startTestServer(t, ctrl, hub)
	ctrl.mu.Lock()
	ctrl.status.WebUIURL = authURL
	ctrl.mu.Unlock()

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

	// GET /api/v1/status (and verify web_ui_url token is redacted)
	resp := doJSON(http.MethodGet, "/api/v1/status", nil)
	rawStatusBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read status body: %v", err)
	}
	_ = resp.Body.Close()
	if strings.Contains(string(rawStatusBody), srv.Token()) || strings.Contains(string(rawStatusBody), "token=") {
		t.Fatalf("/api/v1/status exposed session token in payload: %s", string(rawStatusBody))
	}
	var snap model.StatusSnapshot
	if err := json.Unmarshal(rawStatusBody, &snap); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if resp.StatusCode != http.StatusOK || snap.AccountEmail != "usuario@example.com" {
		t.Fatalf("unexpected status response: code=%d snap=%+v", resp.StatusCode, snap)
	}
	if snap.WebUIURL != srv.BaseURL() {
		t.Fatalf("redacted WebUIURL = %q, want %q", snap.WebUIURL, srv.BaseURL())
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

	// GET /api/v1/activity proxy
	resp = doJSON(http.MethodGet, "/api/v1/activity?action=download&q=relatorio&limit=25&offset=5", nil)
	var actResp ipc.ActivityListResponse
	if err := json.NewDecoder(resp.Body).Decode(&actResp); err != nil {
		t.Fatalf("decode activity: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || actResp.Total != 1 || len(actResp.Entries) != 1 || actResp.AuditLogPath != "/tmp/driveway/audit.log" {
		t.Fatalf("unexpected /api/v1/activity response: status=%d resp=%+v", resp.StatusCode, actResp)
	}
	if ctrl.lastActAction != "download" || ctrl.lastActQuery != "relatorio" || ctrl.lastActLimit != 25 || ctrl.lastActOffset != 5 {
		t.Fatalf("unexpected ListActivity params: action=%q query=%q limit=%d offset=%d", ctrl.lastActAction, ctrl.lastActQuery, ctrl.lastActLimit, ctrl.lastActOffset)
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
	if strings.Contains(initialEv.Status.WebUIURL, srv.Token()) || strings.Contains(initialEv.Status.WebUIURL, "token=") {
		t.Fatalf("SSE initial status exposed token in WebUIURL: %q", initialEv.Status.WebUIURL)
	}

	// Publish a live status event with the tokenized WebUIURL and verify SSE redacts it
	// without mutating the caller's StatusSnapshot.
	liveSnap := model.StatusSnapshot{
		State:    model.StateSyncing,
		WebUIURL: authURL,
	}
	hub.Publish(ipc.Event{
		Type:   ipc.EventTypeStatus,
		Status: &liveSnap,
	})
	liveStatusEv := readEvent()
	if liveStatusEv.Type != ipc.EventTypeStatus || liveStatusEv.Status == nil {
		t.Fatalf("expected live status event, got %+v", liveStatusEv)
	}
	if liveStatusEv.Status.WebUIURL != srv.BaseURL() || strings.Contains(liveStatusEv.Status.WebUIURL, srv.Token()) {
		t.Fatalf("SSE live status exposed token: got %q, want %q", liveStatusEv.Status.WebUIURL, srv.BaseURL())
	}
	if liveSnap.WebUIURL != authURL {
		t.Fatalf("SSE redaction mutated shared StatusSnapshot: got %q, want %q", liveSnap.WebUIURL, authURL)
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

	// Non-existent dir returns 404 without leaking raw OS error strings.
	missingDir := filepath.Join(root, "nope")
	req404, _ := http.NewRequest(http.MethodGet, srv.BaseURL()+"/api/local-dirs?path="+url.QueryEscape(missingDir), nil)
	req404.Header.Set(sessionHeaderName, srv.Token())
	resp404, err := http.DefaultClient.Do(req404)
	if err != nil {
		t.Fatalf("GET missing local-dirs failed: %v", err)
	}
	body404, _ := io.ReadAll(resp404.Body)
	_ = resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent dir, got %d", resp404.StatusCode)
	}
	if strings.Contains(string(body404), missingDir) || strings.Contains(string(body404), "no such file") {
		t.Fatalf("404 response leaked raw OS path/error: %s", string(body404))
	}

	// Blocked system pseudo-filesystems and hidden dot-segments return 403.
	for _, blocked := range []string{"/proc", "/proc/self", "/sys", "/dev", filepath.Join(root, ".hidden")} {
		reqBlocked, _ := http.NewRequest(http.MethodGet, srv.BaseURL()+"/api/local-dirs?path="+url.QueryEscape(blocked), nil)
		reqBlocked.Header.Set(sessionHeaderName, srv.Token())
		respBlocked, err := http.DefaultClient.Do(reqBlocked)
		if err != nil {
			t.Fatalf("GET %s failed: %v", blocked, err)
		}
		_ = respBlocked.Body.Close()
		if respBlocked.StatusCode != http.StatusForbidden {
			t.Fatalf("GET /api/local-dirs?path=%s status = %d, want 403", blocked, respBlocked.StatusCode)
		}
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
		"Visão Geral",
		"Pastas",
		"Atividade",
		"Configurações",
		"Tema: Sistema",
		"Configuração Inicial",
		"Estado da Sincronização",
		"Atividade Recente",
		"Ver histórico completo →",
		"Todas as ações",
		"Pasta Enviada",
		"Pasta Baixada",
		"Movido/Renomeado",
		"Sincronizado",
		"Carregar mais",
		"Atualizar",
		"Arquivo de auditoria:",
		"Sincronizar Agora",
		"Abrir Pasta Local",
		"+ Conectar conta Google",
		"Contas Google",
		"Pasta Local de Sincronização",
		"Iniciar automaticamente com o sistema",
		"Sincronizar arquivos na raiz do Meu Drive",
		"Sincronizar todo o Meu Drive",
		"Escolher pastas específicas",
		"Meu Drive",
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

	for _, idToken := range []string{
		`type="module" src="/js/main.js"`,
		`class="sidebar"`,
		`class="app-main"`,
		`id="nav-overview"`,
		`id="nav-folders"`,
		`id="nav-activity"`,
		`id="nav-settings"`,
		`id="sse-indicator"`,
		`id="btn-theme-toggle"`,
		`id="theme-label"`,
		`id="view-overview"`,
		`id="onboarding-card"`,
		`id="step-creds"`,
		`id="step-account"`,
		`id="step-folder"`,
		`id="btn-onboard-creds"`,
		`id="btn-onboard-account"`,
		`id="btn-onboard-folder"`,
		`id="status-hero-card"`,
		`id="storage-local-panel"`,
		`id="storage-local-body"`,
		`id="progress-block"`,
		`id="overview-accounts-card"`,
		`id="overview-accounts-list"`,
		`id="overview-activity-body"`,
		`id="btn-view-full-activity"`,
		`id="view-folders"`,
		`id="folders-account-pills"`,
		`id="folders-empty-state"`,
		`id="folders-workspace"`,
		`id="folders-mode-all"`,
		`id="folders-mode-selective"`,
		`id="sync-root-files-toggle"`,
		`id="subtab-mydrive"`,
		`id="subtab-shared"`,
		`id="folder-panel-mydrive"`,
		`id="folder-panel-shared"`,
		`id="folder-search-input"`,
		`id="btn-reload-folders"`,
		`id="mydrive-tree"`,
		`id="shared-tree"`,
		`id="folders-dirty-bar"`,
		`id="folders-dirty-summary"`,
		`id="btn-discard-folders"`,
		`id="btn-apply-folders"`,
		`id="view-activity"`,
		`id="activity-filter-action"`,
		`id="activity-filter-account"`,
		`id="activity-filter-query"`,
		`id="btn-refresh-activity"`,
		`id="audit-activity-body"`,
		`id="audit-activity-count"`,
		`id="btn-activity-more"`,
		`id="audit-tech-details"`,
		`id="audit-log-path"`,
		`id="view-settings"`,
		`id="settings-accounts-list"`,
		`id="btn-auth-start"`,
		`id="auth-link-box"`,
		`id="auth-external-link"`,
		`id="local-root-input"`,
		`id="btn-browse-local"`,
		`id="pref-workspace-mode"`,
		`id="pref-export-format"`,
		`id="pdf-bidirectional-note"`,
		`id="pref-poll-interval"`,
		`id="pref-full-scan"`,
		`id="pref-ignore-patterns"`,
		`id="pref-desktop-notify"`,
		`id="autostart-toggle"`,
		`id="settings-advanced-details"`,
		`id="credentials-status-badge"`,
		`id="credentials-file"`,
		`id="btn-upload-creds"`,
		`id="credentials-path-hint"`,
		`id="settings-dirty-bar"`,
		`id="btn-discard-settings"`,
		`id="btn-save-settings"`,
		`id="app-version-info"`,
		`id="toast"`,
		`id="local-picker-dialog"`,
		`id="picker-breadcrumbs"`,
		`id="unselect-dialog"`,
	} {
		if !strings.Contains(indexHTML, idToken) {
			t.Errorf("index.html missing expected element %s", idToken)
		}
	}

	// Verify autostart toggle and app version footer are inside #view-settings.
	settingsIdx := strings.Index(indexHTML, `id="view-settings"`)
	autostartIdx := strings.Index(indexHTML, `id="autostart-toggle"`)
	if !(settingsIdx >= 0 && autostartIdx > settingsIdx) {
		t.Errorf("autostart-toggle must be located inside #view-settings: settings=%d autostart=%d", settingsIdx, autostartIdx)
	}
	advancedIdx := strings.Index(indexHTML, `id="settings-advanced-details"`)
	versionIdx := strings.Index(indexHTML, `id="app-version-info"`)
	if !(advancedIdx >= 0 && versionIdx > advancedIdx) {
		t.Errorf("app-version-info must be located after settings-advanced-details inside #view-settings: advanced=%d version=%d", advancedIdx, versionIdx)
	}
	if strings.Contains(indexHTML, "Ao vivo") {
		t.Errorf("index.html should no longer contain legacy label \"Ao vivo\"")
	}
	if !strings.Contains(indexHTML, `id="sse-indicator"`) || !strings.Contains(indexHTML, ">Conectando…<") {
		t.Errorf("index.html sse-indicator should start with \"Conectando…\"")
	}

	// GET /driveway.svg
	reqLogo := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/driveway.svg", nil)
	recLogo := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recLogo, reqLogo)
	if recLogo.Code != http.StatusOK {
		t.Fatalf("GET /driveway.svg status = %d, want 200", recLogo.Code)
	}
	if ct := recLogo.Header().Get("Content-Type"); !strings.Contains(ct, "image/svg+xml") {
		t.Fatalf("GET /driveway.svg Content-Type = %q, want image/svg+xml", ct)
	}
	if !strings.Contains(recLogo.Body.String(), "drivewayBg") {
		t.Fatalf("GET /driveway.svg missing expected SVG content")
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
		`html[data-theme="light"]`,
		`html[data-theme="dark"]`,
		"--bg:", "--surface:", "--border:", "--text:", "--muted:",
		"--accent:", "--success:", "--neutral:", "--warning:", "--danger:",
		"#1D99F3", "#00ADD8", "#27AE60", "#7F8C8D", "#F39C12", "#E74C3C",
		".sidebar", ".nav-btn", ".onboarding-card", ".account-pills", ".dirty-bar",
		".picker-breadcrumbs", ".account-summary-item", ".accounts-list",
		".activity-filters", ".audit-path-hint", ".activity-account-badge",
		".subtab-bar", ".subtab-btn", ".folder-root-controls",
		".tree-inherited-badge", ".tree-recursive-btn",
		".action-folder_upload", ".action-folder_download", ".action-move", ".action-sync",
		".settings-version-footer",
	} {
		if !strings.Contains(css, token) {
			t.Errorf("styles.css missing expected token %q", token)
		}
	}

	// GET /js/main.js and module assets
	for _, jsPath := range []string{
		"/js/main.js",
		"/js/api.js",
		"/js/state.js",
		"/js/ui.js",
		"/js/views/overview.js",
		"/js/views/folders.js",
		"/js/views/activity.js",
		"/js/views/settings.js",
		"/js/modals/local-picker.js",
		"/js/modals/unselect-folders.js",
	} {
		reqJS := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+jsPath, nil)
		recJS := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recJS, reqJS)
		if recJS.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", jsPath, recJS.Code)
		}
		if ct := recJS.Header().Get("Content-Type"); !strings.Contains(ct, "application/javascript") {
			t.Errorf("GET %s Content-Type = %q, want application/javascript", jsPath, ct)
		}
		if cc := recJS.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("GET %s Cache-Control = %q, want no-cache", jsPath, cc)
		}
		js := recJS.Body.String()
		if strings.Contains(js, ".style.") {
			t.Errorf("%s should use CSS classes rather than inline .style. assignments", jsPath)
		}
		if strings.Contains(strings.ToLower(js), "style=") {
			t.Errorf("%s must not contain inline style= attributes", jsPath)
		}
		if jsPath == "/js/main.js" {
			for _, label := range []string{"Conectando…", "Conectado", "Reconectando…", "Desconectado"} {
				if !strings.Contains(js, label) {
					t.Errorf("main.js missing expected SSE status label %q", label)
				}
			}
			if strings.Contains(js, "Ao vivo") {
				t.Errorf("main.js should no longer contain legacy label \"Ao vivo\"")
			}
		}
		if jsPath == "/js/views/overview.js" {
			if strings.Contains(js, "storage-visual-card") || strings.Contains(js, "storage-cloud-panel") || strings.Contains(js, "renderStorageCard") {
				t.Errorf("overview.js still references dead storage card identifiers")
			}
			if !strings.Contains(js, "renderLocalStorage(el, snapshot)") {
				t.Errorf("overview.js should call renderLocalStorage(el, snapshot) directly")
			}
		}
		if jsPath == "/js/views/folders.js" {
			if strings.Contains(js, "btnReset") || strings.Contains(js, "syncAllNote") || strings.Contains(js, "sync-all-note") {
				t.Errorf("folders.js still references dead identifiers (btnReset/syncAllNote)")
			}
			if !strings.Contains(js, "btnDiscard") {
				t.Errorf("folders.js missing btnDiscard reference")
			}
		}
		if jsPath == "/js/state.js" && !strings.Contains(js, "restarting: false") {
			t.Errorf("state.js should initialize restarting: false")
		}
		if jsPath == "/js/views/settings.js" && !strings.Contains(js, `["http:", "https:"]`) {
			t.Errorf("settings.js should validate http/https auth_url protocol")
		}
	}
}

func TestServeStaticJSValidation(t *testing.T) {
	ctrl := newFakeController(t.TempDir())
	srv, err := NewServer(ctrl, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}

	for _, badPath := range []string{
		"/js/../index.html",
		"/js/..%2Fstyles.css",
		"/js/nao-existe.js",
		"/app.js",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+badPath, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", badPath, rec.Code)
		}
	}
}

func TestMultiAccountAPIRoutes(t *testing.T) {
	ctrl := newFakeController(t.TempDir())
	srv, _ := startTestServer(t, ctrl, nil)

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

	// GET /api/v1/accounts
	resp := doJSON(http.MethodGet, "/api/v1/accounts", nil)
	var accounts []model.AccountStatus
	if err := json.NewDecoder(resp.Body).Decode(&accounts); err != nil {
		t.Fatalf("decode accounts: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(accounts) != 1 || accounts[0].ID != "acc-1" {
		t.Fatalf("unexpected /api/v1/accounts response: code=%d accounts=%+v", resp.StatusCode, accounts)
	}

	// POST /api/v1/accounts/auth/start
	resp = doJSON(http.MethodPost, "/api/v1/accounts/auth/start", nil)
	var authResp ipc.AuthStartResponse
	if err := json.NewDecoder(resp.Body).Decode(&authResp); err != nil {
		t.Fatalf("decode auth start: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || authResp.AuthURL != ctrl.authURL {
		t.Fatalf("unexpected /api/v1/accounts/auth/start response: code=%d body=%+v", resp.StatusCode, authResp)
	}

	// POST /api/v1/accounts/{id}/sync, /pause, /resume
	for _, route := range []string{
		"/api/v1/accounts/acc-1/sync",
		"/api/v1/accounts/acc-1/pause",
		"/api/v1/accounts/acc-1/resume",
	} {
		r := doJSON(http.MethodPost, route, nil)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("POST %s returned %d", route, r.StatusCode)
		}
	}
	if ctrl.syncedAccountID != "acc-1" || ctrl.pausedAccountID != "acc-1" || ctrl.resumedAccountID != "acc-1" {
		t.Fatalf("unexpected account action IDs: sync=%q pause=%q resume=%q", ctrl.syncedAccountID, ctrl.pausedAccountID, ctrl.resumedAccountID)
	}

	// Account-scoped sync routes via ?account= query parameter
	ctrl.syncedAccountID = ""
	ctrl.pausedAccountID = ""
	ctrl.resumedAccountID = ""
	for _, route := range []string{
		"/api/v1/sync/now?account=acc-1",
		"/api/v1/sync/pause?account=acc-1",
		"/api/v1/sync/resume?account=acc-1",
	} {
		r := doJSON(http.MethodPost, route, nil)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("POST %s returned %d", route, r.StatusCode)
		}
	}
	if ctrl.syncedAccountID != "acc-1" || ctrl.pausedAccountID != "acc-1" || ctrl.resumedAccountID != "acc-1" {
		t.Fatalf("unexpected ?account= action IDs: sync=%q pause=%q resume=%q", ctrl.syncedAccountID, ctrl.pausedAccountID, ctrl.resumedAccountID)
	}

	// PUT /api/v1/accounts/{id}/sync-settings (invalid JSON returns 400 from real ipc.Server)
	badReq, err := http.NewRequest(http.MethodPut, srv.BaseURL()+"/api/v1/accounts/acc-1/sync-settings", strings.NewReader("{bad"))
	if err != nil {
		t.Fatalf("NewRequest invalid sync-settings: %v", err)
	}
	badReq.Header.Set(sessionHeaderName, srv.Token())
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("PUT invalid sync-settings failed: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on malformed sync-settings JSON, got %d", badResp.StatusCode)
	}

	// PUT /api/v1/accounts/{id}/sync-settings
	resp = doJSON(http.MethodPut, "/api/v1/accounts/acc-1/sync-settings", ipc.AccountSyncSettingsRequest{
		SyncAllMyDrive: false,
		SyncRootFiles:  true,
	})
	var updatedAcct model.AccountStatus
	if err := json.NewDecoder(resp.Body).Decode(&updatedAcct); err != nil {
		t.Fatalf("decode sync-settings: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || updatedAcct.SyncAllMyDrive || !updatedAcct.SyncRootFiles {
		t.Fatalf("unexpected sync-settings response: code=%d acct=%+v", resp.StatusCode, updatedAcct)
	}

	// Account-scoped folder & activity routes
	resp = doJSON(http.MethodGet, "/api/v1/folders/remote?account=acc-1&shared=false", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || ctrl.lastAccountID != "acc-1" {
		t.Fatalf("GET /api/v1/folders/remote?account=acc-1 status=%d lastAccount=%q", resp.StatusCode, ctrl.lastAccountID)
	}

	resp = doJSON(http.MethodPut, "/api/v1/folders/selected?account=acc-1", ipc.SetSelectedFoldersRequest{
		Folders: []model.SelectedFolder{
			{DriveID: "f-work", Name: "Trabalho", Recursive: false},
		},
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(ctrl.selectedFolders) != 1 || ctrl.selectedFolders[0].Recursive {
		t.Fatalf("PUT /api/v1/folders/selected?account=acc-1 status=%d selected=%+v", resp.StatusCode, ctrl.selectedFolders)
	}

	resp = doJSON(http.MethodGet, "/api/v1/folders/selected?account=acc-1", nil)
	var sel []model.SelectedFolder
	if err := json.NewDecoder(resp.Body).Decode(&sel); err != nil {
		t.Fatalf("decode selected folders: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(sel) != 1 || sel[0].DriveID != "f-work" {
		t.Fatalf("GET /api/v1/folders/selected?account=acc-1 status=%d sel=%+v", resp.StatusCode, sel)
	}

	resp = doJSON(http.MethodGet, "/api/v1/activity?account=acc-1&limit=10", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || ctrl.lastAccountID != "acc-1" {
		t.Fatalf("GET /api/v1/activity?account=acc-1 status=%d lastAccount=%q", resp.StatusCode, ctrl.lastAccountID)
	}

	// DELETE /api/v1/accounts/{id}
	resp = doJSON(http.MethodDelete, "/api/v1/accounts/acc-1", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || ctrl.removedAccountID != "acc-1" {
		t.Fatalf("DELETE /api/v1/accounts/acc-1 status=%d removed=%q", resp.StatusCode, ctrl.removedAccountID)
	}
}

func TestNewServerWithOptions_DefaultsCustomAndWildcard(t *testing.T) {
	t.Run("default options generate unique 32-byte hex tokens", func(t *testing.T) {
		ctrl := newFakeController(t.TempDir())
		srv1, err := NewServerWithOptions(ctrl, nil, Options{})
		if err != nil {
			t.Fatalf("NewServerWithOptions #1 error = %v", err)
		}
		srv2, err := NewServerWithOptions(ctrl, nil, Options{})
		if err != nil {
			t.Fatalf("NewServerWithOptions #2 error = %v", err)
		}
		if len(srv1.Token()) != 64 || len(srv2.Token()) != 64 {
			t.Fatalf("expected 64-char hex tokens, got %d and %d", len(srv1.Token()), len(srv2.Token()))
		}
		if srv1.Token() == srv2.Token() {
			t.Fatalf("expected unique random tokens, got identical %q", srv1.Token())
		}
	})

	t.Run("custom ListenAddr and SessionToken", func(t *testing.T) {
		// Reserve an ephemeral port then release it to test binding a specific ListenAddr.
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("probe listen: %v", err)
		}
		addr := probe.Addr().String()
		_ = probe.Close()

		ctrl := newFakeController(t.TempDir())
		srv, err := NewServerWithOptions(ctrl, nil, Options{
			ListenAddr:   addr,
			SessionToken: "qa-fixed-token-123",
		})
		if err != nil {
			t.Fatalf("NewServerWithOptions error = %v", err)
		}
		if srv.Token() != "qa-fixed-token-123" {
			t.Fatalf("Token() = %q, want qa-fixed-token-123", srv.Token())
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		authURL, err := srv.Start(ctx)
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		wantBase := "http://" + addr
		if srv.BaseURL() != wantBase {
			t.Fatalf("BaseURL() = %q, want %q", srv.BaseURL(), wantBase)
		}
		if authURL != wantBase+"/auth?token=qa-fixed-token-123" {
			t.Fatalf("AuthURL = %q, want %q", authURL, wantBase+"/auth?token=qa-fixed-token-123")
		}

		// Verify fixed token authenticates and wrong token is rejected.
		client := &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		resp, err := client.Get(authURL)
		if err != nil {
			t.Fatalf("GET authURL: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("GET authURL status = %d, want 303", resp.StatusCode)
		}

		badResp, err := client.Get(wantBase + "/auth?token=wrong")
		if err != nil {
			t.Fatalf("GET wrong token: %v", err)
		}
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET wrong token status = %d, want 403", badResp.StatusCode)
		}
	})

	t.Run("wildcard host advertises 127.0.0.1 and allows loopback origins", func(t *testing.T) {
		for _, listenAddr := range []string{"0.0.0.0:0", "[::]:0"} {
			t.Run(listenAddr, func(t *testing.T) {
				ctrl := newFakeController(t.TempDir())
				srv, err := NewServerWithOptions(ctrl, nil, Options{
					ListenAddr:   listenAddr,
					SessionToken: "wildcard-token",
				})
				if err != nil {
					t.Fatalf("NewServerWithOptions(%s) error = %v", listenAddr, err)
				}

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				authURL, err := srv.Start(ctx)
				if err != nil {
					t.Fatalf("Start(%s) error = %v", listenAddr, err)
				}
				t.Cleanup(func() { _ = srv.Close() })

				parsedBase, err := url.Parse(srv.BaseURL())
				if err != nil {
					t.Fatalf("parse BaseURL %q: %v", srv.BaseURL(), err)
				}
				if parsedBase.Hostname() != "127.0.0.1" || parsedBase.Port() == "" {
					t.Fatalf("expected http://127.0.0.1:<port>, got %q", srv.BaseURL())
				}
				if authURL != srv.BaseURL()+"/auth?token=wildcard-token" {
					t.Fatalf("unexpected AuthURL %q", authURL)
				}

				// Both 127.0.0.1:<port> and localhost:<port> must be allowed on mutating requests.
				for _, originHost := range []string{"127.0.0.1", "localhost"} {
					req, err := http.NewRequest(http.MethodPost, srv.BaseURL()+"/api/v1/sync/now", nil)
					if err != nil {
						t.Fatalf("NewRequest: %v", err)
					}
					req.Header.Set(sessionHeaderName, "wildcard-token")
					req.Header.Set("Origin", "http://"+net.JoinHostPort(originHost, parsedBase.Port()))
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatalf("POST /api/v1/sync/now origin=%s error: %v", originHost, err)
					}
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("POST /api/v1/sync/now origin=%s status = %d, want 200", originHost, resp.StatusCode)
					}
				}

				// External origin must still be rejected with 403.
				badOriginReq, err := http.NewRequest(http.MethodPost, srv.BaseURL()+"/api/v1/sync/now", nil)
				if err != nil {
					t.Fatalf("NewRequest bad origin: %v", err)
				}
				badOriginReq.Header.Set(sessionHeaderName, "wildcard-token")
				badOriginReq.Header.Set("Origin", "http://"+net.JoinHostPort("evil.example", parsedBase.Port()))
				badOriginResp, err := http.DefaultClient.Do(badOriginReq)
				if err != nil {
					t.Fatalf("POST bad origin error: %v", err)
				}
				_ = badOriginResp.Body.Close()
				if badOriginResp.StatusCode != http.StatusForbidden {
					t.Fatalf("POST bad origin status = %d, want 403", badOriginResp.StatusCode)
				}
			})
		}
	})
}
