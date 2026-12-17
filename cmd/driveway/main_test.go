package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/auth"
	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/daemon"
	"github.com/ronoaldo/driveway/internal/desktopui"
	"github.com/ronoaldo/driveway/internal/ipc"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

func setupRunningDaemonForCLI(t *testing.T, authenticated bool) (*daemon.Daemon, *fakedrive.Server, context.CancelFunc, <-chan error) {
	t.Helper()
	base := t.TempDir()
	cfgDir := filepath.Join(base, "config", "driveway")
	dataDir := filepath.Join(base, "data", "driveway")
	runDir := filepath.Join(base, "run", "driveway")
	paths := config.Paths{
		ConfigDir:       cfgDir,
		DataDir:         dataDir,
		RuntimeDir:      runDir,
		ConfigFile:      filepath.Join(cfgDir, "config.json"),
		TokenFile:       filepath.Join(cfgDir, "token.json"),
		CredentialsFile: filepath.Join(cfgDir, "credentials.json"),
		DBFile:          filepath.Join(dataDir, "state.db"),
		SocketFile:      filepath.Join(runDir, "driveway.sock"),
	}

	localRoot := filepath.Join(base, "Drive")
	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	fake := fakedrive.NewServer()
	fake.SetAccountEmail("cli@exemplo.com")
	fake.AddFolder("Documentos", "root")

	if authenticated {
		rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"http://127.0.0.1/auth","token_uri":"http://127.0.0.1/token"}}`)
		if _, err := auth.SaveCredentials(paths.CredentialsFile, rawCreds); err != nil {
			t.Fatalf("save creds: %v", err)
		}
		if err := auth.SaveToken(paths.TokenFile, &auth.Token{
			AccessToken:  "tok-cli",
			RefreshToken: "ref-cli",
			TokenType:    "Bearer",
			Expiry:       time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatalf("save token: %v", err)
		}
	}

	d, err := daemon.New(daemon.Options{
		Paths:                     paths,
		ExecPath:                  "/usr/bin/driveway",
		DriveBaseURL:              fake.URL() + "/drive/v3",
		DriveUploadURL:            fake.URL() + "/upload/drive/v3",
		Debounce:                  50 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	if err != nil {
		fake.Close()
		t.Fatalf("daemon.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		defer close(errCh)
		errCh <- d.Start(ctx)
	}()

	select {
	case <-d.Ready():
	case err := <-errCh:
		cancel()
		fake.Close()
		t.Fatalf("daemon failed to start: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		fake.Close()
		t.Fatalf("daemon Ready() timed out")
	}

	return d, fake, cancel, errCh
}

func runCLI(app *cliApp, args ...string) (int, string, string) {
	var out, errBuf bytes.Buffer
	app.stdout = &out
	app.stderr = &errBuf
	code := app.run(context.Background(), args)
	return code, out.String(), errBuf.String()
}

func TestCLIVersionAndHelp(t *testing.T) {
	app := &cliApp{}

	code, out, errOut := runCLI(app, "version")
	if code != 0 || !strings.Contains(out, "driveway ") || errOut != "" {
		t.Fatalf("version failed: code=%d out=%q err=%q", code, out, errOut)
	}

	code, out, _ = runCLI(app, "--help")
	if code != 0 || !strings.Contains(out, "Comandos disponíveis:") {
		t.Fatalf("help failed: code=%d out=%q", code, out)
	}

	code, _, errOut = runCLI(app, "nao-existe")
	if code != 2 || !strings.Contains(errOut, "Comando desconhecido") {
		t.Fatalf("unknown command expected code 2: code=%d err=%q", code, errOut)
	}
}

func TestCLISubcommandsAgainstDaemon(t *testing.T) {
	d, fake, cancel, errCh := setupRunningDaemonForCLI(t, true)
	defer fake.Close()
	defer func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Errorf("daemon did not stop")
		}
	}()

	var openedURLs []string
	app := &cliApp{
		openURL: func(u string) error {
			openedURLs = append(openedURLs, u)
			return nil
		},
	}
	sock := d.SocketPath()

	// status (text) must redact Web UI token
	code, out, errOut := runCLI(app, "status", "--socket", sock)
	if code != 0 || !strings.Contains(out, "cli@exemplo.com") {
		t.Fatalf("status failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.Contains(out, d.WebUIToken()) || strings.Contains(out, "token=") {
		t.Fatalf("status text output leaked WebUI token: %q", out)
	}

	// status --json must also redact Web UI token
	code, out, errOut = runCLI(app, "status", "--json", "--socket", sock)
	if code != 0 {
		t.Fatalf("status --json failed: code=%d err=%q", code, errOut)
	}
	if strings.Contains(out, d.WebUIToken()) || strings.Contains(out, "token=") {
		t.Fatalf("status --json output leaked WebUI token: %q", out)
	}
	var snap model.StatusSnapshot
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatalf("status --json invalid JSON: %v\n%s", err, out)
	}
	if snap.AccountEmail != "cli@exemplo.com" {
		t.Fatalf("expected AccountEmail=cli@exemplo.com, got %q", snap.AccountEmail)
	}

	// ui (already running daemon)
	code, out, errOut = runCLI(app, "ui", "--socket", sock)
	if code != 0 || !strings.Contains(out, "Interface web disponível") {
		t.Fatalf("ui failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if len(openedURLs) != 1 || !strings.Contains(openedURLs[0], "/auth/exchange?code=") {
		t.Fatalf("expected openURL called with exchange URL, got %v", openedURLs)
	}

	// pause, resume, sync
	if code, _, errOut := runCLI(app, "pause", "--socket", sock); code != 0 {
		t.Fatalf("pause failed: code=%d err=%q", code, errOut)
	}
	if code, _, errOut := runCLI(app, "resume", "--socket", sock); code != 0 {
		t.Fatalf("resume failed: code=%d err=%q", code, errOut)
	}
	if code, _, errOut := runCLI(app, "sync", "--socket", sock); code != 0 {
		t.Fatalf("sync failed: code=%d err=%q", code, errOut)
	}

	// folders list & selected
	code, out, errOut = runCLI(app, "folders", "list", "--socket", sock)
	if code != 0 || !strings.Contains(out, "Documentos") {
		t.Fatalf("folders list failed: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = runCLI(app, "folders", "selected", "--socket", sock)
	if code != 0 || !strings.Contains(out, "Nenhuma pasta") {
		t.Fatalf("folders selected failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// config show & set
	code, out, errOut = runCLI(app, "config", "show", "--socket", sock)
	if code != 0 || !strings.Contains(out, "Pasta local:") {
		t.Fatalf("config show failed: code=%d out=%q err=%q", code, out, errOut)
	}

	newRoot := filepath.Join(t.TempDir(), "NovoDrive")
	code, out, errOut = runCLI(app, "config", "set",
		"--socket", sock,
		"--local-root", newRoot,
		"--workspace-mode", "download_only",
		"--export-format", "ooxml",
		"--poll-interval", "90",
	)
	if code != 0 || !strings.Contains(out, `"poll_interval_sec": 90`) {
		t.Fatalf("config set failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// autostart enable / status / disable
	if code, _, errOut := runCLI(app, "autostart", "enable", "--socket", sock); code != 0 {
		t.Fatalf("autostart enable failed: code=%d err=%q", code, errOut)
	}
	if code, out, errOut := runCLI(app, "autostart", "status", "--socket", sock); code != 0 || !strings.Contains(out, "ativada") {
		t.Fatalf("autostart status failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, errOut := runCLI(app, "autostart", "disable", "--socket", sock); code != 0 {
		t.Fatalf("autostart disable failed: code=%d err=%q", code, errOut)
	}

	// auth credentials, auth status, auth logout
	credFile := filepath.Join(t.TempDir(), "credentials.json")
	rawCreds := []byte(`{"installed":{"client_id":"cid2","client_secret":"csec2","auth_uri":"http://127.0.0.1/auth","token_uri":"http://127.0.0.1/token"}}`)
	if err := os.WriteFile(credFile, rawCreds, 0o600); err != nil {
		t.Fatalf("write creds file: %v", err)
	}
	if code, _, errOut := runCLI(app, "auth", "credentials", "--socket", sock, credFile); code != 0 {
		t.Fatalf("auth credentials failed: code=%d err=%q", code, errOut)
	}
	if code, out, errOut := runCLI(app, "auth", "status", "--socket", sock); code != 0 || !strings.Contains(out, "cli@exemplo.com") {
		t.Fatalf("auth status failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, errOut := runCLI(app, "auth", "logout", "--socket", sock); code != 0 {
		t.Fatalf("auth logout failed: code=%d err=%q", code, errOut)
	}
	if code, out, errOut := runCLI(app, "auth", "status", "--socket", sock); code != 0 || !strings.Contains(out, "Não autenticado") {
		t.Fatalf("auth status after logout failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// shutdown
	if code, _, errOut := runCLI(app, "shutdown", "--socket", sock); code != 0 {
		t.Fatalf("shutdown failed: code=%d err=%q", code, errOut)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("daemon exited with error after shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("daemon did not shut down in time")
	}
}

func TestCLIUISpawnsDaemonWhenOffline(t *testing.T) {
	base := t.TempDir()
	sock := filepath.Join(base, "run", "driveway", "driveway.sock")

	var spawned bool
	var openedURL string
	var startedCancel context.CancelFunc
	var errCh chan error

	app := &cliApp{
		openURL: func(u string) error {
			openedURL = u
			return nil
		},
		spawnDaemon: func(socketPath string) error {
			spawned = true
			cfgDir := filepath.Join(base, "config", "driveway")
			cfg := config.DefaultConfig()
			cfg.LocalRoot = filepath.Join(base, "Drive")
			if err := config.Save(filepath.Join(cfgDir, "config.json"), cfg); err != nil {
				return err
			}
			d, err := daemon.New(daemon.Options{
				Paths: config.Paths{
					ConfigDir:  cfgDir,
					DataDir:    filepath.Join(base, "data", "driveway"),
					RuntimeDir: filepath.Join(base, "run", "driveway"),
					SocketFile: socketPath,
				},
				DisableAutostartSystemctl: true,
			})
			if err != nil {
				return err
			}
			ctx, cancel := context.WithCancel(context.Background())
			startedCancel = cancel
			errCh = make(chan error, 1)
			go func() {
				defer close(errCh)
				errCh <- d.Start(ctx)
			}()
			return nil
		},
	}

	defer func() {
		if startedCancel != nil {
			startedCancel()
			<-errCh
		}
	}()

	// Default no-arg behavior with --socket invokes ui.
	code, out, errOut := runCLI(app, "--socket", sock)
	if code != 0 {
		t.Fatalf("default ui failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if !spawned {
		t.Fatalf("expected spawnDaemon to be called")
	}
	if !strings.HasPrefix(openedURL, "http://127.0.0.1:") {
		t.Fatalf("expected openedURL to be local http URL, got %q", openedURL)
	}
}

type fakeCLIMultiController struct {
	status           model.StatusSnapshot
	lastSyncAccount  string
	lastPauseAccount string
	lastResAccount   string
	lastRemovedAcct  string
	lastFolderAcct   string
}

func (f *fakeCLIMultiController) Status(context.Context) model.StatusSnapshot { return f.status }
func (f *fakeCLIMultiController) GetConfig(context.Context) model.Config      { return model.Config{} }
func (f *fakeCLIMultiController) UpdateConfig(_ context.Context, c model.Config) (model.Config, error) {
	return c, nil
}
func (f *fakeCLIMultiController) SyncNow(context.Context) error                 { return nil }
func (f *fakeCLIMultiController) Pause(context.Context) error                   { return nil }
func (f *fakeCLIMultiController) Resume(context.Context) error                  { return nil }
func (f *fakeCLIMultiController) SaveCredentials(context.Context, []byte) error { return nil }
func (f *fakeCLIMultiController) StartAuth(context.Context) (string, error)     { return "", nil }
func (f *fakeCLIMultiController) Logout(context.Context) error                  { return nil }
func (f *fakeCLIMultiController) ListRemoteFolders(context.Context, string, bool) ([]model.RemoteFolderInfo, error) {
	return nil, nil
}
func (f *fakeCLIMultiController) GetSelectedFolders(context.Context) ([]model.SelectedFolder, error) {
	return nil, nil
}
func (f *fakeCLIMultiController) SetSelectedFolders(context.Context, []model.SelectedFolder, bool) error {
	return nil
}
func (f *fakeCLIMultiController) ListActivity(context.Context, string, string, int, int) (ipc.ActivityListResponse, error) {
	return ipc.ActivityListResponse{}, nil
}
func (f *fakeCLIMultiController) SetAutostart(context.Context, bool) error { return nil }
func (f *fakeCLIMultiController) Shutdown(context.Context) error           { return nil }
func (f *fakeCLIMultiController) ListAccounts(context.Context) []model.AccountStatus {
	return f.status.Accounts
}
func (f *fakeCLIMultiController) RemoveAccount(_ context.Context, id string) error {
	f.lastRemovedAcct = id
	return nil
}
func (f *fakeCLIMultiController) SyncAccount(_ context.Context, id string) error {
	f.lastSyncAccount = id
	return nil
}
func (f *fakeCLIMultiController) PauseAccount(_ context.Context, id string) error {
	f.lastPauseAccount = id
	return nil
}
func (f *fakeCLIMultiController) ResumeAccount(_ context.Context, id string) error {
	f.lastResAccount = id
	return nil
}
func (f *fakeCLIMultiController) ListAccountRemoteFolders(_ context.Context, id, _ string, _ bool) ([]model.RemoteFolderInfo, error) {
	f.lastFolderAcct = id
	return []model.RemoteFolderInfo{{DriveID: "d1", Name: "Pasta-" + id}}, nil
}
func (f *fakeCLIMultiController) GetAccountSelectedFolders(_ context.Context, id string) ([]model.SelectedFolder, error) {
	f.lastFolderAcct = id
	return []model.SelectedFolder{{DriveID: "d1", Name: "Pasta-" + id, LocalSubdir: "Pasta-" + id}}, nil
}
func (f *fakeCLIMultiController) SetAccountSelectedFolders(context.Context, string, []model.SelectedFolder, bool) error {
	return nil
}
func (f *fakeCLIMultiController) UpdateAccountSyncSettings(_ context.Context, id string, syncAll, syncRoot bool) (model.AccountStatus, error) {
	return model.AccountStatus{ID: id, SyncAllMyDrive: syncAll, SyncRootFiles: syncRoot}, nil
}
func (f *fakeCLIMultiController) ListAccountActivity(context.Context, string, string, string, int, int) (ipc.ActivityListResponse, error) {
	return ipc.ActivityListResponse{}, nil
}

func TestCLIMultiAccountFlagsAndStatus(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "multi.sock")
	ctrl := &fakeCLIMultiController{
		status: model.StatusSnapshot{
			State:        model.StateIdle,
			AccountEmail: "alice@example.com (+1)",
			LocalRoot:    "/home/user/Driveway",
			Accounts: []model.AccountStatus{
				{ID: "alice-example-com", Email: "alice@example.com", State: model.StateIdle},
				{ID: "bob-example-com", Email: "bob@example.com", State: model.StatePaused},
			},
		},
	}

	srv := ipc.NewServer(sock, ctrl, ipc.NewBroadcaster())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(ctx) }()
	select {
	case <-srv.Ready():
	case err := <-errCh:
		t.Fatalf("ipc server start failed: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for ipc server")
	}

	app := &cliApp{}

	code, out, errOut := runCLI(app, "status", "--socket", sock)
	if code != 0 || !strings.Contains(out, "alice@example.com") || !strings.Contains(out, "bob@example.com") || !strings.Contains(out, "Contas Google (2):") {
		t.Fatalf("multi status failed: code=%d out=%q err=%q", code, out, errOut)
	}

	for _, tc := range []struct {
		args []string
	}{
		{[]string{"sync", "--account", "bob-example-com", "--socket", sock}},
		{[]string{"pause", "--account", "bob-example-com", "--socket", sock}},
		{[]string{"resume", "--account", "bob-example-com", "--socket", sock}},
		{[]string{"folders", "list", "--account", "alice-example-com", "--socket", sock}},
		{[]string{"folders", "selected", "--account", "bob-example-com", "--socket", sock}},
		{[]string{"auth", "logout", "--account", "bob-example-com", "--socket", sock}},
	} {
		code, _, errOut := runCLI(app, tc.args...)
		if code != 0 {
			t.Fatalf("command %v failed: code=%d err=%q", tc.args, code, errOut)
		}
	}

	if ctrl.lastSyncAccount != "bob-example-com" || ctrl.lastPauseAccount != "bob-example-com" || ctrl.lastResAccount != "bob-example-com" || ctrl.lastRemovedAcct != "bob-example-com" || ctrl.lastFolderAcct != "bob-example-com" {
		t.Fatalf("unexpected controller account captures: %+v", ctrl)
	}
}

func TestParseDaemonOptions_FlagsAndEnvPrecedence(t *testing.T) {
	newApp := func() *cliApp {
		var out, errBuf bytes.Buffer
		return &cliApp{stdout: &out, stderr: &errBuf}
	}

	t.Run("defaults when neither env nor flags are set", func(t *testing.T) {
		app := newApp()
		opts, err := app.parseDaemonOptions("", nil, func(string) string { return "" })
		if err != nil {
			t.Fatalf("parseDaemonOptions failed: %v", err)
		}
		if opts.Version != version || opts.Commit != commit || opts.BuildDate != buildDate {
			t.Fatalf("expected build version metadata (%q,%q,%q), got (%q,%q,%q)", version, commit, buildDate, opts.Version, opts.Commit, opts.BuildDate)
		}
		if opts.DriveBaseURL != "" || opts.DriveUploadURL != "" ||
			opts.WebUIAddr != "" || opts.WebUIToken != "" ||
			opts.OAuthCallbackAddr != "" || opts.OAuthRedirectHost != "" ||
			opts.Debounce != 0 {
			t.Fatalf("expected zero QA options by default, got %+v", opts)
		}
	})

	t.Run("env vars populate options", func(t *testing.T) {
		env := map[string]string{
			"DRIVEWAY_DRIVE_BASE_URL":      "http://emu:9000/drive/v3",
			"DRIVEWAY_DRIVE_UPLOAD_URL":    "http://emu:9000/upload/drive/v3",
			"DRIVEWAY_WEBUI_ADDR":          "0.0.0.0:8787",
			"DRIVEWAY_WEBUI_TOKEN":         "env-token",
			"DRIVEWAY_OAUTH_CALLBACK_ADDR": "0.0.0.0:8788",
			"DRIVEWAY_OAUTH_REDIRECT_HOST": "localhost",
			"DRIVEWAY_DEBOUNCE_MS":         "250",
		}
		app := newApp()
		opts, err := app.parseDaemonOptions("/tmp/global.sock", nil, func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("parseDaemonOptions failed: %v", err)
		}
		if opts.Paths.SocketFile != "/tmp/global.sock" ||
			opts.DriveBaseURL != "http://emu:9000/drive/v3" ||
			opts.DriveUploadURL != "http://emu:9000/upload/drive/v3" ||
			opts.WebUIAddr != "0.0.0.0:8787" ||
			opts.WebUIToken != "env-token" ||
			opts.OAuthCallbackAddr != "0.0.0.0:8788" ||
			opts.OAuthRedirectHost != "localhost" ||
			opts.Debounce != 250*time.Millisecond {
			t.Fatalf("unexpected opts from env: %+v", opts)
		}
	})

	t.Run("flags override env vars", func(t *testing.T) {
		env := map[string]string{
			"DRIVEWAY_DRIVE_BASE_URL":      "http://env-emu/drive/v3",
			"DRIVEWAY_DRIVE_UPLOAD_URL":    "http://env-emu/upload/drive/v3",
			"DRIVEWAY_WEBUI_ADDR":          "0.0.0.0:8787",
			"DRIVEWAY_WEBUI_TOKEN":         "env-token",
			"DRIVEWAY_OAUTH_CALLBACK_ADDR": "0.0.0.0:8788",
			"DRIVEWAY_OAUTH_REDIRECT_HOST": "env-host",
			"DRIVEWAY_DEBOUNCE_MS":         "250",
		}
		cfgDir := filepath.Join(t.TempDir(), "cfg")
		args := []string{
			"--config-dir", cfgDir,
			"--socket", "/tmp/override.sock",
			"--drive-base-url", "http://flag-emu/drive/v3",
			"--drive-upload-url", "http://flag-emu/upload/drive/v3",
			"--webui-addr", "127.0.0.1:9999",
			"--webui-token", "flag-token",
			"--oauth-callback-addr", "127.0.0.1:9998",
			"--oauth-redirect-host", "flag-host",
			"--debounce-ms", "75",
		}
		app := newApp()
		opts, err := app.parseDaemonOptions("/tmp/global.sock", args, func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("parseDaemonOptions failed: %v", err)
		}
		if opts.Paths.ConfigDir != cfgDir ||
			opts.Paths.SocketFile != "/tmp/override.sock" ||
			opts.DriveBaseURL != "http://flag-emu/drive/v3" ||
			opts.DriveUploadURL != "http://flag-emu/upload/drive/v3" ||
			opts.WebUIAddr != "127.0.0.1:9999" ||
			opts.WebUIToken != "flag-token" ||
			opts.OAuthCallbackAddr != "127.0.0.1:9998" ||
			opts.OAuthRedirectHost != "flag-host" ||
			opts.Debounce != 75*time.Millisecond {
			t.Fatalf("unexpected opts from flag override: %+v", opts)
		}
	})

	t.Run("invalid DRIVEWAY_DEBOUNCE_MS errors unless flag overrides", func(t *testing.T) {
		env := func(k string) string {
			if k == "DRIVEWAY_DEBOUNCE_MS" {
				return "not-an-int"
			}
			return ""
		}
		app := newApp()
		if _, err := app.parseDaemonOptions("", nil, env); err == nil {
			t.Fatal("expected error for invalid DRIVEWAY_DEBOUNCE_MS")
		}
		opts, err := app.parseDaemonOptions("", []string{"--debounce-ms", "120"}, env)
		if err != nil {
			t.Fatalf("expected flag override to succeed, got %v", err)
		}
		if opts.Debounce != 120*time.Millisecond {
			t.Fatalf("Debounce = %v, want 120ms", opts.Debounce)
		}
	})
}

func TestCmdUIBrowserFlag(t *testing.T) {
	d, fake, cancel, errCh := setupRunningDaemonForCLI(t, true)
	defer fake.Close()
	defer func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Errorf("daemon did not stop")
		}
	}()

	var gotURL string
	var gotOpts desktopui.Options
	app := &cliApp{
		openUI: func(_ context.Context, targetURL string, opts desktopui.Options) error {
			gotURL = targetURL
			gotOpts = opts
			return nil
		},
	}
	sock := d.SocketPath()

	code, _, errOut := runCLI(app, "ui", "--socket", sock)
	if code != 0 {
		t.Fatalf("ui failed: code=%d err=%q", code, errOut)
	}
	if !strings.Contains(gotURL, "/auth/exchange?code=") {
		t.Fatalf("gotURL = %q, want exchange URL", gotURL)
	}
	if gotOpts.ForceBrowser {
		t.Fatal("expected ForceBrowser=false by default")
	}

	gotURL = ""
	code, _, errOut = runCLI(app, "ui", "--browser", "--socket", sock)
	if code != 0 {
		t.Fatalf("ui --browser failed: code=%d err=%q", code, errOut)
	}
	if !strings.Contains(gotURL, "/auth/exchange?code=") {
		t.Fatalf("gotURL = %q, want exchange URL", gotURL)
	}
	if !gotOpts.ForceBrowser {
		t.Fatal("expected ForceBrowser=true with --browser")
	}
}

func TestTrayUILauncher(t *testing.T) {
	t.Run("launches self binary with ui --socket", func(t *testing.T) {
		var launchedExe string
		var launchedArgs []string
		fallbackCalled := false

		launcher := newTrayUILauncherWithExec(
			func() (string, error) { return "/usr/bin/driveway", nil },
			func(exe string, args []string) error {
				launchedExe = exe
				launchedArgs = append([]string(nil), args...)
				return nil
			},
			"/run/user/1000/driveway.sock",
			func(string) error {
				fallbackCalled = true
				return nil
			},
		)

		if err := launcher("http://127.0.0.1:43210/auth?token=abc"); err != nil {
			t.Fatalf("launcher returned error: %v", err)
		}
		if fallbackCalled {
			t.Fatal("fallback should not be called when self-launch succeeds")
		}
		if launchedExe != "/usr/bin/driveway" {
			t.Fatalf("launchedExe = %q, want /usr/bin/driveway", launchedExe)
		}
		wantArgs := []string{"ui", "--socket", "/run/user/1000/driveway.sock"}
		if !reflect.DeepEqual(launchedArgs, wantArgs) {
			t.Fatalf("launchedArgs = %v, want %v", launchedArgs, wantArgs)
		}
	})

	t.Run("falls back to xdg-open when self-launch fails", func(t *testing.T) {
		var fallbackURL string
		launcher := newTrayUILauncherWithExec(
			func() (string, error) { return "/usr/bin/driveway", nil },
			func(string, []string) error { return errors.New("spawn failed") },
			"/run/user/1000/driveway.sock",
			func(u string) error {
				fallbackURL = u
				return nil
			},
		)

		const target = "http://127.0.0.1:43210/auth?token=abc"
		if err := launcher(target); err != nil {
			t.Fatalf("launcher returned error: %v", err)
		}
		if fallbackURL != target {
			t.Fatalf("fallbackURL = %q, want %q", fallbackURL, target)
		}
	})
}

func TestReexecDaemonEnv(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"DRIVEWAY_WEBUI_ADDR=127.0.0.1:9999",
		"DRIVEWAY_WEBUI_TOKEN=old-token",
	}
	got := reexecDaemonEnv(base, "http://127.0.0.1:38337/auth?token=new-secret", "new-secret")

	envMap := make(map[string]string, len(got))
	for _, entry := range got {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", entry)
		}
		if _, dup := envMap[k]; dup {
			t.Fatalf("duplicate env key %q in %v", k, got)
		}
		envMap[k] = v
	}

	if envMap["PATH"] != "/usr/bin" {
		t.Fatalf("PATH = %q, want /usr/bin", envMap["PATH"])
	}
	if envMap["DRIVEWAY_WEBUI_ADDR"] != "127.0.0.1:38337" {
		t.Fatalf("DRIVEWAY_WEBUI_ADDR = %q, want 127.0.0.1:38337", envMap["DRIVEWAY_WEBUI_ADDR"])
	}
	if envMap["DRIVEWAY_WEBUI_TOKEN"] != "new-secret" {
		t.Fatalf("DRIVEWAY_WEBUI_TOKEN = %q, want new-secret", envMap["DRIVEWAY_WEBUI_TOKEN"])
	}
}

func TestCLIValidationFixes(t *testing.T) {
	app := &cliApp{}

	// Missing --socket value returns exit code 2.
	for _, args := range [][]string{{"--socket"}, {"--socket="}, {"--socket", "   "}} {
		code, _, errOut := runCLI(app, args...)
		if code != 2 || !strings.Contains(errOut, "--socket") {
			t.Errorf("args %v: code=%d err=%q, want code 2 mentioning --socket", args, code, errOut)
		}
	}

	// openWithXDG rejects non-http/https schemes.
	for _, bad := range []string{"file:///etc/passwd", "javascript:alert(1)", "smb://host/share", "-flag"} {
		if err := openWithXDG(bad); err == nil {
			t.Errorf("openWithXDG(%q) should fail", bad)
		}
	}

	// Oversized credentials file (>1 MiB) is rejected before dialing daemon.
	bigCreds := filepath.Join(t.TempDir(), "big-creds.json")
	if err := os.WriteFile(bigCreds, make([]byte, maxCredsFileBytes+10), 0o600); err != nil {
		t.Fatalf("write oversized creds: %v", err)
	}
	code, _, errOut := runCLI(app, "auth", "credentials", bigCreds)
	if code != 1 || !strings.Contains(errOut, "excede o limite") {
		t.Errorf("oversized auth credentials: code=%d err=%q", code, errOut)
	}
}

func TestCLIImportCommand(t *testing.T) {
	d, fake, cancel, errCh := setupRunningDaemonForCLI(t, true)
	defer func() {
		cancel()
		<-errCh
		fake.Close()
	}()

	// Add a file inside "Documentos" folder (created by setupRunningDaemonForCLI).
	var docsID string
	for _, f := range fake.ListAllStoredFiles() {
		if f.Name == "Documentos" && f.MimeType == "application/vnd.google-apps.folder" {
			docsID = f.ID
			break
		}
	}
	if docsID == "" {
		t.Fatal("missing Documentos folder in fakedrive")
	}
	fake.AddFile("contrato.pdf", docsID, "application/pdf", []byte("contrato-bytes-abc"))

	insyncDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(insyncDir, "contrato.pdf"), []byte("contrato-bytes-abc"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := &cliApp{}
	sock := d.SocketPath()

	// Missing positional source arg fails with exit code 1.
	code, _, errOut := runCLI(app, "--socket", sock, "import")
	if code != 1 || !strings.Contains(errOut, "diretório local de origem") {
		t.Fatalf("expected usage error when missing source dir, got code=%d err=%q", code, errOut)
	}

	// Dry-run with --json.
	code, out, errOut := runCLI(app, "--socket", sock, "import", "--target", "Documentos", "--json", insyncDir)
	if code != 0 || errOut != "" {
		t.Fatalf("import dry-run failed: code=%d out=%q err=%q", code, out, errOut)
	}
	var dryReport model.ImportReport
	if err := json.Unmarshal([]byte(out), &dryReport); err != nil {
		t.Fatalf("decode dry-run JSON: %v (out=%q)", err, out)
	}
	if dryReport.Applied || dryReport.MovedCount != 1 {
		t.Fatalf("unexpected dry-run report: %+v", dryReport)
	}

	// Apply via CLI text output.
	code, out, errOut = runCLI(app, "--socket", sock, "import", "--target", "Documentos", "--apply", insyncDir)
	if code != 0 || errOut != "" {
		t.Fatalf("import apply failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "APLICADO") || !strings.Contains(out, "Binários movidos para o Driveway:         1") {
		t.Fatalf("unexpected CLI output:\n%s", out)
	}

	// Verify file moved to daemon's LocalRoot under cli@exemplo.com/Drive/Documentos/contrato.pdf.
	cfg := d.GetConfig(context.Background())
	movedPath := filepath.Join(cfg.LocalRoot, "cli@exemplo.com", "Drive", "Documentos", "contrato.pdf")
	if got, err := os.ReadFile(movedPath); err != nil || string(got) != "contrato-bytes-abc" {
		t.Fatalf("expected moved file at %s, err=%v data=%q", movedPath, err, got)
	}
}
