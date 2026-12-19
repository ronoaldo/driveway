// Package daemon coordinates configuration, per-account SQLite state stores,
// OAuth authentication, Drive synchronization engines, local IPC, and the Web UI.
package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ronoaldo/driveway/internal/audit"
	"github.com/ronoaldo/driveway/internal/auth"
	"github.com/ronoaldo/driveway/internal/autostart"
	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/fsutil"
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
	maxActivityLimit     = 1000
	maxActivityOffset    = 100000
	kvAccountEmail       = "account_email"
	storageQuotaTTL      = 5 * time.Minute
	storageQuotaTimeout  = 10 * time.Second
	localFolderSizeTTL   = 2 * time.Minute
)

// ErrRestartRequested is returned by Daemon.Start when the daemon exited cleanly
// in response to a Restart() request and should be re-executed by the caller.
var ErrRestartRequested = errors.New("daemon: restart requested")

// Options configures a Daemon instance.
type Options struct {
	Paths                     config.Paths
	ExecPath                  string
	Version                   string
	Commit                    string
	BuildDate                 string
	DriveBaseURL              string
	DriveUploadURL            string
	WebUIAddr                 string
	WebUIToken                string
	OAuthCallbackAddr         string
	OAuthRedirectHost         string
	HTTPClient                *http.Client
	TrashDataHome             string
	Debounce                  time.Duration
	BinaryWatchInterval       time.Duration
	Now                       func() time.Time
	DisableAutostartSystemctl bool
}

type accountRuntime struct {
	id             string
	mu             sync.RWMutex
	email          string
	authMgr        *auth.Manager
	store          *store.Store
	storeClosed    bool
	engine         *syncer.Engine
	cancel         context.CancelFunc
	done           chan struct{}
	quota          *model.StorageQuota
	quotaFetchedAt time.Time
	quotaFetching  bool
}

func (rt *accountRuntime) getStorageQuota() *model.StorageQuota {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.quota == nil {
		return nil
	}
	cp := *rt.quota
	return &cp
}

func (rt *accountRuntime) setStorageQuota(q model.StorageQuota, fetchedAt time.Time) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	cp := q
	rt.quota = &cp
	rt.quotaFetchedAt = fetchedAt
	rt.quotaFetching = false
}

func (rt *accountRuntime) getEmail() string {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.email
}

func (rt *accountRuntime) setEmail(email string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.email = email
}

func (rt *accountRuntime) getAuthMgr() *auth.Manager {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.authMgr
}

func (rt *accountRuntime) setAuthMgr(mgr *auth.Manager) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.authMgr = mgr
}

func (rt *accountRuntime) setKV(ctx context.Context, key, val string) error {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.storeClosed || rt.store == nil {
		return nil
	}
	return rt.store.SetKV(ctx, key, val)
}

func (rt *accountRuntime) getKV(ctx context.Context, key string) (string, bool, error) {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.storeClosed || rt.store == nil {
		return "", false, nil
	}
	return rt.store.GetKV(ctx, key)
}

func (rt *accountRuntime) queryActivity(ctx context.Context, filter store.ActivityFilter) ([]model.ActivityEntry, int, error) {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.storeClosed || rt.store == nil {
		return nil, 0, &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta removida: %s", rt.id)}
	}
	return rt.store.QueryActivity(ctx, filter)
}

func (rt *accountRuntime) listRecentActivity(ctx context.Context, limit int) ([]model.ActivityEntry, error) {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.storeClosed || rt.store == nil {
		return nil, nil
	}
	return rt.store.ListRecentActivity(ctx, limit)
}

func (rt *accountRuntime) closeStore(deleteEmailCtx context.Context) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.storeClosed || rt.store == nil {
		rt.storeClosed = true
		return nil
	}
	if deleteEmailCtx != nil {
		if err := rt.store.DeleteKV(deleteEmailCtx, kvAccountEmail); err != nil {
			log.Printf("daemon: erro ao remover account_email do store %s: %v", rt.id, err)
		}
	}
	err := rt.store.Close()
	rt.storeClosed = true
	rt.store = nil
	return err
}

// Daemon coordinates configuration, persistence, OAuth authentication, Drive
// synchronization, local IPC, local Web UI, and desktop autostart integration.
type Daemon struct {
	opts           Options
	paths          config.Paths
	fallbackStore  *store.Store
	fallbackEngine *syncer.Engine
	auditLog       *audit.Logger
	autostartMgr   *autostart.Manager
	hub            *ipc.Broadcaster
	ipcSrv         *ipc.Server
	webSrv         *webui.Server

	readyCh   chan struct{}
	readyOnce sync.Once
	closeOnce sync.Once
	wg        sync.WaitGroup

	configMu         sync.Mutex
	fallbackMu       sync.RWMutex
	localStorageMu   sync.RWMutex
	localSyncBytes   int64
	localSyncRoot    string
	localSyncAt      time.Time
	localSyncRunning bool
	mu               sync.RWMutex
	cfg              model.Config
	creds            *auth.Credentials
	hasCreds         bool
	accounts         map[string]*accountRuntime
	accountOrder     []string
	webUIURL         string
	webUIToken       string
	started          bool
	stopping         bool
	fallbackClosed   bool
	runCtx           context.Context
	runCancel        context.CancelFunc
	authCancel       context.CancelFunc
	updateAvailable  atomic.Bool
	restartRequested atomic.Bool
}

var (
	_ ipc.Controller        = (*Daemon)(nil)
	_ ipc.AccountController = (*Daemon)(nil)
	_ ipc.RestartController = (*Daemon)(nil)
)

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
		if err := config.EnsurePrivateDir(dir); err != nil {
			return nil, fmt.Errorf("daemon: criar/verificar diretório %s: %w", dir, err)
		}
	}

	cfg, err := config.Load(paths.ConfigFile)
	if err != nil {
		return nil, fmt.Errorf("daemon: carregar configuração: %w", err)
	}

	fallbackStore, err := store.Open(paths.DBFile)
	if err != nil {
		return nil, fmt.Errorf("daemon: abrir banco de dados: %w", err)
	}

	auditLog, err := audit.NewLogger(paths.AuditLogFile)
	if err != nil {
		_ = fallbackStore.Close()
		return nil, fmt.Errorf("daemon: abrir log de auditoria: %w", err)
	}

	creds, resolvedCredsPath := loadInitialCredentials(cfg, paths)
	if creds != nil && cfg.CredentialsPath == "" {
		cfg.CredentialsPath = resolvedCredsPath
	}

	autostartMgr, err := newAutostartManager(opts, paths)
	if err != nil {
		_ = auditLog.Close()
		_ = fallbackStore.Close()
		return nil, fmt.Errorf("daemon: configurar autostart: %w", err)
	}

	hub := ipc.NewBroadcaster()

	debounce := opts.Debounce
	if debounce <= 0 {
		debounce = defaultDebounce
	}
	opts.Debounce = debounce

	d := &Daemon{
		opts:          opts,
		paths:         paths,
		fallbackStore: fallbackStore,
		auditLog:      auditLog,
		autostartMgr:  autostartMgr,
		hub:           hub,
		readyCh:       make(chan struct{}),
		cfg:           cloneConfig(cfg),
		creds:         creds,
		hasCreds:      creds != nil,
		accounts:      make(map[string]*accountRuntime),
	}

	d.fallbackEngine = d.newAccountEngine("", nil, cloneConfig(cfg), fallbackStore)

	// Initialize any pre-configured accounts from config.json.
	for _, acctCfg := range cfg.Accounts {
		rt, initErr := d.initAccountRuntime(acctCfg, creds)
		if initErr != nil {
			_ = d.closeStore()
			return nil, fmt.Errorf("daemon: inicializar conta %s: %w", acctCfg.ID, initErr)
		}
		d.accounts[rt.id] = rt
		d.accountOrder = append(d.accountOrder, rt.id)
	}

	d.ipcSrv = ipc.NewServer(paths.SocketFile, d, hub)

	webSrv, err := webui.NewServerWithOptions(d, hub, webui.Options{
		ListenAddr:   opts.WebUIAddr,
		SessionToken: opts.WebUIToken,
	})
	if err != nil {
		_ = d.closeStore()
		return nil, fmt.Errorf("daemon: criar servidor web ui: %w", err)
	}
	d.webSrv = webSrv
	d.webUIToken = webSrv.Token()

	return d, nil
}

