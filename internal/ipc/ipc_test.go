package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

type mockController struct {
	mu sync.Mutex

	status          model.StatusSnapshot
	cfg             model.Config
	remoteFolders   []model.RemoteFolderInfo
	selectedFolders []model.SelectedFolder
	activityResp    ActivityListResponse
	authURL         string

	lastCreds           []byte
	lastRemoteParentID  string
	lastRemoteShared    bool
	lastSelectedFolders []model.SelectedFolder
	lastTrashUnselected bool
	lastActivityAction  string
	lastActivityQuery   string
	lastActivityLimit   int
	lastActivityOffset  int
	lastAutostart       bool

	syncNowCalls  int
	pauseCalls    int
	resumeCalls   int
	logoutCalls   int
	shutdownCalls int

	updateConfigErr    error
	syncNowErr         error
	pauseErr           error
	resumeErr          error
	saveCredentialsErr error
	startAuthErr       error
	logoutErr          error
	listRemoteErr      error
	getSelectedErr     error
	setSelectedErr     error
	listActivityErr    error
	setAutostartErr    error
	shutdownErr        error
}

func (m *mockController) Status(context.Context) model.StatusSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *mockController) GetConfig(context.Context) model.Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

func (m *mockController) UpdateConfig(_ context.Context, cfg model.Config) (model.Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updateConfigErr != nil {
		return model.Config{}, m.updateConfigErr
	}
	m.cfg = cfg
	return m.cfg, nil
}

func (m *mockController) SyncNow(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncNowCalls++
	return m.syncNowErr
}

func (m *mockController) Pause(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pauseCalls++
	return m.pauseErr
}

func (m *mockController) Resume(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resumeCalls++
	return m.resumeErr
}

func (m *mockController) SaveCredentials(_ context.Context, raw []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.saveCredentialsErr != nil {
		return m.saveCredentialsErr
	}
	m.lastCreds = append([]byte(nil), raw...)
	return nil
}

func (m *mockController) StartAuth(context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startAuthErr != nil {
		return "", m.startAuthErr
	}
	return m.authURL, nil
}

func (m *mockController) Logout(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logoutCalls++
	return m.logoutErr
}

func (m *mockController) ListRemoteFolders(_ context.Context, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastRemoteParentID = parentID
	m.lastRemoteShared = shared
	if m.listRemoteErr != nil {
		return nil, m.listRemoteErr
	}
	return m.remoteFolders, nil
}

func (m *mockController) GetSelectedFolders(context.Context) ([]model.SelectedFolder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getSelectedErr != nil {
		return nil, m.getSelectedErr
	}
	return m.selectedFolders, nil
}

func (m *mockController) SetSelectedFolders(_ context.Context, folders []model.SelectedFolder, trashUnselected bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setSelectedErr != nil {
		return m.setSelectedErr
	}
	m.lastSelectedFolders = append([]model.SelectedFolder(nil), folders...)
	m.lastTrashUnselected = trashUnselected
	m.selectedFolders = append([]model.SelectedFolder(nil), folders...)
	return nil
}

func (m *mockController) ListActivity(_ context.Context, action, query string, limit, offset int) (ActivityListResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastActivityAction = action
	m.lastActivityQuery = query
	m.lastActivityLimit = limit
	m.lastActivityOffset = offset
	if m.listActivityErr != nil {
		return ActivityListResponse{}, m.listActivityErr
	}
	return m.activityResp, nil
}

func (m *mockController) SetAutostart(_ context.Context, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setAutostartErr != nil {
		return m.setAutostartErr
	}
	m.lastAutostart = enabled
	return nil
}

func (m *mockController) Shutdown(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shutdownCalls++
	return m.shutdownErr
}

func startTestServer(t *testing.T, sockPath string, ctrl Controller, hub *Broadcaster) (*Server, context.CancelFunc, <-chan error) {
	t.Helper()
	srv := NewServer(sockPath, ctrl, hub)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(ctx)
	}()

	select {
	case <-srv.Ready():
	case err := <-errCh:
		cancel()
		t.Fatalf("server failed to start: %v", err)
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for server ready")
	}

	return srv, cancel, errCh
}

