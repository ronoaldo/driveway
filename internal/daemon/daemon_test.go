package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/auth"
	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/daemon"
	"github.com/ronoaldo/driveway/internal/ipc"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

func tempPaths(t *testing.T) config.Paths {
	t.Helper()
	base := t.TempDir()
	cfgDir := filepath.Join(base, "config", "driveway")
	dataDir := filepath.Join(base, "data", "driveway")
	runDir := filepath.Join(base, "run", "driveway")
	return config.Paths{
		ConfigDir:       cfgDir,
		DataDir:         dataDir,
		RuntimeDir:      runDir,
		ConfigFile:      filepath.Join(cfgDir, "config.json"),
		TokenFile:       filepath.Join(cfgDir, "token.json"),
		CredentialsFile: filepath.Join(cfgDir, "credentials.json"),
		DBFile:          filepath.Join(dataDir, "state.db"),
		SocketFile:      filepath.Join(runDir, "driveway.sock"),
	}
}

func startTestDaemon(t *testing.T, opts daemon.Options) (*daemon.Daemon, context.CancelFunc, <-chan error) {
	t.Helper()
	d, err := daemon.New(opts)
	if err != nil {
		t.Fatalf("daemon.New failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Start(ctx)
	}()

	select {
	case <-d.Ready():
	case err := <-errCh:
		cancel()
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for daemon Ready()")
	}

	return d, cancel, errCh
}

func waitDaemonStop(t *testing.T, errCh <-chan error) {
	t.Helper()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("daemon exited with unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for daemon shutdown")
	}
}

func TestDaemonLifecycleIPCWebUIAndControls(t *testing.T) {
	paths := tempPaths(t)
	localRoot := filepath.Join(t.TempDir(), "Drive")
	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save initial config: %v", err)
	}

	fake := fakedrive.NewServer()
	defer fake.Close()

	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		ExecPath:                  "/usr/bin/driveway",
		DriveBaseURL:              fake.URL() + "/drive/v3",
		DriveUploadURL:            fake.URL() + "/upload/drive/v3",
		TrashDataHome:             filepath.Join(t.TempDir(), "trash"),
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer cancel()

	// Verify Web UI is listening and authenticated entry URL works.
	webURL := d.WebUIURL()
	if !strings.HasPrefix(webURL, "http://127.0.0.1:") || !strings.Contains(webURL, d.WebUIToken()) {
		t.Fatalf("unexpected WebUIURL=%q token=%q", webURL, d.WebUIToken())
	}
	httpClient := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := httpClient.Get(webURL)
	if err != nil {
		t.Fatalf("GET WebUIURL failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected Web UI auth status: %d", resp.StatusCode)
	}

	// Verify IPC client connectivity.
	client := ipc.NewClient(d.SocketPath())
	defer client.Close()

	ctx, ctxCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctxCancel()

	if err := client.Ping(ctx); err != nil {
		t.Fatalf("IPC Ping failed: %v", err)
	}

	// Unauthenticated status & SyncNow error.
	snap, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if snap.State != model.StateUnauth {
		t.Fatalf("expected StateUnauth, got %q", snap.State)
	}
	if snap.WebUIURL != webURL {
		t.Fatalf("expected WebUIURL %q, got %q", webURL, snap.WebUIURL)
	}
	if snap.LocalRoot != localRoot {
		t.Fatalf("expected LocalRoot %q, got %q", localRoot, snap.LocalRoot)
	}
	if err := client.SyncNow(ctx); err == nil {
		t.Fatalf("expected SyncNow to fail when unauthenticated")
	}

	// Config read & update.
	gotCfg, err := client.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig failed: %v", err)
	}
	if gotCfg.LocalRoot != localRoot {
		t.Fatalf("expected config local_root %q, got %q", localRoot, gotCfg.LocalRoot)
	}

	gotCfg.PollIntervalSec = 45
	gotCfg.ExportFormat = model.FormatOOXML
	updatedCfg, err := client.UpdateConfig(ctx, gotCfg)
	if err != nil {
		t.Fatalf("UpdateConfig failed: %v", err)
	}
	if updatedCfg.PollIntervalSec != 45 || updatedCfg.ExportFormat != model.FormatOOXML {
		t.Fatalf("unexpected updated config: %+v", updatedCfg)
	}

	// Pause & Resume (engine tracks paused flag even before authentication).
	if err := client.Pause(ctx); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	if !d.Engine().IsPaused() {
		t.Fatalf("expected engine to be paused after Pause")
	}

	if err := client.Resume(ctx); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if d.Engine().IsPaused() {
		t.Fatalf("expected engine not paused after Resume")
	}

	// Autostart enable & disable (isolated in temp dir, systemctl disabled).
	if err := client.SetAutostart(ctx, true); err != nil {
		t.Fatalf("SetAutostart(true) failed: %v", err)
	}
	snap, err = client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after SetAutostart(true) failed: %v", err)
	}
	if !snap.AutostartOn {
		t.Fatalf("expected AutostartOn=true after enabling")
	}

	if err := client.SetAutostart(ctx, false); err != nil {
		t.Fatalf("SetAutostart(false) failed: %v", err)
	}
	snap, err = client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after SetAutostart(false) failed: %v", err)
	}
	if snap.AutostartOn {
		t.Fatalf("expected AutostartOn=false after disabling")
	}

	// Clean Shutdown over IPC.
	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("IPC Shutdown failed: %v", err)
	}
	waitDaemonStop(t, errCh)
}

