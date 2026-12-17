package tray

import (
	"context"
	"fmt"
	"html"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
	"github.com/ronoaldo/driveway/internal/model"
)

const maxTooltipFieldRunes = 300

const (
	// SNIPath is the D-Bus object path for org.kde.StatusNotifierItem.
	SNIPath dbus.ObjectPath = "/StatusNotifierItem"
	// SNIInterface is the D-Bus interface name for KDE StatusNotifierItem.
	SNIInterface = "org.kde.StatusNotifierItem"

	// WatcherBusName is the D-Bus service name for the KDE StatusNotifierWatcher.
	WatcherBusName = "org.kde.StatusNotifierWatcher"
	// WatcherPath is the D-Bus object path for the KDE StatusNotifierWatcher.
	WatcherPath dbus.ObjectPath = "/StatusNotifierWatcher"
	// WatcherInterface is the D-Bus interface name for the KDE StatusNotifierWatcher.
	WatcherInterface = "org.kde.StatusNotifierWatcher"

	sniAppID    = "driveway"
	sniAppTitle = "driveway"
)

// ToolTip encodes the org.kde.StatusNotifierItem ToolTip property matching signature (sa(iiay)ss).
type ToolTip struct {
	IconName    string
	IconPixmap  []IconPixmap
	Title       string
	Description string
}

// SNICallbacks holds the callbacks triggered by tray icon mouse interactions.
type SNICallbacks struct {
	OnOpenUI  func()
	OnSyncNow func()
}

// StatusNotifierItem implements org.kde.StatusNotifierItem on /StatusNotifierItem.
type StatusNotifierItem struct {
	mu      sync.RWMutex
	conn    *dbus.Conn
	props   *prop.Properties
	cb      SNICallbacks
	busName string
	state   model.SyncState
	warning bool
	pixmaps []IconPixmap
	tooltip ToolTip
}

// NewStatusNotifierItem constructs a StatusNotifierItem initialized with the given initial status.
// conn may be nil for offline unit testing.
func NewStatusNotifierItem(conn *dbus.Conn, initial model.StatusSnapshot, cb SNICallbacks) *StatusNotifierItem {
	if initial.State == "" {
		initial.State = model.StateUnauth
	}
	return &StatusNotifierItem{
		conn:    conn,
		cb:      cb,
		state:   initial.State,
		warning: initial.DiskSpaceWarning,
		pixmaps: SnapshotIconPixmaps(initial),
		tooltip: FormatToolTip(initial),
	}
}

// Export exports org.kde.StatusNotifierItem, org.freedesktop.DBus.Properties,
// and org.freedesktop.DBus.Introspectable on /StatusNotifierItem.
func (s *StatusNotifierItem) Export(conn *dbus.Conn) error {
	if conn == nil {
		return fmt.Errorf("tray: nil dbus connection")
	}

	s.mu.Lock()
	s.conn = conn
	pixmaps := s.pixmaps
	tip := s.tooltip
	s.mu.Unlock()

	if err := conn.Export(s, SNIPath, SNIInterface); err != nil {
		return fmt.Errorf("tray: export StatusNotifierItem: %w", err)
	}

	spec := s.propSpec(pixmaps, tip)
	props, err := prop.Export(conn, SNIPath, spec)
	if err != nil {
		return fmt.Errorf("tray: export StatusNotifierItem properties: %w", err)
	}

	s.mu.Lock()
	s.props = props
	s.mu.Unlock()

	node := s.introspectNode(spec)
	if err := conn.Export(introspect.NewIntrospectable(node), SNIPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		return fmt.Errorf("tray: export StatusNotifierItem introspection: %w", err)
	}
	return nil
}