func TestRoundTripAllEndpoints(t *testing.T) {
	tmpDir := t.TempDir()
	sockPath := filepath.Join(tmpDir, "run", "driveway.sock")

	now := time.Now().UTC().Truncate(time.Second)
	ctrl := &mockController{
		status: model.StatusSnapshot{
			State:         model.StateIdle,
			AccountEmail:  "user@example.com",
			LocalRoot:     "/home/user/GoogleDrive",
			WebUIURL:      "http://127.0.0.1:8787",
			CurrentFile:   "docs/readme.md",
			ProgressDone:  3,
			ProgressTotal: 10,
			PendingCount:  7,
			LastSyncAt:    &now,
			AutostartOn:   true,
			RecentActivity: []model.ActivityEntry{
				{ID: 1, Timestamp: now, Action: "download", Path: "docs/readme.md", Detail: "ok"},
			},
		},
		cfg: model.Config{
			LocalRoot:           "/home/user/GoogleDrive",
			CredentialsPath:     "/home/user/.config/driveway/credentials.json",
			PollIntervalSec:     60,
			FullScanIntervalMin: 30,
			WorkspaceMode:       model.WorkspaceBidirectional,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      false,
			IgnorePatterns:      []string{"*.tmp", ".git"},
			DesktopNotify:       true,
		},
		authURL: "https://accounts.google.com/o/oauth2/auth?state=xyz",
		remoteFolders: []model.RemoteFolderInfo{
			{DriveID: "f1", Name: "Projects", ParentID: "root", IsShared: false, HasKids: true},
			{DriveID: "f2", Name: "SharedTeam", ParentID: "", IsShared: true, ShortcutID: "sc1", HasKids: false},
		},
		selectedFolders: []model.SelectedFolder{
			{DriveID: "f1", Name: "Projects", ParentID: "root", LocalSubdir: "Projects"},
		},
		activityResp: ActivityListResponse{
			Entries: []model.ActivityEntry{
				{ID: 10, Timestamp: now, Action: "upload", Path: "docs/report.odt", Detail: "enviado"},
			},
			Total:        42,
			AuditLogPath: "/home/user/.local/share/driveway/audit.log",
		},
	}

	_, cancel, errCh := startTestServer(t, sockPath, ctrl, NewBroadcaster())
	client := NewClient(sockPath)
	defer client.Close()

	// Verify directory permissions 0700 and socket permissions 0600.
	dirInfo, err := os.Stat(filepath.Dir(sockPath))
	if err != nil {
		t.Fatalf("stat socket dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("socket dir perm = %o, want 0700", perm)
	}
	sockInfo, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("lstat socket: %v", err)
	}
	if perm := sockInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket perm = %o, want 0600", perm)
	}

	ctx, ctxCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctxCancel()

	// Ping
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	// Status
	gotStatus, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if !reflect.DeepEqual(gotStatus, ctrl.status) {
		t.Errorf("Status mismatch:\ngot:  %+v\nwant: %+v", gotStatus, ctrl.status)
	}

	// GetConfig
	gotCfg, err := client.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig failed: %v", err)
	}
	if !reflect.DeepEqual(gotCfg, ctrl.cfg) {
		t.Errorf("GetConfig mismatch:\ngot:  %+v\nwant: %+v", gotCfg, ctrl.cfg)
	}

	// UpdateConfig
	newCfg := ctrl.cfg
	newCfg.PollIntervalSec = 120
	newCfg.WorkspaceMode = model.WorkspaceShortcut
	newCfg.ExportFormat = model.FormatOOXML
	newCfg.SyncAllMyDrive = true
	updatedCfg, err := client.UpdateConfig(ctx, newCfg)
	if err != nil {
		t.Fatalf("UpdateConfig failed: %v", err)
	}
	if !reflect.DeepEqual(updatedCfg, newCfg) {
		t.Errorf("UpdateConfig mismatch:\ngot:  %+v\nwant: %+v", updatedCfg, newCfg)
	}

	// SyncNow, Pause, Resume
	if err := client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow failed: %v", err)
	}
	if err := client.Pause(ctx); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	if err := client.Resume(ctx); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if ctrl.syncNowCalls != 1 || ctrl.pauseCalls != 1 || ctrl.resumeCalls != 1 {
		t.Errorf("unexpected sync calls: now=%d pause=%d resume=%d", ctrl.syncNowCalls, ctrl.pauseCalls, ctrl.resumeCalls)
	}

	// SaveCredentials
	rawCreds := []byte(`{"installed":{"client_id":"abc","client_secret":"secret"}}`)
	if err := client.SaveCredentials(ctx, rawCreds); err != nil {
		t.Fatalf("SaveCredentials failed: %v", err)
	}
	if string(ctrl.lastCreds) != string(rawCreds) {
		t.Errorf("SaveCredentials got %q, want %q", ctrl.lastCreds, rawCreds)
	}

	// StartAuth
	gotAuthURL, err := client.StartAuth(ctx)
	if err != nil {
		t.Fatalf("StartAuth failed: %v", err)
	}
	if gotAuthURL != ctrl.authURL {
		t.Errorf("StartAuth = %q, want %q", gotAuthURL, ctrl.authURL)
	}

	// Logout
	if err := client.Logout(ctx); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if ctrl.logoutCalls != 1 {
		t.Errorf("logoutCalls = %d, want 1", ctrl.logoutCalls)
	}

	// ListRemoteFolders (non-shared with parentID)
	gotRemote, err := client.ListRemoteFolders(ctx, "parent-123", false)
	if err != nil {
		t.Fatalf("ListRemoteFolders(false) failed: %v", err)
	}
	if !reflect.DeepEqual(gotRemote, ctrl.remoteFolders) {
		t.Errorf("ListRemoteFolders mismatch: got %+v, want %+v", gotRemote, ctrl.remoteFolders)
	}
	if ctrl.lastRemoteParentID != "parent-123" || ctrl.lastRemoteShared {
		t.Errorf("ListRemoteFolders params = (%q, %v), want (parent-123, false)", ctrl.lastRemoteParentID, ctrl.lastRemoteShared)
	}

	// ListRemoteFolders (shared=true)
	_, err = client.ListRemoteFolders(ctx, "", true)
	if err != nil {
		t.Fatalf("ListRemoteFolders(true) failed: %v", err)
	}
	if ctrl.lastRemoteParentID != "" || !ctrl.lastRemoteShared {
		t.Errorf("ListRemoteFolders params = (%q, %v), want (\"\", true)", ctrl.lastRemoteParentID, ctrl.lastRemoteShared)
	}

	// GetSelectedFolders
	gotSelected, err := client.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders failed: %v", err)
	}
	if !reflect.DeepEqual(gotSelected, ctrl.selectedFolders) {
		t.Errorf("GetSelectedFolders mismatch: got %+v, want %+v", gotSelected, ctrl.selectedFolders)
	}

	// SetSelectedFolders
	nextSelected := []model.SelectedFolder{
		{DriveID: "f1", Name: "Projects", ParentID: "root", LocalSubdir: "Projects"},
		{DriveID: "f2", Name: "SharedTeam", IsShared: true, ShortcutID: "sc1", LocalSubdir: "SharedTeam"},
	}
	if err := client.SetSelectedFolders(ctx, nextSelected, true); err != nil {
		t.Fatalf("SetSelectedFolders failed: %v", err)
	}
	if !reflect.DeepEqual(ctrl.lastSelectedFolders, nextSelected) || !ctrl.lastTrashUnselected {
		t.Errorf("SetSelectedFolders captured (%+v, %v)", ctrl.lastSelectedFolders, ctrl.lastTrashUnselected)
	}

	// ListActivity
	gotActivity, err := client.ListActivity(ctx, "upload", "report", 25, 50)
	if err != nil {
		t.Fatalf("ListActivity failed: %v", err)
	}
	if !reflect.DeepEqual(gotActivity, ctrl.activityResp) {
		t.Errorf("ListActivity mismatch:\ngot:  %+v\nwant: %+v", gotActivity, ctrl.activityResp)
	}
	if ctrl.lastActivityAction != "upload" || ctrl.lastActivityQuery != "report" || ctrl.lastActivityLimit != 25 || ctrl.lastActivityOffset != 50 {
		t.Errorf("ListActivity params = (%q, %q, %d, %d)", ctrl.lastActivityAction, ctrl.lastActivityQuery, ctrl.lastActivityLimit, ctrl.lastActivityOffset)
	}

	// SetAutostart
	if err := client.SetAutostart(ctx, true); err != nil {
		t.Fatalf("SetAutostart(true) failed: %v", err)
	}
	if !ctrl.lastAutostart {
		t.Errorf("lastAutostart = false, want true")
	}
	if err := client.SetAutostart(ctx, false); err != nil {
		t.Fatalf("SetAutostart(false) failed: %v", err)
	}
	if ctrl.lastAutostart {
		t.Errorf("lastAutostart = true, want false")
	}

	// Shutdown
	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	if ctrl.shutdownCalls != 1 {
		t.Errorf("shutdownCalls = %d, want 1", ctrl.shutdownCalls)
	}

	// Cancel server context and verify clean shutdown + socket removal.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("server Start returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server shutdown")
	}

	if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected socket file to be removed after shutdown, stat err = %v", err)
	}
}