// Start runs the Web UI server, IPC Unix socket server, and sync engines until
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

	// Ensure local sync root has the driveway folder icon (.directory) on desktop file managers.
	d.mu.RLock()
	initLocalRoot := d.cfg.LocalRoot
	d.mu.RUnlock()
	if err := fsutil.EnsureFolderIcon(initLocalRoot, d.paths.DataDir); err != nil {
		log.Printf("daemon: aviso ao configurar ícone da pasta local: %v", err)
	}

	// Automatically migrate legacy single-account state if needed and attach Drive clients.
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

	// 3. Start synchronization engines for all configured accounts.
	for _, rt := range d.accountsSnapshot() {
		d.startAccountEngine(rt)
	}

	// 3b. Monitor the running executable on disk so package upgrades can be applied safely.
	if watcher, wErr := fsutil.NewBinaryWatcher(d.opts.ExecPath); wErr == nil {
		d.mu.Lock()
		canWatch := !d.stopping
		if canWatch {
			d.wg.Add(1)
		}
		d.mu.Unlock()
		if canWatch {
			go func() {
				defer d.wg.Done()
				watcher.Watch(runCtx, d.opts.BinaryWatchInterval, func() {
					if d.updateAvailable.CompareAndSwap(false, true) {
						log.Printf("daemon: nova versão detectada em %s; aguardando reinício do usuário", watcher.Path())
						d.broadcastStatusSnapshot()
					}
				})
			}()
		}
	}

	// Signal readiness once both Web UI and IPC are accepting connections.
	d.readyOnce.Do(func() {
		close(d.readyCh)
	})
	d.broadcastStatusSnapshot()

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
	}

	// 5. Graceful shutdown: mark stopping, cancel any background auth flow, stop servers and engines, then close SQLite.
	d.mu.Lock()
	d.stopping = true
	d.mu.Unlock()

	runCancel()
	d.cancelPendingAuth()

	_ = d.webSrv.Close()
	_ = d.ipcSrv.Close()

	if ipcErrCh != nil {
		if err := <-ipcErrCh; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
			runErr = err
		}
	}

	d.wg.Wait()

	if err := d.closeStore(); err != nil && runErr == nil {
		runErr = err
	}

	if runErr == nil && d.restartRequested.Load() {
		return ErrRestartRequested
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

// Engine returns the primary account's synchronization engine, or the fallback engine
// if no accounts are configured yet.
func (d *Daemon) Engine() *syncer.Engine {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.accountOrder) > 0 {
		if rt, ok := d.accounts[d.accountOrder[0]]; ok && rt.engine != nil {
			return rt.engine
		}
	}
	return d.fallbackEngine
}

// Store returns the primary account's SQLite state store, or the fallback store
// if no accounts are configured yet.
func (d *Daemon) Store() *store.Store {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.accountOrder) > 0 {
		if rt, ok := d.accounts[d.accountOrder[0]]; ok && rt.store != nil {
			return rt.store
		}
	}
	return d.fallbackStore
}

// Close closes all SQLite stores and the audit logger (safe to call multiple times).
func (d *Daemon) Close() error {
	return d.closeStore()
}

// Status returns the current enriched multi-account daemon status snapshot.
func (d *Daemon) Status(ctx context.Context) model.StatusSnapshot {
	return d.buildStatusSnapshot(ctx, "", nil)
}

// ListAccounts returns the status of all configured accounts in stable order.
func (d *Daemon) ListAccounts(_ context.Context) []model.AccountStatus {
	d.mu.RLock()
	order := append([]string(nil), d.accountOrder...)
	rts := make([]*accountRuntime, 0, len(order))
	for _, id := range order {
		if rt, ok := d.accounts[id]; ok {
			rts = append(rts, rt)
		}
	}
	acctCfgs := accountConfigMap(d.cfg.Accounts)
	d.mu.RUnlock()

	out := make([]model.AccountStatus, 0, len(rts))
	for _, rt := range rts {
		out = append(out, buildAccountStatus(rt, acctCfgs[rt.id], nil))
	}
	return out
}

// GetConfig returns a copy of the active daemon configuration.
func (d *Daemon) GetConfig(_ context.Context) model.Config {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return cloneConfig(d.cfg)
}

// UpdateConfig validates, persists, and applies an updated configuration.
func (d *Daemon) UpdateConfig(_ context.Context, cfg model.Config) (model.Config, error) {
	d.configMu.Lock()

	d.mu.RLock()
	prevCredsPath := d.cfg.CredentialsPath
	prevLocalRoot := d.cfg.LocalRoot
	existingAccounts := append([]model.AccountConfig(nil), d.cfg.Accounts...)
	hasCreds := d.hasCreds
	d.mu.RUnlock()

	// Always preserve runtime-managed Accounts so concurrent add/remove/pause
	// updates are never overwritten by stale client snapshots.
	cfg.Accounts = existingAccounts
	if cfg.CredentialsPath == "" && hasCreds && prevCredsPath != "" {
		cfg.CredentialsPath = prevCredsPath
	}

	if err := config.Validate(cfg); err != nil {
		d.configMu.Unlock()
		return model.Config{}, &ipc.APIError{StatusCode: http.StatusBadRequest, Message: err.Error()}
	}

	var newCreds *auth.Credentials
	if cfg.CredentialsPath != "" && cfg.CredentialsPath != prevCredsPath {
		loaded, err := auth.LoadCredentials(cfg.CredentialsPath)
		if err != nil {
			d.configMu.Unlock()
			return model.Config{}, &ipc.APIError{StatusCode: http.StatusBadRequest, Message: err.Error()}
		}
		newCreds = loaded
	}

	if err := config.Save(d.paths.ConfigFile, cfg); err != nil {
		d.configMu.Unlock()
		return model.Config{}, err
	}

	d.mu.Lock()
	d.cfg = cloneConfig(cfg)
	if newCreds != nil {
		d.creds = newCreds
		d.hasCreds = true
	}
	rts := make([]*accountRuntime, 0, len(d.accountOrder))
	for _, id := range d.accountOrder {
		if rt, ok := d.accounts[id]; ok {
			rts = append(rts, rt)
		}
	}
	acctCfgs := accountConfigMap(d.cfg.Accounts)
	fbEngine := d.fallbackEngine
	d.mu.Unlock()
	d.configMu.Unlock()

	if cfg.LocalRoot != "" && cfg.LocalRoot != prevLocalRoot {
		if err := fsutil.EnsureFolderIcon(cfg.LocalRoot, d.paths.DataDir); err != nil {
			log.Printf("daemon: aviso ao configurar ícone da pasta local: %v", err)
		}
	}

	if newCreds != nil {
		for _, rt := range rts {
			if mgr := rt.getAuthMgr(); mgr != nil {
				mgr.SetCredentials(newCreds)
			}
		}
	}

	if fbEngine != nil {
		fbEngine.UpdateConfig(cloneConfig(cfg))
	}
	for _, rt := range rts {
		acctCfg, ok := acctCfgs[rt.id]
		if !ok {
			acctCfg = model.AccountConfig{ID: rt.id, Email: rt.getEmail()}
		}
		rt.engine.UpdateConfig(accountEngineConfig(cfg, acctCfg))
	}

	d.broadcastStatusSnapshot()
	return cloneConfig(cfg), nil
}

// SyncNow triggers an immediate synchronization cycle for all authenticated accounts
// or returns syncer.ErrUnauthenticated if none are authenticated.
func (d *Daemon) SyncNow(ctx context.Context) error {
	return d.SyncAccount(ctx, "")
}

// SyncAccount triggers an immediate synchronization cycle for accountID (or all accounts when empty).
func (d *Daemon) SyncAccount(_ context.Context, accountID string) error {
	return d.triggerAccountSync(accountID, false)
}

// FullSyncAccount marks accountID (or all authenticated accounts when empty) for a
// full remote+local scan and triggers an immediate synchronization cycle.
func (d *Daemon) FullSyncAccount(_ context.Context, accountID string) error {
	return d.triggerAccountSync(accountID, true)
}

func (d *Daemon) triggerAccountSync(accountID string, full bool) error {
	trigger := func(eng *syncer.Engine) {
		if full {
			eng.TriggerFullSync()
			return
		}
		eng.TriggerSync()
	}

	if accountID == "" {
		rts := d.accountsSnapshot()
		triggered := 0
		for _, rt := range rts {
			if rt.engine.Status().State != model.StateUnauth {
				trigger(rt.engine)
				triggered++
			}
		}
		if triggered == 0 {
			return &ipc.APIError{StatusCode: http.StatusUnauthorized, Message: syncer.ErrUnauthenticated.Error()}
		}
		return nil
	}

	rt, ok := d.lookupAccount(accountID)
	if !ok {
		return &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta não encontrada: %s", accountID)}
	}
	if rt.engine.Status().State == model.StateUnauth {
		return &ipc.APIError{StatusCode: http.StatusUnauthorized, Message: syncer.ErrUnauthenticated.Error()}
	}
	trigger(rt.engine)
	return nil
}

// Pause pauses automatic synchronization for all accounts.
func (d *Daemon) Pause(ctx context.Context) error {
	return d.PauseAccount(ctx, "")
}

// PauseAccount pauses automatic synchronization for accountID (or all accounts when empty).
func (d *Daemon) PauseAccount(_ context.Context, accountID string) error {
	if accountID == "" {
		rts := d.accountsSnapshot()
		if len(rts) == 0 {
			if fb := d.getFallbackEngine(); fb != nil {
				fb.Pause()
			}
			d.broadcastStatusSnapshot()
			return nil
		}
		for _, rt := range rts {
			rt.engine.Pause()
		}
		d.setAccountsPaused("", true)
		d.broadcastStatusSnapshot()
		return nil
	}

	rt, ok := d.lookupAccount(accountID)
	if !ok {
		return &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta não encontrada: %s", accountID)}
	}
	rt.engine.Pause()
	d.setAccountsPaused(accountID, true)
	d.broadcastStatusSnapshot()
	return nil
}

