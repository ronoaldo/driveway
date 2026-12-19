package syncer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ronoaldo/driveway/internal/auth"
	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/netcheck"
	"github.com/ronoaldo/driveway/internal/store"
)

const (
	defaultDebounce              = 1500 * time.Millisecond
	minSuppressTTL               = 200 * time.Millisecond
	defaultPollSec               = 30
	defaultFullScanMin           = 360
	defaultOfflineRetryBaseDelay = 5 * time.Second
	maxOfflineRetryDelay         = 5 * time.Minute
	kvStartPageToken             = "start_page_token"
	kvScopeSignature             = "scope_signature"
	recentActivityLimit          = 25
)

// ErrUnauthenticated is returned when a Drive operation is attempted before authentication.
var ErrUnauthenticated = errors.New("syncer: Google Drive client not authenticated")

// Options configures a new Engine instance.
type Options struct {
	Config        model.Config
	Drive         drive.Client
	Store         *store.Store
	DataDir       string
	TrashDataHome string
	Debounce      time.Duration
	Now           func() time.Time
	OnStatus      func(model.StatusSnapshot)
	OnActivity    func(model.ActivityEntry)
	DiskSpaceFn   func(dir string) (int64, error)
	// OnlineProbeFn optionally overrides provider connectivity checks (for tests).
	OnlineProbeFn func(ctx context.Context) error
	// OfflineRetryBaseDelay optionally overrides the initial exponential backoff delay while offline.
	OfflineRetryBaseDelay time.Duration
}

const (
	maxItemFailureCooldown = 15 * time.Minute
)

type itemFailure struct {
	Attempts  int
	NextRetry time.Time
	LastErr   string
}

// Engine orchestrates filesystem watching, incremental Drive Changes API polling,
// periodic full scans, selective folder management, and 3-way reconciliation.
type Engine struct {
	store            *store.Store
	dataDir          string
	trashDataHome    string
	debounce         time.Duration
	nowFn            func() time.Time
	onStatus         func(model.StatusSnapshot)
	onActivity       func(model.ActivityEntry)
	diskSpaceFn      func(dir string) (int64, error)
	onlineProbeFn    func(ctx context.Context) error
	offlineRetryBase time.Duration

	syncMu sync.Mutex

	mu                     sync.Mutex
	cfg                    model.Config
	drive                  drive.Client
	accountEmail           string
	state                  model.SyncState
	paused                 bool
	needsFullScan          bool
	scanGen                uint64
	syncCancel             context.CancelFunc
	itemFailures           map[string]itemFailure
	currentFile            string
	progressDone           int
	progressTotal          int
	pendingCount           int
	lastSyncAt             *time.Time
	lastError              string
	offlineAttempts        int
	offlineNextRetry       time.Time
	diskSpaceWarning       bool
	estimatedDownloadBytes int64
	availableDiskBytes     int64

	watcherMu sync.Mutex
	watcher   *fsutil.Watcher

	migratedAccounts map[string]bool

	syncNowCh       chan struct{}
	configChangedCh chan struct{}
}