func TestErrorPropagation(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "err.sock")

	ctrl := &mockController{
		updateConfigErr:    &APIError{StatusCode: http.StatusBadRequest, Message: "invalid poll interval"},
		syncNowErr:         errors.New("sync engine busy"),
		pauseErr:           errors.New("already paused"),
		resumeErr:          errors.New("not paused"),
		saveCredentialsErr: errors.New("malformed credentials json"),
		startAuthErr:       errors.New("missing credentials"),
		logoutErr:          errors.New("token revoke failed"),
		listRemoteErr:      errors.New("drive api unavailable"),
		getSelectedErr:     errors.New("db read error"),
		setSelectedErr:     errors.New("db write error"),
		listActivityErr:    errors.New("activity query failed"),
		setAutostartErr:    errors.New("desktop file permission denied"),
		shutdownErr:        errors.New("shutdown blocked"),
	}

	_, cancel, errCh := startTestServer(t, sockPath, ctrl, NewBroadcaster())
	defer func() {
		cancel()
		<-errCh
	}()

	client := NewClient(sockPath)
	defer client.Close()
	ctx := context.Background()

	assertAPIError := func(t *testing.T, name string, err error, wantCode int, wantMsg string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error %q, got nil", name, wantMsg)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("%s: expected *APIError, got %T (%v)", name, err, err)
		}
		if apiErr.StatusCode != wantCode {
			t.Errorf("%s: status = %d, want %d", name, apiErr.StatusCode, wantCode)
		}
		if apiErr.Error() != wantMsg {
			t.Errorf("%s: message = %q, want %q", name, apiErr.Error(), wantMsg)
		}
	}

	_, err := client.UpdateConfig(ctx, model.Config{})
	assertAPIError(t, "UpdateConfig", err, http.StatusBadRequest, "invalid poll interval")

	assertAPIError(t, "SyncNow", client.SyncNow(ctx), http.StatusInternalServerError, "sync engine busy")
	assertAPIError(t, "Pause", client.Pause(ctx), http.StatusInternalServerError, "already paused")
	assertAPIError(t, "Resume", client.Resume(ctx), http.StatusInternalServerError, "not paused")
	assertAPIError(t, "SaveCredentials", client.SaveCredentials(ctx, []byte("{}")), http.StatusInternalServerError, "malformed credentials json")

	_, err = client.StartAuth(ctx)
	assertAPIError(t, "StartAuth", err, http.StatusInternalServerError, "missing credentials")

	assertAPIError(t, "Logout", client.Logout(ctx), http.StatusInternalServerError, "token revoke failed")

	_, err = client.ListRemoteFolders(ctx, "root", false)
	assertAPIError(t, "ListRemoteFolders", err, http.StatusInternalServerError, "drive api unavailable")

	_, err = client.GetSelectedFolders(ctx)
	assertAPIError(t, "GetSelectedFolders", err, http.StatusInternalServerError, "db read error")

	assertAPIError(t, "SetSelectedFolders", client.SetSelectedFolders(ctx, nil, false), http.StatusInternalServerError, "db write error")
	_, err = client.ListActivity(ctx, "", "", 0, 0)
	assertAPIError(t, "ListActivity", err, http.StatusInternalServerError, "activity query failed")
	assertAPIError(t, "SetAutostart", client.SetAutostart(ctx, true), http.StatusInternalServerError, "desktop file permission denied")
	assertAPIError(t, "Shutdown", client.Shutdown(ctx), http.StatusInternalServerError, "shutdown blocked")
}

