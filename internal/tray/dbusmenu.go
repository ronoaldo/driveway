package tray

import (
	"fmt"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
	"github.com/ronoaldo/driveway/internal/model"
)

const (
	// MenuPath is the D-Bus object path where com.canonical.dbusmenu is exported.
	MenuPath dbus.ObjectPath = "/MenuBar"
	// MenuInterface is the D-Bus interface name for Canonical DBusMenu.
	MenuInterface = "com.canonical.dbusmenu"

	// Menu item IDs exported on /MenuBar.
	MenuIDRoot       int32 = 0
	MenuIDOpenUI     int32 = 1
	MenuIDSyncNow    int32 = 2
	MenuIDToggle     int32 = 3
	MenuIDOpenFolder int32 = 4
	MenuIDSeparator  int32 = 5
	MenuIDQuit       int32 = 6
	MenuIDRestart    int32 = 7
	MenuIDReconnect  int32 = 8

	labelOpenUI     = "Abrir driveway (Painel)"
	labelReconnect  = "Reconectar conta"
	labelSyncNow    = "Sincronizar Agora"
	labelPauseSync  = "Pausar Sincronização"
	labelResumeSync = "Retomar Sincronização"
	labelOpenFolder = "Abrir Pasta Local"
	labelRestartApp = "Reiniciar para aplicar atualização"
	labelQuitApp    = "Sair do driveway"
)

// MenuLayout encodes a DBusMenu layout node matching D-Bus signature (ia{sv}av).
type MenuLayout struct {
	ID       int32
	Props    map[string]dbus.Variant
	Children []dbus.Variant
}

// MenuItemProps encodes a DBusMenu item property tuple matching D-Bus signature (ia{sv}).
type MenuItemProps struct {
	ID    int32
	Props map[string]dbus.Variant
}

// MenuCallbacks holds the callbacks invoked when menu items are clicked.
type MenuCallbacks struct {
	OnOpenUI      func()
	OnReconnect   func()
	OnSyncNow     func()
	OnTogglePause func()
	OnOpenFolder  func()
	OnRestart     func()
	OnQuit        func()
}

// Menu implements com.canonical.dbusmenu for the system tray context menu.
type Menu struct {
	mu              sync.RWMutex
	conn            *dbus.Conn
	cb              MenuCallbacks
	paused          bool
	updateAvailable bool
	reconnectLabel  string
	revision        uint32
}

// NewMenu creates a new Menu instance. conn may be nil for offline unit testing.
func NewMenu(conn *dbus.Conn, cb MenuCallbacks) *Menu {
	return &Menu{
		conn:     conn,
		cb:       cb,
		revision: 1,
	}
}

// Export exports the com.canonical.dbusmenu methods, properties, and introspection on /MenuBar.
func (m *Menu) Export(conn *dbus.Conn) error {
	if conn == nil {
		return fmt.Errorf("tray: nil dbus connection")
	}

	m.mu.Lock()
	m.conn = conn
	m.mu.Unlock()

	if err := conn.Export(m, MenuPath, MenuInterface); err != nil {
		return fmt.Errorf("tray: export dbusmenu: %w", err)
	}

	spec := m.propSpec()
	if _, err := prop.Export(conn, MenuPath, spec); err != nil {
		return fmt.Errorf("tray: export dbusmenu properties: %w", err)
	}

	node := m.introspectNode(spec)
	if err := conn.Export(introspect.NewIntrospectable(node), MenuPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		return fmt.Errorf("tray: export dbusmenu introspection: %w", err)
	}
	return nil
}

// SetPaused updates the pause toggle menu item label. When the paused state flips,
// it increments the revision counter, emits LayoutUpdated on D-Bus (if connected),
// and returns true.
func (m *Menu) SetPaused(paused bool) bool {
	m.mu.Lock()
	if m.paused == paused {
		m.mu.Unlock()
		return false
	}
	m.paused = paused
	m.revision++
	rev := m.revision
	conn := m.conn
	m.mu.Unlock()

	if conn != nil {
		_ = conn.Emit(MenuPath, MenuInterface+".LayoutUpdated", rev, MenuIDRoot)
	}
	return true
}

// SetState updates the menu pause state based on the sync engine state.
func (m *Menu) SetState(state model.SyncState) bool {
	return m.SetPaused(state == model.StatePaused)
}

// SetUpdateAvailable toggles visibility of the "Restart to apply update" menu item.
// When the flag changes, it increments the layout revision and emits LayoutUpdated.
func (m *Menu) SetUpdateAvailable(available bool) bool {
	m.mu.Lock()
	if m.updateAvailable == available {
		m.mu.Unlock()
		return false
	}
	m.updateAvailable = available
	m.revision++
	rev := m.revision
	conn := m.conn
	m.mu.Unlock()

	if conn != nil {
		_ = conn.Emit(MenuPath, MenuInterface+".LayoutUpdated", rev, MenuIDRoot)
	}
	return true
}