// NewEngine constructs a new synchronization Engine with the provided options.
func NewEngine(opts Options) *Engine {
	debounce := opts.Debounce
	if debounce <= 0 {
		debounce = defaultDebounce
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	offlineRetryBase := opts.OfflineRetryBaseDelay
	if offlineRetryBase <= 0 {
		offlineRetryBase = defaultOfflineRetryBaseDelay
	}

	initState := model.StateIdle
	if opts.Drive == nil {
		initState = model.StateUnauth
	}

	return &Engine{
		store:            opts.Store,
		dataDir:          opts.DataDir,
		trashDataHome:    opts.TrashDataHome,
		debounce:         debounce,
		nowFn:            nowFn,
		onStatus:         opts.OnStatus,
		onActivity:       opts.OnActivity,
		diskSpaceFn:      opts.DiskSpaceFn,
		onlineProbeFn:    opts.OnlineProbeFn,
		offlineRetryBase: offlineRetryBase,
		cfg:              cloneConfig(opts.Config),
		drive:            opts.Drive,
		state:            initState,
		needsFullScan:    false,
		migratedAccounts: make(map[string]bool),
		syncNowCh:        make(chan struct{}, 1),
		configChangedCh:  make(chan struct{}, 1),
	}
}

// SetDriveClient attaches or clears the authenticated Google Drive client and account email.
// Passing nil puts the engine into StateUnauth (e.g. on logout).
func (e *Engine) SetDriveClient(client drive.Client, accountEmail string) {
	e.mu.Lock()
	prevEmail := e.accountEmail
	e.drive = client
	e.accountEmail = accountEmail
	if client == nil {
		e.state = model.StateUnauth
		e.lastError = ""
		e.offlineAttempts = 0
		e.offlineNextRetry = time.Time{}
		e.currentFile = ""
		e.progressDone = 0
		e.progressTotal = 0
		e.pendingCount = 0
	} else {
		if prevEmail != "" && accountEmail != "" && prevEmail != accountEmail {
			e.needsFullScan = true
			e.scanGen++
		}
		e.lastError = ""
		e.offlineAttempts = 0
		e.offlineNextRetry = time.Time{}
		if e.paused {
			e.state = model.StatePaused
		} else {
			e.state = model.StateIdle
		}
	}
	shouldTrigger := client != nil && !e.paused
	e.mu.Unlock()

	e.emitStatus()
	if shouldTrigger {
		e.TriggerSync()
	}
}

// UpdateConfig updates the engine's runtime configuration.
// Changes to LocalRoot, IgnorePatterns, polling intervals, or sync scope/Workspace settings
// are applied safely to the running watcher and next reconciliation cycle.
func (e *Engine) UpdateConfig(cfg model.Config) {
	nextCfg := cloneConfig(cfg)

	e.mu.Lock()
	prev := e.cfg
	e.cfg = nextCfg
	syncConfigChanged := prev.SyncAllMyDrive != nextCfg.SyncAllMyDrive ||
		prev.SyncRootFiles != nextCfg.SyncRootFiles ||
		prev.WorkspaceMode != nextCfg.WorkspaceMode ||
		prev.ExportFormat != nextCfg.ExportFormat ||
		prev.LocalRoot != nextCfg.LocalRoot ||
		!slices.Equal(prev.IgnorePatterns, nextCfg.IgnorePatterns)
	if syncConfigChanged {
		e.itemFailures = nil
		e.needsFullScan = true
		e.scanGen++
		e.offlineAttempts = 0
		e.offlineNextRetry = time.Time{}
	}
	e.mu.Unlock()

	e.emitStatus()
	select {
	case e.configChangedCh <- struct{}{}:
	default:
	}
}

// Start runs the filesystem watcher, incremental polling ticker, periodic full scan ticker,
// and manual sync trigger handler until ctx is cancelled.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	curCfg := cloneConfig(e.cfg)
	e.mu.Unlock()

	w, err := e.startWatcher(curCfg)
	if err != nil {
		return err
	}
	defer e.closeWatcher()

	pollInterval := pollDuration(curCfg.PollIntervalSec)
	fullScanInterval := fullScanDuration(curCfg.FullScanIntervalMin)

	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()

	fullScanTicker := time.NewTicker(fullScanInterval)
	defer fullScanTicker.Stop()

	var (
		offlineTimer *time.Timer
		offlineCh    <-chan time.Time
	)
	defer func() {
		if offlineTimer != nil {
			offlineTimer.Stop()
		}
	}()
	syncOfflineTimer := func() {
		delay, offline := e.offlineDelayRemaining()
		if !offline {
			if offlineTimer != nil {
				offlineTimer.Stop()
			}
			offlineCh = nil
			return
		}
		if offlineTimer == nil {
			offlineTimer = time.NewTimer(delay)
		} else {
			offlineTimer.Reset(delay)
		}
		offlineCh = offlineTimer.C
	}
	syncAndUpdate := func() {
		_ = e.SyncOnce(ctx)
		syncOfflineTimer()
	}

	// Run an initial sync pass on startup when authenticated and not paused,
	// draining any pre-start TriggerSync signal so startup does not run twice.
	select {
	case <-e.syncNowCh:
	default:
	}
	syncAndUpdate()

	watchEvents := w.Events()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case _, ok := <-watchEvents:
			if !ok {
				watchEvents = nil
				continue
			}
			// Coalesce any additional ready events into a single reconciliation pass.
		drainLoop:
			for {
				select {
				case nextEv, nextOK := <-watchEvents:
					if !nextOK {
						watchEvents = nil
						break drainLoop
					}
					_ = nextEv
				default:
					break drainLoop
				}
			}
			if !e.isOffline() {
				syncAndUpdate()
			}

		case <-offlineCh:
			offlineCh = nil
			e.probeAndRecover(ctx)
			syncOfflineTimer()

		case <-e.syncNowCh:
			syncAndUpdate()

		case <-pollTicker.C:
			if !e.isOffline() {
				syncAndUpdate()
			}

		case <-fullScanTicker.C:
			e.markNeedsFullScan()
			if !e.isOffline() {
				syncAndUpdate()
			}

		case <-e.configChangedCh:
			e.mu.Lock()
			newCfg := cloneConfig(e.cfg)
			e.mu.Unlock()

			newPoll := pollDuration(newCfg.PollIntervalSec)
			if newPoll != pollInterval {
				pollInterval = newPoll
				pollTicker.Reset(pollInterval)
			}
			newFull := fullScanDuration(newCfg.FullScanIntervalMin)
			if newFull != fullScanInterval {
				fullScanInterval = newFull
				fullScanTicker.Reset(fullScanInterval)
			}

			if newCfg.LocalRoot != curCfg.LocalRoot || !slices.Equal(newCfg.IgnorePatterns, curCfg.IgnorePatterns) {
				e.closeWatcher()
				nw, err := e.startWatcher(newCfg)
				if err != nil {
					e.setError(fmt.Errorf("syncer: restart watcher: %w", err))
				} else {
					watchEvents = nw.Events()
				}
			}
			curCfg = newCfg
			if !e.isOffline() {
				syncAndUpdate()
			}
		}
	}
}