// Register claims a StatusNotifierItem bus name (falling back to the connection's unique name)
// and registers the item with org.kde.StatusNotifierWatcher.
func (s *StatusNotifierItem) Register(conn *dbus.Conn) error {
	if conn == nil {
		return fmt.Errorf("tray: nil dbus connection")
	}

	s.mu.Lock()
	busName := s.busName
	s.mu.Unlock()

	if busName == "" {
		candidate := fmt.Sprintf("org.kde.StatusNotifierItem-%d-1", os.Getpid())
		reply, err := conn.RequestName(candidate, dbus.NameFlagDoNotQueue)
		if err == nil && (reply == dbus.RequestNameReplyPrimaryOwner || reply == dbus.RequestNameReplyAlreadyOwner) {
			busName = candidate
		} else if names := conn.Names(); len(names) > 0 {
			busName = names[0]
		} else {
			return fmt.Errorf("tray: unable to determine D-Bus name for StatusNotifierItem")
		}
		s.mu.Lock()
		s.busName = busName
		s.mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(context.Background(), dbusCallTimeout)
	defer cancel()

	obj := conn.Object(WatcherBusName, WatcherPath)
	call := obj.CallWithContext(ctx, WatcherInterface+".RegisterStatusNotifierItem", 0, busName)
	if call.Err != nil {
		return fmt.Errorf("tray: register StatusNotifierItem (%s): %w", busName, call.Err)
	}
	return nil
}

// UpdateStatus refreshes the exported IconPixmap and ToolTip properties and emits
// NewIcon and NewToolTip D-Bus signals when values change.
func (s *StatusNotifierItem) UpdateStatus(snap model.StatusSnapshot) {
	newTip := FormatToolTip(snap)

	s.mu.Lock()
	iconChanged := snap.State != s.state || snap.DiskSpaceWarning != s.warning
	tipChanged := newTip.Title != s.tooltip.Title || newTip.Description != s.tooltip.Description
	s.state = snap.State
	s.warning = snap.DiskSpaceWarning
	var newPixmaps []IconPixmap
	if iconChanged {
		newPixmaps = SnapshotIconPixmaps(snap)
		s.pixmaps = newPixmaps
	}
	s.tooltip = newTip
	props := s.props
	conn := s.conn
	s.mu.Unlock()

	if props != nil {
		if iconChanged {
			props.SetMust(SNIInterface, "IconPixmap", newPixmaps)
		}
		if tipChanged {
			props.SetMust(SNIInterface, "ToolTip", newTip)
		}
	}

	if conn != nil {
		if iconChanged {
			_ = conn.Emit(SNIPath, SNIInterface+".NewIcon")
		}
		if tipChanged {
			_ = conn.Emit(SNIPath, SNIInterface+".NewToolTip")
		}
	}
}

// State returns the current SyncState represented by the tray icon.
func (s *StatusNotifierItem) State() model.SyncState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

// IconPixmaps returns a snapshot of the current icon pixmaps.
func (s *StatusNotifierItem) IconPixmaps() []IconPixmap {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]IconPixmap, len(s.pixmaps))
	copy(out, s.pixmaps)
	return out
}

// ToolTip returns the current ToolTip value.
func (s *StatusNotifierItem) ToolTip() ToolTip {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tooltip
}

// Properties returns the underlying exported D-Bus Properties manager, or nil if not exported yet.
func (s *StatusNotifierItem) Properties() *prop.Properties {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.props
}

// Activate implements org.kde.StatusNotifierItem.Activate (left click).
func (s *StatusNotifierItem) Activate(x, y int32) *dbus.Error {
	s.mu.RLock()
	fn := s.cb.OnOpenUI
	s.mu.RUnlock()

	if fn != nil {
		fn()
	}
	return nil
}

// SecondaryActivate implements org.kde.StatusNotifierItem.SecondaryActivate (middle click).
func (s *StatusNotifierItem) SecondaryActivate(x, y int32) *dbus.Error {
	s.mu.RLock()
	fn := s.cb.OnSyncNow
	s.mu.RUnlock()

	if fn != nil {
		fn()
	}
	return nil
}

// ContextMenu implements org.kde.StatusNotifierItem.ContextMenu.
// KDE Plasma uses the exported Menu property on /MenuBar for the context menu.
func (s *StatusNotifierItem) ContextMenu(x, y int32) *dbus.Error {
	return nil
}

// Scroll implements org.kde.StatusNotifierItem.Scroll.
func (s *StatusNotifierItem) Scroll(delta int32, orientation string) *dbus.Error {
	return nil
}

// FormatToolTip builds the KDE StatusNotifierItem ToolTip struct in PT-BR for snap.
func FormatToolTip(snap model.StatusSnapshot) ToolTip {
	return ToolTip{
		IconName:    "",
		IconPixmap:  []IconPixmap{},
		Title:       sniAppTitle,
		Description: FormatStatusSubtitle(snap),
	}
}