// Resume resumes automatic synchronization and triggers a sync cycle for all accounts.
func (d *Daemon) Resume(ctx context.Context) error {
	return d.ResumeAccount(ctx, "")
}

// ResumeAccount resumes automatic synchronization for accountID (or all accounts when empty).
func (d *Daemon) ResumeAccount(_ context.Context, accountID string) error {
	if accountID == "" {
		rts := d.accountsSnapshot()
		if len(rts) == 0 {
			if fb := d.getFallbackEngine(); fb != nil {
				fb.Resume()
			}
			d.broadcastStatusSnapshot()
			return nil
		}
		for _, rt := range rts {
			rt.engine.Resume()
		}
		d.setAccountsPaused("", false)
		d.broadcastStatusSnapshot()
		return nil
	}

	rt, ok := d.lookupAccount(accountID)
	if !ok {
		return &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta não encontrada: %s", accountID)}
	}
	rt.engine.Resume()
	d.setAccountsPaused(accountID, false)
	d.broadcastStatusSnapshot()
	return nil
}

// SaveCredentials validates and saves OAuth client credentials JSON and updates
// the active configuration and all account auth managers.
func (d *Daemon) SaveCredentials(_ context.Context, raw []byte) error {
	creds, err := auth.SaveCredentials(d.paths.CredentialsFile, raw)
	if err != nil {
		return &ipc.APIError{StatusCode: http.StatusBadRequest, Message: err.Error()}
	}

	d.configMu.Lock()
	d.mu.Lock()
	cfg := cloneConfig(d.cfg)
	cfg.CredentialsPath = d.paths.CredentialsFile
	if err := config.Save(d.paths.ConfigFile, cfg); err != nil {
		d.mu.Unlock()
		d.configMu.Unlock()
		return err
	}
	d.cfg = cloneConfig(cfg)
	d.creds = creds
	d.hasCreds = true
	rts := make([]*accountRuntime, 0, len(d.accountOrder))
	for _, id := range d.accountOrder {
		if rt, ok := d.accounts[id]; ok {
			rts = append(rts, rt)
		}
	}
	acctCfgs := accountConfigMap(d.cfg.Accounts)
	fbEngine := d.fallbackEngine
	d.mu.Unlock()
	d.configMu.Unlock()

	if fbEngine != nil {
		fbEngine.UpdateConfig(cloneConfig(cfg))
	}
	for _, rt := range rts {
		if mgr := rt.getAuthMgr(); mgr != nil {
			mgr.SetCredentials(creds)
		}
		acctCfg, ok := acctCfgs[rt.id]
		if !ok {
			acctCfg = model.AccountConfig{ID: rt.id, Email: rt.getEmail()}
		}
		rt.engine.UpdateConfig(accountEngineConfig(cfg, acctCfg))
	}

	d.broadcastStatusSnapshot()
	return nil
}

// StartAuth starts a loopback OAuth 2.0 PKCE flow using a temporary auth.Manager
// so existing accounts are untouched, returning the authorization URL immediately
// while completing token exchange and account registration in the background.
func (d *Daemon) StartAuth(ctx context.Context) (string, error) {
	return d.startAuthWithHint(ctx, "")
}

// ReconnectAccount starts a loopback OAuth 2.0 PKCE flow for an existing account,
// pre-filling its email as login_hint so the user can re-authenticate in one click.
func (d *Daemon) ReconnectAccount(ctx context.Context, accountID string) (string, error) {
	rt, ok := d.lookupAccount(accountID)
	if !ok {
		return "", &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta %q não encontrada", accountID)}
	}
	return d.startAuthWithHint(ctx, rt.getEmail())
}

func (d *Daemon) startAuthWithHint(_ context.Context, loginHint string) (string, error) {
	d.mu.RLock()
	stopping := d.stopping
	creds := d.creds
	d.mu.RUnlock()

	if stopping {
		return "", &ipc.APIError{StatusCode: http.StatusConflict, Message: "daemon em encerramento"}
	}

	baseCtx := d.baseContext()
	authCtx, authCancel := context.WithTimeout(baseCtx, authFlowTimeout)

	tempAuthMgr := d.newAuthManager(creds, "")
	authURL, waitFn, err := tempAuthMgr.StartAuthFlowWithHint(authCtx, loginHint)
	if err != nil {
		authCancel()
		return "", mapControllerErr(err)
	}

	// Cancel any superseded in-flight auth flow before installing the new one.
	d.mu.Lock()
	if d.stopping {
		d.mu.Unlock()
		authCancel()
		return "", &ipc.APIError{StatusCode: http.StatusConflict, Message: "daemon em encerramento"}
	}
	prevCancel := d.authCancel
	d.authCancel = authCancel
	d.wg.Add(1)
	d.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}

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

		if err := d.completeAuthFlow(authCtx, tempAuthMgr, tok); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("daemon: erro ao registrar conta autenticada: %v", err)
		}
	}()

	return authURL, nil
}

func (d *Daemon) completeAuthFlow(ctx context.Context, tempAuthMgr *auth.Manager, tok *auth.Token) error {
	tempClient := d.newDriveClient(tempAuthMgr)
	aboutCtx, cancel := context.WithTimeout(ctx, postAuthAboutTimeout)
	email, aboutErr := tempClient.AboutEmail(aboutCtx)
	cancel()

	accountID := config.AccountIDForEmail(email)
	if aboutErr != nil || accountID == "" {
		accountID = fmt.Sprintf("account-%d", time.Now().UnixNano())
	}

	tokenPath := d.paths.AccountTokenFile(accountID)
	if err := auth.SaveToken(tokenPath, tok); err != nil {
		return fmt.Errorf("salvar token da conta %s: %w", accountID, err)
	}

	d.mu.Lock()
	creds := d.creds
	cfg := cloneConfig(d.cfg)
	existingRT, exists := d.accounts[accountID]
	d.mu.Unlock()

	newAuthMgr := d.newAuthManager(creds, tokenPath)
	driveClient := d.newDriveClient(newAuthMgr)

	if exists {
		d.configMu.Lock()
		d.mu.Lock()
		existingRT.setAuthMgr(newAuthMgr)
		if email != "" {
			existingRT.setEmail(email)
		}
		acctEmail := existingRT.getEmail()
		for i := range d.cfg.Accounts {
			if d.cfg.Accounts[i].ID == accountID && email != "" {
				d.cfg.Accounts[i].Email = email
			}
		}
		updatedCfg := cloneConfig(d.cfg)
		d.mu.Unlock()

		if acctEmail != "" {
			if kvErr := existingRT.setKV(ctx, kvAccountEmail, acctEmail); kvErr != nil {
				log.Printf("daemon: erro ao atualizar account_email em cache: %v", kvErr)
			}
		}
		if err := config.Save(d.paths.ConfigFile, updatedCfg); err != nil {
			log.Printf("daemon: erro ao salvar configuração após reconexão: %v", err)
		}
		d.configMu.Unlock()
		existingRT.engine.SetDriveClient(driveClient, acctEmail)
		existingRT.engine.TriggerSync()
		d.broadcastStatusSnapshot()
		return nil
	}

	syncAll := false
	syncRoot := false
	if len(cfg.Accounts) == 0 {
		syncAll = cfg.SyncAllMyDrive
		syncRoot = cfg.SyncRootFiles
	}
	acctCfg := model.AccountConfig{
		ID:             accountID,
		Email:          email,
		SyncAllMyDrive: syncAll,
		SyncRootFiles:  syncRoot,
	}

	rt, err := d.initAccountRuntime(acctCfg, creds)
	if err != nil {
		return err
	}
	rt.setAuthMgr(newAuthMgr)
	if email != "" {
		if kvErr := rt.setKV(ctx, kvAccountEmail, email); kvErr != nil {
			log.Printf("daemon: erro ao salvar account_email em cache: %v", kvErr)
		}
	}
	rt.engine.SetDriveClient(driveClient, email)

	d.configMu.Lock()
	d.mu.Lock()
	// Re-check in case of concurrent auth completion for the same accountID.
	if dup, dupExists := d.accounts[accountID]; dupExists {
		dup.setAuthMgr(newAuthMgr)
		if email != "" {
			dup.setEmail(email)
		}
		dupEmail := dup.getEmail()
		for i := range d.cfg.Accounts {
			if d.cfg.Accounts[i].ID == accountID && email != "" {
				d.cfg.Accounts[i].Email = email
			}
		}
		updatedDupCfg := cloneConfig(d.cfg)
		d.mu.Unlock()
		_ = rt.closeStore(nil)
		if dupEmail != "" {
			_ = dup.setKV(ctx, kvAccountEmail, dupEmail)
		}
		_ = config.Save(d.paths.ConfigFile, updatedDupCfg)
		d.configMu.Unlock()
		dup.engine.SetDriveClient(driveClient, dupEmail)
		dup.engine.TriggerSync()
		d.refreshAccountQuotaAsync(dup, true)
		d.broadcastStatusSnapshot()
		return nil
	}
	d.accounts[accountID] = rt
	d.accountOrder = append(d.accountOrder, accountID)
	d.cfg.Accounts = append(d.cfg.Accounts, acctCfg)
	updatedCfg := cloneConfig(d.cfg)
	started := d.started
	d.mu.Unlock()

	if err := config.Save(d.paths.ConfigFile, updatedCfg); err != nil {
		log.Printf("daemon: erro ao salvar configuração após adicionar conta: %v", err)
	}
	d.configMu.Unlock()

	if started {
		d.startAccountEngine(rt)
	}
	d.refreshAccountQuotaAsync(rt, true)
	d.broadcastStatusSnapshot()
	return nil
}

