// Package tray implements the KDE StatusNotifierItem tray icon, DBusMenu context menu,
// and FreeDesktop desktop notifications for driveway.
package tray

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/ronoaldo/driveway/internal/desktopui"
	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/ipc"
	"github.com/ronoaldo/driveway/internal/model"
)

// TrayDBusName is the well-known D-Bus name claimed by the active tray
// process so callers (such as `driveway ui`) can detect whether a tray icon is
// already running and avoid spawning duplicates.
const TrayDBusName = "io.github.ronoaldo.driveway.Tray"

var (
	// ErrRestartRequested is returned by Runner.Run when the tray exited cleanly
	// to re-exec itself with an upgraded binary.
	ErrRestartRequested = errors.New("tray: restart requested")

	// ErrAlreadyRunning is returned by Runner.Run when another tray instance
	// already owns TrayDBusName on the session bus.
	ErrAlreadyRunning = errors.New("tray: already running")
)

// IsRunning reports whether a driveway tray instance currently owns
// TrayDBusName on the D-Bus session bus, and whether the session bus is
// reachable.
func IsRunning() (running bool, dbusAvailable bool) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return false, false
	}
	defer func() { _ = conn.Close() }()

	var hasOwner bool
	if err := conn.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, TrayDBusName).Store(&hasOwner); err != nil {
		return false, true
	}
	return hasOwner, true
}

const (
	initialReconnectBackoff = 1 * time.Second
	maxReconnectBackoff     = 15 * time.Second
	ipcActionTimeout        = 5 * time.Second
)

// Options configures the KDE Plasma system tray runner.
type Options struct {
	SocketPath          string
	ExecPath            string
	BinaryWatchInterval time.Duration
	OpenURL             func(string) error
	OpenFolder          func(string) error
	CloseUI             func() bool
}

// Runner manages the KDE Plasma StatusNotifierItem tray icon, DBusMenu context menu,
// desktop notifications, and the live SSE connection to the driveway daemon.
type Runner struct {
	opts     Options
	notifier *NotificationTracker

	mu                 sync.RWMutex
	lastStatus         model.StatusSnapshot
	sni                *StatusNotifierItem
	menu               *Menu
	client             *ipc.Client
	conn               *dbus.Conn
	runCancel          context.CancelFunc
	notifyFn           func(summary, body string) error
	updateNotified     atomic.Bool
	localBinaryUpdated atomic.Bool
	restartRequested   atomic.Bool
}

// New creates a new tray Runner with sensible defaults for OpenURL and OpenFolder.
func New(opts Options) *Runner {
	if opts.OpenURL == nil {
		opts.OpenURL = defaultOpen
	}
	if opts.OpenFolder == nil {
		opts.OpenFolder = defaultOpen
	}
	if opts.CloseUI == nil {
		opts.CloseUI = desktopui.CloseRunningWindow
	}
	return &Runner{
		opts:     opts,
		notifier: NewNotificationTracker(),
	}
}