func TestHandlerBadRequestsAndNilSlices(t *testing.T) {
	ctrl := &mockController{} // nil slices for remoteFolders and selectedFolders
	srv := NewServer("", ctrl, NewBroadcaster())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Invalid shared query parameter
	resp, err := http.Get(ts.URL + "/v1/folders/remote?shared=notabool")
	if err != nil {
		t.Fatalf("GET invalid shared: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("invalid shared status = %d, want 400", resp.StatusCode)
	}

	// Malformed JSON body
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/config", strings.NewReader("{bad json"))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT bad json: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad json status = %d, want 400", resp.StatusCode)
	}

	// Invalid limit and offset query parameters (non-numeric and negative)
	for _, path := range []string{
		"/v1/activity?limit=abc",
		"/v1/activity?offset=xyz",
		"/v1/activity?limit=-1",
		"/v1/activity?offset=-5",
	} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", path, resp.StatusCode)
		}
	}

	// Excessively large limit and offset are capped to safe bounds
	resp, err = http.Get(ts.URL + "/v1/activity?limit=5000&offset=200000")
	if err != nil {
		t.Fatalf("GET /v1/activity capped: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/activity capped status = %d, want 200", resp.StatusCode)
	}
	if ctrl.lastActivityLimit != maxActivityLimit || ctrl.lastActivityOffset != maxActivityOffset {
		t.Errorf("capped params = (limit=%d, offset=%d), want (%d, %d)",
			ctrl.lastActivityLimit, ctrl.lastActivityOffset, maxActivityLimit, maxActivityOffset)
	}

	// Trailing tokens after JSON body are rejected
	reqTrailing, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/autostart", strings.NewReader(`{"enabled":true} {"extra":1}`))
	resp, err = http.DefaultClient.Do(reqTrailing)
	if err != nil {
		t.Fatalf("POST trailing JSON: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("trailing JSON status = %d, want 400", resp.StatusCode)
	}

	// Nil slices serialize as [] rather than null
	for _, path := range []string{"/v1/folders/remote", "/v1/folders/selected"} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		srv.Handler().ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		if body := strings.TrimSpace(rec.Body.String()); body != "[]" {
			t.Errorf("GET %s body = %q, want \"[]\"", path, body)
		}
	}

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/v1/activity", nil)
	srv.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/activity status = %d, want 200", rec.Code)
	}
	if body := strings.TrimSpace(rec.Body.String()); !strings.Contains(body, `"entries":[]`) {
		t.Errorf("GET /v1/activity body = %q, want non-null empty entries []", body)
	}
}

func TestStaleSocketCleanup(t *testing.T) {
	t.Run("dead unix socket inode", func(t *testing.T) {
		sockPath := filepath.Join(t.TempDir(), "stale.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("create stale unix socket: %v", err)
		}
		// Keep the socket file on disk after closing the listener to simulate a crashed daemon.
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		if err := ln.Close(); err != nil {
			t.Fatalf("close stale listener: %v", err)
		}

		if _, err := os.Lstat(sockPath); err != nil {
			t.Fatalf("expected stale socket file to exist: %v", err)
		}

		_, cancel, errCh := startTestServer(t, sockPath, &mockController{}, NewBroadcaster())
		defer func() {
			cancel()
			<-errCh
		}()

		client := NewClient(sockPath)
		defer client.Close()
		if err := client.Ping(context.Background()); err != nil {
			t.Fatalf("Ping after stale socket cleanup failed: %v", err)
		}
	})

	t.Run("stale regular file", func(t *testing.T) {
		sockPath := filepath.Join(t.TempDir(), "stale-file.sock")
		if err := os.WriteFile(sockPath, []byte("stale"), 0o600); err != nil {
			t.Fatalf("write stale file: %v", err)
		}

		_, cancel, errCh := startTestServer(t, sockPath, &mockController{}, NewBroadcaster())
		defer func() {
			cancel()
			<-errCh
		}()

		client := NewClient(sockPath)
		defer client.Close()
		if err := client.Ping(context.Background()); err != nil {
			t.Fatalf("Ping after stale file cleanup failed: %v", err)
		}
	})
}