// RemoveAccount stops the account's sync engine, closes its store, deletes its
// OAuth token, and removes it from config.json without deleting local user files.
func (d *Daemon) RemoveAccount(ctx context.Context, accountID string) error {
	if ctx == nil {
		ctx = context.Background()
	}

	d.configMu.Lock()
	d.mu.Lock()
	rt, ok := d.accounts[accountID]
	if !ok {
		d.mu.Unlock()
		d.configMu.Unlock()
		return &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta não encontrada: %s", accountID)}
	}

	delete(d.accounts, accountID)
	nextOrder := make([]string, 0, len(d.accountOrder))
	for _, id := range d.accountOrder {
		if id != accountID {
			nextOrder = append(nextOrder, id)
		}
	}
	d.accountOrder = nextOrder

	nextAccounts := make([]model.AccountConfig, 0, len(d.cfg.Accounts))
	for _, a := range d.cfg.Accounts {
		if a.ID != accountID {
			nextAccounts = append(nextAccounts, a)
		}
	}
	d.cfg.Accounts = nextAccounts
	cfgCopy := cloneConfig(d.cfg)

	cancel := rt.cancel
	done := rt.done
	rt.cancel = nil
	d.mu.Unlock()

	var errs []error
	if err := config.Save(d.paths.ConfigFile, cfgCopy); err != nil {
		errs = append(errs, err)
	}
	d.configMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}

	rt.engine.SetDriveClient(nil, "")

	if authMgr := rt.getAuthMgr(); authMgr != nil {
		if err := authMgr.Logout(); err != nil {
			errs = append(errs, err)
		}
	}
	if err := auth.DeleteToken(d.paths.AccountTokenFile(accountID)); err != nil {
		errs = append(errs, err)
	}

	kvCtx := ctx
	var kvCancel context.CancelFunc
	if kvCtx.Err() != nil {
		kvCtx, kvCancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer kvCancel()
	}
	if err := rt.closeStore(kvCtx); err != nil {
		errs = append(errs, err)
	}

	d.broadcastStatusSnapshot()
	return errors.Join(errs...)
}

// Logout disconnects the primary account (if any) and clears any legacy token.json
// and fallback cached email for backward compatibility.
func (d *Daemon) Logout(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d.cancelPendingAuth()

	var errs []error
	if err := auth.DeleteToken(d.paths.TokenFile); err != nil {
		errs = append(errs, err)
	}
	d.fallbackMu.RLock()
	d.mu.RLock()
	fbStore := d.fallbackStore
	fbEngine := d.fallbackEngine
	d.mu.RUnlock()
	if fbStore != nil {
		if err := fbStore.DeleteKV(ctx, kvAccountEmail); err != nil {
			log.Printf("daemon: erro ao remover account_email do fallback store: %v", err)
		}
	}
	d.fallbackMu.RUnlock()
	if fbEngine != nil {
		fbEngine.SetDriveClient(nil, "")
	}

	d.mu.RLock()
	var primaryID string
	if len(d.accountOrder) > 0 {
		primaryID = d.accountOrder[0]
	}
	d.mu.RUnlock()

	if primaryID != "" {
		if err := d.RemoveAccount(ctx, primaryID); err != nil {
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	}

	d.broadcastStatusSnapshot()
	return errors.Join(errs...)
}

// ListRemoteFolders lists remote Google Drive folders for the primary account.
func (d *Daemon) ListRemoteFolders(ctx context.Context, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	return d.ListAccountRemoteFolders(ctx, "", parentID, shared)
}

// ListAccountRemoteFolders lists remote Google Drive folders for accountID (or primary when empty).
func (d *Daemon) ListAccountRemoteFolders(ctx context.Context, accountID, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	eng, err := d.resolveAccountEngine(accountID)
	if err != nil {
		return nil, err
	}
	folders, err := eng.ListRemoteFolders(ctx, parentID, shared)
	return folders, mapControllerErr(err)
}

// GetSelectedFolders returns the currently configured selective-sync folders for the primary account.
func (d *Daemon) GetSelectedFolders(ctx context.Context) ([]model.SelectedFolder, error) {
	return d.GetAccountSelectedFolders(ctx, "")
}

// GetAccountSelectedFolders returns the selective-sync folders for accountID (or primary when empty).
func (d *Daemon) GetAccountSelectedFolders(ctx context.Context, accountID string) ([]model.SelectedFolder, error) {
	eng, err := d.resolveAccountEngine(accountID)
	if err != nil {
		return nil, err
	}
	folders, err := eng.GetSelectedFolders(ctx)
	return folders, mapControllerErr(err)
}

// SetSelectedFolders updates selective-sync folders for the primary account and triggers a sync pass.
func (d *Daemon) SetSelectedFolders(ctx context.Context, folders []model.SelectedFolder, trashUnselected bool) error {
	return d.SetAccountSelectedFolders(ctx, "", folders, trashUnselected)
}

// SetAccountSelectedFolders updates selective-sync folders for accountID (or primary when empty).
func (d *Daemon) SetAccountSelectedFolders(ctx context.Context, accountID string, folders []model.SelectedFolder, trashUnselected bool) error {
	eng, err := d.resolveAccountEngine(accountID)
	if err != nil {
		return err
	}
	if err := eng.SetSelectedFolders(ctx, folders, trashUnselected); err != nil {
		return mapControllerErr(err)
	}
	if eng.Status().State != model.StateUnauth {
		eng.TriggerSync()
	}
	d.broadcastStatusSnapshot()
	return nil
}

// ResolveAccountFolderConflict resolves a pending manual folder conflict for accountID (or primary when empty).
func (d *Daemon) ResolveAccountFolderConflict(ctx context.Context, accountID, conflictID string, action model.FolderConflictAction, newName string) error {
	eng, err := d.resolveAccountEngine(accountID)
	if err != nil {
		return err
	}
	if err := eng.ResolveFolderConflict(ctx, conflictID, action, newName); err != nil {
		return mapControllerErr(err)
	}
	d.broadcastStatusSnapshot()
	return nil
}

// ImportAccountLocal runs a dry-run or applied local folder import for accountID (or primary when empty).
func (d *Daemon) ImportAccountLocal(ctx context.Context, accountID string, req model.ImportRequest) (model.ImportReport, error) {
	eng, err := d.resolveAccountEngineByIDOrEmail(accountID)
	if err != nil {
		return model.ImportReport{}, err
	}
	report, err := eng.ImportLocal(ctx, req)
	if err != nil {
		return model.ImportReport{}, mapControllerErr(err)
	}
	d.broadcastStatusSnapshot()
	return report, nil
}

// UpdateAccountSyncSettings updates per-account root sync settings, saves config.json,
// applies them to the account's engine, and triggers a sync if authenticated.
func (d *Daemon) UpdateAccountSyncSettings(_ context.Context, accountID string, syncAllMyDrive, syncRootFiles bool) (model.AccountStatus, error) {
	d.configMu.Lock()
	d.mu.Lock()
	rt, ok := d.accounts[accountID]
	if !ok {
		d.mu.Unlock()
		d.configMu.Unlock()
		return model.AccountStatus{}, &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta não encontrada: %s", accountID)}
	}

	var updatedAcct model.AccountConfig
	foundInCfg := false
	for i := range d.cfg.Accounts {
		if d.cfg.Accounts[i].ID == accountID {
			d.cfg.Accounts[i].SyncAllMyDrive = syncAllMyDrive
			d.cfg.Accounts[i].SyncRootFiles = syncRootFiles
			updatedAcct = d.cfg.Accounts[i]
			foundInCfg = true
			break
		}
	}
	if !foundInCfg {
		updatedAcct = model.AccountConfig{
			ID:             accountID,
			Email:          rt.getEmail(),
			SyncAllMyDrive: syncAllMyDrive,
			SyncRootFiles:  syncRootFiles,
		}
		d.cfg.Accounts = append(d.cfg.Accounts, updatedAcct)
	}
	if len(d.cfg.Accounts) == 1 {
		d.cfg.SyncAllMyDrive = syncAllMyDrive
		d.cfg.SyncRootFiles = syncRootFiles
	}
	cfgCopy := cloneConfig(d.cfg)
	engCfg := accountEngineConfig(d.cfg, updatedAcct)
	d.mu.Unlock()

	if err := config.Save(d.paths.ConfigFile, cfgCopy); err != nil {
		d.configMu.Unlock()
		return model.AccountStatus{}, err
	}
	d.configMu.Unlock()

	rt.engine.UpdateConfig(engCfg)
	if rt.engine.Status().State != model.StateUnauth {
		rt.engine.TriggerSync()
	}

	status := buildAccountStatus(rt, updatedAcct, nil)
	d.broadcastStatusSnapshot()
	return status, nil
}

// ListActivity queries stored activity history across all accounts with optional filtering and pagination.
func (d *Daemon) ListActivity(ctx context.Context, action, query string, limit, offset int) (ipc.ActivityListResponse, error) {
	return d.ListAccountActivity(ctx, "", action, query, limit, offset)
}

// ListAccountActivity queries stored activity history for accountID (or merged across all accounts when empty).
func (d *Daemon) ListAccountActivity(ctx context.Context, accountID, action, query string, limit, offset int) (ipc.ActivityListResponse, error) {
	return d.ListAccountActivityByDate(ctx, accountID, action, query, "", limit, offset)
}

// ListAccountActivityByDate queries stored activity history optionally restricted to a local calendar date (YYYY-MM-DD).
func (d *Daemon) ListAccountActivityByDate(ctx context.Context, accountID, action, query, date string, limit, offset int) (ipc.ActivityListResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if limit < 0 {
		return ipc.ActivityListResponse{}, &ipc.APIError{StatusCode: http.StatusBadRequest, Message: "limit não pode ser negativo"}
	}
	if offset < 0 {
		return ipc.ActivityListResponse{}, &ipc.APIError{StatusCode: http.StatusBadRequest, Message: "offset não pode ser negativo"}
	}
	if limit > maxActivityLimit {
		limit = maxActivityLimit
	}
	if offset > maxActivityOffset {
		offset = maxActivityOffset
	}

	var sincePtr, untilPtr *time.Time
	if strings.TrimSpace(date) != "" {
		dayStart, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(date), time.Local)
		if err != nil {
			return ipc.ActivityListResponse{}, &ipc.APIError{StatusCode: http.StatusBadRequest, Message: fmt.Sprintf("data inválida %q (use YYYY-MM-DD)", date)}
		}
		dayEnd := dayStart.AddDate(0, 0, 1)
		sincePtr = &dayStart
		untilPtr = &dayEnd
	}

	if accountID != "" {
		rt, ok := d.lookupAccount(accountID)
		if !ok {
			return ipc.ActivityListResponse{}, &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta não encontrada: %s", accountID)}
		}
		entries, total, err := rt.queryActivity(ctx, store.ActivityFilter{
			Action: action,
			Query:  query,
			Since:  sincePtr,
			Until:  untilPtr,
			Limit:  limit,
			Offset: offset,
		})
		if err != nil {
			return ipc.ActivityListResponse{}, err
		}
		fillActivityAccountEmail(entries, rt.getEmail())
		if entries == nil {
			entries = []model.ActivityEntry{}
		}
		return ipc.ActivityListResponse{
			Entries:      entries,
			Total:        total,
			AuditLogPath: d.paths.AuditLogFile,
		}, nil
	}

	rts := d.accountsSnapshot()
	if len(rts) == 0 {
		entries, total, err := d.queryFallbackActivity(ctx, store.ActivityFilter{
			Action: action,
			Query:  query,
			Since:  sincePtr,
			Until:  untilPtr,
			Limit:  limit,
			Offset: offset,
		})
		if err != nil {
			return ipc.ActivityListResponse{}, err
		}
		if entries == nil {
			entries = []model.ActivityEntry{}
		}
		return ipc.ActivityListResponse{
			Entries:      entries,
			Total:        total,
			AuditLogPath: d.paths.AuditLogFile,
		}, nil
	}

	if len(rts) == 1 {
		entries, total, err := rts[0].queryActivity(ctx, store.ActivityFilter{
			Action: action,
			Query:  query,
			Since:  sincePtr,
			Until:  untilPtr,
			Limit:  limit,
			Offset: offset,
		})
		if err != nil {
			return ipc.ActivityListResponse{}, err
		}
		fillActivityAccountEmail(entries, rts[0].getEmail())
		if entries == nil {
			entries = []model.ActivityEntry{}
		}
		return ipc.ActivityListResponse{
			Entries:      entries,
			Total:        total,
			AuditLogPath: d.paths.AuditLogFile,
		}, nil
	}

	effectiveLimit := limit
	if effectiveLimit <= 0 {
		effectiveLimit = recentActivityLimit
	}
	effectiveOffset := offset
	if effectiveOffset < 0 {
		effectiveOffset = 0
	}
	fetchLimit := effectiveOffset + effectiveLimit
	if fetchLimit < 200 {
		fetchLimit = 200
	}

	var merged []model.ActivityEntry
	totalSum := 0
	for _, rt := range rts {
		entries, total, err := rt.queryActivity(ctx, store.ActivityFilter{
			Action: action,
			Query:  query,
			Since:  sincePtr,
			Until:  untilPtr,
			Limit:  fetchLimit,
			Offset: 0,
		})
		if err != nil {
			return ipc.ActivityListResponse{}, err
		}
		fillActivityAccountEmail(entries, rt.getEmail())
		totalSum += total
		merged = append(merged, entries...)
	}

	sortActivityNewestFirst(merged)

	var paged []model.ActivityEntry
	if effectiveOffset < len(merged) {
		end := effectiveOffset + effectiveLimit
		if end > len(merged) {
			end = len(merged)
		}
		paged = merged[effectiveOffset:end]
	}
	if paged == nil {
		paged = []model.ActivityEntry{}
	}
	return ipc.ActivityListResponse{
		Entries:      paged,
		Total:        totalSum,
		AuditLogPath: d.paths.AuditLogFile,
	}, nil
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
	d.broadcastStatusSnapshot()
	return nil
}