func TestDaemonStartupWithExistingTokenSyncAndLogout(t *testing.T) {
	paths := tempPaths(t)
	localRoot := filepath.Join(t.TempDir(), "Drive")
	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	cfg.SyncAllMyDrive = false
	cfg.PollIntervalSec = 60
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	fake := fakedrive.NewServer()
	defer fake.Close()
	fake.SetAccountEmail("usuario@exemplo.com")
	fake.SetRequiredBearer("valid-access-token")

	folder := fake.AddFolder("Projetos", "root")
	fake.AddFile("notas.txt", folder.ID, "text/plain", []byte("olá mundo"))

	// Pre-seed valid credentials and token before starting daemon.
	rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"http://127.0.0.1/auth","token_uri":"http://127.0.0.1/token"}}`)
	if _, err := auth.SaveCredentials(paths.CredentialsFile, rawCreds); err != nil {
		t.Fatalf("save creds: %v", err)
	}
	if err := auth.SaveToken(paths.TokenFile, &auth.Token{
		AccessToken:  "valid-access-token",
		RefreshToken: "valid-refresh-token",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("save token: %v", err)
	}

	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		DriveBaseURL:              fake.URL() + "/drive/v3",
		DriveUploadURL:            fake.URL() + "/upload/drive/v3",
		TrashDataHome:             filepath.Join(t.TempDir(), "trash"),
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer func() {
		cancel()
		waitDaemonStop(t, errCh)
	}()

	client := ipc.NewClient(d.SocketPath())
	defer client.Close()

	ctx, ctxCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctxCancel()

	snap, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if snap.AccountEmail != "usuario@exemplo.com" {
		t.Fatalf("expected AccountEmail=usuario@exemplo.com, got %q", snap.AccountEmail)
	}
	if snap.State == model.StateUnauth {
		t.Fatalf("expected authenticated state, got %q", snap.State)
	}

	// Verify account_email was cached in state_kv.
	cachedEmail, ok, err := d.Store().GetKV(ctx, "account_email")
	if err != nil || !ok || cachedEmail != "usuario@exemplo.com" {
		t.Fatalf("expected cached account_email=usuario@exemplo.com, got (%q, %v, %v)", cachedEmail, ok, err)
	}

	// List remote folders & select "Projetos".
	remoteFolders, err := client.ListRemoteFolders(ctx, "", false)
	if err != nil {
		t.Fatalf("ListRemoteFolders failed: %v", err)
	}
	if len(remoteFolders) != 1 || remoteFolders[0].DriveID != folder.ID {
		t.Fatalf("unexpected remote folders: %+v", remoteFolders)
	}

	sel := []model.SelectedFolder{{
		DriveID:     folder.ID,
		Name:        folder.Name,
		ParentID:    "root",
		LocalSubdir: folder.Name,
	}}
	if err := client.SetSelectedFolders(ctx, sel, false); err != nil {
		t.Fatalf("SetSelectedFolders failed: %v", err)
	}

	gotSel, err := client.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders failed: %v", err)
	}
	if len(gotSel) != 1 || gotSel[0].DriveID != folder.ID {
		t.Fatalf("unexpected selected folders: %+v", gotSel)
	}

	if err := client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow failed: %v", err)
	}

	// Wait for local file to appear from sync under account-scoped Drive directory.
	targetFile := filepath.Join(localRoot, "usuario@exemplo.com", "Drive", "Projetos", "notas.txt")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(targetFile); err == nil && string(data) == "olá mundo" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	data, err := os.ReadFile(targetFile)
	if err != nil || string(data) != "olá mundo" {
		t.Fatalf("expected synced file %s with 'olá mundo', got data=%q err=%v", targetFile, string(data), err)
	}

	// Pause & Resume while authenticated transitions State to StatePaused.
	if err := client.Pause(ctx); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	snap, err = client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after Pause failed: %v", err)
	}
	if snap.State != model.StatePaused {
		t.Fatalf("expected StatePaused while authenticated, got %q", snap.State)
	}
	if err := client.Resume(ctx); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}

	// Logout clears token, cached email, and returns to unauthenticated state.
	if err := client.Logout(ctx); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	snap, err = client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after Logout failed: %v", err)
	}
	if snap.State != model.StateUnauth || snap.AccountEmail != "" {
		t.Fatalf("expected unauthenticated empty email after Logout, got state=%q email=%q", snap.State, snap.AccountEmail)
	}
	if _, ok, err := d.Store().GetKV(ctx, "account_email"); err != nil || ok {
		t.Fatalf("expected account_email deleted from store, got ok=%v err=%v", ok, err)
	}
}

func TestDaemonAuditLogAndListActivityIPC(t *testing.T) {
	paths := tempPaths(t)
	// Leave paths.AuditLogFile empty to verify resolvePaths defaults it under DataDir.
	localRoot := filepath.Join(t.TempDir(), "Drive")
	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	cfg.SyncAllMyDrive = true
	cfg.PollIntervalSec = 60
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	fake := fakedrive.NewServer()
	defer fake.Close()
	fake.SetAccountEmail("audit@exemplo.com")
	fake.SetRequiredBearer("audit-access-token")
	fake.AddFile("relatorio.txt", "root", "text/plain", []byte("dados de auditoria"))

	rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"http://127.0.0.1/auth","token_uri":"http://127.0.0.1/token"}}`)
	if _, err := auth.SaveCredentials(paths.CredentialsFile, rawCreds); err != nil {
		t.Fatalf("save creds: %v", err)
	}
	if err := auth.SaveToken(paths.TokenFile, &auth.Token{
		AccessToken:  "audit-access-token",
		RefreshToken: "audit-refresh-token",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("save token: %v", err)
	}

	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		DriveBaseURL:              fake.URL() + "/drive/v3",
		DriveUploadURL:            fake.URL() + "/upload/drive/v3",
		TrashDataHome:             filepath.Join(t.TempDir(), "trash"),
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer func() {
		cancel()
		waitDaemonStop(t, errCh)
	}()

	client := ipc.NewClient(d.SocketPath())
	defer client.Close()

	ctx, ctxCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctxCancel()

	if err := client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow failed: %v", err)
	}

	wantAuditPath := filepath.Join(paths.DataDir, "audit.log")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(wantAuditPath)
		if err == nil && strings.Contains(string(raw), "relatorio.txt") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	info, err := os.Stat(wantAuditPath)
	if err != nil {
		t.Fatalf("stat audit.log: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("audit.log perm = %#o, want 0600", perm)
	}

	auditBytes, err := os.ReadFile(wantAuditPath)
	if err != nil {
		t.Fatalf("read audit.log: %v", err)
	}
	if !strings.Contains(string(auditBytes), "\tdownload\t") || !strings.Contains(string(auditBytes), "relatorio.txt") {
		t.Fatalf("expected download entry for relatorio.txt in audit.log, got:\n%s", string(auditBytes))
	}

	// Verify filtered ListActivity over IPC returns entries and audit_log_path.
	actResp, err := client.ListActivity(ctx, "download", "relatorio", 10, 0)
	if err != nil {
		t.Fatalf("ListActivity failed: %v", err)
	}
	if actResp.AuditLogPath != wantAuditPath {
		t.Errorf("AuditLogPath = %q, want %q", actResp.AuditLogPath, wantAuditPath)
	}
	if actResp.Total < 1 || len(actResp.Entries) < 1 {
		t.Fatalf("expected at least 1 matching activity entry, got total=%d len=%d", actResp.Total, len(actResp.Entries))
	}
	if actResp.Entries[0].Action != "download" || !strings.Contains(actResp.Entries[0].Path, "relatorio.txt") {
		t.Errorf("unexpected first activity entry: %+v", actResp.Entries[0])
	}

	// Non-matching filter returns empty non-nil slice and total=0.
	emptyResp, err := client.ListActivity(ctx, "error", "inexistente", 10, 0)
	if err != nil {
		t.Fatalf("ListActivity empty failed: %v", err)
	}
	if emptyResp.Total != 0 || len(emptyResp.Entries) != 0 {
		t.Errorf("expected empty response, got %+v", emptyResp)
	}
}