func TestActiveSocketRejection(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "active.sock")
	ctrl := &mockController{
		status: model.StatusSnapshot{State: model.StateIdle, AccountEmail: "live@example.com"},
	}

	_, cancel1, errCh1 := startTestServer(t, sockPath, ctrl, NewBroadcaster())
	defer func() {
		cancel1()
		<-errCh1
	}()

	// Attempt to start a second server on the exact same live socket.
	srv2 := NewServer(sockPath, ctrl, NewBroadcaster())
	err := srv2.Start(context.Background())
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second server Start err = %v, want wrapping ErrAlreadyRunning", err)
	}

	// Ensure the first server is still completely healthy and its socket was not deleted.
	client := NewClient(sockPath)
	defer client.Close()
	st, err := client.Status(context.Background())
	if err != nil {
		t.Fatalf("live server Status after rejected second server failed: %v", err)
	}
	if st.AccountEmail != "live@example.com" {
		t.Errorf("live server email = %q, want live@example.com", st.AccountEmail)
	}
}

func TestSSEMultipleConcurrentSubscribers(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "sse.sock")
	hub := NewBroadcaster()
	ctrl := &mockController{
		status: model.StatusSnapshot{
			State:        model.StateIdle,
			AccountEmail: "sse@example.com",
		},
	}

	_, cancelSrv, errCh := startTestServer(t, sockPath, ctrl, hub)
	client := NewClient(sockPath)
	defer client.Close()

	const numSubs = 3
	subCtxs := make([]context.Context, numSubs)
	subCancels := make([]context.CancelFunc, numSubs)
	subChs := make([]<-chan Event, numSubs)

	for i := 0; i < numSubs; i++ {
		subCtxs[i], subCancels[i] = context.WithCancel(context.Background())
		ch, err := client.SubscribeEvents(subCtxs[i])
		if err != nil {
			t.Fatalf("subscriber %d failed to connect: %v", i, err)
		}
		subChs[i] = ch
	}

	readEvent := func(t *testing.T, ch <-chan Event, label string) Event {
		t.Helper()
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("%s: channel closed unexpectedly", label)
			}
			return ev
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: timed out waiting for event", label)
			return Event{}
		}
	}

	// Every subscriber should immediately receive the initial status event.
	for i := 0; i < numSubs; i++ {
		ev := readEvent(t, subChs[i], fmt.Sprintf("sub-%d initial", i))
		if ev.Type != EventTypeStatus || ev.Status == nil || ev.Status.AccountEmail != "sse@example.com" {
			t.Fatalf("sub-%d unexpected initial event: %+v", i, ev)
		}
	}

	// Publish a status event and an activity event.
	syncingStatus := model.StatusSnapshot{
		State:         model.StateSyncing,
		CurrentFile:   "report.odt",
		ProgressDone:  1,
		ProgressTotal: 5,
	}
	activity := model.ActivityEntry{
		ID:        42,
		Timestamp: time.Now().UTC().Truncate(time.Second),
		Action:    "upload",
		Path:      "report.odt",
		Detail:    "uploaded revision 2",
	}

	hub.Publish(Event{Type: EventTypeStatus, Status: &syncingStatus})
	hub.Publish(Event{Type: EventTypeActivity, Activity: &activity})

	for i := 0; i < numSubs; i++ {
		ev1 := readEvent(t, subChs[i], fmt.Sprintf("sub-%d status", i))
		if ev1.Type != EventTypeStatus || ev1.Status == nil || ev1.Status.CurrentFile != "report.odt" {
			t.Errorf("sub-%d unexpected status event: %+v", i, ev1)
		}
		ev2 := readEvent(t, subChs[i], fmt.Sprintf("sub-%d activity", i))
		if ev2.Type != EventTypeActivity || ev2.Activity == nil || ev2.Activity.ID != 42 || ev2.Activity.Action != "upload" {
			t.Errorf("sub-%d unexpected activity event: %+v", i, ev2)
		}
	}

	// Cancel subscriber 0 and confirm its channel closes promptly.
	subCancels[0]()
	select {
	case _, ok := <-subChs[0]:
		if ok {
			t.Errorf("expected sub-0 channel to be closed after cancel")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for sub-0 channel to close")
	}

	// Subscribers 1 and 2 continue receiving events.
	idleStatus := model.StatusSnapshot{State: model.StateIdle, PendingCount: 0}
	hub.Publish(Event{Type: EventTypeStatus, Status: &idleStatus})
	for i := 1; i < numSubs; i++ {
		ev := readEvent(t, subChs[i], fmt.Sprintf("sub-%d post-cancel", i))
		if ev.Type != EventTypeStatus || ev.Status == nil || ev.Status.State != model.StateIdle {
			t.Errorf("sub-%d unexpected post-cancel event: %+v", i, ev)
		}
	}

	// Shut down server while subscribers 1 and 2 are still open; server must exit cleanly without hanging.
	cancelSrv()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("server shutdown error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server hung during shutdown with active SSE clients")
	}

	for i := 1; i < numSubs; i++ {
		select {
		case _, ok := <-subChs[i]:
			if ok {
				t.Errorf("expected sub-%d channel to close after server shutdown", i)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for sub-%d channel to close after server shutdown", i)
		}
		subCancels[i]()
	}
}