// Restart requests a clean, asynchronous termination of the running daemon so
// the caller can re-exec the upgraded binary in-place.
func (d *Daemon) Restart(ctx context.Context) error {
	d.restartRequested.Store(true)
	return d.Shutdown(ctx)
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

func (d *Daemon) initAccountRuntime(acctCfg model.AccountConfig, creds *auth.Credentials) (*accountRuntime, error) {
	id := acctCfg.ID
	if id == "" {
		id = config.AccountIDForEmail(acctCfg.Email)
	}
	if id == "" {
		id = "default"
	}

	dbPath := d.paths.AccountDBFile(id)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("criar diretório de banco da conta %s: %w", id, err)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("abrir banco da conta %s: %w", id, err)
	}

	tokenPath := d.paths.AccountTokenFile(id)
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("criar diretório de token da conta %s: %w", id, err)
	}
	authMgr := d.newAuthManager(creds, tokenPath)

	d.mu.RLock()
	baseCfg := cloneConfig(d.cfg)
	d.mu.RUnlock()

	rt := &accountRuntime{
		id:      id,
		email:   acctCfg.Email,
		authMgr: authMgr,
		store:   st,
	}
	eng := d.newAccountEngine(id, rt.getEmail, accountEngineConfig(baseCfg, acctCfg), st)
	if acctCfg.Paused {
		eng.Pause()
	}
	rt.engine = eng
	return rt, nil
}

func (d *Daemon) newAccountEngine(accountID string, emailFn func() string, cfg model.Config, st *store.Store) *syncer.Engine {
	return syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Store:         st,
		DataDir:       d.paths.DataDir,
		TrashDataHome: d.opts.TrashDataHome,
		Debounce:      d.opts.Debounce,
		Now:           d.opts.Now,
		OnStatus: func(snap model.StatusSnapshot) {
			if accountID == "" {
				d.broadcastStatusSnapshot()
				return
			}
			if snap.State == model.StateIdle && snap.LastSyncAt != nil {
				d.mu.RLock()
				rt := d.accounts[accountID]
				lr := d.cfg.LocalRoot
				d.mu.RUnlock()
				if rt != nil {
					d.refreshAccountQuotaAsync(rt, false)
				}
				d.refreshLocalFolderSizeAsync(lr, false)
			}
			d.broadcastStatusFor(accountID, &snap)
		},
		OnActivity: func(act model.ActivityEntry) {
			if act.AccountEmail == "" && emailFn != nil {
				if email := emailFn(); email != "" {
					act.AccountEmail = email
				}
			}
			d.broadcastActivity(act)
		},
	})
}

func (d *Daemon) startAccountEngine(rt *accountRuntime) {
	d.mu.Lock()
	if !d.started || d.stopping || d.runCtx == nil || rt.cancel != nil {
		d.mu.Unlock()
		return
	}
	acctCtx, acctCancel := context.WithCancel(d.runCtx)
	done := make(chan struct{})
	rt.cancel = acctCancel
	rt.done = done
	d.wg.Add(1)
	d.mu.Unlock()

	go func() {
		defer d.wg.Done()
		defer close(done)
		if err := rt.engine.Start(acctCtx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("daemon: engine da conta %s encerrou com erro: %v", rt.id, err)
		}
	}()

	if rt.getAuthMgr() != nil {
		d.refreshAccountQuotaAsync(rt, false)
	}
}