// SyncOnce performs one serialized incremental (or full, when required) synchronization cycle.
// Concurrent calls serialize safely via syncMu.
func (e *Engine) SyncOnce(ctx context.Context) error {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	e.mu.Lock()
	client := e.drive
	cfg := cloneConfig(e.cfg)
	paused := e.paused
	wasOffline := e.state == model.StateOffline
	needFull := e.needsFullScan
	startGen := e.scanGen
	email := e.accountEmail
	if client == nil {
		e.state = model.StateUnauth
		e.mu.Unlock()
		e.emitStatus()
		return nil
	}
	if paused {
		e.state = model.StatePaused
		e.mu.Unlock()
		e.emitStatus()
		return nil
	}
	e.mu.Unlock()

	if wasOffline {
		if probeErr := e.probeOnline(ctx, client); probeErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.setOffline()
			return nil
		}
	}

	e.mu.Lock()
	client = e.drive
	cfg = cloneConfig(e.cfg)
	paused = e.paused
	needFull = e.needsFullScan
	startGen = e.scanGen
	email = e.accountEmail
	if client == nil {
		e.state = model.StateUnauth
		e.mu.Unlock()
		e.emitStatus()
		return nil
	}
	if paused {
		e.state = model.StatePaused
		e.mu.Unlock()
		e.emitStatus()
		return nil
	}
	e.state = model.StateSyncing
	e.lastError = ""
	e.offlineAttempts = 0
	e.offlineNextRetry = time.Time{}
	e.diskSpaceWarning = false
	e.estimatedDownloadBytes = 0
	e.availableDiskBytes = 0
	e.currentFile = ""
	e.progressDone = 0
	e.progressTotal = 0
	e.pendingCount = 0
	passCtx, passCancel := context.WithCancel(ctx)
	e.syncCancel = passCancel
	e.mu.Unlock()
	defer func() {
		passCancel()
		e.mu.Lock()
		e.syncCancel = nil
		e.mu.Unlock()
	}()

	e.emitStatus()

	if email == "" {
		if fetched, err := client.AboutEmail(passCtx); err == nil && fetched != "" {
			e.mu.Lock()
			if e.accountEmail == "" {
				e.accountEmail = fetched
			}
			email = e.accountEmail
			e.mu.Unlock()
		}
	}

	res, err, handledOffline := e.executeSyncPassWithOnlineCheck(passCtx, ctx, client, cfg, email, needFull)
	if handledOffline {
		return nil
	}
	if err != nil {
		return err
	}

	doneAt := e.nowFn().UTC()
	persistentErrs, transientErrs := splitItemErrors(res.ItemErrors)
	if len(transientErrs) > 0 && len(persistentErrs) == 0 {
		if probeErr := e.probeOnline(passCtx, client); probeErr != nil {
			if ctx.Err() != nil {
				e.finishCancelled()
				return ctx.Err()
			}
			if passCtx.Err() != nil {
				e.finishCancelled()
				return passCtx.Err()
			}
			e.mu.Lock()
			if e.scanGen == startGen {
				e.applyOfflineTransientFailuresLocked(doneAt, res.SucceededKeys, transientErrs)
				e.needsFullScan = false
			}
			e.mu.Unlock()
			e.setOffline()
			return nil
		}

		// Provider responded online after transient item errors: retry failed items once immediately.
		e.mu.Lock()
		if e.scanGen == startGen {
			e.applyOfflineTransientFailuresLocked(doneAt, res.SucceededKeys, transientErrs)
		}
		e.mu.Unlock()

		res, err, handledOffline = e.executeSyncPassWithOnlineCheck(passCtx, ctx, client, cfg, email, needFull)
		if handledOffline {
			return nil
		}
		if err != nil {
			return err
		}
		doneAt = e.nowFn().UTC()
		persistentErrs, transientErrs = splitItemErrors(res.ItemErrors)
		if len(transientErrs) > 0 {
			if probeErr := e.probeOnline(passCtx, client); probeErr != nil {
				if ctx.Err() != nil {
					e.finishCancelled()
					return ctx.Err()
				}
				if passCtx.Err() != nil {
					e.finishCancelled()
					return passCtx.Err()
				}
				e.mu.Lock()
				if e.scanGen == startGen {
					e.applyOfflineTransientFailuresLocked(doneAt, res.SucceededKeys, transientErrs)
					e.needsFullScan = false
				}
				e.mu.Unlock()
				e.setOffline()
				return nil
			}
			// Confirmed online and still failing: record deferred transient item errors as real errors.
			for _, ie := range transientErrs {
				e.recordActivity(context.Background(), "error", ie.RelPath, ie.Err.Error())
			}
		}
	} else if len(transientErrs) > 0 {
		if probeErr := e.probeOnline(passCtx, client); probeErr != nil {
			// Offline dropped mid-pass alongside persistent errors: keep transient ones ready for recovery without logging them as errors.
			e.mu.Lock()
			if e.scanGen == startGen {
				e.applyOfflineTransientFailuresLocked(doneAt, res.SucceededKeys, transientErrs)
			}
			e.mu.Unlock()
			res.ItemErrors = persistentErrs
		} else {
			for _, ie := range transientErrs {
				e.recordActivity(context.Background(), "error", ie.RelPath, ie.Err.Error())
			}
		}
	}

	e.mu.Lock()
	if e.scanGen == startGen {
		e.applyPassFailuresLocked(doneAt, res)
		e.needsFullScan = false
	}
	e.lastSyncAt = &doneAt
	e.currentFile = ""
	e.progressDone = 0
	e.progressTotal = 0
	e.pendingCount = 0
	if len(res.ItemErrors) > 0 {
		reauthRequired := false
		for _, itemErr := range res.ItemErrors {
			if auth.IsReauthRequired(itemErr.Err) {
				reauthRequired = true
				break
			}
		}
		if reauthRequired {
			e.lastError = "Sessão expirada ou revogada — reconecte sua conta"
			e.state = model.StateUnauth
		} else {
			lastItemErr := res.ItemErrors[len(res.ItemErrors)-1]
			e.lastError = fmt.Sprintf("%d item(ns) com erro na sincronização (último: %v)", len(res.ItemErrors), lastItemErr.Err)
			e.state = model.StateError
		}
		e.mu.Unlock()
		e.emitStatus()
		return res.ItemErrors[0].Err
	}
	e.lastError = ""
	e.offlineAttempts = 0
	e.offlineNextRetry = time.Time{}
	switch {
	case e.drive == nil:
		e.state = model.StateUnauth
	case e.paused:
		e.state = model.StatePaused
	default:
		e.state = model.StateIdle
	}
	e.mu.Unlock()

	e.emitStatus()
	return nil
}

func (e *Engine) cancelActiveSync() {
	e.mu.Lock()
	cancel := e.syncCancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *Engine) prepareFailureState(now time.Time) (skipKeys map[string]bool, retryReady bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.itemFailures) == 0 {
		return nil, false
	}
	skipKeys = make(map[string]bool)
	for k, f := range e.itemFailures {
		if now.Before(f.NextRetry) {
			skipKeys[k] = true
		} else {
			retryReady = true
		}
	}
	return skipKeys, retryReady
}

func (e *Engine) applyPassFailuresLocked(now time.Time, res reconcileResult) {
	if e.itemFailures == nil {
		e.itemFailures = make(map[string]itemFailure)
	}
	for _, k := range res.SucceededKeys {
		delete(e.itemFailures, k)
	}
	for _, ie := range res.ItemErrors {
		prev := e.itemFailures[ie.Key]
		attempts := prev.Attempts + 1
		cooldown := failureCooldown(attempts)
		e.itemFailures[ie.Key] = itemFailure{
			Attempts:  attempts,
			NextRetry: now.Add(cooldown),
			LastErr:   ie.Err.Error(),
		}
	}
}

func failureCooldown(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return 1 * time.Minute
	case attempts == 2:
		return 5 * time.Minute
	default:
		return maxItemFailureCooldown
	}
}