func TestBroadcasterSlowConsumerAndConcurrency(t *testing.T) {
	hub := NewBroadcaster()

	slowCh, slowCancel := hub.Subscribe()
	defer slowCancel()

	// Publish far more events than buffer capacity without reading slowCh.
	total := defaultSubscriberBuffer * 4
	for i := 0; i < total; i++ {
		id := int64(i)
		hub.Publish(Event{
			Type:     EventTypeActivity,
			Activity: &model.ActivityEntry{ID: id, Path: fmt.Sprintf("file-%d", i)},
		})
	}

	// Slow consumer should have the latest defaultSubscriberBuffer events without blocking Publish.
	var received []int64
	for len(slowCh) > 0 {
		ev := <-slowCh
		received = append(received, ev.Activity.ID)
	}
	if len(received) != defaultSubscriberBuffer {
		t.Fatalf("slow consumer received %d events, want %d", len(received), defaultSubscriberBuffer)
	}
	if received[len(received)-1] != int64(total-1) {
		t.Errorf("last received ID = %d, want %d", received[len(received)-1], total-1)
	}

	// Double cancel must be idempotent.
	slowCancel()
	slowCancel()

	// Concurrent subscribe/publish/cancel stress test for -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				ch, cancel := hub.Subscribe()
				hub.Publish(Event{
					Type:     EventTypeActivity,
					Activity: &model.ActivityEntry{ID: int64(worker*100 + i)},
				})
				select {
				case <-ch:
				default:
				}
				cancel()
			}
		}(g)
	}
	wg.Wait()
}

type mockAccountController struct {
	mockController

	accounts           []model.AccountStatus
	removedAccountID   string
	syncedAccountID    string
	pausedAccountID    string
	resumedAccountID   string
	lastSyncSettingsID string
	lastSyncAll        bool
	lastSyncRoot       bool
	lastAcctFolderID   string
	lastAcctActivityID string
}

func (m *mockAccountController) ListAccounts(context.Context) []model.AccountStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]model.AccountStatus(nil), m.accounts...)
}

func (m *mockAccountController) RemoveAccount(_ context.Context, accountID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removedAccountID = accountID
	return nil
}

func (m *mockAccountController) SyncAccount(_ context.Context, accountID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncedAccountID = accountID
	return nil
}

func (m *mockAccountController) PauseAccount(_ context.Context, accountID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pausedAccountID = accountID
	return nil
}

func (m *mockAccountController) ResumeAccount(_ context.Context, accountID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resumedAccountID = accountID
	return nil
}

func (m *mockAccountController) ListAccountRemoteFolders(_ context.Context, accountID, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastAcctFolderID = accountID
	m.lastRemoteParentID = parentID
	m.lastRemoteShared = shared
	return m.remoteFolders, nil
}

func (m *mockAccountController) GetAccountSelectedFolders(_ context.Context, accountID string) ([]model.SelectedFolder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastAcctFolderID = accountID
	return m.selectedFolders, nil
}

func (m *mockAccountController) SetAccountSelectedFolders(_ context.Context, accountID string, folders []model.SelectedFolder, trashUnselected bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastAcctFolderID = accountID
	m.lastSelectedFolders = append([]model.SelectedFolder(nil), folders...)
	m.lastTrashUnselected = trashUnselected
	return nil
}

func (m *mockAccountController) UpdateAccountSyncSettings(_ context.Context, accountID string, syncAllMyDrive, syncRootFiles bool) (model.AccountStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastSyncSettingsID = accountID
	m.lastSyncAll = syncAllMyDrive
	m.lastSyncRoot = syncRootFiles
	return model.AccountStatus{
		ID:             accountID,
		Email:          "acct@example.com",
		State:          model.StateIdle,
		SyncAllMyDrive: syncAllMyDrive,
		SyncRootFiles:  syncRootFiles,
	}, nil
}

func (m *mockAccountController) ListAccountActivity(_ context.Context, accountID, action, query string, limit, offset int) (ActivityListResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastAcctActivityID = accountID
	m.lastActivityAction = action
	m.lastActivityQuery = query
	m.lastActivityLimit = limit
	m.lastActivityOffset = offset
	return m.activityResp, nil
}