func (d *Daemon) attachExistingAuth(ctx context.Context) {
	d.mu.RLock()
	hasCreds := d.hasCreds
	creds := d.creds
	numAccounts := len(d.accountOrder)
	d.mu.RUnlock()

	// Transparent migration from single-account legacy paths (token.json + state.db).
	if numAccounts == 0 {
		d.migrateLegacyAccount(ctx, creds, hasCreds)
	}

	for _, rt := range d.accountsSnapshot() {
		d.attachAccountRuntimeAuth(ctx, rt, hasCreds)
	}
}

func (d *Daemon) migrateLegacyAccount(ctx context.Context, creds *auth.Credentials, hasCreds bool) {
	legacyAuthMgr := d.newAuthManager(creds, d.paths.TokenFile)
	if !legacyAuthMgr.HasToken() {
		return
	}
	if !hasCreds {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := legacyAuthMgr.AccessToken(probeCtx)
		cancel()
		if err != nil {
			return
		}
	}

	var email string
	d.fallbackMu.RLock()
	d.mu.RLock()
	fbStore := d.fallbackStore
	d.mu.RUnlock()
	var cached string
	var ok bool
	var kvErr error
	if fbStore != nil {
		cached, ok, kvErr = fbStore.GetKV(ctx, kvAccountEmail)
	}
	d.fallbackMu.RUnlock()
	if kvErr == nil && ok && cached != "" {
		email = cached
	} else {
		tempClient := d.newDriveClient(legacyAuthMgr)
		aboutCtx, cancel := context.WithTimeout(ctx, startupAboutTimeout)
		aboutEmail, err := tempClient.AboutEmail(aboutCtx)
		cancel()
		if err == nil && aboutEmail != "" {
			email = aboutEmail
		}
	}

	accountID := config.AccountIDForEmail(email)
	if accountID == "" {
		accountID = "default"
	}

	// Copy legacy token.json to per-account token path if not already migrated.
	acctTokenPath := d.paths.AccountTokenFile(accountID)
	if tok, err := auth.LoadToken(d.paths.TokenFile); err == nil && tok != nil {
		if _, statErr := os.Stat(acctTokenPath); errors.Is(statErr, os.ErrNotExist) {
			if saveErr := auth.SaveToken(acctTokenPath, tok); saveErr != nil {
				log.Printf("daemon: erro ao migrar token legado para %s: %v", acctTokenPath, saveErr)
			}
		}
	}

	// Copy legacy state.db to per-account DB path if not already migrated,
	// preserving baseline sync_nodes, selected_folders, and cached account_email.
	acctDBPath := d.paths.AccountDBFile(accountID)
	if _, statErr := os.Stat(acctDBPath); errors.Is(statErr, os.ErrNotExist) {
		if copyErr := d.copyFallbackDBTo(acctDBPath); copyErr != nil {
			log.Printf("daemon: aviso ao migrar banco legado para %s: %v", acctDBPath, copyErr)
		}
	}

	d.mu.RLock()
	cfg := cloneConfig(d.cfg)
	d.mu.RUnlock()

	acctCfg := model.AccountConfig{
		ID:             accountID,
		Email:          email,
		SyncAllMyDrive: cfg.SyncAllMyDrive,
		SyncRootFiles:  cfg.SyncRootFiles,
	}

	rt, err := d.initAccountRuntime(acctCfg, creds)
	if err != nil {
		log.Printf("daemon: erro ao inicializar conta migrada %s: %v", accountID, err)
		return
	}
	if email != "" {
		_ = rt.setKV(ctx, kvAccountEmail, email)
	}

	d.configMu.Lock()
	d.mu.Lock()
	d.accounts[accountID] = rt
	d.accountOrder = append(d.accountOrder, accountID)
	d.cfg.Accounts = append(d.cfg.Accounts, acctCfg)
	cfgCopy := cloneConfig(d.cfg)
	d.mu.Unlock()

	if err := config.Save(d.paths.ConfigFile, cfgCopy); err != nil {
		log.Printf("daemon: erro ao salvar config após migração de conta: %v", err)
	}
	d.configMu.Unlock()
}

func (d *Daemon) copyFallbackDBTo(destPath string) error {
	d.fallbackMu.Lock()
	defer d.fallbackMu.Unlock()

	if _, err := os.Stat(d.paths.DBFile); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return err
	}

	d.mu.Lock()
	if d.fallbackClosed || d.stopping {
		d.mu.Unlock()
		return errors.New("daemon: store fechado")
	}
	fbStore := d.fallbackStore
	d.fallbackStore = nil
	cfgCopy := cloneConfig(d.cfg)
	d.mu.Unlock()

	if fbStore != nil {
		_ = fbStore.Close()
	}

	in, err := os.Open(d.paths.DBFile)
	var copyErr error
	if err != nil {
		copyErr = err
	} else {
		_, _, copyErr = fsutil.WriteFileAtomic(destPath, in, 0o600)
		_ = in.Close()
	}

	reopened, reopenErr := store.Open(d.paths.DBFile)
	if reopenErr == nil {
		newEngine := d.newAccountEngine("", nil, cfgCopy, reopened)
		d.mu.Lock()
		if d.fallbackClosed {
			d.mu.Unlock()
			_ = reopened.Close()
			return errors.Join(copyErr, errors.New("daemon: store fechado"))
		}
		d.fallbackStore = reopened
		d.fallbackEngine = newEngine
		d.mu.Unlock()
	}
	return errors.Join(copyErr, reopenErr)
}

func (d *Daemon) attachAccountRuntimeAuth(ctx context.Context, rt *accountRuntime, hasCreds bool) {
	authMgr := rt.getAuthMgr()
	if authMgr == nil || !authMgr.HasToken() {
		return
	}

	if !hasCreds {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := authMgr.AccessToken(probeCtx)
		cancel()
		if err != nil {
			return
		}
	}

	client := d.newDriveClient(authMgr)

	cached := rt.getEmail()
	if cached == "" {
		if kvEmail, ok, err := rt.getKV(ctx, kvAccountEmail); err == nil && ok && kvEmail != "" {
			cached = kvEmail
		}
	}

	if cached != "" {
		rt.setEmail(cached)
		_ = rt.setKV(ctx, kvAccountEmail, cached)
		rt.engine.SetDriveClient(client, cached)

		d.mu.Lock()
		canSpawn := !d.stopping
		if canSpawn {
			d.wg.Add(1)
		}
		d.mu.Unlock()
		if !canSpawn {
			return
		}
		go func() {
			defer d.wg.Done()
			aboutCtx, cancel := context.WithTimeout(ctx, startupAboutTimeout)
			email, err := client.AboutEmail(aboutCtx)
			cancel()
			if err == nil && email != "" && email != cached && authMgr.HasToken() {
				_ = rt.setKV(ctx, kvAccountEmail, email)
				d.configMu.Lock()
				d.mu.Lock()
				rt.setEmail(email)
				for i := range d.cfg.Accounts {
					if d.cfg.Accounts[i].ID == rt.id {
						d.cfg.Accounts[i].Email = email
					}
				}
				cfgCopy := cloneConfig(d.cfg)
				d.mu.Unlock()
				_ = config.Save(d.paths.ConfigFile, cfgCopy)
				d.configMu.Unlock()
				rt.engine.SetDriveClient(client, email)
				d.broadcastStatusSnapshot()
			}
		}()
		return
	}

	aboutCtx, cancel := context.WithTimeout(ctx, startupAboutTimeout)
	email, err := client.AboutEmail(aboutCtx)
	cancel()

	if err == nil && email != "" {
		if kvErr := rt.setKV(ctx, kvAccountEmail, email); kvErr != nil {
			log.Printf("daemon: erro ao salvar account_email em cache: %v", kvErr)
		}
		d.configMu.Lock()
		d.mu.Lock()
		rt.setEmail(email)
		for i := range d.cfg.Accounts {
			if d.cfg.Accounts[i].ID == rt.id {
				d.cfg.Accounts[i].Email = email
			}
		}
		cfgCopy := cloneConfig(d.cfg)
		d.mu.Unlock()
		_ = config.Save(d.paths.ConfigFile, cfgCopy)
		d.configMu.Unlock()
	}
	rt.engine.SetDriveClient(client, email)
}

func (d *Daemon) newAuthManager(creds *auth.Credentials, tokenPath string) *auth.Manager {
	mgr := auth.NewManager(creds, tokenPath, d.opts.HTTPClient)
	if d.opts.OAuthCallbackAddr != "" || d.opts.OAuthRedirectHost != "" {
		mgr.SetCallbackConfig(d.opts.OAuthCallbackAddr, d.opts.OAuthRedirectHost)
	}
	return mgr
}

func (d *Daemon) newDriveClient(tp drive.TokenProvider) *drive.HTTPClient {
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
	return drive.NewHTTPClient(tp, opts...)
}