func (e *Engine) runSyncPass(ctx context.Context, client drive.Client, cfg model.Config, accountEmail string, forceFull bool, skipKeys map[string]bool) (reconcileResult, error) {
	if e.store == nil {
		return reconcileResult{}, errors.New("syncer: store must not be nil")
	}

	if accountEmail != "" {
		migKey := accountEmail + "\x00" + cfg.LocalRoot
		if e.migratedAccounts == nil {
			e.migratedAccounts = make(map[string]bool)
		}
		if !e.migratedAccounts[migKey] {
			if err := MigrateOriginPrefixes(ctx, e.store, cfg.LocalRoot, accountEmail); err != nil {
				return reconcileResult{}, err
			}
			e.migratedAccounts[migKey] = true
		}
	}

	scopes, err := resolveScopes(ctx, client, e.store, cfg, accountEmail)
	if err != nil {
		return reconcileResult{}, err
	}

	scopeSig := computeScopeSignature(cfg, scopes)

	storedToken, hasToken, err := e.store.GetKV(ctx, kvStartPageToken)
	if err != nil {
		return reconcileResult{}, fmt.Errorf("syncer: load start_page_token: %w", err)
	}
	storedSig, hasSig, err := e.store.GetKV(ctx, kvScopeSignature)
	if err != nil {
		return reconcileResult{}, fmt.Errorf("syncer: load scope_signature: %w", err)
	}

	fullScan := forceFull || !hasToken || !hasSig || storedSig != scopeSig
	if !fullScan {
		// Ensure newly added selected folders without baseline entries always trigger a full scan.
		for _, sc := range scopes {
			if sc.IsRoot || sc.LocalSubdir == "" {
				continue
			}
			node, gErr := e.store.GetNodeByDriveID(ctx, sc.DriveID)
			if gErr != nil {
				return reconcileResult{}, gErr
			}
			if node == nil {
				fullScan = true
				break
			}
		}
	}

	var (
		changes  []drive.Change
		newToken string
	)
	if !hasToken {
		tok, tokErr := client.GetStartPageToken(ctx)
		if tokErr != nil {
			return reconcileResult{}, fmt.Errorf("syncer: get start page token: %w", tokErr)
		}
		newToken = tok
	} else {
		ch, _, nextStart, chErr := client.ListChanges(ctx, storedToken)
		if chErr != nil {
			return reconcileResult{}, fmt.Errorf("syncer: list Drive changes: %w", chErr)
		}
		changes = ch
		if nextStart != "" {
			newToken = nextStart
		} else {
			newToken = storedToken
		}
	}

	var scanStart time.Time
	if fullScan {
		scanStart = time.Now()
	}
	res, err := reconcileWithResult(ctx, reconcileParams{
		Client:        client,
		Store:         e.store,
		Config:        cfg,
		AccountEmail:  accountEmail,
		Scopes:        scopes,
		DataDir:       e.dataDir,
		TrashDataHome: e.trashDataHome,
		Changes:       changes,
		FullScan:      fullScan,
		SkipKeys:      skipKeys,
		Now:           e.nowFn,
		Suppress:      e.suppressPath,
		OnActivity:    e.onActivity,
		OnProgress:    e.onProgress,
		DiskSpaceFn:   e.diskSpaceFn,
	})
	if err != nil {
		return reconcileResult{}, err
	}
	if fullScan {
		log.Printf("syncer (%s): full scan concluído em %s (%d itens remotos, %d arquivos locais)",
			accountEmail, time.Since(scanStart).Round(time.Millisecond), res.RemoteItemCount, res.LocalItemCount)
	}

	if res.UpdatedScopes != nil {
		scopeSig = computeScopeSignature(cfg, res.UpdatedScopes)
	}
	if newToken != "" {
		if err := e.store.SetKV(ctx, kvStartPageToken, newToken); err != nil {
			return reconcileResult{}, fmt.Errorf("syncer: save start_page_token: %w", err)
		}
	}
	if err := e.store.SetKV(ctx, kvScopeSignature, scopeSig); err != nil {
		return reconcileResult{}, fmt.Errorf("syncer: save scope_signature: %w", err)
	}
	return res, nil
}

// Pause suspends synchronization until Resume is called, cancelling any
// in-flight sync pass so control operations do not block.
func (e *Engine) Pause() {
	e.mu.Lock()
	e.paused = true
	cancel := e.syncCancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	e.syncMu.Lock()
	e.mu.Lock()
	if e.paused && e.drive != nil {
		e.state = model.StatePaused
		e.offlineAttempts = 0
		e.offlineNextRetry = time.Time{}
	}
	e.mu.Unlock()
	e.syncMu.Unlock()

	e.emitStatus()
}

// Resume resumes synchronization and triggers a sync pass.
func (e *Engine) Resume() {
	e.mu.Lock()
	e.paused = false
	e.diskSpaceWarning = false
	e.estimatedDownloadBytes = 0
	e.availableDiskBytes = 0
	e.lastError = ""
	e.offlineAttempts = 0
	e.offlineNextRetry = time.Time{}
	if e.drive != nil {
		e.state = model.StateIdle
	} else {
		e.state = model.StateUnauth
	}
	shouldTrigger := e.drive != nil
	e.mu.Unlock()

	e.emitStatus()
	if shouldTrigger {
		e.TriggerSync()
	}
}

// IsPaused reports whether synchronization is currently paused.
func (e *Engine) IsPaused() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.paused
}

// TriggerSync requests an asynchronous synchronization pass (coalesced if already pending).
func (e *Engine) TriggerSync() {
	select {
	case e.syncNowCh <- struct{}{}:
	default:
	}
}

// TriggerFullSync marks the engine for a full remote+local scan and requests an immediate sync pass.
func (e *Engine) TriggerFullSync() {
	e.markNeedsFullScan()
	e.TriggerSync()
}