func TestMultiAccountEndpointsAndFallback(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "multi.sock")
	ctrl := &mockAccountController{
		mockController: mockController{
			authURL: "https://accounts.google.com/o/oauth2/auth?state=multi",
			remoteFolders: []model.RemoteFolderInfo{
				{DriveID: "f1", Name: "Work", ParentID: "root"},
			},
			selectedFolders: []model.SelectedFolder{
				{DriveID: "f1", Name: "Work", LocalSubdir: "Work", Recursive: true},
			},
			activityResp: ActivityListResponse{
				Entries: []model.ActivityEntry{{ID: 1, AccountEmail: "a@example.com", Action: "download", Path: "a.txt"}},
				Total:   1,
			},
		},
		accounts: []model.AccountStatus{
			{ID: "a-example-com", Email: "a@example.com", State: model.StateIdle, SyncRootFiles: true},
			{ID: "b-example-com", Email: "b@example.com", State: model.StatePaused},
		},
	}

	_, cancel, errCh := startTestServer(t, sockPath, ctrl, NewBroadcaster())
	defer func() {
		cancel()
		<-errCh
	}()

	client := NewClient(sockPath)
	defer client.Close()
	ctx := context.Background()

	// GET /v1/accounts
	accts, err := client.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("ListAccounts failed: %v", err)
	}
	if len(accts) != 2 || accts[0].ID != "a-example-com" || accts[1].State != model.StatePaused {
		t.Fatalf("unexpected accounts: %+v", accts)
	}

	// POST /v1/accounts/auth/start
	resp, err := client.httpClient.Post(ipcBaseURL+"/v1/accounts/auth/start", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /v1/accounts/auth/start failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/accounts/auth/start status = %d, want 200", resp.StatusCode)
	}

	// POST /v1/accounts/{id}/sync, pause, resume
	if err := client.SyncAccount(ctx, "a-example-com"); err != nil {
		t.Fatalf("SyncAccount failed: %v", err)
	}
	if ctrl.syncedAccountID != "a-example-com" {
		t.Errorf("syncedAccountID = %q, want a-example-com", ctrl.syncedAccountID)
	}
	if err := client.PauseAccount(ctx, "b-example-com"); err != nil {
		t.Fatalf("PauseAccount failed: %v", err)
	}
	if ctrl.pausedAccountID != "b-example-com" {
		t.Errorf("pausedAccountID = %q, want b-example-com", ctrl.pausedAccountID)
	}
	if err := client.ResumeAccount(ctx, "b-example-com"); err != nil {
		t.Fatalf("ResumeAccount failed: %v", err)
	}
	if ctrl.resumedAccountID != "b-example-com" {
		t.Errorf("resumedAccountID = %q, want b-example-com", ctrl.resumedAccountID)
	}

	// Query param ?account= on /v1/sync/*
	if err := client.doJSON(ctx, http.MethodPost, "/v1/sync/now?account=a-example-com", nil, nil); err != nil {
		t.Fatalf("POST /v1/sync/now?account=... failed: %v", err)
	}
	if err := client.doJSON(ctx, http.MethodPost, "/v1/sync/pause?account=a-example-com", nil, nil); err != nil {
		t.Fatalf("POST /v1/sync/pause?account=... failed: %v", err)
	}
	if err := client.doJSON(ctx, http.MethodPost, "/v1/sync/resume?account=a-example-com", nil, nil); err != nil {
		t.Fatalf("POST /v1/sync/resume?account=... failed: %v", err)
	}

	// PUT /v1/accounts/{id}/sync-settings
	updatedAcct, err := client.UpdateAccountSyncSettings(ctx, "a-example-com", false, true)
	if err != nil {
		t.Fatalf("UpdateAccountSyncSettings failed: %v", err)
	}
	if ctrl.lastSyncSettingsID != "a-example-com" || ctrl.lastSyncAll || !ctrl.lastSyncRoot || !updatedAcct.SyncRootFiles {
		t.Errorf("unexpected sync settings update: %+v", updatedAcct)
	}

	// ?account= on folders & activity
	if _, err := client.ListAccountRemoteFolders(ctx, "a-example-com", "root", false); err != nil {
		t.Fatalf("ListAccountRemoteFolders failed: %v", err)
	}
	if ctrl.lastAcctFolderID != "a-example-com" {
		t.Errorf("lastAcctFolderID = %q, want a-example-com", ctrl.lastAcctFolderID)
	}
	if _, err := client.GetAccountSelectedFolders(ctx, "b-example-com"); err != nil {
		t.Fatalf("GetAccountSelectedFolders failed: %v", err)
	}
	if ctrl.lastAcctFolderID != "b-example-com" {
		t.Errorf("lastAcctFolderID = %q, want b-example-com", ctrl.lastAcctFolderID)
	}
	if err := client.SetAccountSelectedFolders(ctx, "a-example-com", ctrl.selectedFolders, true); err != nil {
		t.Fatalf("SetAccountSelectedFolders failed: %v", err)
	}
	if ctrl.lastAcctFolderID != "a-example-com" || !ctrl.lastTrashUnselected {
		t.Errorf("SetAccountSelectedFolders mismatch")
	}
	if _, err := client.ListAccountActivity(ctx, "a-example-com", "download", "a", 5, 0); err != nil {
		t.Fatalf("ListAccountActivity failed: %v", err)
	}
	if ctrl.lastAcctActivityID != "a-example-com" {
		t.Errorf("lastAcctActivityID = %q, want a-example-com", ctrl.lastAcctActivityID)
	}

	// DELETE /v1/accounts/{id}
	if err := client.RemoveAccount(ctx, "b-example-com"); err != nil {
		t.Fatalf("RemoveAccount failed: %v", err)
	}
	if ctrl.removedAccountID != "b-example-com" {
		t.Errorf("removedAccountID = %q, want b-example-com", ctrl.removedAccountID)
	}

	// Verify non-AccountController fallback returns 501 for account-specific calls.
	legacySrv := NewServer("", &mockController{}, NewBroadcaster())
	ts := httptest.NewServer(legacySrv.Handler())
	defer ts.Close()
	r, err := http.Get(ts.URL + "/v1/folders/selected?account=foo")
	if err != nil {
		t.Fatalf("GET legacy fallback: %v", err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusNotImplemented {
		t.Errorf("legacy ?account= status = %d, want 501", r.StatusCode)
	}
}

func TestServerDoubleStartAndSymlinkSocketDirRejected(t *testing.T) {
	t.Run("double start returns error", func(t *testing.T) {
		sockPath := filepath.Join(t.TempDir(), "double.sock")
		srv, cancel, errCh := startTestServer(t, sockPath, &mockController{}, NewBroadcaster())
		defer func() {
			cancel()
			<-errCh
		}()

		if err := srv.Start(context.Background()); err == nil {
			t.Fatal("expected second Server.Start call to fail")
		}
	})

	t.Run("symlink socket parent dir is rejected", func(t *testing.T) {
		base := t.TempDir()
		realDir := filepath.Join(base, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatalf("mkdir real: %v", err)
		}
		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		srv := NewServer(filepath.Join(linkDir, "driveway.sock"), &mockController{}, NewBroadcaster())
		if err := srv.Start(context.Background()); err == nil {
			_ = srv.Close()
			t.Fatal("expected Start to reject symlink socket parent directory")
		}
	})
}

type mockFullSyncController struct {
	mockAccountController
	fullCalls []string
}

func (m *mockFullSyncController) FullSyncAccount(_ context.Context, accountID string) error {
	m.fullCalls = append(m.fullCalls, accountID)
	return nil
}

func TestServerFullSyncQueryDispatch(t *testing.T) {
	ctrl := &mockFullSyncController{}
	srv := NewServer(filepath.Join(t.TempDir(), "s.sock"), ctrl, NewBroadcaster())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, path := range []string{"/v1/sync/now?full=true", "/v1/accounts/alice/sync?full=true"} {
		resp, err := http.Post(ts.URL+path, "application/json", nil)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s status = %d, want 200", path, resp.StatusCode)
		}
	}

	if len(ctrl.fullCalls) != 2 || ctrl.fullCalls[0] != "" || ctrl.fullCalls[1] != "alice" {
		t.Fatalf("unexpected FullSyncAccount calls: %v", ctrl.fullCalls)
	}
}