func (d *Daemon) buildStatusSnapshot(ctx context.Context, overrideID string, overrideSnap *model.StatusSnapshot) model.StatusSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}

	d.mu.RLock()
	webURL := d.webUIURL
	localRoot := d.cfg.LocalRoot
	hasCreds := d.hasCreds
	order := append([]string(nil), d.accountOrder...)
	rts := make([]*accountRuntime, 0, len(order))
	for _, id := range order {
		if rt, ok := d.accounts[id]; ok {
			rts = append(rts, rt)
		}
	}
	acctCfgs := accountConfigMap(d.cfg.Accounts)
	d.mu.RUnlock()

	snap := model.StatusSnapshot{
		State:           model.StateUnauth,
		LocalRoot:       localRoot,
		WebUIURL:        webURL,
		HasCredentials:  hasCreds,
		LocalStorage:    d.computeLocalStorageInfo(localRoot),
		AutostartOn:     d.autostartMgr.IsEnabled(),
		UpdateAvailable: d.updateAvailable.Load(),
		Version:         d.opts.Version,
		Commit:          d.opts.Commit,
		BuildDate:       d.opts.BuildDate,
		Accounts:        make([]model.AccountStatus, 0, len(rts)),
		RecentActivity:  []model.ActivityEntry{},
	}

	if len(rts) == 0 {
		if acts, err := d.listFallbackRecentActivity(ctx, recentActivityLimit); err == nil && acts != nil {
			snap.RecentActivity = acts
		}
		return snap
	}

	bestRank := 0
	var latestSync *time.Time
	var authEmails []string
	var recentAll []model.ActivityEntry

	for _, rt := range rts {
		var engSnapPtr *model.StatusSnapshot
		if overrideID == rt.id && overrideSnap != nil {
			engSnapPtr = overrideSnap
		}
		acctStatus := buildAccountStatus(rt, acctCfgs[rt.id], engSnapPtr)
		snap.Accounts = append(snap.Accounts, acctStatus)

		rank := statePriorityRank(acctStatus.State)
		if rank > bestRank {
			bestRank = rank
			snap.State = acctStatus.State
		}

		if acctStatus.State != model.StateUnauth && acctStatus.Email != "" {
			authEmails = append(authEmails, acctStatus.Email)
		}
		if snap.CurrentFile == "" && acctStatus.CurrentFile != "" {
			snap.CurrentFile = acctStatus.CurrentFile
		}
		if snap.LastError == "" && acctStatus.LastError != "" {
			snap.LastError = acctStatus.LastError
		}
		if acctStatus.DiskSpaceWarning {
			snap.DiskSpaceWarning = true
		}
		if len(acctStatus.FolderConflicts) > 0 {
			snap.FolderConflicts = append(snap.FolderConflicts, acctStatus.FolderConflicts...)
		}
		snap.EstimatedDownloadBytes += acctStatus.EstimatedDownloadBytes
		if acctStatus.AvailableDiskBytes > 0 && (snap.AvailableDiskBytes == 0 || acctStatus.AvailableDiskBytes < snap.AvailableDiskBytes) {
			snap.AvailableDiskBytes = acctStatus.AvailableDiskBytes
		}
		snap.ProgressDone += acctStatus.ProgressDone
		snap.ProgressTotal += acctStatus.ProgressTotal
		snap.PendingCount += acctStatus.PendingCount

		if acctStatus.LastSyncAt != nil {
			if latestSync == nil || acctStatus.LastSyncAt.After(*latestSync) {
				t := *acctStatus.LastSyncAt
				latestSync = &t
			}
		}

		if acts, err := rt.listRecentActivity(ctx, recentActivityLimit); err == nil && len(acts) > 0 {
			fillActivityAccountEmail(acts, acctStatus.Email)
			recentAll = append(recentAll, acts...)
		}
	}

	snap.LastSyncAt = latestSync

	if snap.State == model.StateUnauth {
		snap.AccountEmail = ""
		snap.LastError = ""
	} else if len(authEmails) == 1 {
		snap.AccountEmail = authEmails[0]
	} else if len(authEmails) > 1 {
		snap.AccountEmail = fmt.Sprintf("%s (+%d)", authEmails[0], len(authEmails)-1)
	}

	if len(recentAll) > 0 {
		sortActivityNewestFirst(recentAll)
		if len(recentAll) > recentActivityLimit {
			recentAll = recentAll[:recentActivityLimit]
		}
		snap.RecentActivity = recentAll
	}

	return snap
}

func (d *Daemon) broadcastStatusSnapshot() {
	d.broadcastStatusFor("", nil)
}

func (d *Daemon) broadcastStatusFor(overrideID string, overrideSnap *model.StatusSnapshot) {
	enriched := d.buildStatusSnapshot(context.Background(), overrideID, overrideSnap)
	d.hub.Publish(ipc.Event{
		Type:   ipc.EventTypeStatus,
		Status: &enriched,
	})
}

func (d *Daemon) broadcastActivity(act model.ActivityEntry) {
	if d.auditLog != nil {
		if err := d.auditLog.Log(act); err != nil {
			log.Printf("daemon: erro ao gravar log de auditoria: %v", err)
		}
	}
	entry := act
	d.hub.Publish(ipc.Event{
		Type:     ipc.EventTypeActivity,
		Activity: &entry,
	})
}

func (d *Daemon) lookupAccount(accountID string) (*accountRuntime, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	rt, ok := d.accounts[accountID]
	return rt, ok
}

func (d *Daemon) accountsSnapshot() []*accountRuntime {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]*accountRuntime, 0, len(d.accountOrder))
	for _, id := range d.accountOrder {
		if rt, ok := d.accounts[id]; ok {
			out = append(out, rt)
		}
	}
	return out
}

func (d *Daemon) resolveAccountEngine(accountID string) (*syncer.Engine, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if accountID != "" {
		rt, ok := d.accounts[accountID]
		if !ok {
			return nil, &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta não encontrada: %s", accountID)}
		}
		return rt.engine, nil
	}
	if len(d.accountOrder) > 0 {
		if rt, ok := d.accounts[d.accountOrder[0]]; ok && rt.engine != nil {
			return rt.engine, nil
		}
	}
	return d.fallbackEngine, nil
}

func (d *Daemon) resolveAccountEngineByIDOrEmail(accountOrEmail string) (*syncer.Engine, error) {
	trimmed := strings.TrimSpace(accountOrEmail)
	if trimmed == "" {
		return d.resolveAccountEngine("")
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if rt, ok := d.accounts[trimmed]; ok {
		return rt.engine, nil
	}
	if slug := config.AccountIDForEmail(trimmed); slug != "" {
		if rt, ok := d.accounts[slug]; ok {
			return rt.engine, nil
		}
	}
	for _, rt := range d.accounts {
		if strings.EqualFold(rt.getEmail(), trimmed) {
			return rt.engine, nil
		}
	}
	return nil, &ipc.APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("conta não encontrada: %s", accountOrEmail)}
}

func (d *Daemon) setAccountsPaused(accountID string, paused bool) {
	d.configMu.Lock()
	defer d.configMu.Unlock()

	d.mu.Lock()
	changed := false
	for i := range d.cfg.Accounts {
		if accountID == "" || d.cfg.Accounts[i].ID == accountID {
			if d.cfg.Accounts[i].Paused != paused {
				d.cfg.Accounts[i].Paused = paused
				changed = true
			}
		}
	}
	cfgCopy := cloneConfig(d.cfg)
	d.mu.Unlock()

	if changed {
		if err := config.Save(d.paths.ConfigFile, cfgCopy); err != nil {
			log.Printf("daemon: erro ao salvar estado de pausa: %v", err)
		}
	}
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
		var errs []error
		if d.auditLog != nil {
			if e := d.auditLog.Close(); e != nil {
				errs = append(errs, e)
			}
		}
		d.mu.RLock()
		rts := make([]*accountRuntime, 0, len(d.accounts))
		for _, rt := range d.accounts {
			rts = append(rts, rt)
		}
		d.mu.RUnlock()
		for _, rt := range rts {
			if e := rt.closeStore(nil); e != nil {
				errs = append(errs, e)
			}
		}
		d.fallbackMu.Lock()
		d.mu.Lock()
		d.fallbackClosed = true
		fbStore := d.fallbackStore
		d.fallbackStore = nil
		d.mu.Unlock()
		if fbStore != nil {
			if e := fbStore.Close(); e != nil {
				errs = append(errs, e)
			}
		}
		d.fallbackMu.Unlock()
		err = errors.Join(errs...)
	})
	return err
}

func (d *Daemon) getFallbackEngine() *syncer.Engine {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.fallbackEngine
}

func (d *Daemon) queryFallbackActivity(ctx context.Context, filter store.ActivityFilter) ([]model.ActivityEntry, int, error) {
	d.fallbackMu.RLock()
	defer d.fallbackMu.RUnlock()
	d.mu.RLock()
	fb := d.fallbackStore
	d.mu.RUnlock()
	if fb == nil {
		return nil, 0, nil
	}
	return fb.QueryActivity(ctx, filter)
}

func (d *Daemon) listFallbackRecentActivity(ctx context.Context, limit int) ([]model.ActivityEntry, error) {
	d.fallbackMu.RLock()
	defer d.fallbackMu.RUnlock()
	d.mu.RLock()
	fb := d.fallbackStore
	d.mu.RUnlock()
	if fb == nil {
		return nil, nil
	}
	return fb.ListRecentActivity(ctx, limit)
}