// Status returns a point-in-time snapshot of the engine's status and recent activity.
func (e *Engine) Status() model.StatusSnapshot {
	e.mu.Lock()
	snap := model.StatusSnapshot{
		State:                  e.state,
		AccountEmail:           e.accountEmail,
		LocalRoot:              e.cfg.LocalRoot,
		CurrentFile:            e.currentFile,
		ProgressDone:           e.progressDone,
		ProgressTotal:          e.progressTotal,
		PendingCount:           e.pendingCount,
		LastError:              e.lastError,
		DiskSpaceWarning:       e.diskSpaceWarning,
		EstimatedDownloadBytes: e.estimatedDownloadBytes,
		AvailableDiskBytes:     e.availableDiskBytes,
	}
	if e.lastSyncAt != nil {
		t := *e.lastSyncAt
		snap.LastSyncAt = &t
	}
	e.mu.Unlock()

	if e.store != nil {
		if recent, err := e.store.ListRecentActivity(context.Background(), recentActivityLimit); err == nil {
			snap.RecentActivity = recent
		}
		if conflicts, err := e.store.ListFolderConflicts(context.Background()); err == nil && len(conflicts) > 0 {
			for i := range conflicts {
				conflicts[i].AccountEmail = snap.AccountEmail
			}
			snap.FolderConflicts = conflicts
		}
	}
	return snap
}

// Sentinel errors for manual folder conflict resolution.
var (
	ErrFolderConflictNotFound      = errors.New("syncer: folder conflict not found")
	ErrInvalidFolderConflictAction = errors.New("syncer: invalid folder conflict action")
	ErrInvalidFolderName           = errors.New("syncer: invalid folder name")
	ErrFolderNameCollision         = errors.New("syncer: folder name already exists")
)

// ListFolderConflicts returns all pending manual folder conflicts for this engine.
func (e *Engine) ListFolderConflicts(ctx context.Context) ([]model.FolderConflict, error) {
	if e.store == nil {
		return nil, nil
	}
	conflicts, err := e.store.ListFolderConflicts(ctx)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	email := e.accountEmail
	e.mu.Unlock()
	for i := range conflicts {
		conflicts[i].AccountEmail = email
	}
	return conflicts, nil
}

// ResolveFolderConflict resolves a pending manual folder conflict either by renaming the local
// directory so it syncs as a new folder on Drive, or by enabling sync on the existing remote folder.
func (e *Engine) ResolveFolderConflict(ctx context.Context, conflictID string, action model.FolderConflictAction, newName string) error {
	if e.store == nil {
		return errors.New("syncer: store must not be nil")
	}
	conflictID = strings.TrimSpace(conflictID)
	if conflictID == "" {
		return ErrFolderConflictNotFound
	}
	if action != model.FolderConflictRenameLocal && action != model.FolderConflictSyncExisting {
		return fmt.Errorf("%w: %q", ErrInvalidFolderConflictAction, action)
	}

	e.cancelActiveSync()
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	e.mu.Lock()
	localRoot := e.cfg.LocalRoot
	client := e.drive
	e.itemFailures = nil
	e.mu.Unlock()

	conflict, err := e.store.GetFolderConflict(ctx, conflictID)
	if err != nil {
		return err
	}
	if conflict == nil {
		return ErrFolderConflictNotFound
	}

	switch action {
	case model.FolderConflictRenameLocal:
		trimmed := strings.TrimSpace(newName)
		if trimmed == "" || trimmed == "." || trimmed == ".." ||
			strings.ContainsAny(trimmed, "/\\") ||
			fsutil.SanitizeFilename(trimmed) != trimmed {
			return fmt.Errorf("%w: informe um nome de pasta válido sem barras", ErrInvalidFolderName)
		}

		oldAbs, err := safeAbsPath(localRoot, conflict.LocalRelPath)
		if err != nil {
			return err
		}
		if info, statErr := os.Lstat(oldAbs); statErr != nil || !info.IsDir() {
			_ = e.store.DeleteFolderConflict(ctx, conflict.ID)
			return fmt.Errorf("%w: a pasta local não existe mais", ErrFolderConflictNotFound)
		}

		parentRelPath := parentRel(conflict.LocalRelPath)
		newRelPath := joinRel(parentRelPath, trimmed)
		newAbs, err := safeAbsPath(localRoot, newRelPath)
		if err != nil {
			return err
		}
		if _, statErr := os.Lstat(newAbs); statErr == nil {
			return fmt.Errorf("%w: já existe uma pasta ou arquivo local chamado %q", ErrFolderNameCollision, trimmed)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("syncer: inspect target local path %q: %w", newRelPath, statErr)
		}

		if client != nil && conflict.ParentDriveID != "" {
			remoteChildren, listErr := client.ListFolderChildren(ctx, conflict.ParentDriveID)
			if listErr != nil {
				return fmt.Errorf("syncer: check remote folder name collision: %w", listErr)
			}
			for _, child := range remoteChildren {
				if child.Trashed {
					continue
				}
				isFolder := child.MimeType == drive.FolderMimeType ||
					(child.MimeType == drive.ShortcutMimeType && child.ShortcutTarget != nil && child.ShortcutTarget.TargetMimeType == drive.FolderMimeType)
				if !isFolder {
					continue
				}
				if child.Name == trimmed || fsutil.SanitizeFilename(child.Name) == trimmed {
					return fmt.Errorf("%w: já existe uma pasta remota chamada %q no Google Drive", ErrFolderNameCollision, trimmed)
				}
			}
		}

		e.suppressPath(conflict.LocalRelPath)
		e.suppressPath(newRelPath)
		if err := os.Rename(oldAbs, newAbs); err != nil {
			return fmt.Errorf("syncer: rename conflicted local folder %q -> %q: %w", conflict.LocalRelPath, newRelPath, err)
		}
		if err := e.store.DeleteFolderConflict(ctx, conflict.ID); err != nil {
			return err
		}
		_ = e.store.DeleteIgnoredLocalFolder(ctx, newRelPath)
		e.recordActivity(ctx, "sync", newRelPath,
			fmt.Sprintf("Conflito resolvido: pasta local renomeada de %q para %q para sincronizar como nova pasta", conflict.FolderName, trimmed))
		e.emitStatus()
		e.TriggerSync()
		return nil

	case model.FolderConflictSyncExisting:
		sf := model.SelectedFolder{
			DriveID:     conflict.RemoteDriveID,
			Name:        conflict.FolderName,
			ParentID:    conflict.ParentDriveID,
			IsShared:    conflict.IsShared,
			ShortcutID:  conflict.RemoteShortcutID,
			LocalSubdir: conflict.LocalSubdir,
			Recursive:   true,
		}
		if err := e.store.UpsertSelectedFolder(ctx, sf); err != nil {
			return err
		}
		if err := e.store.DeleteFolderConflict(ctx, conflict.ID); err != nil {
			return err
		}
		_ = e.store.DeleteIgnoredLocalFoldersByPrefix(ctx, conflict.LocalRelPath)
		e.recordActivity(ctx, "sync", conflict.LocalRelPath,
			fmt.Sprintf("Conflito resolvido: pasta remota existente %q incluída na sincronização (com subpastas)", conflict.FolderName))
		e.markNeedsFullScan()
		e.emitStatus()
		e.TriggerSync()
		return nil
	}

	return ErrInvalidFolderConflictAction
}