type mockImportController struct {
	mockAccountController
	lastAccount string
	lastReq     model.ImportRequest
	report      model.ImportReport
	err         error
}

func (m *mockImportController) ImportAccountLocal(_ context.Context, accountID string, req model.ImportRequest) (model.ImportReport, error) {
	m.lastAccount = accountID
	m.lastReq = req
	return m.report, m.err
}

func TestServerAndClientImportLocal(t *testing.T) {
	ctrl := &mockImportController{
		report: model.ImportReport{
			AccountEmail:     "alice@example.com",
			TargetFolderName: "Projetos",
			MovedCount:       3,
			BytesSaved:       4096,
			Applied:          true,
		},
	}
	sockPath := filepath.Join(t.TempDir(), "import.sock")
	srv, cancel, errCh := startTestServer(t, sockPath, ctrl, NewBroadcaster())
	defer func() {
		cancel()
		<-errCh
		_ = srv.Close()
	}()

	client := NewClient(sockPath)
	defer client.Close()

	req := model.ImportRequest{
		SourceDir:      "/tmp/insync",
		TargetPath:     "Projetos",
		Apply:          true,
		SelectFolder:   true,
		CleanEmptyDirs: true,
	}
	got, err := client.ImportAccountLocal(context.Background(), "alice-example-com", req)
	if err != nil {
		t.Fatalf("ImportAccountLocal failed: %v", err)
	}
	if ctrl.lastAccount != "alice-example-com" || ctrl.lastReq != req {
		t.Fatalf("unexpected server args: account=%q req=%+v", ctrl.lastAccount, ctrl.lastReq)
	}
	if !reflect.DeepEqual(got, ctrl.report) {
		t.Fatalf("report = %+v, want %+v", got, ctrl.report)
	}

	// Controller without ImportController must return 501.
	legacySrv := NewServer("", &mockController{}, NewBroadcaster())
	ts := httptest.NewServer(legacySrv.Handler())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/v1/import", "application/json", strings.NewReader(`{"source_dir":"/tmp/x"}`))
	if err != nil {
		t.Fatalf("POST /v1/import legacy: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("legacy POST /v1/import status = %d, want 501", resp.StatusCode)
	}
}

type mockFolderConflictController struct {
	mockAccountController
	lastAccount  string
	lastConflict string
	lastAction   model.FolderConflictAction
	lastNewName  string
	err          error
}

func (m *mockFolderConflictController) ResolveAccountFolderConflict(_ context.Context, accountID, conflictID string, action model.FolderConflictAction, newName string) error {
	m.lastAccount = accountID
	m.lastConflict = conflictID
	m.lastAction = action
	m.lastNewName = newName
	return m.err
}

func TestServerResolveFolderConflictRoutes(t *testing.T) {
	ctrl := &mockFolderConflictController{}
	srv := NewServer("", ctrl, NewBroadcaster())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/accounts/alice/folder-conflicts/c-123/resolve", "application/json",
		strings.NewReader(`{"action":"rename_local","new_name":"Fotos (local)"}`))
	if err != nil {
		t.Fatalf("POST account folder conflict resolve: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ctrl.lastAccount != "alice" || ctrl.lastConflict != "c-123" || ctrl.lastAction != model.FolderConflictRenameLocal || ctrl.lastNewName != "Fotos (local)" {
		t.Fatalf("unexpected controller args: account=%q conflict=%q action=%q newName=%q",
			ctrl.lastAccount, ctrl.lastConflict, ctrl.lastAction, ctrl.lastNewName)
	}

	resp2, err := http.Post(ts.URL+"/v1/folder-conflicts/c-456/resolve", "application/json",
		strings.NewReader(`{"action":"sync_existing"}`))
	if err != nil {
		t.Fatalf("POST primary folder conflict resolve: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp2.StatusCode)
	}
	if ctrl.lastAccount != "" || ctrl.lastConflict != "c-456" || ctrl.lastAction != model.FolderConflictSyncExisting {
		t.Fatalf("unexpected primary controller args: account=%q conflict=%q action=%q",
			ctrl.lastAccount, ctrl.lastConflict, ctrl.lastAction)
	}
}