// Run connects to the session D-Bus, exports the StatusNotifierItem and DBusMenu interfaces,
// registers with org.kde.StatusNotifierWatcher, and subscribes to daemon events until ctx is
// canceled or the user selects "Sair do driveway".
func (r *Runner) Run(ctx context.Context) error {
	runCtx, runCancel := context.WithCancel(ctx)

	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		runCancel()
		return fmt.Errorf("tray: connect session dbus: %w", err)
	}

	reply, err := conn.RequestName(TrayDBusName, dbus.NameFlagDoNotQueue)
	if err != nil {
		runCancel()
		_ = conn.Close()
		return fmt.Errorf("tray: request dbus name %s: %w", TrayDBusName, err)
	}
	if reply != dbus.RequestNameReplyPrimaryOwner && reply != dbus.RequestNameReplyAlreadyOwner {
		runCancel()
		_ = conn.Close()
		return ErrAlreadyRunning
	}

	client := ipc.NewClient(r.opts.SocketPath)

	var wg sync.WaitGroup
	var spawnMu sync.Mutex
	var closing atomic.Bool
	defer func() {
		spawnMu.Lock()
		closing.Store(true)
		spawnMu.Unlock()
		runCancel()
		_ = conn.Close()
		_ = client.Close()
		wg.Wait()
	}()

	spawn := func(fn func(context.Context)) {
		spawnMu.Lock()
		if closing.Load() {
			spawnMu.Unlock()
			return
		}
		wg.Add(1)
		spawnMu.Unlock()
		go func() {
			defer wg.Done()
			fn(runCtx)
		}()
	}

	menu := NewMenu(conn, MenuCallbacks{
		OnOpenUI:      func() { spawn(r.handleOpenUI) },
		OnReconnect:   func() { spawn(r.handleReconnect) },
		OnSyncNow:     func() { spawn(r.handleSyncNow) },
		OnTogglePause: func() { spawn(r.handleTogglePause) },
		OnOpenFolder:  func() { spawn(r.handleOpenFolder) },
		OnRestart:     func() { spawn(r.handleRestart) },
		OnQuit:        func() { spawn(r.handleQuit) },
	})

	initial := disconnectedStatus("Conectando ao serviço...")
	sni := NewStatusNotifierItem(conn, initial, SNICallbacks{
		OnOpenUI:  func() { spawn(r.handleOpenUI) },
		OnSyncNow: func() { spawn(r.handleSyncNow) },
	})

	r.mu.Lock()
	r.conn = conn
	r.client = client
	r.menu = menu
	r.sni = sni
	r.runCancel = runCancel
	r.lastStatus = initial
	r.notifyFn = func(summary, body string) error {
		return sendNotificationRaw(conn, summary, body)
	}
	r.mu.Unlock()

	if err := menu.Export(conn); err != nil {
		return err
	}
	if err := sni.Export(conn); err != nil {
		return err
	}
	if err := sni.Register(conn); err != nil {
		// Desktop environment may still be starting; watcher listener will re-register once available.
		log.Printf("tray: initial StatusNotifierWatcher registration failed (will retry when watcher appears): %v", err)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		watchStatusNotifierWatcher(runCtx, conn, sni)
	}()

	if watcher, wErr := fsutil.NewBinaryWatcher(r.opts.ExecPath); wErr == nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			watcher.Watch(runCtx, r.opts.BinaryWatchInterval, func() {
				r.localBinaryUpdated.Store(true)
				r.notifyUpdateAvailable(runCtx)
			})
		}()
	}

	r.ipcLoop(runCtx, client)
	if r.restartRequested.Load() {
		return ErrRestartRequested
	}
	return nil
}

func (r *Runner) ipcLoop(ctx context.Context, client *ipc.Client) {
	backoff := initialReconnectBackoff

	for {
		if ctx.Err() != nil {
			return
		}

		reqCtx, cancel := context.WithTimeout(ctx, ipcActionTimeout)
		snap, err := client.Status(reqCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.applyDisconnected("Serviço desconectado — reconectando...")
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		r.handleStatusEvent(ctx, snap)

		evCh, err := client.SubscribeEvents(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.applyDisconnected("Serviço desconectado — reconectando...")
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		backoff = initialReconnectBackoff

		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-evCh:
				if !ok {
					if ctx.Err() != nil {
						return
					}
					r.applyDisconnected("Serviço desconectado — reconectando...")
					if !sleepContext(ctx, backoff) {
						return
					}
					backoff = nextBackoff(backoff)
					goto reconnect
				}
				switch ev.Type {
				case ipc.EventTypeStatus:
					if ev.Status != nil {
						r.handleStatusEvent(ctx, *ev.Status)
					}
				case ipc.EventTypeActivity:
					if ev.Activity != nil {
						r.handleActivityEvent(ctx, *ev.Activity)
					}
				}
			}
		}

	reconnect:
	}
}

func (r *Runner) handleStatusEvent(ctx context.Context, snap model.StatusSnapshot) {
	r.mu.Lock()
	r.lastStatus = snap
	sni := r.sni
	menu := r.menu
	r.mu.Unlock()

	if sni != nil {
		sni.UpdateStatus(snap)
	}
	if menu != nil {
		menu.SetState(snap.State)
		menu.SetReconnectLabel(reconnectMenuLabel(snap))
	}

	if snap.UpdateAvailable {
		r.notifyUpdateAvailable(ctx)
	} else if r.localBinaryUpdated.Load() {
		// Daemon already restarted with the upgraded binary (e.g., via Web UI);
		// re-exec the tray process as well so both run the new version.
		r.requestSelfRestart()
		return
	}

	if !r.notifier.Seeded() {
		r.notifier.Seed(snap.RecentActivity)
		return
	}

	notes := r.notifier.CheckBatch(snap.RecentActivity)
	for _, n := range notes {
		r.dispatchNotification(ctx, n)
	}
}

func (r *Runner) handleActivityEvent(ctx context.Context, entry model.ActivityEntry) {
	if n, ok := r.notifier.Check(entry); ok {
		r.dispatchNotification(ctx, n)
	}
}