func TestDaemonOfflineStartupFallsBackToCachedEmail(t *testing.T) {
	paths := tempPaths(t)
	localRoot := filepath.Join(t.TempDir(), "Drive")
	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	// Pre-populate store with cached account_email.
	if err := os.MkdirAll(paths.DataDir, 0o700); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}
	st, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.SetKV(context.Background(), "account_email", "offline@exemplo.com"); err != nil {
		t.Fatalf("set cached email: %v", err)
	}
	_ = st.Close()

	// Pre-seed credentials + token pointing to an unreachable server.
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()

	rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"` + deadURL + `/auth","token_uri":"` + deadURL + `/token"}}`)
	if _, err := auth.SaveCredentials(paths.CredentialsFile, rawCreds); err != nil {
		t.Fatalf("save creds: %v", err)
	}
	if err := auth.SaveToken(paths.TokenFile, &auth.Token{
		AccessToken:  "offline-token",
		RefreshToken: "offline-refresh",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("save token: %v", err)
	}

	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		DriveBaseURL:              deadURL + "/drive/v3",
		DriveUploadURL:            deadURL + "/upload/drive/v3",
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer func() {
		cancel()
		waitDaemonStop(t, errCh)
	}()

	snap := d.Status(context.Background())
	if snap.AccountEmail != "offline@exemplo.com" {
		t.Fatalf("expected cached AccountEmail=offline@exemplo.com, got %q", snap.AccountEmail)
	}
	if snap.State == model.StateUnauth || snap.State == model.StateError {
		t.Fatalf("expected daemon to remain authenticated offline without error state, got %q (last_error=%q)", snap.State, snap.LastError)
	}
	if snap.LastError != "" {
		t.Fatalf("expected empty LastError while offline, got %q", snap.LastError)
	}
}

func TestDaemonSaveCredentialsAndOAuthFlow(t *testing.T) {
	paths := tempPaths(t)
	localRoot := filepath.Join(t.TempDir(), "Drive")
	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	fake := fakedrive.NewServer()
	defer fake.Close()
	fake.SetAccountEmail("oauth@exemplo.com")
	fake.SetRequiredBearer("oauth-access-token")

	// Mock OAuth2 token endpoint.
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "oauth-access-token",
				"refresh_token": "oauth-refresh-token",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer oauthSrv.Close()

	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		DriveBaseURL:              fake.URL() + "/drive/v3",
		DriveUploadURL:            fake.URL() + "/upload/drive/v3",
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer func() {
		cancel()
		waitDaemonStop(t, errCh)
	}()

	client := ipc.NewClient(d.SocketPath())
	defer client.Close()

	ctx, ctxCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctxCancel()

	rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"` + oauthSrv.URL + `/auth","token_uri":"` + oauthSrv.URL + `/token"}}`)
	if err := client.SaveCredentials(ctx, rawCreds); err != nil {
		t.Fatalf("SaveCredentials failed: %v", err)
	}

	authURL, err := client.StartAuth(ctx)
	if err != nil {
		t.Fatalf("StartAuth failed: %v", err)
	}

	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	redirectURI := parsed.Query().Get("redirect_uri")
	state := parsed.Query().Get("state")
	if redirectURI == "" || state == "" {
		t.Fatalf("missing redirect_uri or state in authURL: %s", authURL)
	}

	// Simulate browser callback returning OAuth authorization code.
	cbURL := redirectURI + "?code=test-auth-code&state=" + url.QueryEscape(state)
	cbResp, err := http.Get(cbURL)
	if err != nil {
		t.Fatalf("OAuth callback request failed: %v", err)
	}
	cbResp.Body.Close()

	// Wait for background auth completion to attach Drive client and email.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := client.Status(ctx)
		if err == nil && snap.AccountEmail == "oauth@exemplo.com" && snap.State != model.StateUnauth {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	snap, _ := client.Status(ctx)
	t.Fatalf("OAuth flow did not attach authenticated client in time; last status: %+v", snap)
}

