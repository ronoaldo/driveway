package main

import (
	"bytes"
	"context"
	"encoding/json"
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

	// status (text)
	code, out, errOut := runCLI(app, "status", "--socket", sock)
	if code != 0 || !strings.Contains(out, "cli@exemplo.com") {
		t.Fatalf("status failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// status --json
	code, out, errOut = runCLI(app, "status", "--json", "--socket", sock)
	if code != 0 {
		t.Fatalf("status --json failed: code=%d err=%q", code, errOut)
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
	if code != 0 || !strings.Contains(out, d.WebUIURL()) {
		t.Fatalf("ui failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if len(openedURLs) != 1 || openedURLs[0] != d.WebUIURL() {
		t.Fatalf("expected openURL called with %q, got %v", d.WebUIURL(), openedURLs)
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
func (f *fakeCLIMultiController) SyncNow(context.Context) error                    { return nil }
func (f *fakeCLIMultiController) Pause(context.Context) error                      { return nil }
func (f *fakeCLIMultiController) Resume(context.Context) error                     { return nil }
func (f *fakeCLIMultiController) SaveCredentials(context.Context, []byte) error    { return nil }
func (f *fakeCLIMultiController) StartAuth(context.Context) (string, error)        { return "", nil }
func (f *fakeCLIMultiController) Logout(context.Context) error                     { return nil }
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