func (r *Runner) dispatchNotification(ctx context.Context, n Notification) {
	r.mu.RLock()
	client := r.client
	notifyFn := r.notifyFn
	r.mu.RUnlock()

	if notifyFn == nil {
		return
	}

	if client != nil {
		cfgCtx, cancel := context.WithTimeout(ctx, ipcActionTimeout)
		cfg, err := client.GetConfig(cfgCtx)
		cancel()
		if err == nil && !cfg.DesktopNotify {
			return
		}
	}

	if err := notifyFn(n.Summary, n.Body); err != nil {
		log.Printf("tray: failed to send desktop notification: %v", err)
	}
}

func (r *Runner) applyDisconnected(reason string) {
	snap := disconnectedStatus(reason)

	r.mu.Lock()
	// Preserve previously known WebUIURL / LocalRoot if available so folder opening still works.
	snap.WebUIURL = r.lastStatus.WebUIURL
	snap.LocalRoot = r.lastStatus.LocalRoot
	r.lastStatus = snap
	sni := r.sni
	menu := r.menu
	r.mu.Unlock()

	if sni != nil {
		sni.UpdateStatus(snap)
	}
	if menu != nil {
		menu.SetState(snap.State)
		menu.SetReconnectLabel(reconnectMenuLabel(snap))
	}
}

func (r *Runner) handleOpenUI(ctx context.Context) {
	snap := r.fetchOrCachedStatus(ctx)
	if snap.WebUIURL == "" {
		log.Printf("tray: web UI URL unavailable")
		return
	}
	if err := r.opts.OpenURL(snap.WebUIURL); err != nil {
		log.Printf("tray: failed to open web UI (%s): %v", redactURLQuery(snap.WebUIURL), err)
	}
}

func (r *Runner) handleReconnect(ctx context.Context) {
	r.mu.RLock()
	client := r.client
	snap := r.lastStatus
	r.mu.RUnlock()
	if client == nil {
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, ipcActionTimeout)
	defer cancel()

	var (
		authURL string
		err     error
	)
	if accID, _ := findUnauthenticatedAccount(snap); accID != "" {
		authURL, err = client.ReconnectAccount(reqCtx, accID)
	} else {
		authURL, err = client.StartAuth(reqCtx)
	}
	if err != nil {
		log.Printf("tray: reconnect failed: %v", err)
		return
	}
	if authURL != "" {
		if err := r.opts.OpenURL(authURL); err != nil {
			log.Printf("tray: failed to open reconnect URL: %v", err)
		}
	}
}

func findUnauthenticatedAccount(snap model.StatusSnapshot) (id, email string) {
	for _, acc := range snap.Accounts {
		if acc.State == model.StateUnauth {
			return acc.ID, acc.Email
		}
	}
	return "", ""
}

func reconnectMenuLabel(snap model.StatusSnapshot) string {
	if id, email := findUnauthenticatedAccount(snap); id != "" {
		if email != "" {
			return "Reconectar " + email
		}
		return labelReconnect
	}
	if snap.State == model.StateUnauth && len(snap.Accounts) > 0 {
		return labelReconnect
	}
	return ""
}

func (r *Runner) handleSyncNow(ctx context.Context) {
	r.mu.RLock()
	client := r.client
	r.mu.RUnlock()
	if client == nil {
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, ipcActionTimeout)
	defer cancel()
	if err := client.SyncNow(reqCtx); err != nil {
		log.Printf("tray: sync now failed: %v", err)
	}
}

func (r *Runner) handleTogglePause(ctx context.Context) {
	r.mu.RLock()
	client := r.client
	menu := r.menu
	r.mu.RUnlock()
	if client == nil {
		return
	}

	paused := menu != nil && menu.IsPaused()
	reqCtx, cancel := context.WithTimeout(ctx, ipcActionTimeout)
	defer cancel()

	var err error
	if paused {
		err = client.Resume(reqCtx)
	} else {
		err = client.Pause(reqCtx)
	}
	if err != nil {
		log.Printf("tray: toggle pause failed: %v", err)
	}
}

func (r *Runner) handleOpenFolder(ctx context.Context) {
	snap := r.fetchOrCachedStatus(ctx)
	root := strings.TrimSpace(snap.LocalRoot)
	if root == "" || !filepath.IsAbs(root) {
		log.Printf("tray: local folder path unavailable or invalid")
		return
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		log.Printf("tray: local folder path is not an accessible directory (%s)", root)
		return
	}
	if err := r.opts.OpenFolder(root); err != nil {
		log.Printf("tray: failed to open local folder (%s): %v", root, err)
	}
}

