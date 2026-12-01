package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ronoaldo/driveway/internal/auth"
	"github.com/ronoaldo/driveway/internal/autostart"
	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/ipc"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
	"github.com/ronoaldo/driveway/internal/syncer"
	"github.com/ronoaldo/driveway/internal/webui"
)

const (
	defaultDebounce      = 1500 * time.Millisecond
	authFlowTimeout      = 5 * time.Minute
	startupAboutTimeout  = 2 * time.Second
	postAuthAboutTimeout = 15 * time.Second
	recentActivityLimit  = 50
	kvAccountEmail       = "account_email"
)

// Options configures a Daemon instance.
type Options struct {
	Paths                     config.Paths
	ExecPath                  string
	DriveBaseURL              string
	DriveUploadURL            string
	HTTPClient                *http.Client
	TrashDataHome             string
	Debounce                  time.Duration
	Now                       func() time.Time
	DisableAutostartSystemctl bool
}

// Daemon coordinates configuration, persistence, OAuth authentication, Drive
// synchronization, local IPC, local Web UI, and desktop autostart integration.
type Daemon struct {
	opts         Options
	paths        config.Paths
	store        *store.Store
	authMgr      *auth.Manager
	autostartMgr *autostart.Manager
	hub          *ipc.Broadcaster
	engine       *syncer.Engine
	ipcSrv       *ipc.Server
	webSrv       *webui.Server

	readyCh   chan struct{}
	readyOnce sync.Once
	closeOnce sync.Once
	wg        sync.WaitGroup

	mu            sync.RWMutex
	cfg           model.Config
	hasCreds      bool
	authenticated bool
	webUIURL      string
	webUIToken    string
	started       bool
	runCtx        context.Context
	runCancel     context.CancelFunc
	authCancel    context.CancelFunc
}

var _ ipc.Controller = (*Daemon)(nil)

// New constructs and wires a new Daemon without starting its background loops.
func New(opts Options) (*Daemon, error) {
	paths, err := resolvePaths(opts.Paths)
	if err != nil {
		return nil, fmt.Errorf("daemon: resolver caminhos XDG: %w", err)
	}

	for _, dir := range []string{paths.ConfigDir, paths.DataDir, paths.RuntimeDir} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("daemon: criar diretório %s: %w", dir, err)
		}
	}

	cfg, err := config.Load(paths.ConfigFile)
	if err != nil {
		return nil, fmt.Errorf("daemon: carregar configuração: %w", err)
	}

	st, err := store.Open(paths.DBFile)
	if err != nil {
		return nil, fmt.Errorf("daemon: abrir banco de dados: %w", err)
	}

	creds := loadInitialCredentials(cfg, paths)
	authMgr := auth.NewManager(creds, paths.TokenFile, opts.HTTPClient)

	autostartMgr, err := newAutostartManager(opts, paths)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("daemon: configurar autostart: %w", err)
	}

	hub := ipc.NewBroadcaster()

	debounce := opts.Debounce
	if debounce <= 0 {
		debounce = defaultDebounce
	}

	d := &Daemon{
		opts:         opts,
		paths:        paths,
		store:        st,
		authMgr:      authMgr,
		autostartMgr: autostartMgr,
		hub:          hub,
		readyCh:      make(chan struct{}),
		cfg:          cloneConfig(cfg),
		hasCreds:     creds != nil,
	}

	d.engine = syncer.NewEngine(syncer.Options{
		Config:        cloneConfig(cfg),
		Store:         st,
		TrashDataHome: opts.TrashDataHome,
		Debounce:      debounce,
		Now:           opts.Now,
		OnStatus:      d.broadcastStatus,
		OnActivity:    d.broadcastActivity,
	})

	d.ipcSrv = ipc.NewServer(paths.SocketFile, d, hub)

	webSrv, err := webui.NewServer(d, hub)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("daemon: criar servidor web ui: %w", err)
	}
	d.webSrv = webSrv
	d.webUIToken = webSrv.Token()

	return d, nil
}