func mapControllerErr(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *ipc.APIError
	if errors.As(err, &apiErr) {
		return err
	}
	switch {
	case errors.Is(err, syncer.ErrUnauthenticated):
		return &ipc.APIError{StatusCode: http.StatusUnauthorized, Message: err.Error()}
	case errors.Is(err, auth.ErrNoCredentials):
		return &ipc.APIError{StatusCode: http.StatusConflict, Message: err.Error()}
	case errors.Is(err, syncer.ErrFolderConflictNotFound):
		return &ipc.APIError{StatusCode: http.StatusNotFound, Message: err.Error()}
	case errors.Is(err, syncer.ErrInvalidFolderConflictAction), errors.Is(err, syncer.ErrInvalidFolderName):
		return &ipc.APIError{StatusCode: http.StatusBadRequest, Message: err.Error()}
	case errors.Is(err, syncer.ErrFolderNameCollision):
		return &ipc.APIError{StatusCode: http.StatusConflict, Message: err.Error()}
	default:
		return err
	}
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
		} else if out.AuditLogFile != "" {
			out.DataDir = filepath.Dir(out.AuditLogFile)
		} else {
			out.DataDir = defaults.DataDir
		}
	}
	if out.DBFile == "" {
		out.DBFile = filepath.Join(out.DataDir, "state.db")
	}
	if out.AuditLogFile == "" {
		out.AuditLogFile = filepath.Join(out.DataDir, "audit.log")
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

func loadInitialCredentials(cfg model.Config, paths config.Paths) (*auth.Credentials, string) {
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
			return creds, p
		}
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("daemon: ignorando credenciais inválidas em %s: %v", p, err)
		}
	}
	return nil, ""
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
	if cfg.Accounts != nil {
		out.Accounts = append([]model.AccountConfig(nil), cfg.Accounts...)
	}
	return out
}

func accountEngineConfig(globalCfg model.Config, acctCfg model.AccountConfig) model.Config {
	cfg := cloneConfig(globalCfg)
	cfg.SyncAllMyDrive = acctCfg.SyncAllMyDrive
	cfg.SyncRootFiles = acctCfg.SyncRootFiles
	return cfg
}

func accountConfigMap(accounts []model.AccountConfig) map[string]model.AccountConfig {
	m := make(map[string]model.AccountConfig, len(accounts))
	for _, a := range accounts {
		m[a.ID] = a
	}
	return m
}

func buildAccountStatus(rt *accountRuntime, acctCfg model.AccountConfig, engSnapOverride *model.StatusSnapshot) model.AccountStatus {
	var engSnap model.StatusSnapshot
	if engSnapOverride != nil {
		engSnap = *engSnapOverride
	} else {
		engSnap = rt.engine.Status()
	}

	email := engSnap.AccountEmail
	if email == "" {
		email = rt.getEmail()
	}
	if email == "" {
		email = acctCfg.Email
	}

	state := engSnap.State
	if state == "" {
		state = model.StateUnauth
	}

	var conflicts []model.FolderConflict
	if len(engSnap.FolderConflicts) > 0 {
		conflicts = make([]model.FolderConflict, len(engSnap.FolderConflicts))
		copy(conflicts, engSnap.FolderConflicts)
		for i := range conflicts {
			conflicts[i].AccountID = rt.id
			if conflicts[i].AccountEmail == "" {
				conflicts[i].AccountEmail = email
			}
		}
	}

	return model.AccountStatus{
		ID:                     rt.id,
		Email:                  email,
		State:                  state,
		CurrentFile:            engSnap.CurrentFile,
		ProgressDone:           engSnap.ProgressDone,
		ProgressTotal:          engSnap.ProgressTotal,
		PendingCount:           engSnap.PendingCount,
		LastSyncAt:             engSnap.LastSyncAt,
		LastError:              engSnap.LastError,
		DiskSpaceWarning:       engSnap.DiskSpaceWarning,
		EstimatedDownloadBytes: engSnap.EstimatedDownloadBytes,
		AvailableDiskBytes:     engSnap.AvailableDiskBytes,
		StorageQuota:           rt.getStorageQuota(),
		SyncAllMyDrive:         acctCfg.SyncAllMyDrive,
		SyncRootFiles:          acctCfg.SyncRootFiles,
		FolderConflicts:        conflicts,
	}
}

func (d *Daemon) nowTime() time.Time {
	if d.opts.Now != nil {
		return d.opts.Now()
	}
	return time.Now()
}

func (d *Daemon) refreshAccountQuotaAsync(rt *accountRuntime, force bool) {
	if rt == nil {
		return
	}
	now := d.nowTime()
	rt.mu.Lock()
	if rt.quotaFetching || (!force && !rt.quotaFetchedAt.IsZero() && now.Sub(rt.quotaFetchedAt) < storageQuotaTTL) {
		rt.mu.Unlock()
		return
	}
	authMgr := rt.authMgr
	if authMgr == nil {
		rt.mu.Unlock()
		return
	}
	d.mu.RLock()
	runCtx := d.runCtx
	stopping := d.stopping
	d.mu.RUnlock()
	if stopping || runCtx == nil {
		rt.mu.Unlock()
		return
	}
	rt.quotaFetching = true
	rt.mu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		qCtx, cancel := context.WithTimeout(runCtx, storageQuotaTimeout)
		defer cancel()

		client := d.newDriveClient(authMgr)
		q, err := client.AboutQuota(qCtx)
		if err != nil {
			rt.mu.Lock()
			rt.quotaFetching = false
			rt.mu.Unlock()
			return
		}
		rt.setStorageQuota(q, d.nowTime())
		d.broadcastStatusSnapshot()
	}()
}

func (d *Daemon) computeLocalStorageInfo(localRoot string) *model.LocalStorageInfo {
	if localRoot == "" {
		return nil
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(localRoot, &st); err != nil {
		if err2 := syscall.Statfs(filepath.Dir(localRoot), &st); err2 != nil {
			return nil
		}
	}
	var total, free int64
	if st.Bsize > 0 {
		total = int64(st.Blocks) * int64(st.Bsize)
		free = int64(st.Bavail) * int64(st.Bsize)
	}
	if free < 0 {
		free = 0
	}
	used := total - free
	if used < 0 {
		used = 0
	}

	now := d.nowTime()
	d.localStorageMu.RLock()
	syncBytes := d.localSyncBytes
	stale := d.localSyncRoot != localRoot || d.localSyncAt.IsZero() || now.Sub(d.localSyncAt) >= localFolderSizeTTL
	d.localStorageMu.RUnlock()

	if stale {
		d.refreshLocalFolderSizeAsync(localRoot, false)
	}

	return &model.LocalStorageInfo{
		TotalBytes:      total,
		FreeBytes:       free,
		UsedBytes:       used,
		SyncFolderBytes: syncBytes,
	}
}

func (d *Daemon) refreshLocalFolderSizeAsync(localRoot string, force bool) {
	if localRoot == "" {
		return
	}
	now := d.nowTime()
	d.localStorageMu.Lock()
	if d.localSyncRunning || (!force && d.localSyncRoot == localRoot && !d.localSyncAt.IsZero() && now.Sub(d.localSyncAt) < localFolderSizeTTL) {
		d.localStorageMu.Unlock()
		return
	}
	d.mu.RLock()
	runCtx := d.runCtx
	stopping := d.stopping
	d.mu.RUnlock()
	if stopping || runCtx == nil {
		d.localStorageMu.Unlock()
		return
	}
	d.localSyncRunning = true
	d.localStorageMu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		var sum int64
		_ = filepath.WalkDir(localRoot, func(_ string, entry fs.DirEntry, err error) error {
			if runCtx.Err() != nil {
				return runCtx.Err()
			}
			if err != nil || entry.IsDir() {
				return nil
			}
			if info, statErr := entry.Info(); statErr == nil && info.Mode().IsRegular() {
				sum += info.Size()
			}
			return nil
		})
		if runCtx.Err() != nil {
			d.localStorageMu.Lock()
			d.localSyncRunning = false
			d.localStorageMu.Unlock()
			return
		}
		d.localStorageMu.Lock()
		d.localSyncBytes = sum
		d.localSyncRoot = localRoot
		d.localSyncAt = d.nowTime()
		d.localSyncRunning = false
		d.localStorageMu.Unlock()
		d.broadcastStatusSnapshot()
	}()
}

func statePriorityRank(state model.SyncState) int {
	switch state {
	case model.StateError:
		return 5
	case model.StateSyncing:
		return 4
	case model.StatePaused, model.StateOffline:
		return 3
	case model.StateIdle:
		return 2
	case model.StateUnauth:
		return 1
	default:
		return 0
	}
}

func fillActivityAccountEmail(entries []model.ActivityEntry, email string) {
	if email == "" {
		return
	}
	for i := range entries {
		if entries[i].AccountEmail == "" {
			entries[i].AccountEmail = email
		}
	}
}

func sortActivityNewestFirst(entries []model.ActivityEntry) {
	slices.SortStableFunc(entries, func(a, b model.ActivityEntry) int {
		if !a.Timestamp.Equal(b.Timestamp) {
			if a.Timestamp.After(b.Timestamp) {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.ID, a.ID)
	})
}
