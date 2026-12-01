package daemon_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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

	// Wait for local file to appear from sync.
	targetFile := filepath.Join(localRoot, "Projetos", "notas.txt")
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
	if snap.State == model.StateUnauth {
		t.Fatalf("expected daemon to remain authenticated offline, got %q", snap.State)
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