// Start runs the Web UI server, IPC Unix socket server, and sync engine until
// ctx is canceled or Shutdown is invoked.
func (d *Daemon) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		return errors.New("daemon: já iniciado")
	}
	runCtx, runCancel := context.WithCancel(ctx)
	d.started = true
	d.runCtx = runCtx
	d.runCancel = runCancel
	d.mu.Unlock()

	defer runCancel()

	// Automatically attach Drive client if credentials/token are already present.
	d.attachExistingAuth(runCtx)

	// 1. Start local authenticated Web UI on 127.0.0.1:0.
	authURL, err := d.webSrv.Start(runCtx)
	if err != nil {
		_ = d.closeStore()
		return fmt.Errorf("daemon: iniciar web ui: %w", err)
	}
	d.mu.Lock()
	d.webUIURL = authURL
	d.webUIToken = d.webSrv.Token()
	d.mu.Unlock()

	// 2. Start Unix domain socket IPC server.
	ipcErrCh := make(chan error, 1)
	go func() {
		ipcErrCh <- d.ipcSrv.Start(runCtx)
	}()

	select {
	case <-d.ipcSrv.Ready():
	case err := <-ipcErrCh:
		runCancel()
		_ = d.webSrv.Close()
		_ = d.closeStore()
		return err
	case <-runCtx.Done():
		_ = d.webSrv.Close()
		_ = d.ipcSrv.Close()
		<-ipcErrCh
		_ = d.closeStore()
		return nil
	}

	// 3. Start synchronization engine in the background.
	engineErrCh := make(chan error, 1)
	go func() {
		engineErrCh <- d.engine.Start(runCtx)
	}()

	// Signal readiness once both Web UI and IPC are accepting connections.
	d.readyOnce.Do(func() {
		close(d.readyCh)
	})
	d.broadcastStatus(d.engine.Status())

	// 4. Wait until shutdown/cancellation or fatal component failure.
	var runErr error
	select {
	case <-runCtx.Done():
	case err := <-ipcErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			runErr = err
		}
		runCancel()
		ipcErrCh = nil
	case err := <-engineErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			runErr = err
		}
		runCancel()
		engineErrCh = nil
	}

	// 5. Graceful shutdown: cancel any background auth flow, stop servers and engine, then close SQLite.
	runCancel()
	d.cancelPendingAuth()

	_ = d.webSrv.Close()
	_ = d.ipcSrv.Close()

	if ipcErrCh != nil {
		if err := <-ipcErrCh; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
			runErr = err
		}
	}
	if engineErrCh != nil {
		if err := <-engineErrCh; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
			runErr = err
		}
	}

	d.wg.Wait()

	if err := d.closeStore(); err != nil && runErr == nil {
		runErr = err
	}

	return runErr
}

// Ready returns a channel that is closed once both the IPC socket server and
// the local Web UI server are accepting connections.
func (d *Daemon) Ready() <-chan struct{} {
	return d.readyCh
}

// WebUIURL returns the authenticated Web UI entry URL once started.
func (d *Daemon) WebUIURL() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.webUIURL
}

// WebUIToken returns the Web UI session token.
func (d *Daemon) WebUIToken() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.webUIToken
}

// SocketPath returns the path to the daemon's Unix domain socket.
func (d *Daemon) SocketPath() string {
	return d.paths.SocketFile
}

// Engine returns the underlying synchronization engine.
func (d *Daemon) Engine() *syncer.Engine {
	return d.engine
}

// Store returns the underlying SQLite state store.
func (d *Daemon) Store() *store.Store {
	return d.store
}

// Close closes the underlying SQLite store (safe to call multiple times).
func (d *Daemon) Close() error {
	return d.closeStore()
}

// Status returns the current enriched daemon status snapshot.
func (d *Daemon) Status(ctx context.Context) model.StatusSnapshot {
	return d.enrichStatus(ctx, d.engine.Status())
}

// GetConfig returns a copy of the active daemon configuration.
func (d *Daemon) GetConfig(_ context.Context) model.Config {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return cloneConfig(d.cfg)
}

// UpdateConfig validates, persists, and applies an updated configuration.
func (d *Daemon) UpdateConfig(_ context.Context, cfg model.Config) (model.Config, error) {
	if err := config.Validate(cfg); err != nil {
		return model.Config{}, err
	}
	if err := config.Save(d.paths.ConfigFile, cfg); err != nil {
		return model.Config{}, err
	}

	d.mu.Lock()
	prevCredsPath := d.cfg.CredentialsPath
	d.cfg = cloneConfig(cfg)
	d.mu.Unlock()

	if cfg.CredentialsPath != "" && cfg.CredentialsPath != prevCredsPath {
		if creds, err := auth.LoadCredentials(cfg.CredentialsPath); err == nil {
			d.authMgr.SetCredentials(creds)
			d.mu.Lock()
			d.hasCreds = true
			d.mu.Unlock()
		}
	}

	d.engine.UpdateConfig(cloneConfig(cfg))
	d.broadcastStatus(d.engine.Status())
	return cloneConfig(cfg), nil
}