func (r *Runner) notifyUpdateAvailable(ctx context.Context) {
	r.mu.RLock()
	menu := r.menu
	r.mu.RUnlock()

	if menu != nil {
		menu.SetUpdateAvailable(true)
	}
	if r.updateNotified.CompareAndSwap(false, true) {
		r.dispatchNotification(ctx, Notification{
			Summary: "driveway: atualização instalada",
			Body:    "Uma nova versão está disponível. Clique em \"Reiniciar para aplicar atualização\" no menu da bandeja ou no painel.",
		})
	}
}

func (r *Runner) handleRestart(ctx context.Context) {
	r.mu.RLock()
	client := r.client
	r.mu.RUnlock()

	if client != nil {
		reqCtx, cancel := context.WithTimeout(ctx, ipcActionTimeout)
		if err := client.Restart(reqCtx); err != nil {
			log.Printf("tray: daemon restart request failed: %v", err)
		}
		cancel()
	}

	r.requestSelfRestart()
}

func (r *Runner) handleQuit(ctx context.Context) {
	if r.opts.CloseUI != nil {
		r.opts.CloseUI()
	}

	r.mu.RLock()
	client := r.client
	cancel := r.runCancel
	r.mu.RUnlock()

	if client != nil {
		reqCtx, reqCancel := context.WithTimeout(ctx, ipcActionTimeout)
		if err := client.Shutdown(reqCtx); err != nil {
			log.Printf("tray: daemon shutdown request failed: %v", err)
		}
		reqCancel()
	}

	if cancel != nil {
		cancel()
	}
}

func (r *Runner) requestSelfRestart() {
	r.restartRequested.Store(true)
	r.mu.RLock()
	cancel := r.runCancel
	r.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

func (r *Runner) fetchOrCachedStatus(ctx context.Context) model.StatusSnapshot {
	r.mu.RLock()
	cached := r.lastStatus
	client := r.client
	r.mu.RUnlock()

	if cached.WebUIURL != "" && cached.LocalRoot != "" {
		return cached
	}
	if client == nil {
		return cached
	}

	reqCtx, cancel := context.WithTimeout(ctx, ipcActionTimeout)
	defer cancel()
	fresh, err := client.Status(reqCtx)
	if err != nil {
		return cached
	}
	return fresh
}

func watchStatusNotifierWatcher(ctx context.Context, conn *dbus.Conn, sni *StatusNotifierItem) {
	err := conn.AddMatchSignal(
		dbus.WithMatchObjectPath("/org/freedesktop/DBus"),
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchArg(0, WatcherBusName),
	)
	if err != nil {
		return
	}

	sigCh := make(chan *dbus.Signal, 8)
	conn.Signal(sigCh)
	defer func() {
		conn.RemoveSignal(sigCh)
		_ = conn.RemoveMatchSignal(
			dbus.WithMatchObjectPath("/org/freedesktop/DBus"),
			dbus.WithMatchInterface("org.freedesktop.DBus"),
			dbus.WithMatchMember("NameOwnerChanged"),
			dbus.WithMatchArg(0, WatcherBusName),
		)
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case sig, ok := <-sigCh:
			if !ok {
				return
			}
			if sig.Name != "org.freedesktop.DBus.NameOwnerChanged" || len(sig.Body) < 3 {
				continue
			}
			name, _ := sig.Body[0].(string)
			newOwner, _ := sig.Body[2].(string)
			if name == WatcherBusName && newOwner != "" {
				if err := sni.Register(conn); err != nil {
					log.Printf("tray: re-register StatusNotifierItem failed: %v", err)
				}
			}
		}
	}
}

func disconnectedStatus(reason string) model.StatusSnapshot {
	return model.StatusSnapshot{
		State:     model.StateError,
		LastError: reason,
	}
}

func nextBackoff(current time.Duration) time.Duration {
	next := current * 2
	if next > maxReconnectBackoff {
		return maxReconnectBackoff
	}
	return next
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func redactURLQuery(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		if idx := strings.IndexByte(raw, '?'); idx >= 0 {
			return raw[:idx]
		}
		return raw
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func defaultOpen(target string) error {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") || strings.HasPrefix(trimmed, "-") {
		return errors.New("tray: invalid target for xdg-open")
	}
	if filepath.IsAbs(trimmed) {
		info, err := os.Stat(trimmed)
		if err != nil || !info.IsDir() {
			return errors.New("tray: local folder target is not an existing directory")
		}
	} else {
		u, err := url.Parse(trimmed)
		if err != nil {
			return errors.New("tray: invalid URL target for xdg-open")
		}
		scheme := strings.ToLower(u.Scheme)
		if (scheme != "http" && scheme != "https") || u.Host == "" {
			return errors.New("tray: disallowed URL scheme for xdg-open")
		}
	}
	cmd := exec.Command("xdg-open", trimmed)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