// ListRemoteFolders lists remote Drive folders using the engine's active Drive client.
func (e *Engine) ListRemoteFolders(ctx context.Context, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	e.mu.Lock()
	client := e.drive
	e.mu.Unlock()

	return ListRemoteFolders(ctx, client, parentID, shared)
}

// GetSelectedFolders returns the currently configured selective-sync folders from the store.
func (e *Engine) GetSelectedFolders(ctx context.Context) ([]model.SelectedFolder, error) {
	if e.store == nil {
		return nil, errors.New("syncer: store must not be nil")
	}
	return e.store.ListSelectedFolders(ctx)
}

// SetSelectedFolders updates the selective-sync folder selection, resolves remote hierarchy paths
// when authenticated, clears baseline nodes for deselected folders, optionally trashes deselected
// local folders, records activity entries, and triggers a full sync.
func (e *Engine) SetSelectedFolders(ctx context.Context, folders []model.SelectedFolder, trashUnselected bool) error {
	e.cancelActiveSync()
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	e.mu.Lock()
	localRoot := e.cfg.LocalRoot
	client := e.drive
	email := e.accountEmail
	e.itemFailures = nil
	e.mu.Unlock()

	if client != nil && email == "" {
		if fetched, err := client.AboutEmail(ctx); err == nil && fetched != "" {
			e.mu.Lock()
			if e.accountEmail == "" {
				e.accountEmail = fetched
			}
			email = e.accountEmail
			e.mu.Unlock()
		}
	}

	enriched, err := enrichSelectedFolders(ctx, client, folders)
	if err != nil {
		return err
	}

	deselected, err := applySelectedFolders(ctx, e.store, localRoot, e.trashDataHome, email, enriched, trashUnselected)
	if err != nil {
		return err
	}

	for _, d := range deselected {
		actPath := d.EffectivePath
		if actPath == "" {
			actPath = d.Folder.Name
		}
		var action, detail string
		switch {
		case d.CoveredByParent:
			action = "sync"
			detail = fmt.Sprintf("Pasta %q abrangida pela seleção da pasta pai", d.Folder.Name)
		case d.PreservedForOverlap:
			action = "sync"
			detail = fmt.Sprintf("Pasta %q desmarcada; subpastas selecionadas preservadas localmente", d.Folder.Name)
		case d.Trashed:
			action = "trash_local"
			detail = fmt.Sprintf("Pasta %q desmarcada e movida para a Lixeira local", d.Folder.Name)
		case trashUnselected:
			action = "trash_local"
			detail = fmt.Sprintf("Pasta %q desmarcada da sincronização (Lixeira local)", d.Folder.Name)
		default:
			action = "sync"
			detail = fmt.Sprintf("Pasta %q desmarcada da sincronização (arquivos locais preservados)", d.Folder.Name)
		}
		e.recordActivity(ctx, action, actPath, detail)
	}

	e.markNeedsFullScan()
	e.TriggerSync()
	return nil
}

type cachedGetFileEntry struct {
	file *drive.RemoteFile
	err  error
}

type inflightGetFile struct {
	done  chan struct{}
	entry cachedGetFileEntry
}

type cachedGetFileClient struct {
	drive.Client
	mu       sync.Mutex
	cache    map[string]cachedGetFileEntry
	inflight map[string]*inflightGetFile
}

func (c *cachedGetFileClient) GetFile(ctx context.Context, fileID string) (*drive.RemoteFile, error) {
	c.mu.Lock()
	if entry, ok := c.cache[fileID]; ok {
		c.mu.Unlock()
		return entry.file, entry.err
	}
	if c.inflight == nil {
		c.inflight = make(map[string]*inflightGetFile)
	}
	if call, ok := c.inflight[fileID]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.entry.file, call.entry.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &inflightGetFile{done: make(chan struct{})}
	c.inflight[fileID] = call
	c.mu.Unlock()

	rf, err := c.Client.GetFile(ctx, fileID)
	call.entry = cachedGetFileEntry{file: rf, err: err}

	c.mu.Lock()
	delete(c.inflight, fileID)
	if err == nil || isNotFoundOrForbidden(err) {
		c.cache[fileID] = call.entry
	}
	c.mu.Unlock()
	close(call.done)

	return rf, err
}