// SyncNow triggers an immediate synchronization cycle or returns
// syncer.ErrUnauthenticated if the user is not authenticated.
func (d *Daemon) SyncNow(_ context.Context) error {
	if !d.isAuthenticated() {
		return syncer.ErrUnauthenticated
	}
	d.engine.TriggerSync()
	return nil
}

// Pause pauses automatic synchronization.
func (d *Daemon) Pause(_ context.Context) error {
	d.engine.Pause()
	d.broadcastStatus(d.engine.Status())
	return nil
}

// Resume resumes automatic synchronization and triggers a sync cycle.
func (d *Daemon) Resume(_ context.Context) error {
	d.engine.Resume()
	d.broadcastStatus(d.engine.Status())
	return nil
}

// SaveCredentials validates and saves OAuth client credentials JSON and updates
// the active configuration and auth manager.
func (d *Daemon) SaveCredentials(_ context.Context, raw []byte) error {
	creds, err := auth.SaveCredentials(d.paths.CredentialsFile, raw)
	if err != nil {
		return err
	}

	d.mu.RLock()
	cfg := cloneConfig(d.cfg)
	d.mu.RUnlock()

	cfg.CredentialsPath = d.paths.CredentialsFile
	if err := config.Save(d.paths.ConfigFile, cfg); err != nil {
		return err
	}

	d.mu.Lock()
	d.cfg = cloneConfig(cfg)
	d.hasCreds = true
	d.mu.Unlock()

	d.authMgr.SetCredentials(creds)
	d.engine.UpdateConfig(cloneConfig(cfg))
	d.broadcastStatus(d.engine.Status())
	return nil
}

// StartAuth starts a loopback OAuth 2.0 PKCE flow, returning the authorization
// URL immediately while completing token exchange in the background.
func (d *Daemon) StartAuth(_ context.Context) (string, error) {
	baseCtx := d.baseContext()
	authCtx, authCancel := context.WithTimeout(baseCtx, authFlowTimeout)

	authURL, waitFn, err := d.authMgr.StartAuthFlow(authCtx)
	if err != nil {
		authCancel()
		return "", err
	}

	// Cancel any superseded in-flight auth flow before installing the new one.
	d.mu.Lock()
	prevCancel := d.authCancel
	d.authCancel = authCancel
	d.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer authCancel()

		tok, err := waitFn(authCtx)
		if err != nil || tok == nil {
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("daemon: fluxo OAuth falhou: %v", err)
			}
			return
		}

		d.attachDriveClient(authCtx, postAuthAboutTimeout)
		d.engine.TriggerSync()
		d.broadcastStatus(d.engine.Status())
	}()

	return authURL, nil
}