// FormatStatusSubtitle returns the localized PT-BR tooltip subtitle for snap,
// escaping HTML/RichText markup and truncating long untrusted fields.
func FormatStatusSubtitle(snap model.StatusSnapshot) string {
	switch snap.State {
	case model.StateIdle:
		if len(snap.Accounts) > 1 {
			return fmt.Sprintf("Sincronizado (%d contas)", len(snap.Accounts))
		}
		if len(snap.Accounts) == 1 {
			if email := escapeTooltipField(snap.Accounts[0].Email); email != "" {
				return fmt.Sprintf("Sincronizado (%s)", email)
			}
		}
		if email := escapeTooltipField(snap.AccountEmail); email != "" {
			return fmt.Sprintf("Sincronizado (%s)", email)
		}
		return "Sincronizado"
	case model.StateSyncing:
		file := escapeTooltipField(snap.CurrentFile)
		switch {
		case file != "" && snap.ProgressTotal > 0:
			return fmt.Sprintf("Sincronizando: %s (%d/%d)", file, snap.ProgressDone, snap.ProgressTotal)
		case file != "":
			return fmt.Sprintf("Sincronizando: %s", file)
		case snap.ProgressTotal > 0:
			return fmt.Sprintf("Sincronizando (%d/%d)", snap.ProgressDone, snap.ProgressTotal)
		default:
			return "Sincronizando..."
		}
	case model.StatePaused:
		if snap.DiskSpaceWarning {
			if msg := escapeTooltipField(snap.LastError); msg != "" {
				return fmt.Sprintf("Alerta: %s", msg)
			}
			return "Alerta: espaço em disco insuficiente"
		}
		return "Pausado"
	case model.StateOffline:
		return "Sem conexão (offline)"
	case model.StateError:
		if msg := escapeTooltipField(snap.LastError); msg != "" {
			return fmt.Sprintf("Erro: %s", msg)
		}
		return "Erro na sincronização"
	case model.StateUnauth:
		return "Não conectado"
	default:
		if msg := escapeTooltipField(snap.LastError); msg != "" {
			return fmt.Sprintf("Desconectado: %s", msg)
		}
		return "Desconectado"
	}
}

func escapeTooltipField(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	return html.EscapeString(truncateRunes(trimmed, maxTooltipFieldRunes))
}

func (s *StatusNotifierItem) propSpec(pixmaps []IconPixmap, tip ToolTip) prop.Map {
	return prop.Map{
		SNIInterface: {
			"Category":            {Value: "ApplicationStatus", Writable: false, Emit: prop.EmitConst},
			"Id":                  {Value: sniAppID, Writable: false, Emit: prop.EmitConst},
			"Title":               {Value: sniAppTitle, Writable: false, Emit: prop.EmitConst},
			"Status":              {Value: "Active", Writable: false, Emit: prop.EmitFalse},
			"WindowId":            {Value: int32(0), Writable: false, Emit: prop.EmitConst},
			"IconName":            {Value: "", Writable: false, Emit: prop.EmitFalse},
			"IconPixmap":          {Value: pixmaps, Writable: false, Emit: prop.EmitFalse},
			"OverlayIconName":     {Value: "", Writable: false, Emit: prop.EmitFalse},
			"OverlayIconPixmap":   {Value: []IconPixmap{}, Writable: false, Emit: prop.EmitFalse},
			"AttentionIconName":   {Value: "", Writable: false, Emit: prop.EmitFalse},
			"AttentionIconPixmap": {Value: []IconPixmap{}, Writable: false, Emit: prop.EmitFalse},
			"ToolTip":             {Value: tip, Writable: false, Emit: prop.EmitFalse},
			"ItemIsMenu":          {Value: false, Writable: false, Emit: prop.EmitConst},
			"Menu":                {Value: MenuPath, Writable: false, Emit: prop.EmitConst},
		},
	}
}

func (s *StatusNotifierItem) introspectNode(spec prop.Map) *introspect.Node {
	return &introspect.Node{
		Name: string(SNIPath),
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			prop.IntrospectData,
			{
				Name:       SNIInterface,
				Methods:    introspect.Methods(s),
				Properties: introspectProps(spec, SNIInterface),
				Signals: []introspect.Signal{
					{Name: "NewTitle"},
					{Name: "NewIcon"},
					{Name: "NewAttentionIcon"},
					{Name: "NewOverlayIcon"},
					{Name: "NewToolTip"},
					{
						Name: "NewStatus",
						Args: []introspect.Arg{
							{Name: "status", Type: "s"},
						},
					},
				},
			},
		},
	}
}

func introspectProps(spec prop.Map, iface string) []introspect.Property {
	m := spec[iface]
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]introspect.Property, 0, len(names))
	for _, name := range names {
		out = append(out, m[name].Introspection(name))
	}
	return out
}