func enrichSelectedFolders(ctx context.Context, client drive.Client, folders []model.SelectedFolder) ([]model.SelectedFolder, error) {
	enriched := make([]model.SelectedFolder, len(folders))
	if client == nil {
		for i, sf := range folders {
			nf := sf
			nf.LocalSubdir = normalizeScopeSubdir(nf.LocalSubdir, nf.Name)
			enriched[i] = nf
		}
		return disambiguateSelectedSubdirs(enriched), nil
	}

	cachedClient := &cachedGetFileClient{
		Client: client,
		cache:  make(map[string]cachedGetFileEntry),
	}

	var (
		rootID     string
		needRootID bool
	)
	for i, sf := range folders {
		nf := sf
		if strings.TrimSpace(nf.LocalSubdir) == "" {
			needRootID = true
		} else {
			nf.LocalSubdir = normalizeScopeSubdir(nf.LocalSubdir, nf.Name)
		}
		enriched[i] = nf
	}

	if needRootID {
		id, err := cachedClient.GetRootID(ctx)
		if err != nil {
			return nil, fmt.Errorf("syncer: resolve root folder ID: %w", err)
		}
		if id == "" {
			id = "root"
		}
		rootID = id

		var needResolve []int
		for i := range enriched {
			if strings.TrimSpace(enriched[i].LocalSubdir) == "" {
				needResolve = append(needResolve, i)
			}
		}

		resolveCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		idxCh := make(chan int, len(needResolve))
		for _, idx := range needResolve {
			idxCh <- idx
		}
		close(idxCh)

		workers := min(remoteWalkConcurrency, len(needResolve))
		errs := make([]error, len(enriched))
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range idxCh {
					if resolveCtx.Err() != nil {
						return
					}
					resolved, err := resolveRemoteHierarchyPath(resolveCtx, cachedClient, enriched[idx], rootID)
					if err != nil {
						errs[idx] = err
						cancel()
						return
					}
					enriched[idx].LocalSubdir = resolved
				}
			}()
		}
		wg.Wait()

		for _, err := range errs {
			if err != nil {
				return nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	return disambiguateSelectedSubdirs(enriched), nil
}

// --- Internal helpers ---

func (e *Engine) startWatcher(cfg model.Config) (*fsutil.Watcher, error) {
	if err := os.MkdirAll(cfg.LocalRoot, 0o755); err != nil {
		return nil, fmt.Errorf("syncer: create local root %q: %w", cfg.LocalRoot, err)
	}
	matcher, err := config.NewIgnoreMatcher(cfg.IgnorePatterns, filepath.Join(cfg.LocalRoot, ".drivewayignore"))
	if err != nil {
		return nil, fmt.Errorf("syncer: init watcher ignore matcher: %w", err)
	}
	w, err := fsutil.NewWatcher(cfg.LocalRoot, e.debounce, matcher.Match)
	if err != nil {
		return nil, fmt.Errorf("syncer: start filesystem watcher: %w", err)
	}
	e.watcherMu.Lock()
	e.watcher = w
	e.watcherMu.Unlock()
	return w, nil
}

func (e *Engine) closeWatcher() {
	e.watcherMu.Lock()
	w := e.watcher
	e.watcher = nil
	e.watcherMu.Unlock()
	if w != nil {
		_ = w.Close()
	}
}

func (e *Engine) suppressPath(relPath string) {
	e.watcherMu.Lock()
	w := e.watcher
	e.watcherMu.Unlock()
	if w == nil {
		return
	}
	ttl := e.debounce
	if ttl < minSuppressTTL {
		ttl = minSuppressTTL
	}
	w.Suppress(relPath, ttl)
}

func (e *Engine) markNeedsFullScan() {
	e.mu.Lock()
	e.needsFullScan = true
	e.scanGen++
	e.mu.Unlock()
}

func (e *Engine) onProgress(currentFile string, done, total int) {
	e.mu.Lock()
	e.currentFile = currentFile
	e.progressDone = done
	e.progressTotal = total
	if total >= done {
		e.pendingCount = total - done
	} else {
		e.pendingCount = 0
	}
	e.mu.Unlock()
	e.emitStatus()
}

func (e *Engine) recordActivity(ctx context.Context, action, relPath, detail string) {
	if e.store == nil {
		return
	}
	e.mu.Lock()
	email := e.accountEmail
	e.mu.Unlock()

	entry := model.ActivityEntry{
		Timestamp:    e.nowFn().UTC(),
		AccountEmail: email,
		Action:       action,
		Path:         relPath,
		Detail:       detail,
	}
	saved, addErr := e.store.AddActivity(ctx, entry)
	if addErr == nil {
		entry = saved
	}
	if e.onActivity != nil {
		e.onActivity(entry)
	}
}

func (e *Engine) setError(err error) {
	msg := err.Error()
	state := model.StateError
	if auth.IsReauthRequired(err) {
		state = model.StateUnauth
		msg = "Sessão expirada ou revogada — reconecte sua conta"
	}
	e.mu.Lock()
	e.state = state
	e.lastError = msg
	e.offlineAttempts = 0
	e.offlineNextRetry = time.Time{}
	e.currentFile = ""
	e.progressDone = 0
	e.progressTotal = 0
	e.pendingCount = 0
	e.mu.Unlock()

	e.recordActivity(context.Background(), "error", "", msg)
	e.emitStatus()
}

func (e *Engine) setOffline() {
	now := e.nowFn().UTC()
	e.mu.Lock()
	switch {
	case e.drive == nil:
		e.state = model.StateUnauth
		e.offlineAttempts = 0
		e.offlineNextRetry = time.Time{}
	case e.paused:
		e.state = model.StatePaused
		e.offlineAttempts = 0
		e.offlineNextRetry = time.Time{}
	default:
		e.state = model.StateOffline
		e.offlineAttempts++
		delay := e.offlineBackoffDelayLocked(e.offlineAttempts)
		e.offlineNextRetry = now.Add(delay)
	}
	e.lastError = ""
	e.currentFile = ""
	e.progressDone = 0
	e.progressTotal = 0
	e.pendingCount = 0
	e.mu.Unlock()

	e.emitStatus()
}

func (e *Engine) offlineBackoffDelayLocked(attempts int) time.Duration {
	base := e.offlineRetryBase
	if base <= 0 {
		base = defaultOfflineRetryBaseDelay
	}
	shift := max(0, min(attempts-1, 10))
	delay := base << shift
	if delay <= 0 || delay > maxOfflineRetryDelay {
		delay = maxOfflineRetryDelay
	}
	if jitterRange := int64(delay / 4); jitterRange > 0 {
		delay += time.Duration(rand.Int64N(jitterRange))
	}
	if delay > maxOfflineRetryDelay {
		delay = maxOfflineRetryDelay
	}
	return delay
}

func (e *Engine) isOffline() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state == model.StateOffline
}

func (e *Engine) offlineDelayRemaining() (time.Duration, bool) {
	now := e.nowFn().UTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state != model.StateOffline || e.paused || e.drive == nil {
		return 0, false
	}
	if e.offlineNextRetry.IsZero() || !e.offlineNextRetry.After(now) {
		return e.offlineBackoffDelayLocked(max(1, e.offlineAttempts)), true
	}
	return e.offlineNextRetry.Sub(now), true
}