// Logout signs out of Google Drive, clears stored tokens, detaches the Drive
// client from the sync engine, and removes the cached account email.
func (d *Daemon) Logout(ctx context.Context) error {
	d.cancelPendingAuth()

	d.mu.Lock()
	d.authenticated = false
	d.mu.Unlock()

	d.engine.SetDriveClient(nil, "")

	if err := d.authMgr.Logout(); err != nil {
		return err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if err := d.store.DeleteKV(ctx, kvAccountEmail); err != nil {
		log.Printf("daemon: erro ao remover account_email do store: %v", err)
	}

	d.broadcastStatus(d.engine.Status())
	return nil
}

// ListRemoteFolders lists remote Google Drive folders for selective sync.
func (d *Daemon) ListRemoteFolders(ctx context.Context, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	return d.engine.ListRemoteFolders(ctx, parentID, shared)
}

// GetSelectedFolders returns the currently configured selective-sync folders.
func (d *Daemon) GetSelectedFolders(ctx context.Context) ([]model.SelectedFolder, error) {
	return d.engine.GetSelectedFolders(ctx)
}

// SetSelectedFolders updates selective-sync folders and triggers a sync pass.
func (d *Daemon) SetSelectedFolders(ctx context.Context, folders []model.SelectedFolder, trashUnselected bool) error {
	if err := d.engine.SetSelectedFolders(ctx, folders, trashUnselected); err != nil {
		return err
	}
	if d.isAuthenticated() {
		d.engine.TriggerSync()
	}
	d.broadcastStatus(d.engine.Status())
	return nil
}

// SetAutostart enables or disables systemd/FreeDesktop autostart integration.
func (d *Daemon) SetAutostart(_ context.Context, enabled bool) error {
	var err error
	if enabled {
		err = d.autostartMgr.Enable()
	} else {
		err = d.autostartMgr.Disable()
	}
	if err != nil {
		return err
	}
	d.broadcastStatus(d.engine.Status())
	return nil
}

// Shutdown requests a clean, asynchronous termination of the running daemon so
// in-flight IPC/HTTP responses can finish flushing cleanly.
func (d *Daemon) Shutdown(_ context.Context) error {
	d.mu.RLock()
	cancel := d.runCancel
	d.mu.RUnlock()

	if cancel != nil {
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()
	}
	return nil
}

func (d *Daemon) attachExistingAuth(ctx context.Context) {
	if !d.authMgr.HasToken() {
		return
	}

	d.mu.RLock()
	hasCreds := d.hasCreds
	d.mu.RUnlock()

	if !hasCreds {
		// Allow pre-seeded unexpired access tokens (e.g., in tests) without credentials.json.
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := d.authMgr.AccessToken(probeCtx)
		cancel()
		if err != nil {
			return
		}
	}

	// If a cached email already exists, attach immediately without blocking startup
	// (important for fast offline boot) and refresh the email in the background.
	if cached, ok, err := d.store.GetKV(ctx, kvAccountEmail); err == nil && ok && cached != "" {
		client := d.newDriveClient()
		d.mu.Lock()
		d.authenticated = true
		d.mu.Unlock()
		d.engine.SetDriveClient(client, cached)

		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			aboutCtx, cancel := context.WithTimeout(ctx, startupAboutTimeout)
			email, err := client.AboutEmail(aboutCtx)
			cancel()
			if err == nil && email != "" && email != cached && d.isAuthenticated() {
				_ = d.store.SetKV(ctx, kvAccountEmail, email)
				d.engine.SetDriveClient(client, email)
				d.broadcastStatus(d.engine.Status())
			}
		}()
		return
	}

	d.attachDriveClient(ctx, startupAboutTimeout)
}

func (d *Daemon) attachDriveClient(ctx context.Context, aboutTimeout time.Duration) {
	client := d.newDriveClient()

	aboutCtx, cancel := context.WithTimeout(ctx, aboutTimeout)
	email, err := client.AboutEmail(aboutCtx)
	cancel()

	if err == nil && email != "" {
		if kvErr := d.store.SetKV(ctx, kvAccountEmail, email); kvErr != nil {
			log.Printf("daemon: erro ao salvar account_email em cache: %v", kvErr)
		}
	} else {
		if cached, ok, kvErr := d.store.GetKV(ctx, kvAccountEmail); kvErr == nil && ok {
			email = cached
		}
	}

	d.mu.Lock()
	d.authenticated = true
	d.mu.Unlock()

	d.engine.SetDriveClient(client, email)
}

func (d *Daemon) newDriveClient() *drive.HTTPClient {
	var opts []drive.Option
	if d.opts.DriveBaseURL != "" {
		opts = append(opts, drive.WithBaseURL(d.opts.DriveBaseURL))
	}
	if d.opts.DriveUploadURL != "" {
		opts = append(opts, drive.WithUploadURL(d.opts.DriveUploadURL))
	}
	if d.opts.HTTPClient != nil {
		opts = append(opts, drive.WithHTTPClient(d.opts.HTTPClient))
	}
	return drive.NewHTTPClient(d.authMgr, opts...)
}

func (d *Daemon) enrichStatus(ctx context.Context, snap model.StatusSnapshot) model.StatusSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}

	d.mu.RLock()
	webURL := d.webUIURL
	localRoot := d.cfg.LocalRoot
	authenticated := d.authenticated
	d.mu.RUnlock()

	if !authenticated {
		snap.State = model.StateUnauth
		snap.AccountEmail = ""
		snap.LastError = ""
	}
	snap.WebUIURL = webURL
	snap.AutostartOn = d.autostartMgr.IsEnabled()
	if snap.LocalRoot == "" {
		snap.LocalRoot = localRoot
	}

	if acts, err := d.store.ListRecentActivity(ctx, recentActivityLimit); err == nil {
		snap.RecentActivity = acts
	}
	if snap.RecentActivity == nil {
		snap.RecentActivity = []model.ActivityEntry{}
	}

	return snap
}