// UpdateAvailable reports whether the restart-for-update menu item is currently shown.
func (m *Menu) UpdateAvailable() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.updateAvailable
}

// SetReconnectLabel toggles visibility of the "Reconnect account" menu item.
// Passing an empty string hides the item.
func (m *Menu) SetReconnectLabel(label string) bool {
	m.mu.Lock()
	if m.reconnectLabel == label {
		m.mu.Unlock()
		return false
	}
	m.reconnectLabel = label
	m.revision++
	rev := m.revision
	conn := m.conn
	m.mu.Unlock()

	if conn != nil {
		_ = conn.Emit(MenuPath, MenuInterface+".LayoutUpdated", rev, MenuIDRoot)
	}
	return true
}

// IsPaused reports whether the menu currently displays the paused state.
func (m *Menu) IsPaused() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.paused
}

// Revision returns the current menu layout revision counter.
func (m *Menu) Revision() uint32 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.revision
}

// GetLayout implements com.canonical.dbusmenu.GetLayout.
func (m *Menu) GetLayout(parentID int32, recursionDepth int32, propertyNames []string) (uint32, MenuLayout, *dbus.Error) {
	m.mu.RLock()
	paused := m.paused
	updateAvail := m.updateAvailable
	reconnectLabel := m.reconnectLabel
	rev := m.revision
	m.mu.RUnlock()

	if parentID == MenuIDRoot {
		rootProps := filterProps(itemProps(MenuIDRoot, paused, reconnectLabel), propertyNames)
		children := make([]dbus.Variant, 0)
		if recursionDepth != 0 {
			for _, id := range menuChildIDs(updateAvail, reconnectLabel != "") {
				child := MenuLayout{
					ID:       id,
					Props:    filterProps(itemProps(id, paused, reconnectLabel), propertyNames),
					Children: []dbus.Variant{},
				}
				children = append(children, dbus.MakeVariant(child))
			}
		}
		return rev, MenuLayout{
			ID:       MenuIDRoot,
			Props:    rootProps,
			Children: children,
		}, nil
	}

	props := itemProps(parentID, paused, reconnectLabel)
	if props == nil {
		return rev, MenuLayout{}, dbus.MakeFailedError(fmt.Errorf("unknown menu item id %d", parentID))
	}

	return rev, MenuLayout{
		ID:       parentID,
		Props:    filterProps(props, propertyNames),
		Children: []dbus.Variant{},
	}, nil
}

const maxGroupPropertyIDs = 256

// GetGroupProperties implements com.canonical.dbusmenu.GetGroupProperties.
func (m *Menu) GetGroupProperties(ids []int32, propertyNames []string) ([]MenuItemProps, *dbus.Error) {
	if len(ids) > maxGroupPropertyIDs {
		return nil, dbus.MakeFailedError(fmt.Errorf("too many menu item ids (%d)", len(ids)))
	}

	m.mu.RLock()
	paused := m.paused
	updateAvail := m.updateAvailable
	reconnectLabel := m.reconnectLabel
	m.mu.RUnlock()

	allIDs := allMenuIDs(updateAvail, reconnectLabel != "")
	targetIDs := ids
	if len(targetIDs) == 0 {
		targetIDs = allIDs
	}

	capHint := len(targetIDs)
	if capHint > len(allIDs) {
		capHint = len(allIDs)
	}
	out := make([]MenuItemProps, 0, capHint)
	for _, id := range targetIDs {
		props := itemProps(id, paused, reconnectLabel)
		if props == nil {
			continue
		}
		out = append(out, MenuItemProps{
			ID:    id,
			Props: filterProps(props, propertyNames),
		})
	}
	return out, nil
}

// GetProperty implements com.canonical.dbusmenu.GetProperty.
func (m *Menu) GetProperty(id int32, name string) (dbus.Variant, *dbus.Error) {
	m.mu.RLock()
	paused := m.paused
	reconnectLabel := m.reconnectLabel
	m.mu.RUnlock()

	props := itemProps(id, paused, reconnectLabel)
	if props == nil {
		return dbus.Variant{}, dbus.MakeFailedError(fmt.Errorf("unknown menu item id %d", id))
	}
	v, ok := props[name]
	if !ok {
		return dbus.Variant{}, dbus.MakeFailedError(fmt.Errorf("property %q not found on menu item %d", name, id))
	}
	return v, nil
}