func (e *Engine) probeOnline(ctx context.Context, client drive.Client) error {
	if e.onlineProbeFn != nil {
		return e.onlineProbeFn(ctx)
	}
	if prober, ok := client.(drive.OnlineProber); ok {
		return prober.ProbeOnline(ctx)
	}
	return nil
}

func (e *Engine) probeAndRecover(ctx context.Context) {
	e.syncMu.Lock()
	e.mu.Lock()
	client := e.drive
	paused := e.paused
	offline := e.state == model.StateOffline
	e.mu.Unlock()
	if !offline || paused || client == nil {
		e.syncMu.Unlock()
		return
	}
	probeErr := e.probeOnline(ctx, client)
	e.syncMu.Unlock()

	if probeErr != nil {
		if ctx.Err() == nil {
			e.setOffline()
		}
		return
	}
	_ = e.SyncOnce(ctx)
}

func (e *Engine) executeSyncPassWithOnlineCheck(
	passCtx context.Context,
	rootCtx context.Context,
	client drive.Client,
	cfg model.Config,
	email string,
	needFull bool,
) (reconcileResult, error, bool) {
	for attempt := 0; attempt < 2; attempt++ {
		now := e.nowFn().UTC()
		skipKeys, retryReady := e.prepareFailureState(now)
		res, err := e.runSyncPass(passCtx, client, cfg, email, needFull || retryReady, skipKeys)
		if err == nil {
			return res, nil, false
		}
		if rootCtx.Err() != nil {
			e.finishCancelled()
			return reconcileResult{}, rootCtx.Err(), false
		}
		if passCtx.Err() != nil {
			e.finishCancelled()
			return reconcileResult{}, passCtx.Err(), false
		}
		var diskErr *InsufficientDiskSpaceError
		if errors.As(err, &diskErr) {
			e.setDiskSpaceWarning(diskErr)
			return reconcileResult{}, err, false
		}
		if netcheck.IsTransientNetworkError(err) {
			if probeErr := e.probeOnline(passCtx, client); probeErr != nil {
				if rootCtx.Err() != nil {
					e.finishCancelled()
					return reconcileResult{}, rootCtx.Err(), false
				}
				if passCtx.Err() != nil {
					e.finishCancelled()
					return reconcileResult{}, passCtx.Err(), false
				}
				e.setOffline()
				return reconcileResult{}, nil, true
			}
			// Provider responded online: retry once before reporting a real error.
			if attempt == 0 {
				continue
			}
		}
		e.setError(err)
		return reconcileResult{}, err, false
	}
	return reconcileResult{}, nil, false
}

func splitItemErrors(errs []itemError) (persistent, transient []itemError) {
	for _, ie := range errs {
		if ie.TransientNetwork {
			transient = append(transient, ie)
		} else {
			persistent = append(persistent, ie)
		}
	}
	return persistent, transient
}

func (e *Engine) applyOfflineTransientFailuresLocked(now time.Time, succeededKeys []string, transient []itemError) {
	if e.itemFailures == nil {
		e.itemFailures = make(map[string]itemFailure)
	}
	for _, k := range succeededKeys {
		delete(e.itemFailures, k)
	}
	for _, ie := range transient {
		if ie.Key == "" {
			continue
		}
		e.itemFailures[ie.Key] = itemFailure{
			Attempts:  0,
			NextRetry: now,
			LastErr:   ie.Err.Error(),
		}
	}
}

func (e *Engine) setDiskSpaceWarning(diskErr *InsufficientDiskSpaceError) {
	e.mu.Lock()
	e.paused = true
	e.state = model.StatePaused
	e.diskSpaceWarning = true
	e.estimatedDownloadBytes = diskErr.Estimated
	e.availableDiskBytes = diskErr.Available
	e.lastError = diskErr.Error()
	e.currentFile = ""
	e.progressDone = 0
	e.progressTotal = 0
	e.pendingCount = 0
	e.mu.Unlock()
	e.emitStatus()
}

func (e *Engine) finishCancelled() {
	e.mu.Lock()
	e.currentFile = ""
	e.progressDone = 0
	e.progressTotal = 0
	e.pendingCount = 0
	switch {
	case e.drive == nil:
		e.state = model.StateUnauth
	case e.paused:
		e.state = model.StatePaused
	default:
		e.state = model.StateIdle
	}
	e.mu.Unlock()
	e.emitStatus()
}

func (e *Engine) emitStatus() {
	if e.onStatus == nil {
		return
	}
	e.onStatus(e.Status())
}

func pollDuration(sec int) time.Duration {
	if sec <= 0 {
		sec = defaultPollSec
	}
	return time.Duration(sec) * time.Second
}

func fullScanDuration(mins int) time.Duration {
	if mins <= 0 {
		mins = defaultFullScanMin
	}
	return time.Duration(mins) * time.Minute
}

func cloneConfig(cfg model.Config) model.Config {
	out := cfg
	if cfg.IgnorePatterns != nil {
		out.IgnorePatterns = slices.Clone(cfg.IgnorePatterns)
	}
	if cfg.Accounts != nil {
		out.Accounts = slices.Clone(cfg.Accounts)
	}
	return out
}

func computeScopeSignature(cfg model.Config, scopes []syncScope) string {
	parts := make([]string, 0, len(scopes)+4)
	parts = append(parts,
		fmt.Sprintf("all=%t", cfg.SyncAllMyDrive),
		fmt.Sprintf("rootfiles=%t", cfg.SyncRootFiles),
		fmt.Sprintf("wmode=%s", cfg.WorkspaceMode),
		fmt.Sprintf("wfmt=%s", cfg.ExportFormat),
	)
	scopeParts := make([]string, 0, len(scopes))
	for _, s := range scopes {
		scopeParts = append(scopeParts, fmt.Sprintf("%s|%s|%s|%t", s.DriveID, s.ShortcutID, s.LocalSubdir, s.Recursive))
	}
	sort.Strings(scopeParts)
	parts = append(parts, scopeParts...)
	return strings.Join(parts, ";")
}
