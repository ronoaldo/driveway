package syncer

import (
	"context"
	"errors"
	"fmt"
	"log"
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
	"github.com/ronoaldo/driveway/internal/store"
)

const (
	defaultDebounce     = 1500 * time.Millisecond
	minSuppressTTL      = 200 * time.Millisecond
	defaultPollSec      = 30
	defaultFullScanMin  = 360
	kvStartPageToken    = "start_page_token"
	kvScopeSignature    = "scope_signature"
	recentActivityLimit = 25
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
	store         *store.Store
	dataDir       string
	trashDataHome string
	debounce      time.Duration
	nowFn         func() time.Time
	onStatus      func(model.StatusSnapshot)
	onActivity    func(model.ActivityEntry)
	diskSpaceFn   func(dir string) (int64, error)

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

	// Run an initial sync pass on startup when authenticated and not paused,
	// draining any pre-start TriggerSync signal so startup does not run twice.
	select {
	case <-e.syncNowCh:
	default:
	}
	_ = e.SyncOnce(ctx)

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
			_ = e.SyncOnce(ctx)

		case <-e.syncNowCh:
			_ = e.SyncOnce(ctx)

		case <-pollTicker.C:
			_ = e.SyncOnce(ctx)

		case <-fullScanTicker.C:
			e.markNeedsFullScan()
			_ = e.SyncOnce(ctx)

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
			_ = e.SyncOnce(ctx)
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
	e.state = model.StateSyncing
	e.lastError = ""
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

	now := e.nowFn().UTC()
	skipKeys, retryReady := e.prepareFailureState(now)
	res, err := e.runSyncPass(passCtx, client, cfg, email, needFull || retryReady, skipKeys)
	if err != nil {
		if ctx.Err() != nil {
			e.finishCancelled()
			return ctx.Err()
		}
		if passCtx.Err() != nil {
			e.finishCancelled()
			return passCtx.Err()
		}
		var diskErr *InsufficientDiskSpaceError
		if errors.As(err, &diskErr) {
			e.setDiskSpaceWarning(diskErr)
			return err
		}
		e.setError(err)
		return err
	}

	doneAt := e.nowFn().UTC()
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
	}
	return snap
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
	e.currentFile = ""
	e.progressDone = 0
	e.progressTotal = 0
	e.pendingCount = 0
	e.mu.Unlock()

	e.recordActivity(context.Background(), "error", "", msg)
	e.emitStatus()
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