func TestDaemonAutoDetectsCredentialsWithoutConfigField(t *testing.T) {
	paths := tempPaths(t)
	cfg := config.DefaultConfig()
	cfg.LocalRoot = filepath.Join(t.TempDir(), "Drive")
	cfg.CredentialsPath = "" // explicitly empty in config.json
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"http://127.0.0.1/auth","token_uri":"http://127.0.0.1/token"}}`)
	if _, err := auth.SaveCredentials(paths.CredentialsFile, rawCreds); err != nil {
		t.Fatalf("save creds: %v", err)
	}

	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer func() {
		cancel()
		waitDaemonStop(t, errCh)
	}()

	client := ipc.NewClient(d.SocketPath())
	defer client.Close()
	ctx := context.Background()

	gotCfg, err := client.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig failed: %v", err)
	}
	if gotCfg.CredentialsPath != paths.CredentialsFile {
		t.Fatalf("GetConfig.CredentialsPath = %q, want %q", gotCfg.CredentialsPath, paths.CredentialsFile)
	}

	snap, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if !snap.HasCredentials {
		t.Fatalf("Status.HasCredentials = false, want true")
	}
}

func TestDaemonMultiAccountWorkflow(t *testing.T) {
	paths := tempPaths(t)
	localRoot := filepath.Join(t.TempDir(), "Drive")
	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	cfg.PollIntervalSec = 60
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	fakeAlice := fakedrive.NewServer()
	defer fakeAlice.Close()
	fakeAlice.SetAccountEmail("alice@exemplo.com")
	fakeAlice.SetRequiredBearer("token-code-alice")
	folder := fakeAlice.AddFolder("Docs", "root")
	fakeAlice.AddFile("a.txt", folder.ID, "text/plain", []byte("conteudo-a"))

	fakeBob := fakedrive.NewServer()
	defer fakeBob.Close()
	fakeBob.SetAccountEmail("bob@exemplo.com")
	fakeBob.SetRequiredBearer("token-code-bob")
	bobFolder := fakeBob.AddFolder("Pessoal", "root")
	fakeBob.AddFile("b.txt", bobFolder.ID, "text/plain", []byte("conteudo-b"))

	aliceURL, _ := url.Parse(fakeAlice.URL())
	bobURL, _ := url.Parse(fakeBob.URL())
	aliceProxy := httputil.NewSingleHostReverseProxy(aliceURL)
	bobProxy := httputil.NewSingleHostReverseProxy(bobURL)

	driveRouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), "token-code-bob") {
			bobProxy.ServeHTTP(w, r)
			return
		}
		aliceProxy.ServeHTTP(w, r)
	}))
	defer driveRouter.Close()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			code := r.FormValue("code")
			tok := "token-" + code
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  tok,
				"refresh_token": "refresh-" + code,
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer oauthSrv.Close()

	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		DriveBaseURL:              driveRouter.URL + "/drive/v3",
		DriveUploadURL:            driveRouter.URL + "/upload/drive/v3",
		TrashDataHome:             filepath.Join(t.TempDir(), "trash"),
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer func() {
		cancel()
		waitDaemonStop(t, errCh)
	}()

	client := ipc.NewClient(d.SocketPath())
	defer client.Close()
	ctx, ctxCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ctxCancel()

	rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"` + oauthSrv.URL + `/auth","token_uri":"` + oauthSrv.URL + `/token"}}`)
	if err := client.SaveCredentials(ctx, rawCreds); err != nil {
		t.Fatalf("SaveCredentials failed: %v", err)
	}

	completeOAuth := func(email, code string) {
		t.Helper()
		authURL, err := client.StartAuth(ctx)
		if err != nil {
			t.Fatalf("StartAuth(%s) failed: %v", email, err)
		}
		parsed, err := url.Parse(authURL)
		if err != nil {
			t.Fatalf("parse authURL: %v", err)
		}
		cbURL := parsed.Query().Get("redirect_uri") + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(parsed.Query().Get("state"))
		cbResp, err := http.Get(cbURL)
		if err != nil {
			t.Fatalf("OAuth callback(%s) failed: %v", email, err)
		}
		cbResp.Body.Close()
	}

	// Connect first account.
	completeOAuth("alice@exemplo.com", "code-alice")
	aliceID := config.AccountIDForEmail("alice@exemplo.com")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		accts, err := client.ListAccounts(ctx)
		if err == nil && len(accts) == 1 && accts[0].Email == "alice@exemplo.com" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Connect second account without overwriting first account.
	completeOAuth("bob@exemplo.com", "code-bob")
	bobID := config.AccountIDForEmail("bob@exemplo.com")

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		accts, err := client.ListAccounts(ctx)
		if err == nil && len(accts) == 2 && accts[1].Email == "bob@exemplo.com" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	accts, err := client.ListAccounts(ctx)
	if err != nil || len(accts) != 2 {
		t.Fatalf("expected 2 accounts, got %+v (err=%v)", accts, err)
	}
	if accts[0].ID != aliceID || accts[1].ID != bobID {
		t.Fatalf("unexpected account order: %+v", accts)
	}

	// Verify per-account token files exist.
	for _, id := range []string{aliceID, bobID} {
		if _, err := os.Stat(paths.AccountTokenFile(id)); err != nil {
			t.Fatalf("expected token file for %s: %v", id, err)
		}
	}

	// Update sync settings on alice only.
	updatedAlice, err := client.UpdateAccountSyncSettings(ctx, aliceID, false, true)
	if err != nil {
		t.Fatalf("UpdateAccountSyncSettings failed: %v", err)
	}
	if updatedAlice.SyncAllMyDrive || !updatedAlice.SyncRootFiles {
		t.Fatalf("unexpected updatedAlice: %+v", updatedAlice)
	}

	// UpdateConfig with nil Accounts preserves both accounts.
	cfgUpdate := cfg
	cfgUpdate.Accounts = nil
	cfgUpdate.PollIntervalSec = 90
	savedCfg, err := client.UpdateConfig(ctx, cfgUpdate)
	if err != nil {
		t.Fatalf("UpdateConfig failed: %v", err)
	}
	if len(savedCfg.Accounts) != 2 {
		t.Fatalf("UpdateConfig dropped accounts: %+v", savedCfg.Accounts)
	}

	// Wait for any triggered sync passes (from UpdateAccountSyncSettings / UpdateConfig)
	// to settle back to idle before testing PauseAccount(bob) aggregation.
	settled := false
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		accts, err := client.ListAccounts(ctx)
		if err == nil && len(accts) == 2 && accts[0].State == model.StateIdle && accts[1].State == model.StateIdle {
			settled = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !settled {
		accts, _ := client.ListAccounts(ctx)
		t.Fatalf("accounts did not settle to idle after UpdateConfig: %+v", accts)
	}

	// Pause bob only -> bob paused, alice not paused, aggregated status is paused.
	if err := client.PauseAccount(ctx, bobID); err != nil {
		t.Fatalf("PauseAccount(bob) failed: %v", err)
	}
	var snap model.StatusSnapshot
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var sErr error
		snap, sErr = client.Status(ctx)
		if sErr == nil && snap.State == model.StatePaused && len(snap.Accounts) == 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if snap.State != model.StatePaused || len(snap.Accounts) != 2 {
		t.Fatalf("expected aggregated StatePaused with 2 accounts, got state=%q accounts=%+v", snap.State, snap.Accounts)
	}
	if snap.Accounts[0].State == model.StatePaused || snap.Accounts[1].State != model.StatePaused {
		t.Fatalf("expected only bob paused, got %+v", snap.Accounts)
	}

	if err := client.ResumeAccount(ctx, bobID); err != nil {
		t.Fatalf("ResumeAccount(bob) failed: %v", err)
	}

	// Per-account selective folders & sync on alice.
	if err := client.SetAccountSelectedFolders(ctx, aliceID, []model.SelectedFolder{{
		DriveID:     folder.ID,
		Name:        folder.Name,
		ParentID:    "root",
		LocalSubdir: folder.Name,
		Recursive:   true,
	}}, false); err != nil {
		t.Fatalf("SetAccountSelectedFolders failed: %v", err)
	}
	if err := client.SyncAccount(ctx, aliceID); err != nil {
		t.Fatalf("SyncAccount(alice) failed: %v", err)
	}
	aliceFile := filepath.Join(localRoot, "alice@exemplo.com", "Drive", "Docs", "a.txt")
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(aliceFile); err == nil && string(data) == "conteudo-a" {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if data, err := os.ReadFile(aliceFile); err != nil || string(data) != "conteudo-a" {
		t.Fatalf("expected alice synced file at %s, got data=%q err=%v", aliceFile, string(data), err)
	}

	// Activity query per account and merged.
	var aliceAct ipc.ActivityListResponse
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var aErr error
		aliceAct, aErr = client.ListAccountActivity(ctx, aliceID, "", "", 10, 0)
		if aErr == nil && aliceAct.Total > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if aliceAct.Total == 0 {
		t.Fatalf("expected alice activity entries, got %+v", aliceAct)
	}
	allAct, err := client.ListAccountActivity(ctx, "", "", "", 10, 0)
	if err != nil || allAct.Total < aliceAct.Total {
		t.Fatalf("expected merged activity >= alice, got %+v err=%v", allAct, err)
	}

	// Nonexistent account returns 404 APIError.
	if err := client.SyncAccount(ctx, "nao-existe"); err == nil {
		t.Fatalf("expected 404 error for nonexistent account")
	}

	// Remove bob: token removed, alice remains, local files untouched.
	if err := client.RemoveAccount(ctx, bobID); err != nil {
		t.Fatalf("RemoveAccount(bob) failed: %v", err)
	}
	if _, err := os.Stat(paths.AccountTokenFile(bobID)); !os.IsNotExist(err) {
		t.Fatalf("expected bob token deleted, stat err=%v", err)
	}
	accts, err = client.ListAccounts(ctx)
	if err != nil || len(accts) != 1 || accts[0].ID != aliceID {
		t.Fatalf("expected only alice remaining, got %+v (err=%v)", accts, err)
	}
	if _, err := os.Stat(aliceFile); err != nil {
		t.Fatalf("expected alice local file preserved: %v", err)
	}
}

func TestDaemonQAOptionsWiring(t *testing.T) {
	paths := tempPaths(t)
	cfg := config.DefaultConfig()
	cfg.LocalRoot = filepath.Join(t.TempDir(), "Drive")
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	probeWeb, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe web listen: %v", err)
	}
	webAddr := probeWeb.Addr().String()
	_ = probeWeb.Close()

	probeCB, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe callback listen: %v", err)
	}
	cbAddr := probeCB.Addr().String()
	_, cbPort, _ := net.SplitHostPort(cbAddr)
	_ = probeCB.Close()

	const customToken = "qa-daemon-fixed-token"
	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		Version:                   "v1.2.3-test",
		Commit:                    "abc1234",
		BuildDate:                 "2026-12-17T00:00:00Z",
		WebUIAddr:                 webAddr,
		WebUIToken:                customToken,
		OAuthCallbackAddr:         cbAddr,
		OAuthRedirectHost:         "localhost",
		DisableAutostartSystemctl: true,
	})
	defer func() {
		cancel()
		waitDaemonStop(t, errCh)
	}()

	snap := d.Status(context.Background())
	if snap.Version != "v1.2.3-test" || snap.Commit != "abc1234" || snap.BuildDate != "2026-12-17T00:00:00Z" {
		t.Fatalf("unexpected build version metadata in Status: version=%q commit=%q buildDate=%q", snap.Version, snap.Commit, snap.BuildDate)
	}

	if d.WebUIToken() != customToken {
		t.Fatalf("WebUIToken() = %q, want %q", d.WebUIToken(), customToken)
	}
	wantWebURL := "http://" + webAddr + "/auth?token=" + customToken
	if d.WebUIURL() != wantWebURL {
		t.Fatalf("WebUIURL() = %q, want %q", d.WebUIURL(), wantWebURL)
	}

	httpClient := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := httpClient.Get(d.WebUIURL())
	if err != nil {
		t.Fatalf("GET WebUIURL failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("GET WebUIURL status = %d, want 303", resp.StatusCode)
	}

	client := ipc.NewClient(d.SocketPath())
	defer client.Close()
	ctx, ctxCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctxCancel()

	rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"http://127.0.0.1:1/auth","token_uri":"http://127.0.0.1:1/token"}}`)
	if err := client.SaveCredentials(ctx, rawCreds); err != nil {
		t.Fatalf("SaveCredentials failed: %v", err)
	}
	authURL, err := client.StartAuth(ctx)
	if err != nil {
		t.Fatalf("StartAuth failed: %v", err)
	}
	parsedAuth, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL %q: %v", authURL, err)
	}
	wantRedirect := "http://localhost:" + cbPort + "/callback"
	if got := parsedAuth.Query().Get("redirect_uri"); got != wantRedirect {
		t.Fatalf("StartAuth redirect_uri = %q, want %q", got, wantRedirect)
	}
}

func TestDaemonBinaryUpdateDetectionAndRestart(t *testing.T) {
	paths := tempPaths(t)
	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "driveway")
	if err := os.WriteFile(fakeBin, []byte("v1-binary"), 0o755); err != nil {
		t.Fatalf("write fake binary v1: %v", err)
	}

	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		ExecPath:                  fakeBin,
		BinaryWatchInterval:       20 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer cancel()

	client := ipc.NewClient(d.SocketPath())
	defer client.Close()

	ctx, ctxCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctxCancel()

	initial, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("initial Status failed: %v", err)
	}
	if initial.UpdateAvailable {
		t.Fatalf("initial UpdateAvailable = true, want false")
	}

	// Simulate dpkg atomic binary upgrade.
	tmpBin := filepath.Join(binDir, "driveway.new")
	if err := os.WriteFile(tmpBin, []byte("v2-binary-upgraded"), 0o755); err != nil {
		t.Fatalf("write fake binary v2: %v", err)
	}
	if err := os.Rename(tmpBin, fakeBin); err != nil {
		t.Fatalf("rename upgraded binary: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		snap, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("Status while waiting for update failed: %v", err)
		}
		if snap.UpdateAvailable {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for UpdateAvailable=true after binary replacement")
		}
		time.Sleep(25 * time.Millisecond)
	}

	if err := client.Restart(ctx); err != nil {
		t.Fatalf("client.Restart failed: %v", err)
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, daemon.ErrRestartRequested) {
			t.Fatalf("daemon.Start returned %v, want ErrRestartRequested", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for daemon exit after Restart")
	}
}

func TestDaemonAPIErrorsAndConcurrency(t *testing.T) {
	paths := tempPaths(t)
	localRoot := filepath.Join(t.TempDir(), "Drive")
	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	cfg.PollIntervalSec = 60
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	d, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer func() {
		cancel()
		waitDaemonStop(t, errCh)
	}()

	ctx := context.Background()

	assertAPIStatus := func(t *testing.T, name string, err error, wantStatus int) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error status %d, got nil", name, wantStatus)
		}
		var apiErr *ipc.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("%s: expected *ipc.APIError, got %T (%v)", name, err, err)
		}
		if apiErr.StatusCode != wantStatus {
			t.Errorf("%s: StatusCode = %d, want %d (%v)", name, apiErr.StatusCode, wantStatus, err)
		}
	}

	// Unauthenticated SyncNow -> 401
	assertAPIStatus(t, "SyncNow unauth", d.SyncNow(ctx), http.StatusUnauthorized)

	// StartAuth without credentials -> 409
	_, err := d.StartAuth(ctx)
	assertAPIStatus(t, "StartAuth no creds", err, http.StatusConflict)

	// SaveCredentials invalid JSON -> 400
	assertAPIStatus(t, "SaveCredentials invalid", d.SaveCredentials(ctx, []byte("{bad")), http.StatusBadRequest)

	// UpdateConfig invalid poll interval -> 400
	badCfg := cfg
	badCfg.PollIntervalSec = 0
	_, err = d.UpdateConfig(ctx, badCfg)
	assertAPIStatus(t, "UpdateConfig invalid", err, http.StatusBadRequest)

	// UpdateConfig nonexistent CredentialsPath -> 400
	badCredsCfg := cfg
	badCredsCfg.CredentialsPath = filepath.Join(t.TempDir(), "missing.json")
	_, err = d.UpdateConfig(ctx, badCredsCfg)
	assertAPIStatus(t, "UpdateConfig missing creds path", err, http.StatusBadRequest)

	// Negative limit/offset -> 400
	_, err = d.ListAccountActivity(ctx, "", "", "", -1, 0)
	assertAPIStatus(t, "ListAccountActivity negative limit", err, http.StatusBadRequest)
	_, err = d.ListAccountActivity(ctx, "", "", "", 10, -2)
	assertAPIStatus(t, "ListAccountActivity negative offset", err, http.StatusBadRequest)

	// Concurrent UpdateConfig + Status + ListActivity race check
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := cfg
			c.PollIntervalSec = 30 + idx
			_, _ = d.UpdateConfig(ctx, c)
			_ = d.Status(ctx)
			_, _ = d.ListAccountActivity(ctx, "", "", "", 50, 0)
		}(i)
	}
	wg.Wait()
}

func TestDaemonLocalStorageCalculationAndBroadcast(t *testing.T) {
	paths := tempPaths(t)
	localRoot := filepath.Join(t.TempDir(), "Drive")
	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	cfg.PollIntervalSec = 60
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	_, cancel, errCh := startTestDaemon(t, daemon.Options{
		Paths:                     paths,
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	defer func() {
		cancel()
		waitDaemonStop(t, errCh)
	}()

	ctx, evCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer evCancel()

	client := ipc.NewClient(paths.SocketFile)
	events, err := client.SubscribeEvents(ctx)
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}

	nextRoot := filepath.Join(t.TempDir(), "DriveNext")
	if err := os.MkdirAll(nextRoot, 0o755); err != nil {
		t.Fatalf("mkdir nextRoot: %v", err)
	}
	payload := strings.Repeat("a", 4096)
	if err := os.WriteFile(filepath.Join(nextRoot, "sample.bin"), []byte(payload), 0o600); err != nil {
		t.Fatalf("write sample file: %v", err)
	}

	cfg.LocalRoot = nextRoot
	if _, err := client.UpdateConfig(ctx, cfg); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	snap, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if snap.LocalStorage == nil || snap.LocalStorage.TotalBytes <= 0 {
		t.Fatalf("expected non-empty LocalStorage in Status snapshot, got %+v", snap.LocalStorage)
	}
	if snap.LocalStorage.SyncFolderBytes >= int64(len(payload)) {
		return
	}

	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("event stream closed before LocalStorage broadcast")
			}
			if ev.Type == ipc.EventTypeStatus && ev.Status != nil && ev.Status.LocalStorage != nil {
				if ev.Status.LocalStorage.TotalBytes > 0 && ev.Status.LocalStorage.SyncFolderBytes >= int64(len(payload)) {
					return
				}
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for status broadcast with SyncFolderBytes>=%d", len(payload))
		}
	}
}

func TestDaemonLegacyMigrationRace(t *testing.T) {
	seedLegacy := func(t *testing.T) (config.Paths, *fakedrive.Server) {
		t.Helper()
		paths := tempPaths(t)
		cfg := config.DefaultConfig()
		cfg.LocalRoot = filepath.Join(t.TempDir(), "Drive")
		if err := config.Save(paths.ConfigFile, cfg); err != nil {
			t.Fatalf("save config: %v", err)
		}

		legacyDB, err := store.Open(paths.DBFile)
		if err != nil {
			t.Fatalf("open legacy db: %v", err)
		}
		if err := legacyDB.SetKV(context.Background(), "account_email", "legacy@exemplo.com"); err != nil {
			_ = legacyDB.Close()
			t.Fatalf("set kv: %v", err)
		}
		if _, err := legacyDB.AddActivity(context.Background(), model.ActivityEntry{
			Action: "upload",
			Path:   "legacy.txt",
			Detail: "ok",
		}); err != nil {
			_ = legacyDB.Close()
			t.Fatalf("record activity: %v", err)
		}
		if err := legacyDB.Close(); err != nil {
			t.Fatalf("close legacy db: %v", err)
		}

		rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"http://127.0.0.1/auth","token_uri":"http://127.0.0.1/token"}}`)
		if _, err := auth.SaveCredentials(paths.CredentialsFile, rawCreds); err != nil {
			t.Fatalf("save creds: %v", err)
		}
		if err := auth.SaveToken(paths.TokenFile, &auth.Token{
			AccessToken:  "valid-access-token",
			RefreshToken: "valid-refresh-token",
			TokenType:    "Bearer",
			Expiry:       time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatalf("save token: %v", err)
		}

		fake := fakedrive.NewServer()
		fake.SetAccountEmail("legacy@exemplo.com")
		fake.SetRequiredBearer("valid-access-token")
		return paths, fake
	}

	t.Run("readers", func(t *testing.T) {
		paths, fake := seedLegacy(t)
		defer fake.Close()

		d, err := daemon.New(daemon.Options{
			Paths:                     paths,
			DriveBaseURL:              fake.URL() + "/drive/v3",
			DriveUploadURL:            fake.URL() + "/upload/drive/v3",
			TrashDataHome:             filepath.Join(t.TempDir(), "trash"),
			Debounce:                  50 * time.Millisecond,
			DisableAutostartSystemctl: true,
		})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		stopReaders := make(chan struct{})
		var readerWG sync.WaitGroup
		for i := 0; i < 4; i++ {
			readerWG.Add(1)
			go func() {
				defer readerWG.Done()
				for {
					select {
					case <-stopReaders:
						return
					default:
						_ = d.Engine()
						_ = d.Store()
						_ = d.Status(ctx)
						_, _ = d.ListAccountActivity(ctx, "", "", "", 10, 0)
					}
				}
			}()
		}

		errCh := make(chan error, 1)
		go func() {
			errCh <- d.Start(ctx)
		}()

		select {
		case <-d.Ready():
		case err := <-errCh:
			close(stopReaders)
			readerWG.Wait()
			t.Fatalf("daemon exited before ready: %v", err)
		case <-time.After(5 * time.Second):
			close(stopReaders)
			readerWG.Wait()
			t.Fatalf("timed out waiting for daemon Ready()")
		}

		close(stopReaders)
		readerWG.Wait()

		acctDB := paths.AccountDBFile(config.AccountIDForEmail("legacy@exemplo.com"))
		if _, err := os.Stat(acctDB); err != nil {
			t.Fatalf("expected migrated account db at %s: %v", acctDB, err)
		}

		cancel()
		waitDaemonStop(t, errCh)
	})

	t.Run("close", func(t *testing.T) {
		paths, fake := seedLegacy(t)
		defer fake.Close()

		d, err := daemon.New(daemon.Options{
			Paths:                     paths,
			DriveBaseURL:              fake.URL() + "/drive/v3",
			DriveUploadURL:            fake.URL() + "/upload/drive/v3",
			TrashDataHome:             filepath.Join(t.TempDir(), "trash"),
			Debounce:                  50 * time.Millisecond,
			DisableAutostartSystemctl: true,
		})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- d.Start(ctx)
		}()

		// Trigger Close and cancel concurrently with startup legacy DB migration.
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if closeErr := d.Close(); closeErr != nil {
				t.Errorf("Close returned error: %v", closeErr)
			}
		}()
		go func() {
			defer wg.Done()
			cancel()
		}()
		wg.Wait()

		select {
		case startErr := <-errCh:
			if startErr != nil && !errors.Is(startErr, context.Canceled) {
				t.Fatalf("unexpected Start error on cancel: %v", startErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for Start to exit")
		}
	})
}
