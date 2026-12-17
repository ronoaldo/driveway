package tray

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/ronoaldo/driveway/internal/model"
)

func TestDBusSignatures(t *testing.T) {
	cases := []struct {
		name string
		val  any
		want string
	}{
		{"IconPixmap", IconPixmap{}, "(iiay)"},
		{"IconPixmapSlice", []IconPixmap{}, "a(iiay)"},
		{"ToolTip", ToolTip{}, "(sa(iiay)ss)"},
		{"MenuLayout", MenuLayout{}, "(ia{sv}av)"},
		{"MenuItemPropsSlice", []MenuItemProps{}, "a(ia{sv})"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := dbus.SignatureOf(tc.val).String()
			if got != tc.want {
				t.Fatalf("signature of %s = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestRenderStateIconAndPixmaps(t *testing.T) {
	states := []model.SyncState{
		model.StateIdle,
		model.StateSyncing,
		model.StatePaused,
		model.StateError,
		model.StateUnauth,
	}

	// Zero/negative size returns empty pixmap safely.
	if empty := RenderStateIcon(model.StateIdle, 0); empty.Width != 0 || empty.Height != 0 || len(empty.Data) != 0 {
		t.Fatalf("expected empty pixmap for size 0, got %+v", empty)
	}

	rendered48 := make(map[model.SyncState][]byte, len(states))

	for _, state := range states {
		pixmaps := StateIconPixmaps(state)
		if len(pixmaps) != 2 {
			t.Fatalf("StateIconPixmaps(%q) returned %d pixmaps, want 2", state, len(pixmaps))
		}
		wantSizes := []int32{22, 48}
		for i, wantSize := range wantSizes {
			pm := pixmaps[i]
			if pm.Width != wantSize || pm.Height != wantSize {
				t.Fatalf("state %q pixmap[%d] dims = %dx%d, want %dx%d", state, i, pm.Width, pm.Height, wantSize, wantSize)
			}
			wantLen := int(wantSize) * int(wantSize) * 4
			if len(pm.Data) != wantLen {
				t.Fatalf("state %q pixmap[%d] byte len = %d, want %d", state, i, len(pm.Data), wantLen)
			}
		}

		pm48 := pixmaps[1]
		rendered48[state] = pm48.Data

		// Corner pixel (0, 0) must be fully transparent (A=0, R=0, G=0, B=0).
		corner := pm48.Data[0:4]
		if !bytes.Equal(corner, []byte{0, 0, 0, 0}) {
			t.Fatalf("state %q corner pixel = %v, want [0 0 0 0]", state, corner)
		}

		// Verify ARGB32 byte order and state tinting by sampling:
		// 1) A known interior base hexagon pixel (x=22, y=10).
		// 2) The corner status badge center pixel (x=37, y=37 -> nx≈+0.56, ny≈+0.56) in StateBadgeColor(state).
		hexPx, hexPy := 22, 10
		hexOff := (hexPy*48 + hexPx) * 4
		gotHexA, gotHexR, gotHexG, gotHexB := pm48.Data[hexOff], pm48.Data[hexOff+1], pm48.Data[hexOff+2], pm48.Data[hexOff+3]
		if gotHexA != 0xff {
			t.Fatalf("state %q base hexagon pixel alpha = %#02x, want 0xff", state, gotHexA)
		}
		switch state {
		case model.StateIdle:
			if gotHexR > 0x25 || gotHexG < 0x90 || gotHexB < 0xd0 {
				t.Fatalf("state %q base hexagon pixel ARGB = [%#02x %#02x %#02x %#02x], want opaque brand blue-cyan",
					state, gotHexA, gotHexR, gotHexG, gotHexB)
			}
		case model.StateSyncing:
			if gotHexB <= gotHexR || gotHexB < 0x90 {
				t.Fatalf("state %q expected blue-tinted hexagon pixel, got ARGB = [%#02x %#02x %#02x %#02x]",
					state, gotHexA, gotHexR, gotHexG, gotHexB)
			}
		case model.StatePaused:
			if gotHexR == 0 || gotHexR > gotHexG+15 || gotHexG > gotHexR+15 || gotHexB > gotHexG+15 {
				t.Fatalf("state %q expected gray-tinted hexagon pixel, got ARGB = [%#02x %#02x %#02x %#02x]",
					state, gotHexA, gotHexR, gotHexG, gotHexB)
			}
		case model.StateError, model.StateUnauth:
			if gotHexR <= gotHexG || gotHexR <= gotHexB {
				t.Fatalf("state %q expected red-tinted hexagon pixel, got ARGB = [%#02x %#02x %#02x %#02x]",
					state, gotHexA, gotHexR, gotHexG, gotHexB)
			}
		}

		badgePx, badgePy := 37, 37
		badgeOff := (badgePy*48 + badgePx) * 4
		gotA, gotR, gotG, gotB := pm48.Data[badgeOff], pm48.Data[badgeOff+1], pm48.Data[badgeOff+2], pm48.Data[badgeOff+3]
		wantBadge := StateBadgeColor(state)
		if gotA != 0xff || gotR != wantBadge.R || gotG != wantBadge.G || gotB != wantBadge.B {
			t.Fatalf("state %q 48x48 badge pixel ARGB = [%#02x %#02x %#02x %#02x], want [0xff %#02x %#02x %#02x]",
				state, gotA, gotR, gotG, gotB, wantBadge.R, wantBadge.G, wantBadge.B)
		}

		// Also verify the 22x22 icon has the exact badge color at its corner badge center (16, 16).
		pm22 := pixmaps[0]
		badge22Off := (16*22 + 16) * 4
		got22A, got22R, got22G, got22B := pm22.Data[badge22Off], pm22.Data[badge22Off+1], pm22.Data[badge22Off+2], pm22.Data[badge22Off+3]
		if got22A != 0xff || got22R != wantBadge.R || got22G != wantBadge.G || got22B != wantBadge.B {
			t.Fatalf("state %q 22x22 badge pixel ARGB = [%#02x %#02x %#02x %#02x], want [0xff %#02x %#02x %#02x]",
				state, got22A, got22R, got22G, got22B, wantBadge.R, wantBadge.G, wantBadge.B)
		}
	}

	// Ensure every pair of the 5 states produces distinct pixel data.
	for i := 0; i < len(states); i++ {
		for j := i + 1; j < len(states); j++ {
			if bytes.Equal(rendered48[states[i]], rendered48[states[j]]) {
				t.Fatalf("states %q and %q rendered identical pixel data", states[i], states[j])
			}
		}
	}

	// StateOffline must render gray identically to StatePaused to signal inactive/offline.
	offlinePix := StateIconPixmaps(model.StateOffline)
	if !bytes.Equal(offlinePix[1].Data, rendered48[model.StatePaused]) {
		t.Fatalf("StateOffline 48x48 icon did not render gray matching StatePaused")
	}
}

func TestMenuLayoutPropertiesAndEvents(t *testing.T) {
	var called struct {
		openUI      int
		syncNow     int
		togglePause int
		openFolder  int
		quit        int
	}

	menu := NewMenu(nil, MenuCallbacks{
		OnOpenUI:      func() { called.openUI++ },
		OnSyncNow:     func() { called.syncNow++ },
		OnTogglePause: func() { called.togglePause++ },
		OnOpenFolder:  func() { called.openFolder++ },
		OnQuit:        func() { called.quit++ },
	})

	rev, layout, dbusErr := menu.GetLayout(MenuIDRoot, -1, nil)
	if dbusErr != nil {
		t.Fatalf("GetLayout root failed: %v", dbusErr)
	}
	if rev != 1 {
		t.Fatalf("initial revision = %d, want 1", rev)
	}
	if layout.ID != MenuIDRoot {
		t.Fatalf("root ID = %d, want 0", layout.ID)
	}
	if got := layout.Props["children-display"].Value(); got != "submenu" {
		t.Fatalf("root children-display = %v, want submenu", got)
	}
	if len(layout.Children) != 6 {
		t.Fatalf("child count = %d, want 6", len(layout.Children))
	}

	wantLabels := map[int32]string{
		MenuIDOpenUI:     "Abrir driveway (Painel)",
		MenuIDSyncNow:    "Sincronizar Agora",
		MenuIDToggle:     "Pausar Sincronização",
		MenuIDOpenFolder: "Abrir Pasta Local",
		MenuIDQuit:       "Sair do driveway",
	}

	for i, childVar := range layout.Children {
		child, ok := childVar.Value().(MenuLayout)
		if !ok {
			t.Fatalf("child[%d] is %T, want MenuLayout", i, childVar.Value())
		}
		wantID := int32(i + 1)
		if child.ID != wantID {
			t.Fatalf("child[%d].ID = %d, want %d", i, child.ID, wantID)
		}
		if wantID == MenuIDSeparator {
			if typ := child.Props["type"].Value(); typ != "separator" {
				t.Fatalf("separator type = %v, want separator", typ)
			}
			continue
		}
		if label := child.Props["label"].Value(); label != wantLabels[wantID] {
			t.Fatalf("item %d label = %q, want %q", wantID, label, wantLabels[wantID])
		}
	}

	// recursionDepth == 0 omits children.
	_, shallow, dbusErr := menu.GetLayout(MenuIDRoot, 0, []string{"children-display"})
	if dbusErr != nil {
		t.Fatalf("shallow GetLayout failed: %v", dbusErr)
	}
	if len(shallow.Children) != 0 {
		t.Fatalf("shallow children = %d, want 0", len(shallow.Children))
	}

	// GetGroupProperties with filtering.
	group, dbusErr := menu.GetGroupProperties([]int32{MenuIDToggle, MenuIDSeparator}, []string{"label", "type"})
	if dbusErr != nil {
		t.Fatalf("GetGroupProperties failed: %v", dbusErr)
	}
	if len(group) != 2 {
		t.Fatalf("group len = %d, want 2", len(group))
	}
	if group[0].Props["label"].Value() != "Pausar Sincronização" {
		t.Fatalf("toggle label = %v, want Pausar Sincronização", group[0].Props["label"].Value())
	}
	if _, hasEnabled := group[0].Props["enabled"]; hasEnabled {
		t.Fatalf("unexpected unfiltered property 'enabled' in GetGroupProperties")
	}
	if group[1].Props["type"].Value() != "separator" {
		t.Fatalf("separator type = %v, want separator", group[1].Props["type"].Value())
	}

	// GetGroupProperties with empty ids returns all items (root + 6 children).
	allGroup, dbusErr := menu.GetGroupProperties(nil, nil)
	if dbusErr != nil || len(allGroup) != 7 {
		t.Fatalf("GetGroupProperties(nil) = (%d, %v), want (7, nil)", len(allGroup), dbusErr)
	}

	// GetProperty valid & invalid.
	val, dbusErr := menu.GetProperty(MenuIDOpenUI, "label")
	if dbusErr != nil || val.Value() != "Abrir driveway (Painel)" {
		t.Fatalf("GetProperty(1, label) = (%v, %v)", val, dbusErr)
	}
	if _, err := menu.GetProperty(999, "label"); err == nil {
		t.Fatalf("expected error for unknown item ID")
	}
	if _, err := menu.GetProperty(MenuIDOpenUI, "nonexistent"); err == nil {
		t.Fatalf("expected error for unknown property name")
	}

	// AboutToShow returns false without error.
	if needUpdate, err := menu.AboutToShow(MenuIDRoot); err != nil || needUpdate {
		t.Fatalf("AboutToShow = (%v, %v), want (false, nil)", needUpdate, err)
	}

	// Dynamic pause/resume switching + revision increments only on flip.
	if changed := menu.SetState(model.StateIdle); changed {
		t.Fatalf("SetState(idle) when already unpaused should not report change")
	}
	if menu.Revision() != 1 {
		t.Fatalf("revision = %d, want 1", menu.Revision())
	}

	if changed := menu.SetState(model.StatePaused); !changed {
		t.Fatalf("SetState(paused) should report change")
	}
	if menu.Revision() != 2 || !menu.IsPaused() {
		t.Fatalf("after pause: rev=%d paused=%v, want rev=2 paused=true", menu.Revision(), menu.IsPaused())
	}
	lbl, dbusErr := menu.GetProperty(MenuIDToggle, "label")
	if dbusErr != nil || lbl.Value() != "Retomar Sincronização" {
		t.Fatalf("paused toggle label = (%v, %v), want Retomar Sincronização", lbl, dbusErr)
	}

	// Repeated paused state does not bump revision.
	if changed := menu.SetState(model.StatePaused); changed || menu.Revision() != 2 {
		t.Fatalf("repeated SetState(paused) changed=%v rev=%d, want false, 2", changed, menu.Revision())
	}

	// Resuming flips back and bumps revision.
	if changed := menu.SetState(model.StateSyncing); !changed || menu.Revision() != 3 || menu.IsPaused() {
		t.Fatalf("after resume: changed=%v rev=%d paused=%v", changed, menu.Revision(), menu.IsPaused())
	}
	lbl, dbusErr = menu.GetProperty(MenuIDToggle, "label")
	if dbusErr != nil || lbl.Value() != "Pausar Sincronização" {
		t.Fatalf("resumed toggle label = (%v, %v), want Pausar Sincronização", lbl, dbusErr)
	}

	// Dispatch all menu callbacks on "clicked" and ignore non-clicked events.
	_ = menu.Event(MenuIDOpenUI, "hovered", dbus.MakeVariant(""), 0)
	if called.openUI != 0 {
		t.Fatalf("hovered event should not trigger callback")
	}

	_ = menu.Event(MenuIDOpenUI, "clicked", dbus.MakeVariant(""), 1)
	_ = menu.Event(MenuIDSyncNow, "clicked", dbus.MakeVariant(""), 2)
	_ = menu.Event(MenuIDToggle, "clicked", dbus.MakeVariant(""), 3)
	_ = menu.Event(MenuIDOpenFolder, "clicked", dbus.MakeVariant(""), 4)
	_ = menu.Event(MenuIDSeparator, "clicked", dbus.MakeVariant(""), 5)
	_ = menu.Event(MenuIDQuit, "clicked", dbus.MakeVariant(""), 6)

	if called.openUI != 1 || called.syncNow != 1 || called.togglePause != 1 || called.openFolder != 1 || called.quit != 1 {
		t.Fatalf("unexpected callback counts: %+v", called)
	}

	// Verify dbusmenu introspection builds cleanly offline.
	xmlStr, err := introspect.NewIntrospectable(menu.introspectNode(menu.propSpec())).Introspect()
	if err != nil {
		t.Fatalf("menu Introspect failed: %v", err)
	}
	for _, token := range []string{MenuInterface, "GetLayout", "GetGroupProperties", "Event", "LayoutUpdated"} {
		if !strings.Contains(xmlStr, token) {
			t.Fatalf("menu introspection XML missing %q", token)
		}
	}
}

func TestFormatToolTipAllStates(t *testing.T) {
	cases := []struct {
		name     string
		snap     model.StatusSnapshot
		wantDesc string
	}{
		{
			name:     "idle plain",
			snap:     model.StatusSnapshot{State: model.StateIdle},
			wantDesc: "Sincronizado",
		},
		{
			name:     "idle with email",
			snap:     model.StatusSnapshot{State: model.StateIdle, AccountEmail: "ana@example.com"},
			wantDesc: "Sincronizado (ana@example.com)",
		},
		{
			name: "idle with multiple accounts",
			snap: model.StatusSnapshot{
				State: model.StateIdle,
				Accounts: []model.AccountStatus{
					{ID: "ana-example-com", Email: "ana@example.com", State: model.StateIdle},
					{ID: "bob-example-com", Email: "bob@example.com", State: model.StateIdle},
				},
			},
			wantDesc: "Sincronizado (2 contas)",
		},
		{
			name: "syncing file and progress",
			snap: model.StatusSnapshot{
				State:         model.StateSyncing,
				CurrentFile:   "arquivo.ods",
				ProgressDone:  3,
				ProgressTotal: 10,
			},
			wantDesc: "Sincronizando: arquivo.ods (3/10)",
		},
		{
			name: "syncing file only",
			snap: model.StatusSnapshot{
				State:       model.StateSyncing,
				CurrentFile: "relatorio.odt",
			},
			wantDesc: "Sincronizando: relatorio.odt",
		},
		{
			name: "syncing progress only",
			snap: model.StatusSnapshot{
				State:         model.StateSyncing,
				ProgressDone:  2,
				ProgressTotal: 5,
			},
			wantDesc: "Sincronizando (2/5)",
		},
		{
			name:     "syncing bare",
			snap:     model.StatusSnapshot{State: model.StateSyncing},
			wantDesc: "Sincronizando...",
		},
		{
			name:     "paused",
			snap:     model.StatusSnapshot{State: model.StatePaused},
			wantDesc: "Pausado",
		},
		{
			name:     "offline",
			snap:     model.StatusSnapshot{State: model.StateOffline},
			wantDesc: "Sem conexão (offline)",
		},
		{
			name:     "error with detail",
			snap:     model.StatusSnapshot{State: model.StateError, LastError: "sem internet"},
			wantDesc: "Erro: sem internet",
		},
		{
			name:     "error without detail",
			snap:     model.StatusSnapshot{State: model.StateError},
			wantDesc: "Erro na sincronização",
		},
		{
			name:     "unauthenticated",
			snap:     model.StatusSnapshot{State: model.StateUnauth},
			wantDesc: "Não conectado",
		},
		{
			name:     "unknown disconnected",
			snap:     model.StatusSnapshot{State: model.SyncState("unknown")},
			wantDesc: "Desconectado",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tip := FormatToolTip(tc.snap)
			if tip.Title != "driveway" {
				t.Fatalf("ToolTip.Title = %q, want %q", tip.Title, "driveway")
			}
			if tip.Description != tc.wantDesc {
				t.Fatalf("ToolTip.Description = %q, want %q", tip.Description, tc.wantDesc)
			}
		})
	}
}

func TestStatusNotifierItemOffline(t *testing.T) {
	var openUI, syncNow int

	sni := NewStatusNotifierItem(nil, model.StatusSnapshot{State: model.StateIdle}, SNICallbacks{
		OnOpenUI:  func() { openUI++ },
		OnSyncNow: func() { syncNow++ },
	})

	spec := sni.propSpec(sni.IconPixmaps(), sni.ToolTip())[SNIInterface]

	if got := spec["Category"].Value; got != "ApplicationStatus" {
		t.Fatalf("Category = %v, want ApplicationStatus", got)
	}
	if got := spec["Id"].Value; got != "driveway" {
		t.Fatalf("Id = %v, want driveway", got)
	}
	if got := spec["Title"].Value; got != "driveway" {
		t.Fatalf("Title = %v, want driveway", got)
	}
	if got := spec["Status"].Value; got != "Active" {
		t.Fatalf("Status = %v, want Active", got)
	}
	if got := spec["WindowId"].Value; got != int32(0) {
		t.Fatalf("WindowId = %v (%T), want int32(0)", got, got)
	}
	if got := spec["IconName"].Value; got != "" {
		t.Fatalf("IconName = %v, want empty string", got)
	}
	if got := spec["ItemIsMenu"].Value; got != false {
		t.Fatalf("ItemIsMenu = %v, want false", got)
	}
	if got := spec["Menu"].Value; got != MenuPath {
		t.Fatalf("Menu = %v, want %v", got, MenuPath)
	}

	// Updating status refreshes State, IconPixmaps, and ToolTip cleanly.
	sni.UpdateStatus(model.StatusSnapshot{
		State:         model.StateSyncing,
		CurrentFile:   "planilha.ods",
		ProgressDone:  4,
		ProgressTotal: 12,
	})

	if sni.State() != model.StateSyncing {
		t.Fatalf("State() = %q, want %q", sni.State(), model.StateSyncing)
	}
	tip := sni.ToolTip()
	if tip.Description != "Sincronizando: planilha.ods (4/12)" {
		t.Fatalf("updated ToolTip.Description = %q", tip.Description)
	}

	pix := sni.IconPixmaps()
	if len(pix) != 2 {
		t.Fatalf("IconPixmaps len = %d, want 2", len(pix))
	}
	wantSyncing := StateIconPixmaps(model.StateSyncing)
	if !bytes.Equal(pix[0].Data, wantSyncing[0].Data) {
		t.Fatalf("updated IconPixmap does not match StateSyncing pixels")
	}

	// Verify dbus.Store round-trip compatibility used internally by prop.Properties.SetMust.
	var dstPix []IconPixmap
	if err := dbus.Store([]interface{}{pix}, &dstPix); err != nil {
		t.Fatalf("dbus.Store([]IconPixmap) failed: %v", err)
	}
	var dstTip ToolTip
	if err := dbus.Store([]interface{}{tip}, &dstTip); err != nil {
		t.Fatalf("dbus.Store(ToolTip) failed: %v", err)
	}
	if dstTip.Description != tip.Description || len(dstPix) != 2 {
		t.Fatalf("dbus.Store round-trip mismatch: tip=%+v pixLen=%d", dstTip, len(dstPix))
	}

	// Methods dispatch callbacks without error.
	if err := sni.Activate(10, 20); err != nil {
		t.Fatalf("Activate returned error: %v", err)
	}
	if err := sni.SecondaryActivate(10, 20); err != nil {
		t.Fatalf("SecondaryActivate returned error: %v", err)
	}
	if err := sni.ContextMenu(10, 20); err != nil {
		t.Fatalf("ContextMenu returned error: %v", err)
	}
	if err := sni.Scroll(1, "vertical"); err != nil {
		t.Fatalf("Scroll returned error: %v", err)
	}
	if openUI != 1 || syncNow != 1 {
		t.Fatalf("callbacks openUI=%d syncNow=%d, want 1, 1", openUI, syncNow)
	}

	// Verify SNI introspection XML builds cleanly offline.
	xmlStr, err := introspect.NewIntrospectable(sni.introspectNode(sni.propSpec(pix, tip))).Introspect()
	if err != nil {
		t.Fatalf("SNI Introspect failed: %v", err)
	}
	for _, token := range []string{SNIInterface, "Activate", "SecondaryActivate", "NewIcon", "NewToolTip", "IconPixmap", "ToolTip"} {
		if !strings.Contains(xmlStr, token) {
			t.Fatalf("SNI introspection XML missing %q", token)
		}
	}
}

func TestNotificationDeduplication(t *testing.T) {
	if err := SendNotification(nil, "sum", "body"); err == nil {
		t.Fatalf("expected error from SendNotification with nil conn")
	}

	tracker := NewNotificationTracker()

	// Seed with historical events (including an old error and conflict).
	tracker.Seed([]model.ActivityEntry{
		{ID: 12, Action: "error", Path: "old.txt", Detail: "old error"},
		{ID: 10, Action: "conflict", Path: "older.txt", Detail: "old conflict"},
	})
	if !tracker.Seeded() || tracker.LastSeenID() != 12 {
		t.Fatalf("Seeded=%v LastSeenID=%d, want true, 12", tracker.Seeded(), tracker.LastSeenID())
	}

	// Replaying seeded or older IDs must be ignored.
	if _, ok := tracker.Check(model.ActivityEntry{ID: 12, Action: "error", Path: "old.txt"}); ok {
		t.Fatalf("duplicate ID 12 should be suppressed")
	}
	if _, ok := tracker.Check(model.ActivityEntry{ID: 11, Action: "conflict", Path: "old2.txt"}); ok {
		t.Fatalf("older ID 11 should be suppressed")
	}

	// Non-notifiable action advances lastSeenID without notifying.
	if _, ok := tracker.Check(model.ActivityEntry{ID: 13, Action: "upload", Path: "doc.odt"}); ok {
		t.Fatalf("upload action should not notify")
	}
	if tracker.LastSeenID() != 13 {
		t.Fatalf("LastSeenID = %d, want 13", tracker.LastSeenID())
	}

	// New conflict notifies once, then deduplicates.
	n, ok := tracker.Check(model.ActivityEntry{ID: 14, Action: "conflict", Path: "docs/a.odt", Detail: "conflito local e remoto"})
	if !ok {
		t.Fatalf("expected notification for conflict ID 14")
	}
	if !strings.Contains(n.Summary, "Conflito") || !strings.Contains(n.Body, "docs/a.odt") {
		t.Fatalf("unexpected conflict notification: %+v", n)
	}
	if _, ok := tracker.Check(model.ActivityEntry{ID: 14, Action: "conflict", Path: "docs/a.odt"}); ok {
		t.Fatalf("duplicate conflict ID 14 should be suppressed")
	}

	// CheckBatch handles newest-first ordering without dropping ID 15 when ID 17 is also present.
	batch := tracker.CheckBatch([]model.ActivityEntry{
		{ID: 17, Action: "upload", Path: "ok.pdf"},
		{ID: 16, Action: "error", Path: "broken.xlsx", Detail: "falha 500"},
		{ID: 15, Action: "conflict", Path: "notes.md", Detail: "cópia de conflito criada"},
		{ID: 14, Action: "conflict", Path: "docs/a.odt", Detail: "already seen"},
	})
	if len(batch) != 2 {
		t.Fatalf("batch len = %d, want 2: %+v", len(batch), batch)
	}
	if batch[0].ActivityID != 15 || batch[0].Action != "conflict" {
		t.Fatalf("batch[0] = %+v, want ID 15 conflict", batch[0])
	}
	if batch[1].ActivityID != 16 || batch[1].Action != "error" {
		t.Fatalf("batch[1] = %+v, want ID 16 error", batch[1])
	}
	if tracker.LastSeenID() != 17 {
		t.Fatalf("LastSeenID = %d, want 17", tracker.LastSeenID())
	}

	// Running the same batch again produces zero notifications.
	if again := tracker.CheckBatch([]model.ActivityEntry{
		{ID: 17, Action: "upload", Path: "ok.pdf"},
		{ID: 16, Action: "error", Path: "broken.xlsx", Detail: "falha 500"},
		{ID: 15, Action: "conflict", Path: "notes.md", Detail: "cópia de conflito criada"},
	}); len(again) != 0 {
		t.Fatalf("repeated batch produced %d notifications, want 0", len(again))
	}
}

func TestRunnerOfflineEventFlow(t *testing.T) {
	var sent []Notification

	r := New(Options{SocketPath: "/nonexistent.sock"})
	r.sni = NewStatusNotifierItem(nil, model.StatusSnapshot{State: model.StateUnauth}, SNICallbacks{})
	r.menu = NewMenu(nil, MenuCallbacks{})
	r.notifyFn = func(summary, body string) error {
		sent = append(sent, Notification{Summary: summary, Body: body})
		return nil
	}

	ctx := context.Background()

	// Initial status seeds historical activity IDs without sending notifications.
	r.handleStatusEvent(ctx, model.StatusSnapshot{
		State:        model.StateIdle,
		AccountEmail: "user@example.com",
		WebUIURL:     "http://127.0.0.1:43210",
		LocalRoot:    "/home/user/GoogleDrive",
		RecentActivity: []model.ActivityEntry{
			{ID: 5, Action: "error", Path: "historical.txt", Detail: "old"},
		},
	})
	if len(sent) != 0 {
		t.Fatalf("initial seeded status should not send notifications, got %d", len(sent))
	}
	if r.menu.IsPaused() {
		t.Fatalf("menu should not be paused on StateIdle")
	}

	// Subsequent activity event triggers desktop notification once.
	ev := model.ActivityEntry{ID: 6, Action: "conflict", Path: "planilha.ods", Detail: "editado nos dois lados"}
	r.handleActivityEvent(ctx, ev)
	r.handleActivityEvent(ctx, ev)
	if len(sent) != 1 {
		t.Fatalf("expected exactly 1 notification after duplicate activity event, got %d", len(sent))
	}

	// Status update transitioning to paused updates both SNI and Menu.
	r.handleStatusEvent(ctx, model.StatusSnapshot{
		State: model.StatePaused,
		RecentActivity: []model.ActivityEntry{
			ev, // already seen via activity stream
		},
	})
	if len(sent) != 1 {
		t.Fatalf("status replay of activity ID 6 should not duplicate notification, got %d", len(sent))
	}
	if !r.menu.IsPaused() {
		t.Fatalf("menu should reflect paused state")
	}
	tip := r.sni.ToolTip()
	if tip.Description != "Pausado" {
		t.Fatalf("SNI tooltip = %q, want Pausado", tip.Description)
	}
}

func TestDrivewayBrandingAndPalette(t *testing.T) {
	if notificationAppName != "driveway" {
		t.Fatalf("notificationAppName = %q, want %q", notificationAppName, "driveway")
	}
	if notificationAppIcon != "driveway" {
		t.Fatalf("notificationAppIcon = %q, want %q", notificationAppIcon, "driveway")
	}

	conflict := FormatActivityNotification(model.ActivityEntry{Action: "conflict", Path: "a.txt"})
	if conflict.Summary != "driveway — Conflito detectado" {
		t.Fatalf("conflict summary = %q", conflict.Summary)
	}
	errNote := FormatActivityNotification(model.ActivityEntry{Action: "error", Path: "b.txt"})
	if errNote.Summary != "driveway — Erro de sincronização" {
		t.Fatalf("error summary = %q", errNote.Summary)
	}

	if ColorBrandBlue.R != 0x1D || ColorBrandBlue.G != 0x99 || ColorBrandBlue.B != 0xF3 {
		t.Fatalf("ColorBrandBlue = %+v, want #1D99F3", ColorBrandBlue)
	}
	if ColorBrandCyan.R != 0x00 || ColorBrandCyan.G != 0xAD || ColorBrandCyan.B != 0xD8 {
		t.Fatalf("ColorBrandCyan = %+v, want #00ADD8", ColorBrandCyan)
	}
	if ColorStateIdle.R != 0x27 || ColorStateIdle.G != 0xAE || ColorStateIdle.B != 0x60 {
		t.Fatalf("ColorStateIdle = %+v, want #27AE60", ColorStateIdle)
	}
	if ColorStatePaused.R != 0x7F || ColorStatePaused.G != 0x8C || ColorStatePaused.B != 0x8D {
		t.Fatalf("ColorStatePaused = %+v, want #7F8C8D", ColorStatePaused)
	}
	if WarningBadgeColor() != ColorStateWarning || ColorStateWarning.R != 0xF3 || ColorStateWarning.G != 0x9C || ColorStateWarning.B != 0x12 {
		t.Fatalf("ColorStateWarning = %+v, want #F39C12", ColorStateWarning)
	}
	if ColorStateError.R != 0xE7 || ColorStateError.G != 0x4C || ColorStateError.B != 0x3C {
		t.Fatalf("ColorStateError = %+v, want #E74C3C", ColorStateError)
	}
}

func TestTrayUpdateAvailableMenuAndNotification(t *testing.T) {
	var restarted bool
	menu := NewMenu(nil, MenuCallbacks{
		OnRestart: func() { restarted = true },
	})

	// Before update is available, MenuIDRestart must not appear in layout.
	_, layout, dbusErr := menu.GetLayout(MenuIDRoot, -1, nil)
	if dbusErr != nil {
		t.Fatalf("GetLayout error: %v", dbusErr)
	}
	for _, childVar := range layout.Children {
		child := childVar.Value().(MenuLayout)
		if child.ID == MenuIDRestart {
			t.Fatalf("MenuIDRestart should not be present before update is available")
		}
	}

	var notes []string
	r := New(Options{})
	r.menu = menu
	r.sni = NewStatusNotifierItem(nil, disconnectedStatus("init"), SNICallbacks{})
	r.notifyFn = func(summary, body string) error {
		notes = append(notes, summary+": "+body)
		return nil
	}

	// First status with UpdateAvailable=true should add menu item and send one notification.
	r.handleStatusEvent(context.Background(), model.StatusSnapshot{
		State:           model.StateIdle,
		UpdateAvailable: true,
	})
	// Second status with UpdateAvailable=true should not duplicate the notification.
	r.handleStatusEvent(context.Background(), model.StatusSnapshot{
		State:           model.StateIdle,
		UpdateAvailable: true,
	})

	if !menu.UpdateAvailable() {
		t.Fatalf("menu.UpdateAvailable() = false, want true")
	}
	if len(notes) != 1 {
		t.Fatalf("update notifications sent = %d, want 1 (%v)", len(notes), notes)
	}

	_, updatedLayout, dbusErr := menu.GetLayout(MenuIDRoot, -1, nil)
	if dbusErr != nil {
		t.Fatalf("GetLayout after update error: %v", dbusErr)
	}
	if len(updatedLayout.Children) == 0 || updatedLayout.Children[0].Value().(MenuLayout).ID != MenuIDRestart {
		t.Fatalf("expected MenuIDRestart as first menu item when update is available")
	}

	if evErr := menu.Event(MenuIDRestart, "clicked", dbus.MakeVariant(int32(0)), 0); evErr != nil {
		t.Fatalf("Event(MenuIDRestart) error: %v", evErr)
	}
	if !restarted {
		t.Fatalf("expected OnRestart callback to be invoked")
	}
}

func TestTrayHandleQuitClosesUIAndCancelsRunner(t *testing.T) {
	var uiClosed, canceled bool
	r := New(Options{
		CloseUI: func() bool {
			uiClosed = true
			return true
		},
	})
	r.runCancel = func() { canceled = true }

	r.handleQuit(context.Background())

	if !uiClosed {
		t.Fatalf("expected CloseUI to be called on quit")
	}
	if !canceled {
		t.Fatalf("expected runner context to be canceled on quit")
	}
}

func TestMarkupEscapingAndTruncation(t *testing.T) {
	longPath := strings.Repeat("a", 500) + ".txt"
	n := FormatActivityNotification(model.ActivityEntry{
		Action: "conflict",
		Path:   `<b>evil</b> & "quoted"`,
		Detail: `<script>alert(1)</script>`,
	})
	if strings.ContainsAny(n.Body, "<>") {
		t.Fatalf("expected HTML tags to be escaped in notification body, got %q", n.Body)
	}
	if !strings.Contains(n.Body, "&lt;b&gt;evil&lt;/b&gt;") || !strings.Contains(n.Body, "&lt;script&gt;") {
		t.Fatalf("expected escaped markup in body, got %q", n.Body)
	}

	nLong := FormatActivityNotification(model.ActivityEntry{
		Action: "error",
		Path:   longPath,
	})
	if utf8.RuneCountInString(nLong.Body) > maxNotificationBodyRunes {
		t.Fatalf("expected notification body <= %d runes, got %d", maxNotificationBodyRunes, utf8.RuneCountInString(nLong.Body))
	}

	tip := FormatToolTip(model.StatusSnapshot{
		State:       model.StateSyncing,
		CurrentFile: `<img src=x onerror=alert(1)>` + strings.Repeat("z", 500),
	})
	if strings.ContainsAny(tip.Description, "<>") {
		t.Fatalf("expected HTML tags to be escaped in tooltip, got %q", tip.Description)
	}
	if utf8.RuneCountInString(tip.Description) > 360 {
		t.Fatalf("expected truncated tooltip description, got rune len %d", utf8.RuneCountInString(tip.Description))
	}
}

func TestRedactURLQuery(t *testing.T) {
	got := redactURLQuery("http://127.0.0.1:43210/auth?token=supersecret#frag")
	if strings.Contains(got, "supersecret") || strings.Contains(got, "token") {
		t.Fatalf("expected query token to be redacted, got %q", got)
	}
	if got != "http://127.0.0.1:43210/auth" {
		t.Fatalf("redactURLQuery = %q, want http://127.0.0.1:43210/auth", got)
	}
}

func TestHandleOpenFolderValidationAndDefaultOpen(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	var opened []string
	r := New(Options{
		OpenFolder: func(p string) error {
			opened = append(opened, p)
			return nil
		},
	})

	// Relative, non-existent, and regular file paths must be ignored.
	for _, bad := range []string{"", "relative/path", filepath.Join(dir, "missing"), filePath} {
		r.mu.Lock()
		r.lastStatus = model.StatusSnapshot{LocalRoot: bad, WebUIURL: "http://127.0.0.1:1234"}
		r.mu.Unlock()
		r.handleOpenFolder(context.Background())
	}
	if len(opened) != 0 {
		t.Fatalf("expected no folders opened for invalid paths, got %v", opened)
	}

	// Valid absolute directory is opened.
	r.mu.Lock()
	r.lastStatus = model.StatusSnapshot{LocalRoot: dir, WebUIURL: "http://127.0.0.1:1234"}
	r.mu.Unlock()
	r.handleOpenFolder(context.Background())
	if len(opened) != 1 || opened[0] != dir {
		t.Fatalf("opened = %v, want [%s]", opened, dir)
	}

	// defaultOpen rejects leading '-', disallowed URI schemes, relative paths, and non-dirs.
	for _, bad := range []string{"", "-flag", "relative/dir", "file:///etc/passwd", "javascript:alert(1)", filePath} {
		if err := defaultOpen(bad); err == nil {
			t.Errorf("defaultOpen(%q) expected error, got nil", bad)
		}
	}
}

func TestMenuGetGroupPropertiesLimit(t *testing.T) {
	menu := NewMenu(nil, MenuCallbacks{})
	tooMany := make([]int32, maxGroupPropertyIDs+1)
	if _, err := menu.GetGroupProperties(tooMany, nil); err == nil {
		t.Fatal("expected error when GetGroupProperties receives excessive IDs")
	}
}

func TestTrayWarningIconTintingAndTooltip(t *testing.T) {
	pausedIcon := RenderVisualIcon(model.StatePaused, false, 48)
	warningIcon := RenderVisualIcon(model.StatePaused, true, 48)
	if bytes.Equal(pausedIcon.Data, warningIcon.Data) {
		t.Fatal("expected warning=true icon pixels to differ from normal StatePaused pixels")
	}

	sni := NewStatusNotifierItem(nil, model.StatusSnapshot{State: model.StatePaused}, SNICallbacks{})
	before := sni.IconPixmaps()[1].Data

	sni.UpdateStatus(model.StatusSnapshot{
		State:            model.StatePaused,
		DiskSpaceWarning: true,
		LastError:        "espaço em disco insuficiente: estimado 10.0 GiB, disponível 2.0 GiB",
	})
	after := sni.IconPixmaps()[1].Data
	if bytes.Equal(before, after) {
		t.Fatal("expected StatusNotifierItem to refresh IconPixmap when DiskSpaceWarning toggles true")
	}
	tip := sni.ToolTip()
	if !strings.Contains(tip.Description, "Alerta:") || !strings.Contains(tip.Description, "espaço em disco insuficiente") {
		t.Fatalf("unexpected warning tooltip description: %q", tip.Description)
	}
}

func TestMenuReconnectItem(t *testing.T) {
	var reconnected bool
	menu := NewMenu(nil, MenuCallbacks{
		OnReconnect: func() { reconnected = true },
	})

	if !menu.SetReconnectLabel("Reconectar user@ronoaldo.com") {
		t.Fatal("expected SetReconnectLabel to report change")
	}
	_, layout, dbusErr := menu.GetLayout(MenuIDRoot, 1, nil)
	if dbusErr != nil {
		t.Fatalf("GetLayout failed: %v", dbusErr)
	}
	found := false
	for _, v := range layout.Children {
		child, ok := v.Value().(MenuLayout)
		if ok && child.ID == MenuIDReconnect {
			found = true
			if got := child.Props["label"].Value().(string); got != "Reconectar user@ronoaldo.com" {
				t.Fatalf("reconnect label = %q, want %q", got, "Reconectar user@ronoaldo.com")
			}
		}
	}
	if !found {
		t.Fatal("expected MenuIDReconnect in menu layout")
	}

	if err := menu.Event(MenuIDReconnect, "clicked", dbus.MakeVariant(""), 0); err != nil {
		t.Fatalf("Event failed: %v", err)
	}
	if !reconnected {
		t.Fatal("expected OnReconnect callback to be invoked")
	}
}