// Event implements com.canonical.dbusmenu.Event.
func (m *Menu) Event(id int32, eventID string, data dbus.Variant, timestamp uint32) *dbus.Error {
	if eventID != "clicked" {
		return nil
	}

	m.mu.RLock()
	cb := m.cb
	m.mu.RUnlock()

	var fn func()
	switch id {
	case MenuIDOpenUI:
		fn = cb.OnOpenUI
	case MenuIDReconnect:
		fn = cb.OnReconnect
	case MenuIDSyncNow:
		fn = cb.OnSyncNow
	case MenuIDToggle:
		fn = cb.OnTogglePause
	case MenuIDOpenFolder:
		fn = cb.OnOpenFolder
	case MenuIDRestart:
		fn = cb.OnRestart
	case MenuIDQuit:
		fn = cb.OnQuit
	}

	if fn != nil {
		fn()
	}
	return nil
}

// AboutToShow implements com.canonical.dbusmenu.AboutToShow.
func (m *Menu) AboutToShow(id int32) (bool, *dbus.Error) {
	return false, nil
}

func (m *Menu) propSpec() prop.Map {
	return prop.Map{
		MenuInterface: {
			"Version":       {Value: uint32(3), Writable: false, Emit: prop.EmitConst},
			"TextDirection": {Value: "ltr", Writable: false, Emit: prop.EmitConst},
			"Status":        {Value: "normal", Writable: false, Emit: prop.EmitFalse},
			"IconThemePath": {Value: []string{}, Writable: false, Emit: prop.EmitConst},
		},
	}
}

func (m *Menu) introspectNode(spec prop.Map) *introspect.Node {
	return &introspect.Node{
		Name: string(MenuPath),
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			prop.IntrospectData,
			{
				Name:       MenuInterface,
				Methods:    introspect.Methods(m),
				Properties: introspectProps(spec, MenuInterface),
				Signals: []introspect.Signal{
					{
						Name: "ItemsPropertiesUpdated",
						Args: []introspect.Arg{
							{Name: "updatedProps", Type: "a(ia{sv})"},
							{Name: "removedProps", Type: "a(ias)"},
						},
					},
					{
						Name: "LayoutUpdated",
						Args: []introspect.Arg{
							{Name: "revision", Type: "u"},
							{Name: "parent", Type: "i"},
						},
					},
					{
						Name: "ItemActivationRequested",
						Args: []introspect.Arg{
							{Name: "id", Type: "i"},
							{Name: "timestamp", Type: "u"},
						},
					},
				},
			},
		},
	}
}

func menuChildIDs(updateAvailable, showReconnect bool) []int32 {
	ids := make([]int32, 0, 8)
	if updateAvailable {
		ids = append(ids, MenuIDRestart)
	}
	if showReconnect {
		ids = append(ids, MenuIDReconnect)
	}
	return append(ids,
		MenuIDOpenUI,
		MenuIDSyncNow,
		MenuIDToggle,
		MenuIDOpenFolder,
		MenuIDSeparator,
		MenuIDQuit,
	)
}

func allMenuIDs(updateAvailable, showReconnect bool) []int32 {
	return append([]int32{MenuIDRoot}, menuChildIDs(updateAvailable, showReconnect)...)
}

func itemProps(id int32, paused bool, reconnectLabel string) map[string]dbus.Variant {
	switch id {
	case MenuIDRoot:
		return map[string]dbus.Variant{
			"children-display": dbus.MakeVariant("submenu"),
		}
	case MenuIDRestart:
		return standardItemProps(labelRestartApp)
	case MenuIDReconnect:
		label := reconnectLabel
		if label == "" {
			label = labelReconnect
		}
		return standardItemProps(label)
	case MenuIDOpenUI:
		return standardItemProps(labelOpenUI)
	case MenuIDSyncNow:
		return standardItemProps(labelSyncNow)
	case MenuIDToggle:
		label := labelPauseSync
		if paused {
			label = labelResumeSync
		}
		return standardItemProps(label)
	case MenuIDOpenFolder:
		return standardItemProps(labelOpenFolder)
	case MenuIDSeparator:
		return map[string]dbus.Variant{
			"type":    dbus.MakeVariant("separator"),
			"visible": dbus.MakeVariant(true),
		}
	case MenuIDQuit:
		return standardItemProps(labelQuitApp)
	default:
		return nil
	}
}

func standardItemProps(label string) map[string]dbus.Variant {
	return map[string]dbus.Variant{
		"type":    dbus.MakeVariant("standard"),
		"label":   dbus.MakeVariant(label),
		"enabled": dbus.MakeVariant(true),
		"visible": dbus.MakeVariant(true),
	}
}

func filterProps(all map[string]dbus.Variant, names []string) map[string]dbus.Variant {
	if len(names) == 0 {
		out := make(map[string]dbus.Variant, len(all))
		for k, v := range all {
			out[k] = v
		}
		return out
	}
	out := make(map[string]dbus.Variant, len(names))
	for _, name := range names {
		if v, ok := all[name]; ok {
			out[name] = v
		}
	}
	return out
}