func (d *Daemon) broadcastStatus(snap model.StatusSnapshot) {
	enriched := d.enrichStatus(context.Background(), snap)
	d.hub.Publish(ipc.Event{
		Type:   ipc.EventTypeStatus,
		Status: &enriched,
	})
}

func (d *Daemon) broadcastActivity(act model.ActivityEntry) {
	entry := act
	d.hub.Publish(ipc.Event{
		Type:     ipc.EventTypeActivity,
		Activity: &entry,
	})
}

func (d *Daemon) isAuthenticated() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.authenticated
}

func (d *Daemon) baseContext() context.Context {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.runCtx != nil {
		return d.runCtx
	}
	return context.Background()
}

func (d *Daemon) cancelPendingAuth() {
	d.mu.Lock()
	cancel := d.authCancel
	d.authCancel = nil
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (d *Daemon) closeStore() error {
	var err error
	d.closeOnce.Do(func() {
		if d.store != nil {
			err = d.store.Close()
		}
	})
	return err
}

func resolvePaths(p config.Paths) (config.Paths, error) {
	defaults, err := config.ResolvePaths()
	if err != nil {
		// Only fail if caller didn't supply all required paths explicitly.
		if p.ConfigDir == "" || p.DataDir == "" || p.RuntimeDir == "" {
			return config.Paths{}, err
		}
	}

	out := p
	if out.ConfigDir == "" {
		if out.ConfigFile != "" {
			out.ConfigDir = filepath.Dir(out.ConfigFile)
		} else {
			out.ConfigDir = defaults.ConfigDir
		}
	}
	if out.ConfigFile == "" {
		out.ConfigFile = filepath.Join(out.ConfigDir, "config.json")
	}
	if out.TokenFile == "" {
		out.TokenFile = filepath.Join(out.ConfigDir, "token.json")
	}
	if out.CredentialsFile == "" {
		out.CredentialsFile = filepath.Join(out.ConfigDir, "credentials.json")
	}

	if out.DataDir == "" {
		if out.DBFile != "" {
			out.DataDir = filepath.Dir(out.DBFile)
		} else {
			out.DataDir = defaults.DataDir
		}
	}
	if out.DBFile == "" {
		out.DBFile = filepath.Join(out.DataDir, "state.db")
	}

	if out.RuntimeDir == "" {
		if out.SocketFile != "" {
			out.RuntimeDir = filepath.Dir(out.SocketFile)
		} else {
			out.RuntimeDir = defaults.RuntimeDir
		}
	}
	if out.SocketFile == "" {
		out.SocketFile = filepath.Join(out.RuntimeDir, "driveway.sock")
	}

	return out, nil
}

func loadInitialCredentials(cfg model.Config, paths config.Paths) *auth.Credentials {
	candidates := []string{}
	if cfg.CredentialsPath != "" {
		candidates = append(candidates, cfg.CredentialsPath)
	}
	if paths.CredentialsFile != "" && paths.CredentialsFile != cfg.CredentialsPath {
		candidates = append(candidates, paths.CredentialsFile)
	}
	for _, p := range candidates {
		creds, err := auth.LoadCredentials(p)
		if err == nil {
			return creds
		}
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("daemon: ignorando credenciais inválidas em %s: %v", p, err)
		}
	}
	return nil
}

func newAutostartManager(opts Options, paths config.Paths) (*autostart.Manager, error) {
	mgr, err := autostart.NewManager(opts.ExecPath)
	if err != nil {
		return nil, err
	}
	if opts.Paths.ConfigDir != "" {
		if filepath.Base(paths.ConfigDir) == "driveway" {
			mgr.ConfigHome = filepath.Dir(paths.ConfigDir)
		} else {
			mgr.ConfigHome = paths.ConfigDir
		}
	}
	if opts.Paths.DataDir != "" {
		if filepath.Base(paths.DataDir) == "driveway" {
			mgr.DataHome = filepath.Dir(paths.DataDir)
		} else {
			mgr.DataHome = paths.DataDir
		}
	}
	if opts.DisableAutostartSystemctl {
		mgr.RunSystemctl = false
	}
	return mgr, nil
}

func cloneConfig(cfg model.Config) model.Config {
	out := cfg
	if cfg.IgnorePatterns != nil {
		out.IgnorePatterns = append([]string(nil), cfg.IgnorePatterns...)
	}
	return out
}
