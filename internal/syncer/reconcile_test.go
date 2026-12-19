package syncer_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
	"github.com/ronoaldo/driveway/internal/syncer"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

const (
	testAccountEmail = "esposa@example.com"
	testMyDriveBase  = testAccountEmail + "/Drive"
	testSharedBase   = testAccountEmail + "/Shared"
)

func myDriveRel(rel string) string {
	if rel == "" {
		return testMyDriveBase
	}
	return testMyDriveBase + "/" + rel
}

func sharedRel(rel string) string {
	if rel == "" {
		return testSharedBase
	}
	return testSharedBase + "/" + rel
}

type testHarness struct {
	t         *testing.T
	srv       *fakedrive.Server
	client    drive.Client
	store     *store.Store
	localRoot string
	dataDir   string
	trashHome string
	now       time.Time
	engine    *syncer.Engine
}

func newHarness(t *testing.T, cfgMod func(*model.Config)) *testHarness {
	t.Helper()

	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	client := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	localRoot := t.TempDir()
	dataDir := t.TempDir()
	trashHome := t.TempDir()

	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 15,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      true,
	}
	if cfgMod != nil {
		cfgMod(&cfg)
	}

	h := &testHarness{
		t:         t,
		srv:       srv,
		client:    client,
		store:     st,
		localRoot: localRoot,
		dataDir:   dataDir,
		trashHome: trashHome,
		now:       time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC),
	}

	h.engine = syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		DataDir:       dataDir,
		TrashDataHome: trashHome,
		Debounce:      50 * time.Millisecond,
		Now:           func() time.Time { return h.now },
	})

	return h
}

func (h *testHarness) advanceTime(d time.Duration) {
	h.now = h.now.Add(d)
}

func (h *testHarness) syncOnce() {
	h.t.Helper()
	if err := h.engine.SyncOnce(context.Background()); err != nil {
		h.t.Fatalf("SyncOnce failed: %v", err)
	}
}

func (h *testHarness) writeLocal(rel string, data string) {
	h.t.Helper()
	h.writeLocalBytes(rel, []byte(data))
}

func (h *testHarness) writeLocalBytes(rel string, data []byte) {
	h.t.Helper()
	abs := filepath.Join(h.localRoot, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		h.t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		h.t.Fatalf("write %s: %v", abs, err)
	}
}

func (h *testHarness) readLocal(rel string) string {
	h.t.Helper()
	abs := filepath.Join(h.localRoot, filepath.FromSlash(rel))
	b, err := os.ReadFile(abs)
	if err != nil {
		h.t.Fatalf("read %s: %v", abs, err)
	}
	return string(b)
}

func (h *testHarness) assertNotExists(rel string) {
	h.t.Helper()
	abs := filepath.Join(h.localRoot, filepath.FromSlash(rel))
	if _, err := os.Lstat(abs); !os.IsNotExist(err) {
		h.t.Fatalf("expected %s not to exist, stat err=%v", rel, err)
	}
}

func (h *testHarness) findRemoteByName(name string, includeTrashed bool) *fakedrive.StoredFile {
	for _, f := range h.srv.ListAllStoredFiles() {
		if f.Name == name && (includeTrashed || !f.Trashed) {
			return f
		}
	}
	return nil
}

func (h *testHarness) findRemoteInFolder(name, parentID string) *fakedrive.StoredFile {
	for _, f := range h.srv.ListAllStoredFiles() {
		if f.Name == name && !f.Trashed {
			for _, p := range f.Parents {
				if p == parentID {
					return f
				}
			}
		}
	}
	return nil
}

func (h *testHarness) assertTrashContains(baseName string) {
	h.t.Helper()
	filesDir := filepath.Join(h.trashHome, "Trash", "files")
	infoDir := filepath.Join(h.trashHome, "Trash", "info")

	entries, err := os.ReadDir(filesDir)
	if err != nil {
		h.t.Fatalf("read trash files dir: %v", err)
	}
	foundFile := false
	for _, e := range entries {
		if e.Name() == baseName || strings.HasPrefix(e.Name(), strings.TrimSuffix(baseName, filepath.Ext(baseName))+".") {
			foundFile = true
			infoPath := filepath.Join(infoDir, e.Name()+".trashinfo")
			infoBytes, err := os.ReadFile(infoPath)
			if err != nil {
				h.t.Fatalf("expected matching trashinfo %s: %v", infoPath, err)
			}
			if !strings.Contains(string(infoBytes), "[Trash Info]") || !strings.Contains(string(infoBytes), "Path=") {
				h.t.Fatalf("invalid trashinfo content:\n%s", string(infoBytes))
			}
		}
	}
	if !foundFile {
		h.t.Fatalf("expected %q in Trash/files (%s), entries=%v", baseName, filesDir, entries)
	}
}

func TestSelectiveSyncShortcutsSharedAndDeselect(t *testing.T) {
	h := newHarness(t, func(c *model.Config) {
		c.SyncAllMyDrive = false
	})

	ctx := context.Background()

	docs := h.srv.AddFolder("Documentos", "root")
	h.srv.AddFile("nota.txt", docs.ID, "text/plain", []byte("conteudo nota"))

	unselected := h.srv.AddFolder("NaoSelecionada", "root")
	h.srv.AddFile("ignorado.txt", unselected.ID, "text/plain", []byte("nao baixar"))

	// Shared With Me folder
	shared := h.srv.AddSharedFolder("Familia")
	h.srv.AddFile("foto.txt", shared.ID, "text/plain", []byte("foto familia"))

	// Shortcut in My Drive pointing to another folder
	target := h.srv.AddFolder("ProjetosTarget", "")
	h.srv.AddFile("plano.txt", target.ID, "text/plain", []byte("plano secreto"))
	sc := h.srv.AddShortcut("AtalhoProjetos", "root", target.ID, drive.FolderMimeType)

	// Nested folder shortcut inside Documentos + cyclic shortcut back to Documentos!
	subTarget := h.srv.AddFolder("SubTarget", "")
	h.srv.AddFile("sub.txt", subTarget.ID, "text/plain", []byte("sub conteudo"))
	h.srv.AddShortcut("AtalhoSub", docs.ID, subTarget.ID, drive.FolderMimeType)
	h.srv.AddShortcut("CicloVolta", subTarget.ID, docs.ID, drive.FolderMimeType)

	// Verify ListRemoteFolders for My Drive root
	rootFolders, err := h.engine.ListRemoteFolders(ctx, "", false)
	if err != nil {
		t.Fatalf("ListRemoteFolders root: %v", err)
	}
	var foundShortcut bool
	for _, rf := range rootFolders {
		if rf.Name == "AtalhoProjetos" {
			foundShortcut = true
			if rf.ShortcutID != sc.ID || rf.DriveID != target.ID {
				t.Fatalf("unexpected shortcut RemoteFolderInfo: %+v", rf)
			}
		}
	}
	if !foundShortcut {
		t.Fatalf("expected AtalhoProjetos in root folders: %+v", rootFolders)
	}

	// Verify ListRemoteFolders for Shared With Me
	sharedFolders, err := h.engine.ListRemoteFolders(ctx, "", true)
	if err != nil {
		t.Fatalf("ListRemoteFolders shared: %v", err)
	}
	if len(sharedFolders) != 1 || sharedFolders[0].DriveID != shared.ID || !sharedFolders[0].IsShared {
		t.Fatalf("unexpected shared folders: %+v", sharedFolders)
	}

	// Select Documentos (recursive to include AtalhoSub), Familia (shared), and AtalhoProjetos (passing shortcut ID directly to test resolution)
	err = h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: docs.ID, Name: "Documentos", LocalSubdir: "Documentos", Recursive: true},
		{DriveID: shared.ID, Name: "Familia", IsShared: true, LocalSubdir: "Compartilhados/Familia"},
		{DriveID: sc.ID, Name: "AtalhoProjetos", LocalSubdir: "AtalhoProjetos"},
	}, false)
	if err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}

	h.syncOnce()

	// Verify selected folders + shortcuts + shared synced cleanly without cycle loop!
	if got := h.readLocal(myDriveRel("Documentos/nota.txt")); got != "conteudo nota" {
		t.Fatalf("Documentos/nota.txt = %q", got)
	}
	if got := h.readLocal(myDriveRel("Documentos/AtalhoSub/sub.txt")); got != "sub conteudo" {
		t.Fatalf("Documentos/AtalhoSub/sub.txt = %q", got)
	}
	if got := h.readLocal(sharedRel("Familia/foto.txt")); got != "foto familia" {
		t.Fatalf("Shared/Familia/foto.txt = %q", got)
	}
	if got := h.readLocal(myDriveRel("AtalhoProjetos/plano.txt")); got != "plano secreto" {
		t.Fatalf("AtalhoProjetos/plano.txt = %q", got)
	}
	h.assertNotExists(myDriveRel("NaoSelecionada/ignorado.txt"))
	h.assertNotExists(myDriveRel("NaoSelecionada"))

	// Deselect Documentos with trashUnselected=false -> keep local files, stop syncing!
	err = h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: shared.ID, Name: "Familia", IsShared: true, LocalSubdir: "Compartilhados/Familia"},
		{DriveID: sc.ID, Name: "AtalhoProjetos", LocalSubdir: "AtalhoProjetos"},
	}, false)
	if err != nil {
		t.Fatalf("deselect Documentos: %v", err)
	}

	// Local files remain untouched
	if got := h.readLocal(myDriveRel("Documentos/nota.txt")); got != "conteudo nota" {
		t.Fatalf("expected deselected local file to stay untouched, got %q", got)
	}
	// Baseline nodes for Documentos must be gone
	if node, _ := h.store.GetNodeByPath(ctx, myDriveRel("Documentos/nota.txt")); node != nil {
		t.Fatalf("expected baseline node for Documentos/nota.txt to be deleted")
	}

	// Remote addition inside deselected Documentos must NOT be downloaded
	h.srv.AddFile("nova_nota.txt", docs.ID, "text/plain", []byte("nao sincronizar"))
	h.syncOnce()
	h.assertNotExists(myDriveRel("Documentos/nova_nota.txt"))

	// Deselect Familia with trashUnselected=true -> move local folder to FreeDesktop Trash!
	err = h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: sc.ID, Name: "AtalhoProjetos", LocalSubdir: "AtalhoProjetos"},
	}, true)
	if err != nil {
		t.Fatalf("deselect Familia with trash: %v", err)
	}
	h.assertNotExists(sharedRel("Familia"))
	h.assertTrashContains("Familia")
}

func TestLocalCreateEditRenameAndIncrementalRemoteChanges(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()

	// Initial empty sync sets start_page_token
	h.syncOnce()
	tok1, ok, err := h.store.GetKV(ctx, "start_page_token")
	if err != nil || !ok || tok1 == "" {
		t.Fatalf("expected start_page_token saved, got (%q, %v, %v)", tok1, ok, err)
	}

	// Ignored files must not be uploaded
	h.writeLocal(myDriveRel(".~lock.planilha.ods#"), "lock")
	h.writeLocal(myDriveRel("draft.tmp"), "temp")
	h.writeLocal(".drivewayignore", "*.bak\n")
	h.writeLocal(myDriveRel("backup.bak"), "ignored by .drivewayignore")

	// Local create subfolder + file
	h.writeLocal(myDriveRel("Trabalho/relatorio.txt"), "versao 1")
	h.syncOnce()

	rem := h.findRemoteByName("relatorio.txt", false)
	if rem == nil {
		t.Fatalf("expected relatorio.txt uploaded to Drive")
	}
	if string(rem.Content) != "versao 1" {
		t.Fatalf("remote content = %q, want %q", string(rem.Content), "versao 1")
	}
	if h.findRemoteByName("draft.tmp", false) != nil {
		t.Fatalf("draft.tmp should have been ignored")
	}
	if h.findRemoteByName("backup.bak", false) != nil {
		t.Fatalf("backup.bak should have been ignored by .drivewayignore")
	}

	// Touch mtime without changing content -> must NOT trigger PATCH!
	h.advanceTime(5 * time.Second)
	future := h.now.Add(10 * time.Second)
	if err := os.Chtimes(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Trabalho/relatorio.txt"))), future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	h.syncOnce()
	if pc := h.srv.PatchCount(rem.ID); pc != 0 {
		t.Fatalf("expected 0 patches for mtime-only touch, got %d", pc)
	}

	// Local edit -> PATCH existing file ID
	h.writeLocal(myDriveRel("Trabalho/relatorio.txt"), "versao 2 editada")
	h.syncOnce()
	updated, ok := h.srv.GetStoredFile(rem.ID)
	if !ok || string(updated.Content) != "versao 2 editada" {
		t.Fatalf("expected updated content on same Drive ID %s, got %+v", rem.ID, updated)
	}
	if pc := h.srv.PatchCount(rem.ID); pc != 1 {
		t.Fatalf("expected 1 patch, got %d", pc)
	}

	// Local rename + move to another folder -> MoveOrRenameFile (same Drive ID!)
	h.writeLocal(myDriveRel("Arquivo/.keep"), "keep")
	h.syncOnce()
	oldAbs := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Trabalho/relatorio.txt")))
	newAbs := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Arquivo/relatorio_final.txt")))
	if err := os.Rename(oldAbs, newAbs); err != nil {
		t.Fatalf("rename local: %v", err)
	}
	h.syncOnce()

	moved, ok := h.srv.GetStoredFile(rem.ID)
	if !ok {
		t.Fatalf("renamed file %s missing", rem.ID)
	}
	if moved.Trashed {
		t.Fatalf("expected local rename to call MoveOrRenameFile, not TrashFile")
	}
	if moved.Name != "relatorio_final.txt" {
		t.Fatalf("expected remote name relatorio_final.txt, got %q", moved.Name)
	}
	arquivoFolder := h.findRemoteByName("Arquivo", false)
	if arquivoFolder == nil || len(moved.Parents) == 0 || moved.Parents[0] != arquivoFolder.ID {
		t.Fatalf("expected remote parent to be Arquivo (%v), got %v", arquivoFolder, moved.Parents)
	}

	// Remote edit + remote new file picked up via incremental changes.list
	h.srv.UpdateFileRemote(rem.ID, []byte("versao 3 remota"))
	h.srv.AddFile("remoto_novo.txt", arquivoFolder.ID, "text/plain", []byte("vindo da nuvem"))
	h.syncOnce()

	if got := h.readLocal(myDriveRel("Arquivo/relatorio_final.txt")); got != "versao 3 remota" {
		t.Fatalf("expected remote edit synced locally, got %q", got)
	}
	if got := h.readLocal(myDriveRel("Arquivo/remoto_novo.txt")); got != "vindo da nuvem" {
		t.Fatalf("expected new remote file synced locally, got %q", got)
	}

	tok2, _, _ := h.store.GetKV(ctx, "start_page_token")
	if tok2 == tok1 {
		t.Fatalf("expected start_page_token to advance, still %q", tok1)
	}
}

func TestGoogleWorkspaceModes(t *testing.T) {
	t.Run("bidirectional_sheet_and_non_bidirectional_drawing", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceBidirectional
			c.ExportFormat = model.FormatODF
		})

		sheet := h.srv.AddWorkspaceFile("Orcamento", "root", drive.SheetMime, map[string][]byte{
			"application/vnd.oasis.opendocument.spreadsheet": []byte("ODS-v1"),
		})
		drawing := h.srv.AddWorkspaceFile("Diagrama", "root", drive.DrawingMime, map[string][]byte{
			"image/svg+xml": []byte("<svg>v1</svg>"),
		})

		h.syncOnce()

		if got := h.readLocal(myDriveRel("Orcamento.ods")); got != "ODS-v1" {
			t.Fatalf("Orcamento.ods = %q", got)
		}
		if got := h.readLocal(myDriveRel("Diagrama.svg")); got != "<svg>v1</svg>" {
			t.Fatalf("Diagrama.svg = %q", got)
		}

		// Edit Sheet locally -> MUST patch the SAME Drive file ID!
		h.writeLocal(myDriveRel("Orcamento.ods"), "ODS-editado-localmente")
		// Edit Drawing locally -> Drawings are NOT bidirectional, so Drive MUST NOT be patched and local edit preserved!
		h.writeLocal(myDriveRel("Diagrama.svg"), "<svg>local-edit</svg>")
		h.syncOnce()

		if pc := h.srv.PatchCount(sheet.ID); pc != 1 {
			t.Fatalf("expected PATCH on bidirectional sheet %s, got patch count %d", sheet.ID, pc)
		}
		storedSheet, _ := h.srv.GetStoredFile(sheet.ID)
		if got := string(storedSheet.Exports["application/vnd.oasis.opendocument.spreadsheet"]); got != "ODS-editado-localmente" {
			t.Fatalf("sheet export content = %q", got)
		}

		if pc := h.srv.PatchCount(drawing.ID); pc != 0 {
			t.Fatalf("expected 0 PATCHes on non-bidirectional drawing, got %d", pc)
		}
		if got := h.readLocal(myDriveRel("Diagrama.svg")); got != "<svg>v1</svg>" {
			t.Fatalf("expected original Diagrama.svg restored, got %q", got)
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Diagrama (conflito *).svg"))))
		if len(matches) != 1 {
			t.Fatalf("expected conflict backup for drawing, got %v", matches)
		}
		data, _ := os.ReadFile(matches[0])
		if string(data) != "<svg>local-edit</svg>" {
			t.Fatalf("backup drawing content = %q", string(data))
		}
	})

	t.Run("download_only_never_overwrites_drive_and_preserves_local_edit", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceDownloadOnly
			c.ExportFormat = model.FormatODF
		})

		sheet := h.srv.AddWorkspaceFile("Financeiro", "root", drive.SheetMime, map[string][]byte{
			"application/vnd.oasis.opendocument.spreadsheet": []byte("ODS-original"),
		})

		h.syncOnce()
		if got := h.readLocal(myDriveRel("Financeiro.ods")); got != "ODS-original" {
			t.Fatalf("Financeiro.ods = %q", got)
		}

		// User edits Financeiro.ods locally in download_only mode
		h.writeLocal(myDriveRel("Financeiro.ods"), "ODS-modificado-usuario")
		h.syncOnce()

		// Drive MUST NOT be patched
		if pc := h.srv.PatchCount(sheet.ID); pc != 0 {
			t.Fatalf("expected 0 patches on Drive in download_only mode, got %d", pc)
		}
		// Original exported content is restored at canonical path
		if got := h.readLocal(myDriveRel("Financeiro.ods")); got != "ODS-original" {
			t.Fatalf("Financeiro.ods = %q, want ODS-original", got)
		}
		// User's edit is safely preserved as "(conflito ...)"
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Financeiro (conflito *).ods"))))
		if len(matches) != 1 {
			t.Fatalf("expected 1 conflict copy, got %v", matches)
		}
		saved, _ := os.ReadFile(matches[0])
		if string(saved) != "ODS-modificado-usuario" {
			t.Fatalf("saved local edit = %q", string(saved))
		}

		// Verify conflict activity recorded
		activities, _ := h.store.ListRecentActivity(context.Background(), 10)
		var sawConflict bool
		for _, a := range activities {
			if a.Action == "conflict" && a.Path == myDriveRel("Financeiro.ods") {
				sawConflict = true
			}
		}
		if !sawConflict {
			t.Fatalf("expected conflict activity for download_only local edit, got %+v", activities)
		}
	})

	t.Run("shortcut_mode_writes_desktop_file", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceShortcut
		})

		doc := h.srv.AddWorkspaceFile("Ata Reuniao", "root", drive.DocMime, nil)
		sheet := h.srv.AddWorkspaceFile("Orcamento", "root", drive.SheetMime, nil)
		h.syncOnce()

		rawDoc := h.readLocal(myDriveRel("Ata Reuniao.desktop"))
		gotURL := drive.ParseDesktopShortcutURL([]byte(rawDoc))
		if gotURL != doc.WebViewLink || gotURL == "" {
			t.Fatalf("desktop URL = %q, want %q (raw=%q)", gotURL, doc.WebViewLink, rawDoc)
		}
		if !strings.Contains(rawDoc, "Icon=driveway-doc\n") {
			t.Fatalf("expected Icon=driveway-doc in doc shortcut, got:\n%s", rawDoc)
		}

		rawSheet := h.readLocal(myDriveRel("Orcamento.desktop"))
		if gotSheetURL := drive.ParseDesktopShortcutURL([]byte(rawSheet)); gotSheetURL != sheet.WebViewLink {
			t.Fatalf("sheet desktop URL = %q, want %q", gotSheetURL, sheet.WebViewLink)
		}
		if !strings.Contains(rawSheet, "Icon=driveway-sheet\n") {
			t.Fatalf("expected Icon=driveway-sheet in sheet shortcut, got:\n%s", rawSheet)
		}
	})

	t.Run("non_exportable_workspace_uses_custom_mime_icon", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceBidirectional
			c.ExportFormat = model.FormatODF
		})

		form := h.srv.AddWorkspaceFile("Pesquisa Satisfacao", "root", "application/vnd.google-apps.form", nil)
		site := h.srv.AddWorkspaceFile("Portal Interno", "root", "application/vnd.google-apps.site", nil)
		h.syncOnce()

		rawForm := h.readLocal(myDriveRel("Pesquisa Satisfacao.desktop"))
		if gotURL := drive.ParseDesktopShortcutURL([]byte(rawForm)); gotURL != form.WebViewLink || gotURL == "" {
			t.Fatalf("form desktop URL = %q, want %q", gotURL, form.WebViewLink)
		}
		if !strings.Contains(rawForm, "Icon=driveway-form\n") {
			t.Fatalf("expected Icon=driveway-form in form shortcut, got:\n%s", rawForm)
		}

		rawSite := h.readLocal(myDriveRel("Portal Interno.desktop"))
		if gotURL := drive.ParseDesktopShortcutURL([]byte(rawSite)); gotURL != site.WebViewLink || gotURL == "" {
			t.Fatalf("site desktop URL = %q, want %q", gotURL, site.WebViewLink)
		}
		if !strings.Contains(rawSite, "Icon=driveway-link\n") {
			t.Fatalf("expected Icon=driveway-link in site shortcut, got:\n%s", rawSite)
		}
	})

	t.Run("legacy_desktop_shortcuts_auto_upgrade_to_xdg_icon_name", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceBidirectional
			c.ExportFormat = model.FormatODF
		})

		form := h.srv.AddWorkspaceFile("Pesquisa Legada", "root", "application/vnd.google-apps.form", nil)
		site := h.srv.AddWorkspaceFile("Site Legado", "root", "application/vnd.google-apps.site", nil)
		h.syncOnce()

		setLegacy := func(rel, driveID string, legacyBytes []byte) {
			t.Helper()
			h.writeLocal(rel, string(legacyBytes))
			st, err := os.Stat(filepath.Join(h.localRoot, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatalf("stat legacy desktop %s: %v", rel, err)
			}
			node, err := h.store.GetNodeByDriveID(context.Background(), driveID)
			if err != nil || node == nil {
				t.Fatalf("GetNodeByDriveID(%s) = %v, %v", driveID, node, err)
			}
			node.LocalMD5 = fmt.Sprintf("%x", md5.Sum(legacyBytes))
			node.LocalSize = st.Size()
			node.LocalMtimeUnix = st.ModTime().UnixNano()
			if err := h.store.UpsertNode(context.Background(), *node); err != nil {
				t.Fatalf("UpsertNode legacy baseline: %v", err)
			}
		}

		// Case 1: legacy Icon=text-html
		formRel := myDriveRel("Pesquisa Legada.desktop")
		setLegacy(formRel, form.ID, drive.FormatDesktopShortcut(form.Name, form.WebViewLink))

		// Case 2: legacy absolute path Icon=/home/user/.local/share/driveway/driveway-link.svg
		siteRel := myDriveRel("Site Legado.desktop")
		setLegacy(siteRel, site.ID, drive.FormatDesktopShortcutWithIcon(site.Name, site.WebViewLink, "/home/user/.local/share/driveway/driveway-link.svg"))

		// Next sync must automatically upgrade both to XDG theme icon names.
		h.syncOnce()

		upgradedForm := h.readLocal(formRel)
		if !strings.Contains(upgradedForm, "Icon=driveway-form\n") {
			t.Fatalf("expected Icon=driveway-form after auto-upgrade, got:\n%s", upgradedForm)
		}
		upgradedSite := h.readLocal(siteRel)
		if !strings.Contains(upgradedSite, "Icon=driveway-link\n") {
			t.Fatalf("expected Icon=driveway-link after auto-upgrade, got:\n%s", upgradedSite)
		}
	})

	t.Run("ignore_mode_skips_workspace_and_preserves_existing_on_switch", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceIgnore
		})

		h.srv.AddWorkspaceFile("IgnoradoDoc", "root", drive.DocMime, map[string][]byte{
			"application/vnd.oasis.opendocument.text": []byte("doc-data"),
		})
		h.syncOnce()

		h.assertNotExists(myDriveRel("IgnoradoDoc.odt"))
		h.assertNotExists(myDriveRel("IgnoradoDoc.desktop"))

		// Now switch to download_only -> file gets exported, then switch back to ignore -> local file must NOT be trashed!
		cfg := model.Config{
			LocalRoot:           h.localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
		}
		h.engine.UpdateConfig(cfg)
		h.syncOnce()
		if got := h.readLocal(myDriveRel("IgnoradoDoc.odt")); got != "doc-data" {
			t.Fatalf("IgnoradoDoc.odt = %q", got)
		}

		cfg.WorkspaceMode = model.WorkspaceIgnore
		h.engine.UpdateConfig(cfg)
		h.syncOnce()
		if got := h.readLocal(myDriveRel("IgnoradoDoc.odt")); got != "doc-data" {
			t.Fatalf("switching to WorkspaceIgnore must not delete local file, got %q", got)
		}
	})
}

func TestSimultaneousConflictPreservesBothVersions(t *testing.T) {
	h := newHarness(t, nil)

	f := h.srv.AddFile("contrato.txt", "root", "text/plain", []byte("versao inicial"))
	h.syncOnce()
	if got := h.readLocal(myDriveRel("contrato.txt")); got != "versao inicial" {
		t.Fatalf("initial contrato.txt = %q", got)
	}

	// Simultaneous local and remote edits!
	h.writeLocal(myDriveRel("contrato.txt"), "edicao local concorrente")
	h.srv.UpdateFileRemote(f.ID, []byte("edicao remota concorrente"))
	h.syncOnce()

	// Canonical local path gets remote version
	if got := h.readLocal(myDriveRel("contrato.txt")); got != "edicao remota concorrente" {
		t.Fatalf("contrato.txt = %q, want remote version", got)
	}

	// Local conflict copy exists with local edits
	matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("contrato (conflito *).txt"))))
	if len(matches) != 1 {
		t.Fatalf("expected 1 local conflict file, got %v", matches)
	}
	conflictName := filepath.Base(matches[0])
	conflictData, _ := os.ReadFile(matches[0])
	if string(conflictData) != "edicao local concorrente" {
		t.Fatalf("conflict file content = %q", string(conflictData))
	}

	// Remote also has BOTH the remote file AND the uploaded conflict copy!
	remoteOrig, _ := h.srv.GetStoredFile(f.ID)
	if string(remoteOrig.Content) != "edicao remota concorrente" {
		t.Fatalf("remote original content = %q", string(remoteOrig.Content))
	}
	remoteConflict := h.findRemoteByName(conflictName, false)
	if remoteConflict == nil {
		t.Fatalf("expected conflict copy %q uploaded to Drive", conflictName)
	}
	if string(remoteConflict.Content) != "edicao local concorrente" {
		t.Fatalf("remote conflict copy content = %q", string(remoteConflict.Content))
	}

	// Conflict activity emitted
	acts, _ := h.store.ListRecentActivity(context.Background(), 10)
	var sawConflict bool
	for _, a := range acts {
		if a.Action == "conflict" && a.Path == myDriveRel("contrato.txt") {
			sawConflict = true
		}
	}
	if !sawConflict {
		t.Fatalf("expected conflict activity, got %+v", acts)
	}
}

func TestDeletionsAndZeroDataLoss(t *testing.T) {
	h := newHarness(t, nil)

	fLocalDel := h.srv.AddFile("apagar_local.txt", "root", "text/plain", []byte("a"))
	fRemoteDel := h.srv.AddFile("apagar_remoto.txt", "root", "text/plain", []byte("b"))
	fLocalDelRemoteEdit := h.srv.AddFile("conflito_del_local.txt", "root", "text/plain", []byte("c1"))
	fRemoteDelLocalEdit := h.srv.AddFile("conflito_del_remoto.txt", "root", "text/plain", []byte("d1"))

	h.syncOnce()

	// 1. Delete locally (remote unchanged) -> trash in Drive
	if err := os.Remove(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("apagar_local.txt")))); err != nil {
		t.Fatalf("remove apagar_local.txt: %v", err)
	}

	// 2. Trash remotely (local unchanged) -> move local to FreeDesktop Trash
	h.srv.TrashFileRemote(fRemoteDel.ID)

	// 3. Delete locally + edit remotely -> restore remote locally!
	if err := os.Remove(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("conflito_del_local.txt")))); err != nil {
		t.Fatalf("remove conflito_del_local.txt: %v", err)
	}
	h.srv.UpdateFileRemote(fLocalDelRemoteEdit.ID, []byte("c2-remoto-salvo"))

	// 4. Trash remotely + edit locally -> re-upload local edit to Drive!
	h.srv.TrashFileRemote(fRemoteDelLocalEdit.ID)
	h.writeLocal(myDriveRel("conflito_del_remoto.txt"), "d2-local-salvo")

	h.syncOnce()

	// Verify 1: Drive file is trashed
	sf1, _ := h.srv.GetStoredFile(fLocalDel.ID)
	if !sf1.Trashed {
		t.Fatalf("expected apagar_local.txt to be trashed in Drive")
	}

	// Verify 2: Local file moved to FreeDesktop Trash
	h.assertNotExists(myDriveRel("apagar_remoto.txt"))
	h.assertTrashContains("apagar_remoto.txt")

	// Verify 3: Remote edit restored locally
	if got := h.readLocal(myDriveRel("conflito_del_local.txt")); got != "c2-remoto-salvo" {
		t.Fatalf("expected remote edit restored locally, got %q", got)
	}

	// Verify 4: Local edit re-uploaded as new file in Drive
	if got := h.readLocal(myDriveRel("conflito_del_remoto.txt")); got != "d2-local-salvo" {
		t.Fatalf("local file should remain intact, got %q", got)
	}
	reup := h.findRemoteByName("conflito_del_remoto.txt", false)
	if reup == nil || reup.ID == fRemoteDelLocalEdit.ID {
		t.Fatalf("expected re-uploaded non-trashed file in Drive, got %+v", reup)
	}
	if string(reup.Content) != "d2-local-salvo" {
		t.Fatalf("re-uploaded content = %q", string(reup.Content))
	}
}

func TestFolderDeletions(t *testing.T) {
	h := newHarness(t, nil)

	dirA := h.srv.AddFolder("PastaLocalDel", "root")
	h.srv.AddFile("a.txt", dirA.ID, "text/plain", []byte("aaa"))

	dirB := h.srv.AddFolder("PastaRemoteDel", "root")
	h.srv.AddFile("b.txt", dirB.ID, "text/plain", []byte("bbb"))

	dirC := h.srv.AddFolder("PastaRemoteDelLocalEdit", "root")
	h.srv.AddFile("c.txt", dirC.ID, "text/plain", []byte("ccc"))

	h.syncOnce()

	// Delete dirA locally -> trashed on Drive
	if err := os.RemoveAll(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("PastaLocalDel")))); err != nil {
		t.Fatalf("remove PastaLocalDel: %v", err)
	}
	// Trash dirB remotely -> moved to FreeDesktop Trash locally
	h.srv.TrashFileRemote(dirB.ID)
	// Trash dirC remotely BUT edit c.txt locally -> preserved & re-uploaded!
	h.srv.TrashFileRemote(dirC.ID)
	h.writeLocal(myDriveRel("PastaRemoteDelLocalEdit/c.txt"), "ccc-editado")

	h.syncOnce()

	remA, _ := h.srv.GetStoredFile(dirA.ID)
	if !remA.Trashed {
		t.Fatalf("expected PastaLocalDel to be trashed remotely")
	}

	h.assertNotExists(myDriveRel("PastaRemoteDel"))
	h.assertTrashContains("PastaRemoteDel")

	if got := h.readLocal(myDriveRel("PastaRemoteDelLocalEdit/c.txt")); got != "ccc-editado" {
		t.Fatalf("expected locally edited file inside remotely trashed folder to survive, got %q", got)
	}
	recreatedDir := h.findRemoteByName("PastaRemoteDelLocalEdit", false)
	if recreatedDir == nil || recreatedDir.ID == dirC.ID {
		t.Fatalf("expected PastaRemoteDelLocalEdit recreated on Drive, got %+v", recreatedDir)
	}
	recreatedFile := h.findRemoteInFolder("c.txt", recreatedDir.ID)
	if recreatedFile == nil || string(recreatedFile.Content) != "ccc-editado" {
		t.Fatalf("expected edited c.txt re-uploaded inside %s, got %+v", recreatedDir.ID, recreatedFile)
	}
}

func TestBothNewAndRemoteRenamesAndWorkspacePull(t *testing.T) {
	h := newHarness(t, func(c *model.Config) {
		c.WorkspaceMode = model.WorkspaceBidirectional
		c.ExportFormat = model.FormatODF
	})

	// Both new at same path: identical content -> adopted without conflict; different content -> conflict.
	h.srv.AddFile("igual.txt", "root", "text/plain", []byte("mesmo conteudo"))
	h.writeLocal(myDriveRel("igual.txt"), "mesmo conteudo")

	h.srv.AddFile("diferente.txt", "root", "text/plain", []byte("conteudo remoto"))
	h.writeLocal(myDriveRel("diferente.txt"), "conteudo local")

	// Folder & file that will be renamed remotely.
	dir := h.srv.AddFolder("AntigaPasta", "root")
	rf := h.srv.AddFile("antigo.txt", dir.ID, "text/plain", []byte("dados"))

	// Bidirectional workspace sheet for remote edit test.
	sheet := h.srv.AddWorkspaceFile("Metas", "root", drive.SheetMime, map[string][]byte{
		"application/vnd.oasis.opendocument.spreadsheet": []byte("ods-v1"),
	})

	h.syncOnce()

	// igual.txt adopted with zero conflict files
	if got := h.readLocal(myDriveRel("igual.txt")); got != "mesmo conteudo" {
		t.Fatalf("igual.txt = %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("igual (conflito *).txt")))); len(m) != 0 {
		t.Fatalf("expected no conflict copy for identical files, got %v", m)
	}

	// diferente.txt produced a conflict copy preserving both
	if got := h.readLocal(myDriveRel("diferente.txt")); got != "conteudo remoto" {
		t.Fatalf("diferente.txt = %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("diferente (conflito *).txt")))); len(m) != 1 {
		t.Fatalf("expected conflict copy for different files, got %v", m)
	}

	// Remote rename of folder and file via Drive API
	if _, err := h.client.MoveOrRenameFile(context.Background(), dir.ID, "NovaPasta", "", ""); err != nil {
		t.Fatalf("remote rename folder: %v", err)
	}
	if _, err := h.client.MoveOrRenameFile(context.Background(), rf.ID, "novo.txt", "", ""); err != nil {
		t.Fatalf("remote rename file: %v", err)
	}
	// Remote edit on Workspace sheet
	h.srv.UpdateWorkspaceRemote(sheet.ID, "application/vnd.oasis.opendocument.spreadsheet", []byte("ods-v2-remoto"))

	h.syncOnce()

	h.assertNotExists(myDriveRel("AntigaPasta"))
	if got := h.readLocal(myDriveRel("NovaPasta/novo.txt")); got != "dados" {
		t.Fatalf("NovaPasta/novo.txt = %q", got)
	}
	if got := h.readLocal(myDriveRel("Metas.ods")); got != "ods-v2-remoto" {
		t.Fatalf("Metas.ods = %q", got)
	}
}

type countingDriveClient struct {
	drive.Client
	mu                sync.Mutex
	downloads         int
	exports           int
	trashes           int
	moves             int
	creates           int
	uploads           int
	updates           int
	listChangesHookFn func([]drive.Change) []drive.Change
}

func (c *countingDriveClient) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.downloads = 0
	c.exports = 0
	c.trashes = 0
	c.moves = 0
	c.creates = 0
	c.uploads = 0
	c.updates = 0
}

func (c *countingDriveClient) DownloadFile(ctx context.Context, fileID string, w io.Writer) error {
	c.mu.Lock()
	c.downloads++
	c.mu.Unlock()
	return c.Client.DownloadFile(ctx, fileID, w)
}

func (c *countingDriveClient) ExportFile(ctx context.Context, fileID, exportMime string, w io.Writer) error {
	c.mu.Lock()
	c.exports++
	c.mu.Unlock()
	return c.Client.ExportFile(ctx, fileID, exportMime, w)
}

func (c *countingDriveClient) TrashFile(ctx context.Context, fileID string) error {
	c.mu.Lock()
	c.trashes++
	c.mu.Unlock()
	return c.Client.TrashFile(ctx, fileID)
}

func (c *countingDriveClient) MoveOrRenameFile(ctx context.Context, fileID, newName, addParent, removeParent string) (*drive.RemoteFile, error) {
	c.mu.Lock()
	c.moves++
	c.mu.Unlock()
	return c.Client.MoveOrRenameFile(ctx, fileID, newName, addParent, removeParent)
}

func (c *countingDriveClient) CreateFolder(ctx context.Context, name, parentID string) (*drive.RemoteFile, error) {
	c.mu.Lock()
	c.creates++
	c.mu.Unlock()
	return c.Client.CreateFolder(ctx, name, parentID)
}

func (c *countingDriveClient) UploadNewFile(ctx context.Context, name, parentID, contentMime, targetDriveMime string, r io.Reader, size int64) (*drive.RemoteFile, error) {
	c.mu.Lock()
	c.uploads++
	c.mu.Unlock()
	return c.Client.UploadNewFile(ctx, name, parentID, contentMime, targetDriveMime, r, size)
}

func (c *countingDriveClient) UpdateFileContent(ctx context.Context, fileID, contentMime string, r io.Reader, size int64) (*drive.RemoteFile, error) {
	c.mu.Lock()
	c.updates++
	c.mu.Unlock()
	return c.Client.UpdateFileContent(ctx, fileID, contentMime, r, size)
}

func (c *countingDriveClient) ListChanges(ctx context.Context, pageToken string) ([]drive.Change, string, string, error) {
	changes, nextTok, startTok, err := c.Client.ListChanges(ctx, pageToken)
	c.mu.Lock()
	hook := c.listChangesHookFn
	c.mu.Unlock()
	if err == nil && hook != nil {
		changes = hook(changes)
	}
	return changes, nextTok, startTok, err
}

func newCountingHarness(t *testing.T, cfgMod func(*model.Config)) (*testHarness, *countingDriveClient) {
	t.Helper()
	h := newHarness(t, cfgMod)
	cc := &countingDriveClient{Client: h.client}
	h.client = cc
	cfg := model.Config{
		LocalRoot:           h.localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 15,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      true,
	}
	if cfgMod != nil {
		cfgMod(&cfg)
	}
	h.engine = syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         cc,
		Store:         h.store,
		DataDir:       h.dataDir,
		TrashDataHome: h.trashHome,
		Debounce:      50 * time.Millisecond,
		Now:           func() time.Time { return h.now },
	})
	return h, cc
}

func TestPostUploadVersionBumpDoesNotRedownload(t *testing.T) {
	h, cc := newCountingHarness(t, nil)
	ctx := context.Background()

	// Initial upload of new local file.
	h.writeLocal(myDriveRel("estavel.txt"), "conteudo estavel")
	h.syncOnce()

	rem := h.findRemoteByName("estavel.txt", false)
	if rem == nil {
		t.Fatalf("expected estavel.txt uploaded")
	}

	// Simulate Google Drive background indexing bumping Version & ModifiedTime with identical MD5.
	h.srv.UpdateFileRemote(rem.ID, []byte("conteudo estavel"))
	cc.reset()
	h.syncOnce()

	if cc.downloads != 0 {
		t.Fatalf("expected 0 downloads after same-MD5 version bump, got %d", cc.downloads)
	}
	node, err := h.store.GetNodeByDriveID(ctx, rem.ID)
	if err != nil || node == nil {
		t.Fatalf("GetNodeByDriveID: %v, %+v", err, node)
	}
	bumped, _ := h.srv.GetStoredFile(rem.ID)
	if node.RemoteVersion != bumped.Version {
		t.Fatalf("expected baseline RemoteVersion=%d, got %d", bumped.Version, node.RemoteVersion)
	}

	// Ensure no fake download activity was recorded.
	acts, _ := h.store.ListRecentActivity(ctx, 20)
	for _, a := range acts {
		if a.Action == "download" && a.Path == myDriveRel("estavel.txt") {
			t.Fatalf("unexpected download activity after version bump: %+v", a)
		}
	}

	// Also verify after UpdateFileContent (local edit -> upload -> Drive version bump).
	h.writeLocal(myDriveRel("estavel.txt"), "conteudo editado v2")
	h.syncOnce()
	h.srv.UpdateFileRemote(rem.ID, []byte("conteudo editado v2"))
	cc.reset()
	h.syncOnce()

	if cc.downloads != 0 {
		t.Fatalf("expected 0 downloads after UpdateFileContent + version bump, got %d", cc.downloads)
	}
	acts, _ = h.store.ListRecentActivity(ctx, 20)
	for _, a := range acts {
		if a.Action == "download" && a.Path == myDriveRel("estavel.txt") {
			t.Fatalf("unexpected download activity after update + version bump: %+v", a)
		}
	}
}

func TestLocalFolderRenameAndMoveProtectsDriveFiles(t *testing.T) {
	t.Run("single_zero_byte_and_multi_file_folders", func(t *testing.T) {
		h, cc := newCountingHarness(t, nil)
		ctx := context.Background()

		h.writeLocal(myDriveRel("PastaUnica/unico.txt"), "conteudo unico")
		h.writeLocal(myDriveRel("PastaZero/vazio.txt"), "")
		h.writeLocal(myDriveRel("PastaMulti/a.txt"), "aaa")
		h.writeLocal(myDriveRel("PastaMulti/b.txt"), "bbb")
		h.writeLocal(myDriveRel("PastaMulti/c.txt"), "ccc")
		h.writeLocal(myDriveRel("PastaMulti/d.txt"), "ddd")
		h.writeLocal(myDriveRel("PastaMulti/e.txt"), "eee")
		h.syncOnce()

		dirUnica := h.findRemoteByName("PastaUnica", false)
		dirZero := h.findRemoteByName("PastaZero", false)
		dirMulti := h.findRemoteByName("PastaMulti", false)
		fileA := h.findRemoteByName("a.txt", false)
		if dirUnica == nil || dirZero == nil || dirMulti == nil || fileA == nil {
			t.Fatalf("missing initial remote items")
		}

		// Rename single-file folder, rename 0-byte-file folder, and move multi-file folder into a new parent
		// while simultaneously editing 1 of 5 files (80% match >= 60%).
		if err := os.Rename(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("PastaUnica"))), filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("PastaUnicaRenomeada")))); err != nil {
			t.Fatalf("rename PastaUnica: %v", err)
		}
		if err := os.Rename(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("PastaZero"))), filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("PastaZeroRenomeada")))); err != nil {
			t.Fatalf("rename PastaZero: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("NovoPai"))), 0o755); err != nil {
			t.Fatalf("mkdir NovoPai: %v", err)
		}
		if err := os.Rename(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("PastaMulti"))), filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("NovoPai/PastaMultiMovida")))); err != nil {
			t.Fatalf("move PastaMulti: %v", err)
		}
		h.writeLocal(myDriveRel("NovoPai/PastaMultiMovida/a.txt"), "aaa-editado")

		cc.reset()
		h.syncOnce()

		if cc.trashes != 0 {
			t.Fatalf("expected 0 TrashFile calls on folder renames/moves, got %d", cc.trashes)
		}
		if cc.moves != 3 {
			t.Fatalf("expected 3 MoveOrRenameFile calls, got %d", cc.moves)
		}

		gotUnica, _ := h.srv.GetStoredFile(dirUnica.ID)
		if gotUnica.Trashed || gotUnica.Name != "PastaUnicaRenomeada" {
			t.Fatalf("unexpected PastaUnica after rename: %+v", gotUnica)
		}
		gotZero, _ := h.srv.GetStoredFile(dirZero.ID)
		if gotZero.Trashed || gotZero.Name != "PastaZeroRenomeada" {
			t.Fatalf("unexpected PastaZero after rename: %+v", gotZero)
		}
		novoPai := h.findRemoteByName("NovoPai", false)
		if novoPai == nil {
			t.Fatalf("expected NovoPai folder created on Drive")
		}
		gotMulti, _ := h.srv.GetStoredFile(dirMulti.ID)
		if gotMulti.Trashed || gotMulti.Name != "PastaMultiMovida" || len(gotMulti.Parents) == 0 || gotMulti.Parents[0] != novoPai.ID {
			t.Fatalf("unexpected PastaMulti after move: %+v (novoPai=%s)", gotMulti, novoPai.ID)
		}
		gotA, _ := h.srv.GetStoredFile(fileA.ID)
		if gotA.Trashed || string(gotA.Content) != "aaa-editado" {
			t.Fatalf("expected edited a.txt inside moved folder to update original Drive file, got %+v", gotA)
		}

		// Verify move & folder_upload activities.
		acts, _ := h.store.ListRecentActivity(ctx, 30)
		seenMove := map[string]bool{}
		var seenFolderUpload bool
		for _, a := range acts {
			if a.Action == "move" {
				seenMove[a.Path] = true
			}
			if a.Action == "folder_upload" && a.Path == myDriveRel("NovoPai") {
				seenFolderUpload = true
			}
		}
		if !seenMove[myDriveRel("PastaUnicaRenomeada")] || !seenMove[myDriveRel("PastaZeroRenomeada")] || !seenMove[myDriveRel("NovoPai/PastaMultiMovida")] {
			t.Fatalf("expected move activities for all renamed folders, got %+v", acts)
		}
		if !seenFolderUpload {
			t.Fatalf("expected folder_upload activity for NovoPai, got %+v", acts)
		}
	})

	t.Run("empty_folder_1to1_and_ambiguous", func(t *testing.T) {
		h, cc := newCountingHarness(t, nil)

		vazia := h.srv.AddFolder("Vazia", "root")
		sub := h.srv.AddFolder("Sub", "root")
		amb1 := h.srv.AddFolder("Amb1", sub.ID)
		amb2 := h.srv.AddFolder("Amb2", sub.ID)
		h.syncOnce()

		// 1:1 empty folder rename in root -> MoveOrRenameFile!
		if err := os.Rename(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Vazia"))), filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("VaziaRenomeada")))); err != nil {
			t.Fatalf("rename Vazia: %v", err)
		}
		// 2 empty folders renamed simultaneously in Sub -> ambiguous, must NOT guess!
		if err := os.Rename(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Sub/Amb1"))), filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Sub/Amb1New")))); err != nil {
			t.Fatalf("rename Amb1: %v", err)
		}
		if err := os.Rename(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Sub/Amb2"))), filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Sub/Amb2New")))); err != nil {
			t.Fatalf("rename Amb2: %v", err)
		}

		cc.reset()
		h.syncOnce()

		gotVazia, _ := h.srv.GetStoredFile(vazia.ID)
		if gotVazia.Trashed || gotVazia.Name != "VaziaRenomeada" {
			t.Fatalf("expected 1:1 empty folder Vazia renamed via MoveOrRenameFile, got %+v", gotVazia)
		}
		if cc.moves != 1 {
			t.Fatalf("expected exactly 1 MoveOrRenameFile call (only Vazia), got %d", cc.moves)
		}
		gotAmb1, _ := h.srv.GetStoredFile(amb1.ID)
		gotAmb2, _ := h.srv.GetStoredFile(amb2.ID)
		if !gotAmb1.Trashed || !gotAmb2.Trashed {
			t.Fatalf("expected ambiguous empty folders to be recreated cleanly rather than guessed, got amb1=%+v amb2=%+v", gotAmb1, gotAmb2)
		}
	})
}

func TestLocalFileRenamesWorkspaceAndZeroByte(t *testing.T) {
	t.Run("workspace_bidirectional_rename_preserves_native_doc", func(t *testing.T) {
		h, cc := newCountingHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceBidirectional
			c.ExportFormat = model.FormatODF
		})
		ctx := context.Background()

		doc := h.srv.AddWorkspaceFile("Ata", "root", drive.DocMime, map[string][]byte{
			"application/vnd.oasis.opendocument.text": []byte("odt-conteudo-v1"),
		})
		arquivo := h.srv.AddFolder("Arquivo", "root")
		h.syncOnce()

		if got := h.readLocal(myDriveRel("Ata.odt")); got != "odt-conteudo-v1" {
			t.Fatalf("Ata.odt = %q", got)
		}

		if err := os.Rename(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Ata.odt"))), filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Arquivo/Ata Final.odt")))); err != nil {
			t.Fatalf("rename workspace local: %v", err)
		}

		cc.reset()
		h.syncOnce()

		if cc.trashes != 0 {
			t.Fatalf("expected 0 TrashFile calls for Workspace rename, got %d", cc.trashes)
		}
		if cc.moves != 1 {
			t.Fatalf("expected 1 MoveOrRenameFile call, got %d", cc.moves)
		}
		gotDoc, _ := h.srv.GetStoredFile(doc.ID)
		if gotDoc.Trashed || gotDoc.Name != "Ata Final" || len(gotDoc.Parents) == 0 || gotDoc.Parents[0] != arquivo.ID {
			t.Fatalf("expected native Google Doc renamed & moved with stripped .odt extension, got %+v", gotDoc)
		}

		acts, _ := h.store.ListRecentActivity(ctx, 10)
		var sawMove bool
		for _, a := range acts {
			if a.Action == "move" && a.Path == myDriveRel("Arquivo/Ata Final.odt") {
				sawMove = true
			}
			if a.Action == "upload" && a.Path == myDriveRel("Arquivo/Ata Final.odt") {
				t.Fatalf("expected action=move rather than upload for rename: %+v", a)
			}
		}
		if !sawMove {
			t.Fatalf("expected move activity for Arquivo/Ata Final.odt, got %+v", acts)
		}
	})

	t.Run("zero_byte_regular_files_same_parent_and_global_1to1", func(t *testing.T) {
		h, cc := newCountingHarness(t, nil)

		dirA := h.srv.AddFolder("DirA", "root")
		dirB := h.srv.AddFolder("DirB", "root")
		dirC := h.srv.AddFolder("DirC", "root")
		z1 := h.srv.AddFile("z1.txt", dirA.ID, "text/plain", []byte{})
		z2 := h.srv.AddFile("z2.txt", dirB.ID, "text/plain", []byte{})
		h.syncOnce()

		// 1:1 in DirA, plus 1:1 globally from DirB -> DirC.
		if err := os.Rename(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("DirA/z1.txt"))), filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("DirA/z1_renamed.txt")))); err != nil {
			t.Fatalf("rename z1: %v", err)
		}
		if err := os.Rename(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("DirB/z2.txt"))), filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("DirC/z2_moved.txt")))); err != nil {
			t.Fatalf("move z2: %v", err)
		}

		cc.reset()
		h.syncOnce()

		if cc.trashes != 0 {
			t.Fatalf("expected 0 TrashFile calls for 0-byte renames, got %d", cc.trashes)
		}
		if cc.moves != 2 {
			t.Fatalf("expected 2 MoveOrRenameFile calls, got %d", cc.moves)
		}
		got1, _ := h.srv.GetStoredFile(z1.ID)
		got2, _ := h.srv.GetStoredFile(z2.ID)
		if got1.Trashed || got1.Name != "z1_renamed.txt" {
			t.Fatalf("unexpected z1 after rename: %+v", got1)
		}
		if got2.Trashed || got2.Name != "z2_moved.txt" || len(got2.Parents) == 0 || got2.Parents[0] != dirC.ID {
			t.Fatalf("unexpected z2 after move: %+v", got2)
		}
	})
}

func TestRemoteRenameConflictProtectionAndFolderMerge(t *testing.T) {
	t.Run("remote_file_rename_preserves_existing_local_destination", func(t *testing.T) {
		h := newHarness(t, nil)
		ctx := context.Background()

		f := h.srv.AddFile("origem.txt", "root", "text/plain", []byte("conteudo origem"))
		h.syncOnce()

		if _, err := h.client.MoveOrRenameFile(ctx, f.ID, "destino.txt", "", ""); err != nil {
			t.Fatalf("remote rename: %v", err)
		}
		h.writeLocal(myDriveRel("destino.txt"), "arquivo local pre-existente")

		h.syncOnce()

		h.assertNotExists(myDriveRel("origem.txt"))
		if got := h.readLocal(myDriveRel("destino.txt")); got != "conteudo origem" {
			t.Fatalf("destino.txt = %q, want %q", got, "conteudo origem")
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("destino (conflito *).txt"))))
		if len(matches) != 1 {
			t.Fatalf("expected preserved conflict file for existing destination, got %v", matches)
		}
		saved, _ := os.ReadFile(matches[0])
		if string(saved) != "arquivo local pre-existente" {
			t.Fatalf("conflict file content = %q", string(saved))
		}

		acts, _ := h.store.ListRecentActivity(ctx, 20)
		var sawConflict, sawMove bool
		for _, a := range acts {
			if a.Action == "conflict" && a.Path == myDriveRel("destino.txt") {
				sawConflict = true
			}
			if a.Action == "move" && a.Path == myDriveRel("destino.txt") {
				sawMove = true
			}
		}
		if !sawConflict || !sawMove {
			t.Fatalf("expected conflict and move activities, got %+v", acts)
		}
	})

	t.Run("remote_folder_rename_merges_existing_local_destination", func(t *testing.T) {
		h := newHarness(t, nil)
		ctx := context.Background()

		dir := h.srv.AddFolder("Antiga", "root")
		sub := h.srv.AddFolder("sub", dir.ID)
		h.srv.AddFile("f1.txt", dir.ID, "text/plain", []byte("f1-remoto"))
		h.srv.AddFile("s1.txt", sub.ID, "text/plain", []byte("s1-remoto"))
		h.syncOnce()

		if _, err := h.client.MoveOrRenameFile(ctx, dir.ID, "Destino", "", ""); err != nil {
			t.Fatalf("remote folder rename: %v", err)
		}
		h.writeLocal(myDriveRel("Destino/f1.txt"), "f1-local-existente")
		h.writeLocal(myDriveRel("Destino/extra.txt"), "extra-local")

		h.syncOnce()

		h.assertNotExists(myDriveRel("Antiga"))
		if got := h.readLocal(myDriveRel("Destino/f1.txt")); got != "f1-remoto" {
			t.Fatalf("Destino/f1.txt = %q", got)
		}
		if got := h.readLocal(myDriveRel("Destino/sub/s1.txt")); got != "s1-remoto" {
			t.Fatalf("Destino/sub/s1.txt = %q", got)
		}
		if got := h.readLocal(myDriveRel("Destino/extra.txt")); got != "extra-local" {
			t.Fatalf("Destino/extra.txt = %q", got)
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Destino/f1 (conflito *).txt"))))
		if len(matches) != 1 {
			t.Fatalf("expected conflict backup for Destino/f1.txt, got %v", matches)
		}
		saved, _ := os.ReadFile(matches[0])
		if string(saved) != "f1-local-existente" {
			t.Fatalf("conflict backup content = %q", string(saved))
		}

		acts, _ := h.store.ListRecentActivity(ctx, 20)
		var sawMove, sawConflict bool
		for _, a := range acts {
			if a.Action == "move" && a.Path == myDriveRel("Destino") {
				sawMove = true
			}
			if a.Action == "conflict" && a.Path == myDriveRel("Destino/f1.txt") {
				sawConflict = true
			}
		}
		if !sawMove || !sawConflict {
			t.Fatalf("expected move (Destino) and conflict (Destino/f1.txt) activities, got %+v", acts)
		}
	})

	t.Run("local_edit_with_remote_rename_and_unchanged_version_protects_dest", func(t *testing.T) {
		h, cc := newCountingHarness(t, nil)
		ctx := context.Background()

		f := h.srv.AddFile("nota.txt", "root", "text/plain", []byte("v1"))
		h.syncOnce()
		origStored, _ := h.srv.GetStoredFile(f.ID)

		// Remotely rename nota.txt -> renomeada.txt, but simulate Drive returning the same Version/ModifiedTime
		// (e.g. parent path changed without child version bump) while local edits nota.txt and destination exists.
		if _, err := h.client.MoveOrRenameFile(ctx, f.ID, "renomeada.txt", "", ""); err != nil {
			t.Fatalf("remote rename: %v", err)
		}
		cc.mu.Lock()
		cc.listChangesHookFn = func(changes []drive.Change) []drive.Change {
			for i := range changes {
				if changes[i].FileID == f.ID && changes[i].File != nil {
					changes[i].File.Version = origStored.Version
					changes[i].File.ModifiedTime = origStored.ModifiedTime
				}
			}
			return changes
		}
		cc.mu.Unlock()

		h.writeLocal(myDriveRel("nota.txt"), "v2-local-edit")
		h.writeLocal(myDriveRel("renomeada.txt"), "destino-existente")

		h.syncOnce()

		cc.mu.Lock()
		cc.listChangesHookFn = nil
		cc.mu.Unlock()

		h.assertNotExists(myDriveRel("nota.txt"))
		if got := h.readLocal(myDriveRel("renomeada.txt")); got != "v2-local-edit" {
			t.Fatalf("renomeada.txt = %q, want v2-local-edit", got)
		}
		updated, _ := h.srv.GetStoredFile(f.ID)
		if string(updated.Content) != "v2-local-edit" {
			t.Fatalf("remote content = %q, want v2-local-edit", string(updated.Content))
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("renomeada (conflito *).txt"))))
		if len(matches) != 1 {
			t.Fatalf("expected destination conflict backup for renomeada.txt, got %v", matches)
		}
	})
}

func TestActivityLoggingCompleteness(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()

	// 1. Remote folder -> folder_download.
	remDir := h.srv.AddFolder("PastaRemota", "root")
	// 2. Identical file at same path -> adopted (sync).
	h.srv.AddFile("identico.txt", "root", "text/plain", []byte("igual"))
	h.writeLocal(myDriveRel("identico.txt"), "igual")
	// 3. File that will be deleted on both sides -> both deleted cleanup (sync).
	bothDel := h.srv.AddFile("ambos_del.txt", "root", "text/plain", []byte("temp"))

	h.syncOnce()

	// 4. New local folder -> folder_upload.
	h.writeLocal(myDriveRel("PastaLocal/item.txt"), "item")
	// Delete bothDel on both sides.
	_ = os.Remove(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("ambos_del.txt"))))
	h.srv.TrashFileRemote(bothDel.ID)
	_ = remDir

	h.syncOnce()

	acts, err := h.store.ListRecentActivity(ctx, 50)
	if err != nil {
		t.Fatalf("ListRecentActivity: %v", err)
	}
	var sawFolderDown, sawFolderUp, sawAdopted, sawBothDel bool
	for _, a := range acts {
		switch {
		case a.Action == "folder_download" && a.Path == myDriveRel("PastaRemota"):
			sawFolderDown = true
		case a.Action == "folder_upload" && a.Path == myDriveRel("PastaLocal"):
			sawFolderUp = true
		case a.Action == "sync" && a.Path == myDriveRel("identico.txt"):
			sawAdopted = true
		case a.Action == "sync" && a.Path == myDriveRel("ambos_del.txt"):
			sawBothDel = true
		}
	}
	if !sawFolderDown || !sawFolderUp || !sawAdopted || !sawBothDel {
		t.Fatalf("missing expected activities (folderDown=%v folderUp=%v adopted=%v bothDel=%v), acts=%+v",
			sawFolderDown, sawFolderUp, sawAdopted, sawBothDel, acts)
	}
	for _, a := range acts {
		if a.AccountEmail != testAccountEmail {
			t.Fatalf("expected AccountEmail=%q on activity %+v", testAccountEmail, a)
		}
	}
}

func TestShallowSelectiveSyncAndSyncRootFiles(t *testing.T) {
	ctx := context.Background()

	t.Run("shallow_parent_downloads_only_direct_files", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.SyncAllMyDrive = false
		})

		parent := h.srv.AddFolder("Projetos", "root")
		h.srv.AddFile("direto.txt", parent.ID, "text/plain", []byte("direto"))
		sub := h.srv.AddFolder("SubNaoSelecionada", parent.ID)
		h.srv.AddFile("oculto.txt", sub.ID, "text/plain", []byte("oculto"))

		if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
			{DriveID: parent.ID, Name: "Projetos", LocalSubdir: "Projetos", Recursive: false},
		}, false); err != nil {
			t.Fatalf("SetSelectedFolders: %v", err)
		}
		h.syncOnce()

		if got := h.readLocal(myDriveRel("Projetos/direto.txt")); got != "direto" {
			t.Fatalf("direto.txt = %q, want direto", got)
		}
		h.assertNotExists(myDriveRel("Projetos/SubNaoSelecionada"))
		h.assertNotExists(myDriveRel("Projetos/SubNaoSelecionada/oculto.txt"))

		// Incremental sync: adding another remote subfolder and a new direct file only syncs the direct file.
		sub2 := h.srv.AddFolder("SubIncremental", parent.ID)
		h.srv.AddFile("sub2.txt", sub2.ID, "text/plain", []byte("sub2"))
		h.srv.AddFile("direto2.txt", parent.ID, "text/plain", []byte("direto2"))
		h.syncOnce()

		if got := h.readLocal(myDriveRel("Projetos/direto2.txt")); got != "direto2" {
			t.Fatalf("direto2.txt = %q, want direto2", got)
		}
		h.assertNotExists(myDriveRel("Projetos/SubIncremental"))
	})

	t.Run("shallow_parent_plus_selected_child_and_local_shallow_upload_guard", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.SyncAllMyDrive = false
		})

		parent := h.srv.AddFolder("Work", "root")
		h.srv.AddFile("readme.txt", parent.ID, "text/plain", []byte("readme"))
		childSel := h.srv.AddFolder("ClientA", parent.ID)
		h.srv.AddFile("spec.txt", childSel.ID, "text/plain", []byte("spec"))
		childSub := h.srv.AddFolder("DeepInA", childSel.ID)
		h.srv.AddFile("deep.txt", childSub.ID, "text/plain", []byte("deep"))
		childSkip := h.srv.AddFolder("ClientB", parent.ID)
		h.srv.AddFile("skip.txt", childSkip.ID, "text/plain", []byte("skip"))

		if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
			{DriveID: parent.ID, Name: "Work", LocalSubdir: "Work", Recursive: false},
			{DriveID: childSel.ID, Name: "ClientA", LocalSubdir: "Work/ClientA", Recursive: true},
		}, false); err != nil {
			t.Fatalf("SetSelectedFolders: %v", err)
		}
		h.syncOnce()

		if got := h.readLocal(myDriveRel("Work/readme.txt")); got != "readme" {
			t.Fatalf("readme.txt = %q", got)
		}
		if got := h.readLocal(myDriveRel("Work/ClientA/spec.txt")); got != "spec" {
			t.Fatalf("spec.txt = %q", got)
		}
		if got := h.readLocal(myDriveRel("Work/ClientA/DeepInA/deep.txt")); got != "deep" {
			t.Fatalf("deep.txt = %q", got)
		}
		h.assertNotExists(myDriveRel("Work/ClientB"))

		// Create a new local subfolder inside shallow Work -> must auto-promote as recursive selected folder and upload!
		h.writeLocal(myDriveRel("Work/NewLocalDir/notes.txt"), "synced local dir")
		h.writeLocal(myDriveRel("Work/direct_upload.txt"), "uploaded")
		h.syncOnce()

		if h.findRemoteByName("direct_upload.txt", false) == nil {
			t.Fatalf("expected direct_upload.txt uploaded to Drive")
		}
		if h.findRemoteByName("NewLocalDir", false) == nil {
			t.Fatalf("expected new local subfolder NewLocalDir inside shallow parent to be created remotely")
		}
		if h.findRemoteByName("notes.txt", false) == nil {
			t.Fatalf("expected file inside new local subfolder to be uploaded")
		}
		// Unselected remote subfolder ClientB must still remain undownloaded while Work is shallow.
		h.assertNotExists(myDriveRel("Work/ClientB"))

		// Toggle Work to Recursive: true -> downloads ClientB.
		if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
			{DriveID: parent.ID, Name: "Work", LocalSubdir: "Work", Recursive: true},
		}, false); err != nil {
			t.Fatalf("SetSelectedFolders recursive=true: %v", err)
		}
		h.syncOnce()

		if got := h.readLocal(myDriveRel("Work/ClientB/skip.txt")); got != "skip" {
			t.Fatalf("ClientB/skip.txt = %q after Recursive=true", got)
		}
	})

	t.Run("sync_root_files_only_without_subfolders", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.SyncAllMyDrive = false
			c.SyncRootFiles = true
		})

		h.srv.AddFile("raiz.txt", "root", "text/plain", []byte("na raiz"))
		sub := h.srv.AddFolder("PastaRaiz", "root")
		h.srv.AddFile("interno.txt", sub.ID, "text/plain", []byte("interno"))

		h.syncOnce()

		if got := h.readLocal(myDriveRel("raiz.txt")); got != "na raiz" {
			t.Fatalf("raiz.txt = %q, want 'na raiz'", got)
		}
		h.assertNotExists(myDriveRel("PastaRaiz"))
		h.assertNotExists(myDriveRel("PastaRaiz/interno.txt"))

		// Local unselected subfolder under Drive root must not upload when SyncRootFiles=true, SyncAllMyDrive=false.
		h.writeLocal(myDriveRel("LocalSub/ignore.txt"), "nope")
		h.writeLocal(myDriveRel("raiz_up.txt"), "root upload")
		h.syncOnce()

		if h.findRemoteByName("raiz_up.txt", false) == nil {
			t.Fatalf("expected raiz_up.txt uploaded")
		}
		if h.findRemoteByName("LocalSub", false) != nil {
			t.Fatalf("LocalSub must not be uploaded when SyncRootFiles=true, SyncAllMyDrive=false")
		}
	})

	t.Run("expand_shallow_parent_keeping_child_preserves_child_across_incremental_sync", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.SyncAllMyDrive = false
			c.SyncRootFiles = false
		})
		ctx := context.Background()

		parent := h.srv.AddFolder("Parent", "root")
		childA := h.srv.AddFolder("ChildA", parent.ID)
		h.srv.AddFile("a.txt", childA.ID, "text/plain", []byte("alpha"))

		// First: shallow Parent + explicit ChildA (ChildA stored as ScopeRoot).
		if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
			{DriveID: parent.ID, Name: "Parent", LocalSubdir: "Parent", Recursive: false},
			{DriveID: childA.ID, Name: "ChildA", LocalSubdir: "Parent/ChildA", Recursive: false},
		}, false); err != nil {
			t.Fatalf("SetSelectedFolders initial: %v", err)
		}
		h.syncOnce()
		if got := h.readLocal(myDriveRel("Parent/ChildA/a.txt")); got != "alpha" {
			t.Fatalf("ChildA/a.txt = %q", got)
		}

		// Expand Parent to Recursive: true while keeping ChildA in selected_folders.
		if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
			{DriveID: parent.ID, Name: "Parent", LocalSubdir: "Parent", Recursive: true},
			{DriveID: childA.ID, Name: "ChildA", LocalSubdir: "Parent/ChildA", Recursive: false},
		}, false); err != nil {
			t.Fatalf("SetSelectedFolders expand: %v", err)
		}
		// Full scan pass updates ChildA's ParentDriveID; second pass exercises incremental tree!
		h.syncOnce()
		h.syncOnce()

		if got := h.readLocal(myDriveRel("Parent/ChildA/a.txt")); got != "alpha" {
			t.Fatalf("ChildA/a.txt missing or changed after incremental sync: %q", got)
		}
		node, err := h.store.GetNodeByDriveID(ctx, childA.ID)
		if err != nil || node == nil || node.ParentDriveID != parent.ID {
			t.Fatalf("expected ChildA ParentDriveID=%q after expansion, got %+v err=%v", parent.ID, node, err)
		}
	})
}

func TestReconcile_SecurityAndIntegrityRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("symlink_escape_blocked_on_pull", func(t *testing.T) {
		h := newHarness(t, nil)
		outside := t.TempDir()

		// Create a symlink directory inside LocalRoot/<email>/Drive pointing outside.
		driveDir := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("")))
		if err := os.MkdirAll(driveDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(driveDir, "Escaped")); err != nil {
			t.Fatal(err)
		}

		sub := h.srv.AddFolder("Escaped", "root")
		h.srv.AddFile("pwned.txt", sub.ID, "text/plain", []byte("evil"))

		if err := h.engine.SyncOnce(ctx); err == nil {
			t.Fatal("expected SyncOnce to fail when encountering symlink folder under LocalRoot")
		}
		if _, statErr := os.Stat(filepath.Join(outside, "pwned.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("file was written outside LocalRoot through symlink!")
		}
	})

	t.Run("scanLocalShallow_continues_on_disappearing_file_and_ignores_fifo", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.SyncAllMyDrive = false
			c.SyncRootFiles = true
		})

		// Seed two files in Drive root and sync them locally.
		h.srv.AddFile("keep_a.txt", "root", "text/plain", []byte("alpha"))
		h.srv.AddFile("keep_z.txt", "root", "text/plain", []byte("omega"))
		h.syncOnce()

		driveAbs := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("")))
		// Place a FIFO in the shallow directory; scanLocalShallow must ignore it without hanging.
		fifoPath := filepath.Join(driveAbs, "00_pipe.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}

		// Concurrently create and delete a transient file while running shallow scans;
		// disappearing entries must continue (not abort and trash keep_z.txt!).
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			tmp := filepath.Join(driveAbs, "m_transient.tmp")
			for {
				select {
				case <-stop:
					return
				default:
					_ = os.WriteFile(tmp, []byte("x"), 0o644)
					_ = os.Remove(tmp)
				}
			}
		}()

		for i := 0; i < 5; i++ {
			h.syncOnce()
			if got := h.readLocal(myDriveRel("keep_z.txt")); got != "omega" {
				close(stop)
				<-done
				t.Fatalf("keep_z.txt was lost on iteration %d", i)
			}
		}
		close(stop)
		<-done
	})

	t.Run("max_recursion_depth_enforced", func(t *testing.T) {
		h := newHarness(t, nil)
		parentID := "root"
		for i := 0; i < 68; i++ {
			f := h.srv.AddFolder(fmt.Sprintf("lvl-%02d", i), parentID)
			parentID = f.ID
		}
		err := h.engine.SyncOnce(ctx)
		if err == nil || !strings.Contains(err.Error(), "max depth") {
			t.Fatalf("expected max depth error, got %v", err)
		}
	})
}

func TestReconcile_DeletedSelectedFolderTrashesRemoteAndDeselects(t *testing.T) {
	h := newHarness(t, func(c *model.Config) {
		c.SyncAllMyDrive = false
		c.SyncRootFiles = true
	})

	ctx := context.Background()
	driveTest := h.srv.AddFolder("DrivewayTest", "root")
	sub := h.srv.AddFolder("Sub", driveTest.ID)
	h.srv.AddFile("doc.txt", sub.ID, "text/plain", []byte("hello"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: driveTest.ID, Name: driveTest.Name, Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	localDir := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("DrivewayTest")))
	if _, err := os.Stat(filepath.Join(localDir, "Sub", "doc.txt")); err != nil {
		t.Fatalf("expected synced file before deletion: %v", err)
	}

	// Simulate moving DrivewayTest to the local trash (removing it locally).
	if err := os.RemoveAll(localDir); err != nil {
		t.Fatalf("RemoveAll(%q): %v", localDir, err)
	}
	h.syncOnce()

	// DrivewayTest must NOT be recreated locally, must be trashed on Drive, and must be deselected.
	if _, err := os.Stat(localDir); !os.IsNotExist(err) {
		t.Fatalf("expected %q NOT to be recreated locally, stat err = %v", localDir, err)
	}
	rf, err := h.client.GetFile(ctx, driveTest.ID)
	if err != nil {
		t.Fatalf("GetFile(DrivewayTest): %v", err)
	}
	if !rf.Trashed {
		t.Fatalf("expected DrivewayTest to be trashed on Drive after local deletion")
	}
	selected, err := h.engine.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	if len(selected) != 0 {
		t.Fatalf("expected DrivewayTest to be removed from selected_folders, got %+v", selected)
	}
}

func TestReconcile_RemoteDeletedSelectedFolderTrashesLocalAndDeselects(t *testing.T) {
	h := newHarness(t, func(c *model.Config) {
		c.SyncAllMyDrive = false
		c.SyncRootFiles = true
	})

	ctx := context.Background()
	driveTest := h.srv.AddFolder("DrivewayTest", "root")
	sub := h.srv.AddFolder("Sub", driveTest.ID)
	h.srv.AddFile("doc.txt", sub.ID, "text/plain", []byte("hello"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: driveTest.ID, Name: driveTest.Name, Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	localDir := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("DrivewayTest")))
	if _, err := os.Stat(filepath.Join(localDir, "Sub", "doc.txt")); err != nil {
		t.Fatalf("expected synced file before remote deletion: %v", err)
	}

	// Trash DrivewayTest remotely on Drive.
	if err := h.client.TrashFile(ctx, driveTest.ID); err != nil {
		t.Fatalf("TrashFile(DrivewayTest): %v", err)
	}
	h.syncOnce()

	if _, err := os.Stat(localDir); !os.IsNotExist(err) {
		t.Fatalf("expected %q to be moved to local trash after remote deletion, stat err = %v", localDir, err)
	}
	selected, err := h.engine.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	if len(selected) != 0 {
		t.Fatalf("expected DrivewayTest to be removed from selected_folders, got %+v", selected)
	}

	// Recreating a new folder with the same name can be selected and synced cleanly.
	recreated := h.srv.AddFolder("DrivewayTest", "root")
	h.srv.AddFile("new.txt", recreated.ID, "text/plain", []byte("recreated"))
	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: recreated.ID, Name: recreated.Name, Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders(recreated): %v", err)
	}
	h.syncOnce()

	got, err := os.ReadFile(filepath.Join(localDir, "new.txt"))
	if err != nil || string(got) != "recreated" {
		t.Fatalf("expected recreated folder file new.txt, got=%q err=%v", got, err)
	}
}

func TestReconcile_RemoteRenamedAndRecreatedSameNameNoConflict(t *testing.T) {
	h := newHarness(t, func(c *model.Config) {
		c.SyncAllMyDrive = false
		c.SyncRootFiles = true
	})

	ctx := context.Background()
	f1 := h.srv.AddFolder("Projetos", "root")
	h.srv.AddFile("plano.txt", f1.ID, "text/plain", []byte("original"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: f1.ID, Name: f1.Name, Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	// Rename F1 remotely and create a brand new folder F2 with the old name "Projetos".
	if _, err := h.client.MoveOrRenameFile(ctx, f1.ID, "Projetos Antigos", "", ""); err != nil {
		t.Fatalf("MoveOrRenameFile(F1): %v", err)
	}
	f2 := h.srv.AddFolder("Projetos", "root")
	h.srv.AddFile("novo.txt", f2.ID, "text/plain", []byte("nao-selecionado"))

	h.syncOnce()

	selected, err := h.engine.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	if len(selected) != 1 || selected[0].DriveID != f1.ID || selected[0].Name != "Projetos Antigos" || selected[0].LocalSubdir != "Projetos Antigos" {
		t.Fatalf("expected selection to remain on F1 (%q) updated to Projetos Antigos, got %+v", f1.ID, selected)
	}

	renamedDir := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Projetos Antigos")))
	if b, err := os.ReadFile(filepath.Join(renamedDir, "plano.txt")); err != nil || string(b) != "original" {
		t.Fatalf("expected original plano.txt preserved in Projetos Antigos, got=%q err=%v", b, err)
	}
	oldDir := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Projetos")))
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected old Projetos dir renamed away, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(renamedDir, "novo.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected unselected F2 file novo.txt NOT to be synced, stat err = %v", err)
	}
}

func TestReconcile_LocalRenameSelectedFolderAndChildScopes(t *testing.T) {
	for _, syncRootFiles := range []bool{true, false} {
		name := fmt.Sprintf("SyncRootFiles=%t", syncRootFiles)
		t.Run(name, func(t *testing.T) {
			h, cc := newCountingHarness(t, func(c *model.Config) {
				c.SyncAllMyDrive = false
				c.SyncRootFiles = syncRootFiles
			})
			ctx := context.Background()

			imgs := h.srv.AddFolder("Imagens", "root")
			ass := h.srv.AddFolder("Assinatura", imgs.ID)
			jog := h.srv.AddFolder("Joganeiros", imgs.ID)
			unselected := h.srv.AddFolder("Screenshots", imgs.ID)
			h.srv.AddFile("logo.png", imgs.ID, "image/png", []byte("logo-bytes"))
			h.srv.AddFile("ass.png", ass.ID, "image/png", []byte("assinatura-bytes"))
			h.srv.AddFile("thumb.png", jog.ID, "image/png", []byte("thumb-bytes"))
			h.srv.AddFile("sc.png", unselected.ID, "image/png", []byte("unselected-bytes"))

			if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
				{DriveID: imgs.ID, Name: imgs.Name, ParentID: "root", LocalSubdir: "Imagens", Recursive: false},
				{DriveID: ass.ID, Name: ass.Name, ParentID: imgs.ID, LocalSubdir: "Imagens/Assinatura", Recursive: true},
				{DriveID: jog.ID, Name: jog.Name, ParentID: imgs.ID, LocalSubdir: "Imagens/Joganeiros", Recursive: true},
			}, false); err != nil {
				t.Fatalf("SetSelectedFolders: %v", err)
			}
			h.syncOnce()

			oldDir := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Imagens")))
			newDir := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Imagens@Drive")))
			if err := os.Rename(oldDir, newDir); err != nil {
				t.Fatalf("os.Rename(%q -> %q): %v", oldDir, newDir, err)
			}
			// Create an unrelated untracked sibling dir to ensure probe scanning does not upload it.
			unrelatedDir := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("PastaLocalNaoSelecionada")))
			if err := os.MkdirAll(unrelatedDir, 0o755); err != nil {
				t.Fatalf("mkdir unrelated: %v", err)
			}
			if err := os.WriteFile(filepath.Join(unrelatedDir, "ignorar.txt"), []byte("local-only"), 0o644); err != nil {
				t.Fatalf("write unrelated file: %v", err)
			}

			cc.reset()
			h.syncOnce()

			if cc.trashes != 0 {
				t.Fatalf("expected 0 TrashFile calls on local ScopeRoot rename, got %d", cc.trashes)
			}
			if cc.moves != 1 {
				t.Fatalf("expected 1 MoveOrRenameFile call, got %d", cc.moves)
			}
			if cc.downloads != 0 || cc.exports != 0 {
				t.Fatalf("expected 0 downloads/exports on rename, got downloads=%d exports=%d", cc.downloads, cc.exports)
			}
			if h.findRemoteByName("PastaLocalNaoSelecionada", false) != nil {
				t.Fatalf("unrelated local sibling folder must NOT be uploaded in selective sync")
			}

			storedImgs, _ := h.srv.GetStoredFile(imgs.ID)
			if storedImgs.Trashed || storedImgs.Name != "Imagens@Drive" {
				t.Fatalf("expected Imagens renamed to Imagens@Drive on Drive, got %+v", storedImgs)
			}
			storedAss, _ := h.srv.GetStoredFile(ass.ID)
			if storedAss.Trashed {
				t.Fatalf("expected child Assinatura NOT trashed on Drive")
			}

			selected, err := h.engine.GetSelectedFolders(ctx)
			if err != nil {
				t.Fatalf("GetSelectedFolders: %v", err)
			}
			byID := make(map[string]model.SelectedFolder, len(selected))
			for _, sf := range selected {
				byID[sf.DriveID] = sf
			}
			if len(byID) != 3 ||
				byID[imgs.ID].LocalSubdir != "Imagens@Drive" || byID[imgs.ID].Name != "Imagens@Drive" ||
				byID[ass.ID].LocalSubdir != "Imagens@Drive/Assinatura" ||
				byID[jog.ID].LocalSubdir != "Imagens@Drive/Joganeiros" {
				t.Fatalf("unexpected selected_folders after rename: %+v", selected)
			}

			// Subsequent sync must be an absolute no-op.
			cc.reset()
			h.syncOnce()
			if cc.trashes != 0 || cc.moves != 0 || cc.downloads != 0 || cc.uploads != 0 || cc.creates != 0 {
				t.Fatalf("expected no-op second sync, got trashes=%d moves=%d downloads=%d uploads=%d creates=%d",
					cc.trashes, cc.moves, cc.downloads, cc.uploads, cc.creates)
			}
		})
	}
}

func TestReconcile_DeletedParentSelectedFolderWithChildScopesSingleTrash(t *testing.T) {
	h, cc := newCountingHarness(t, func(c *model.Config) {
		c.SyncAllMyDrive = false
		c.SyncRootFiles = true
	})
	ctx := context.Background()

	imgs := h.srv.AddFolder("Imagens", "root")
	ass := h.srv.AddFolder("Assinatura", imgs.ID)
	jog := h.srv.AddFolder("Joganeiros", imgs.ID)
	h.srv.AddFile("ass.png", ass.ID, "image/png", []byte("ass"))
	h.srv.AddFile("jog.png", jog.ID, "image/png", []byte("jog"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: imgs.ID, Name: imgs.Name, ParentID: "root", LocalSubdir: "Imagens", Recursive: false},
		{DriveID: ass.ID, Name: ass.Name, ParentID: imgs.ID, LocalSubdir: "Imagens/Assinatura", Recursive: true},
		{DriveID: jog.ID, Name: jog.Name, ParentID: imgs.ID, LocalSubdir: "Imagens/Joganeiros", Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	if err := os.RemoveAll(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Imagens")))); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	cc.reset()
	h.syncOnce()

	if cc.trashes != 1 {
		t.Fatalf("expected exactly 1 TrashFile call on parent deletion, got %d", cc.trashes)
	}
	storedImgs, _ := h.srv.GetStoredFile(imgs.ID)
	if !storedImgs.Trashed {
		t.Fatalf("expected Imagens trashed on Drive")
	}
	selected, err := h.engine.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	if len(selected) != 0 {
		t.Fatalf("expected all 3 selections removed after parent deletion, got %+v", selected)
	}
}

func TestReconcile_RemoteRenameSelectedFolderWithChildScopes(t *testing.T) {
	h, cc := newCountingHarness(t, func(c *model.Config) {
		c.SyncAllMyDrive = false
		c.SyncRootFiles = true
	})
	ctx := context.Background()

	imgs := h.srv.AddFolder("Imagens", "root")
	ass := h.srv.AddFolder("Assinatura", imgs.ID)
	h.srv.AddFile("logo.png", imgs.ID, "image/png", []byte("logo-v1"))
	h.srv.AddFile("ass.png", ass.ID, "image/png", []byte("ass-v1"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: imgs.ID, Name: imgs.Name, ParentID: "root", LocalSubdir: "Imagens", Recursive: false},
		{DriveID: ass.ID, Name: ass.Name, ParentID: imgs.ID, LocalSubdir: "Imagens/Assinatura", Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	if _, err := h.client.MoveOrRenameFile(ctx, imgs.ID, "Imagens Remotas", "", ""); err != nil {
		t.Fatalf("MoveOrRenameFile: %v", err)
	}

	cc.reset()
	h.syncOnce()

	if cc.trashes != 0 || cc.downloads != 0 {
		t.Fatalf("expected 0 trashes and 0 re-downloads on remote ScopeRoot rename, got trashes=%d downloads=%d", cc.trashes, cc.downloads)
	}
	h.assertNotExists(myDriveRel("Imagens"))
	if got := h.readLocal(myDriveRel("Imagens Remotas/logo.png")); got != "logo-v1" {
		t.Fatalf("logo.png = %q", got)
	}
	if got := h.readLocal(myDriveRel("Imagens Remotas/Assinatura/ass.png")); got != "ass-v1" {
		t.Fatalf("ass.png = %q", got)
	}

	selected, err := h.engine.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	byID := make(map[string]model.SelectedFolder, len(selected))
	for _, sf := range selected {
		byID[sf.DriveID] = sf
	}
	if len(byID) != 2 ||
		byID[imgs.ID].Name != "Imagens Remotas" || byID[imgs.ID].LocalSubdir != "Imagens Remotas" ||
		byID[ass.ID].LocalSubdir != "Imagens Remotas/Assinatura" {
		t.Fatalf("unexpected selected_folders after remote rename: %+v", selected)
	}
}

func buildTestZipWithTime(t *testing.T, modTime time.Time, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		hdr := &zip.FileHeader{
			Name:     name,
			Method:   zip.Deflate,
			Modified: modTime,
		}
		if strings.HasSuffix(name, "/") {
			hdr.SetMode(0o755 | os.ModeDir)
		} else {
			hdr.SetMode(0o644)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("CreateHeader(%q): %v", name, err)
		}
		if !strings.HasSuffix(name, "/") {
			if _, err := w.Write([]byte(content)); err != nil {
				t.Fatalf("Write(%q): %v", name, err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip Close: %v", err)
	}
	return buf.Bytes()
}

func TestReconcile_WorkspaceBothNewNoFalseConflictAndNoRecursion(t *testing.T) {
	t.Run("svg_and_ods_and_desktop_identical_adopted_without_conflict", func(t *testing.T) {
		h, cc := newCountingHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceBidirectional
			c.ExportFormat = model.FormatODF
		})

		svgBytes := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"><rect width=\"10\" height=\"10\"/></svg>")
		h.srv.AddWorkspaceFile("Arena Battles", "root", drive.DrawingMime, map[string][]byte{
			"image/svg+xml": svgBytes,
		})
		h.writeLocal(myDriveRel("Arena Battles.svg"), string(svgBytes))

		zipEntries := map[string]string{
			"Configurations2/menubar/": "",
			"content.xml":              "<office:document-content>mesmo</office:document-content>",
			"meta.xml":                 "<office:document-meta/>",
		}
		odsLocal := buildTestZipWithTime(t, time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), zipEntries)
		odsRemote := buildTestZipWithTime(t, time.Date(2026, 12, 8, 21, 17, 38, 0, time.UTC), zipEntries)
		if bytes.Equal(odsLocal, odsRemote) {
			t.Fatalf("expected test ZIPs with different timestamps to have different raw bytes")
		}
		h.srv.AddWorkspaceFile("Planilha", "root", drive.SheetMime, map[string][]byte{
			"application/vnd.oasis.opendocument.spreadsheet": odsRemote,
		})
		h.writeLocalBytes(myDriveRel("Planilha.ods"), odsLocal)

		form := h.srv.AddWorkspaceFile("Formulario", "root", "application/vnd.google-apps.form", nil)
		formShortcut := drive.FormatDesktopShortcutWithIcon(form.Name, form.WebViewLink, "driveway-form")
		h.writeLocalBytes(myDriveRel("Formulario.desktop"), formShortcut)

		h.syncOnce()

		if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("*conflito*")))); len(m) != 0 {
			t.Fatalf("expected 0 conflict files, got %v\nFormulario.desktop=%q\nwant=%q",
				m, h.readLocal(myDriveRel("Formulario.desktop")), string(formShortcut))
		}
		if cc.uploads != 0 {
			t.Fatalf("expected 0 uploads when identical Workspace files already exist locally, got %d", cc.uploads)
		}
		if got := h.readLocal(myDriveRel("Arena Battles.svg")); got != string(svgBytes) {
			t.Fatalf("Arena Battles.svg modified: %q", got)
		}

		// Subsequent sync must remain idle with 0 exports/conflicts/uploads.
		cc.reset()
		h.syncOnce()
		if cc.exports != 0 || cc.uploads != 0 || cc.updates != 0 {
			t.Fatalf("expected no-op second sync, got exports=%d uploads=%d updates=%d", cc.exports, cc.uploads, cc.updates)
		}
	})

	t.Run("divergent_svg_produces_single_conflict_without_recursion", func(t *testing.T) {
		h, cc := newCountingHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceBidirectional
			c.ExportFormat = model.FormatODF
		})

		h.srv.AddWorkspaceFile("Diagrama", "root", drive.DrawingMime, map[string][]byte{
			"image/svg+xml": []byte("<svg>remoto-v1</svg>"),
		})
		h.writeLocal(myDriveRel("Diagrama.svg"), "<svg>local-diferente</svg>")

		h.syncOnce()

		if got := h.readLocal(myDriveRel("Diagrama.svg")); got != "<svg>remoto-v1</svg>" {
			t.Fatalf("canonical Diagrama.svg = %q, want remoto-v1", got)
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Diagrama (conflito *).svg"))))
		if len(matches) != 1 {
			t.Fatalf("expected 1 conflict copy, got %v", matches)
		}
		if gotBytes, _ := os.ReadFile(matches[0]); string(gotBytes) != "<svg>local-diferente</svg>" {
			t.Fatalf("conflict copy = %q", string(gotBytes))
		}
		if cc.uploads != 1 {
			t.Fatalf("expected 1 upload for conflict copy, got %d", cc.uploads)
		}

		// Run two more sync cycles to prove zero conflict recursion.
		cc.reset()
		h.syncOnce()
		h.syncOnce()
		if cc.uploads != 0 || cc.exports != 0 {
			t.Fatalf("expected 0 uploads/exports on subsequent syncs, got uploads=%d exports=%d", cc.uploads, cc.exports)
		}
		matches2, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Diagrama (conflito *).svg"))))
		if len(matches2) != 1 {
			t.Fatalf("expected still 1 conflict copy (no recursion), got %v", matches2)
		}
	})
}

func TestReconcile_WorkspaceNoFalseReexportOnVersionOrIdenticalHash(t *testing.T) {
	h, cc := newCountingHarness(t, func(c *model.Config) {
		c.WorkspaceMode = model.WorkspaceDownloadOnly
		c.ExportFormat = model.FormatODF
	})

	odpBytes := []byte("odp-bytes-v1")
	slides := h.srv.AddWorkspaceFile("Apresentacao", "root", "application/vnd.google-apps.presentation", map[string][]byte{
		"application/vnd.oasis.opendocument.presentation": odpBytes,
	})

	h.syncOnce()
	if cc.exports != 1 {
		t.Fatalf("expected 1 initial export, got %d", cc.exports)
	}

	// Remote metadata/ModifiedTime bump with identical exported bytes must update baseline without error.
	cc.reset()
	h.srv.UpdateWorkspaceRemote(slides.ID, "application/vnd.oasis.opendocument.presentation", odpBytes)
	h.syncOnce()

	if got := h.readLocal(myDriveRel("Apresentacao.odp")); got != string(odpBytes) {
		t.Fatalf("Apresentacao.odp = %q, want %q", got, string(odpBytes))
	}
}

type hookDriveClient struct {
	drive.Client
	mu             sync.Mutex
	downloadHookFn func(fileID string) error
	exportHookFn   func(fileID string) error
	uploadHookFn   func(name string)
	updateHookFn   func(fileID string)
}

func (c *hookDriveClient) DownloadFile(ctx context.Context, fileID string, w io.Writer) error {
	c.mu.Lock()
	fn := c.downloadHookFn
	c.mu.Unlock()
	if fn != nil {
		if err := fn(fileID); err != nil {
			return err
		}
	}
	return c.Client.DownloadFile(ctx, fileID, w)
}

func (c *hookDriveClient) ExportFile(ctx context.Context, fileID, exportMime string, w io.Writer) error {
	c.mu.Lock()
	fn := c.exportHookFn
	c.mu.Unlock()
	if fn != nil {
		if err := fn(fileID); err != nil {
			return err
		}
	}
	return c.Client.ExportFile(ctx, fileID, exportMime, w)
}

func (c *hookDriveClient) UploadNewFile(ctx context.Context, name, parentID, contentMime, targetDriveMime string, r io.Reader, size int64) (*drive.RemoteFile, error) {
	rf, err := c.Client.UploadNewFile(ctx, name, parentID, contentMime, targetDriveMime, r, size)
	c.mu.Lock()
	fn := c.uploadHookFn
	c.mu.Unlock()
	if err == nil && fn != nil {
		fn(name)
	}
	return rf, err
}

func (c *hookDriveClient) UpdateFileContent(ctx context.Context, fileID, contentMime string, r io.Reader, size int64) (*drive.RemoteFile, error) {
	rf, err := c.Client.UpdateFileContent(ctx, fileID, contentMime, r, size)
	c.mu.Lock()
	fn := c.updateHookFn
	c.mu.Unlock()
	if err == nil && fn != nil {
		fn(fileID)
	}
	return rf, err
}

func newHookHarness(t *testing.T, cfgMod func(*model.Config)) (*testHarness, *hookDriveClient, *countingDriveClient) {
	t.Helper()
	h, cc := newCountingHarness(t, cfgMod)
	hc := &hookDriveClient{Client: cc}
	h.client = hc
	cfg := model.Config{
		LocalRoot:           h.localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 15,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      true,
	}
	if cfgMod != nil {
		cfgMod(&cfg)
	}
	h.engine = syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         hc,
		Store:         h.store,
		DataDir:       h.dataDir,
		TrashDataHome: h.trashHome,
		Debounce:      50 * time.Millisecond,
		Now:           func() time.Time { return h.now },
	})
	return h, hc, cc
}

func assertNoSwapTempFiles(t *testing.T, localRoot string) {
	t.Helper()
	err := filepath.WalkDir(localRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".driveway.tmp.") {
			t.Fatalf("unexpected leftover temp file on disk: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%s): %v", localRoot, err)
	}
}

func TestReconcile_CollisionSafePullAndErrorShortcutPreservesExistingFiles(t *testing.T) {
	t.Run("failed_predecessor_preserves_existing_file_on_pull", func(t *testing.T) {
		h, hc, _ := newHookHarness(t, nil)
		ctx := context.Background()

		a := h.srv.AddFile("a.txt", "root", "text/plain", []byte("a-v1"))
		b := h.srv.AddFile("b.txt", "root", "text/plain", []byte("b-v1"))
		h.syncOnce()

		// Move b -> c.txt and edit b, while moving a -> b.txt and editing a.
		// Fail DownloadFile on b so b.txt ("b-v1") remains on disk when a pulls to b.txt.
		if _, err := h.client.MoveOrRenameFile(ctx, b.ID, "c.txt", "", ""); err != nil {
			t.Fatalf("rename b -> c: %v", err)
		}
		h.srv.UpdateFileRemote(b.ID, []byte("b-v2"))
		if _, err := h.client.MoveOrRenameFile(ctx, a.ID, "b.txt", "", ""); err != nil {
			t.Fatalf("rename a -> b: %v", err)
		}
		h.srv.UpdateFileRemote(a.ID, []byte("a-v2"))

		hc.mu.Lock()
		hc.downloadHookFn = func(fileID string) error {
			if fileID == b.ID {
				return fmt.Errorf("injected download failure for %s", fileID)
			}
			return nil
		}
		hc.mu.Unlock()

		// SyncOnce returns item error for b, while a proceeds cleanly and preserves b-v1.
		if err := h.engine.SyncOnce(ctx); err == nil {
			t.Fatalf("expected SyncOnce error from failing b download")
		}
		if got := h.readLocal(myDriveRel("b.txt")); got != "a-v2" {
			t.Fatalf("b.txt = %q, want a-v2", got)
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("b (conflito *).txt"))))
		if len(matches) != 1 {
			t.Fatalf("expected conflict backup preserving b-v1, got %v", matches)
		}
		if saved, _ := os.ReadFile(matches[0]); string(saved) != "b-v1" {
			t.Fatalf("preserved conflict file = %q, want b-v1", string(saved))
		}
		assertNoSwapTempFiles(t, h.localRoot)
	})

	t.Run("error_desktop_shortcut_preserves_existing_desktop_file", func(t *testing.T) {
		h, hc, _ := newHookHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceDownloadOnly
			c.ExportFormat = model.FormatODF
		})
		ctx := context.Background()

		// User already has a local Deck.desktop with custom content, while a new Google Slide "Deck" fails permanent export.
		h.writeLocal(myDriveRel("Deck.desktop"), "[Desktop Entry]\nName=CustomUserShortcut\n")
		deck := h.srv.AddWorkspaceFile("Deck", "root", drive.SlideMime, map[string][]byte{
			"application/vnd.oasis.opendocument.presentation": []byte("unused"),
		})
		hc.mu.Lock()
		hc.exportHookFn = func(fileID string) error {
			if fileID == deck.ID {
				return &drive.APIError{StatusCode: 400, Reason: "badRequest", Message: "Bad Request"}
			}
			return nil
		}
		hc.mu.Unlock()

		if err := h.engine.SyncOnce(ctx); err != nil {
			t.Fatalf("SyncOnce: %v", err)
		}

		if got := h.readLocal(myDriveRel("Deck.desktop")); !strings.Contains(got, "Icon=driveway-error\n") {
			t.Fatalf("expected error shortcut at Deck.desktop, got:\n%s", got)
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Deck (conflito *).desktop"))))
		if len(matches) != 1 {
			t.Fatalf("expected existing Deck.desktop preserved in conflict copy, got %v", matches)
		}
		if saved, _ := os.ReadFile(matches[0]); !strings.Contains(string(saved), "CustomUserShortcut") {
			t.Fatalf("preserved Deck.desktop content = %q", string(saved))
		}
	})

	t.Run("symlink_at_destination_refused_without_clobbering_target", func(t *testing.T) {
		h := newHarness(t, nil)
		ctx := context.Background()

		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "victim.txt")
		if err := os.WriteFile(outsideFile, []byte("keep-outside"), 0o644); err != nil {
			t.Fatal(err)
		}

		driveDir := filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("")))
		if err := os.MkdirAll(driveDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(driveDir, "sym.txt")); err != nil {
			t.Fatal(err)
		}

		h.srv.AddFile("sym.txt", "root", "text/plain", []byte("overwrite-attempt"))

		if err := h.engine.SyncOnce(ctx); err == nil {
			t.Fatalf("expected SyncOnce to fail refusing symlink destination")
		}
		gotOutside, err := os.ReadFile(outsideFile)
		if err != nil || string(gotOutside) != "keep-outside" {
			t.Fatalf("outside symlink target was modified: %q err=%v", string(gotOutside), err)
		}
		info, err := os.Lstat(filepath.Join(driveDir, "sym.txt"))
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected symlink to remain untouched, info=%v err=%v", info, err)
		}
	})
}

func TestReconcile_SwapCyclesCleanWithoutSpuriousConflicts(t *testing.T) {
	t.Run("two_file_swap_unchanged_contents", func(t *testing.T) {
		h, cc := newCountingHarness(t, nil)
		ctx := context.Background()

		fa := h.srv.AddFile("alpha.txt", "root", "text/plain", []byte("alpha-content"))
		fb := h.srv.AddFile("beta.txt", "root", "text/plain", []byte("beta-content"))
		h.syncOnce()

		if _, err := h.client.MoveOrRenameFile(ctx, fa.ID, "beta.txt", "", ""); err != nil {
			t.Fatalf("rename fa -> beta: %v", err)
		}
		if _, err := h.client.MoveOrRenameFile(ctx, fb.ID, "alpha.txt", "", ""); err != nil {
			t.Fatalf("rename fb -> alpha: %v", err)
		}

		cc.reset()
		h.syncOnce()

		if got := h.readLocal(myDriveRel("alpha.txt")); got != "beta-content" {
			t.Fatalf("alpha.txt = %q, want beta-content", got)
		}
		if got := h.readLocal(myDriveRel("beta.txt")); got != "alpha-content" {
			t.Fatalf("beta.txt = %q, want alpha-content", got)
		}
		if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("*conflito*")))); len(m) != 0 {
			t.Fatalf("expected 0 spurious conflict copies on swap, got %v", m)
		}
		assertNoSwapTempFiles(t, h.localRoot)

		cc.reset()
		h.syncOnce()
		if cc.downloads != 0 || cc.uploads != 0 || cc.moves != 0 {
			t.Fatalf("expected no-op second sync after swap, got downloads=%d uploads=%d moves=%d", cc.downloads, cc.uploads, cc.moves)
		}
	})

	t.Run("two_file_swap_with_remote_content_updates", func(t *testing.T) {
		h, cc := newCountingHarness(t, nil)
		ctx := context.Background()

		fa := h.srv.AddFile("a.txt", "root", "text/plain", []byte("a-v1"))
		fb := h.srv.AddFile("b.txt", "root", "text/plain", []byte("b-v1"))
		h.syncOnce()

		if _, err := h.client.MoveOrRenameFile(ctx, fa.ID, "b.txt", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := h.client.MoveOrRenameFile(ctx, fb.ID, "a.txt", "", ""); err != nil {
			t.Fatal(err)
		}
		h.srv.UpdateFileRemote(fa.ID, []byte("a-v2"))
		h.srv.UpdateFileRemote(fb.ID, []byte("b-v2"))

		h.syncOnce()

		if got := h.readLocal(myDriveRel("a.txt")); got != "b-v2" {
			t.Fatalf("a.txt = %q, want b-v2", got)
		}
		if got := h.readLocal(myDriveRel("b.txt")); got != "a-v2" {
			t.Fatalf("b.txt = %q, want a-v2", got)
		}
		if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("*conflito*")))); len(m) != 0 {
			t.Fatalf("expected 0 spurious conflict copies on swap+edit, got %v", m)
		}
		assertNoSwapTempFiles(t, h.localRoot)

		cc.reset()
		h.syncOnce()
		if cc.downloads != 0 || cc.uploads != 0 {
			t.Fatalf("expected no-op after swap+edit, got downloads=%d uploads=%d", cc.downloads, cc.uploads)
		}
	})

	t.Run("three_file_rotation_cycle", func(t *testing.T) {
		h := newHarness(t, nil)
		ctx := context.Background()

		fx := h.srv.AddFile("x.txt", "root", "text/plain", []byte("x-data"))
		fy := h.srv.AddFile("y.txt", "root", "text/plain", []byte("y-data"))
		fz := h.srv.AddFile("z.txt", "root", "text/plain", []byte("z-data"))
		h.syncOnce()

		if _, err := h.client.MoveOrRenameFile(ctx, fx.ID, "y.txt", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := h.client.MoveOrRenameFile(ctx, fy.ID, "z.txt", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := h.client.MoveOrRenameFile(ctx, fz.ID, "x.txt", "", ""); err != nil {
			t.Fatal(err)
		}
		h.syncOnce()

		if got := h.readLocal(myDriveRel("y.txt")); got != "x-data" {
			t.Fatalf("y.txt = %q, want x-data", got)
		}
		if got := h.readLocal(myDriveRel("z.txt")); got != "y-data" {
			t.Fatalf("z.txt = %q, want y-data", got)
		}
		if got := h.readLocal(myDriveRel("x.txt")); got != "z-data" {
			t.Fatalf("x.txt = %q, want z-data", got)
		}
		if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("*conflito*")))); len(m) != 0 {
			t.Fatalf("expected 0 conflict files in 3-cycle, got %v", m)
		}
		assertNoSwapTempFiles(t, h.localRoot)
	})

	t.Run("failed_staged_member_restores_without_temp_leak_or_data_loss", func(t *testing.T) {
		h, hc, _ := newHookHarness(t, nil)
		ctx := context.Background()

		fa := h.srv.AddFile("a.txt", "root", "text/plain", []byte("a-v1"))
		fb := h.srv.AddFile("b.txt", "root", "text/plain", []byte("b-v1"))
		h.syncOnce()

		if _, err := h.client.MoveOrRenameFile(ctx, fa.ID, "b.txt", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := h.client.MoveOrRenameFile(ctx, fb.ID, "a.txt", "", ""); err != nil {
			t.Fatal(err)
		}
		h.srv.UpdateFileRemote(fa.ID, []byte("a-v2"))
		h.srv.UpdateFileRemote(fb.ID, []byte("b-v2"))

		hc.mu.Lock()
		hc.downloadHookFn = func(fileID string) error {
			return fmt.Errorf("network failure on %s", fileID)
		}
		hc.mu.Unlock()

		if err := h.engine.SyncOnce(ctx); err == nil {
			t.Fatalf("expected SyncOnce error on failing downloads")
		}
		assertNoSwapTempFiles(t, h.localRoot)
		if got := h.readLocal(myDriveRel("a.txt")); got != "a-v1" {
			t.Fatalf("a.txt = %q, want restored a-v1", got)
		}
		if got := h.readLocal(myDriveRel("b.txt")); got != "b-v1" {
			t.Fatalf("b.txt = %q, want b-v1", got)
		}
	})

	t.Run("workspace_format_switch_swap_cycle", func(t *testing.T) {
		h, cc := newCountingHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceDownloadOnly
			c.ExportFormat = model.FormatODF
		})
		ctx := context.Background()

		// Under ODF: Workspace Doc "Alpha" -> Alpha.odt; binary file "Alpha.docx" -> Alpha.docx.
		doc := h.srv.AddWorkspaceFile("Alpha", "root", drive.DocMime, map[string][]byte{
			"application/vnd.oasis.opendocument.text":                                 []byte("alpha-odt"),
			"application/vnd.openxmlformats-officedocument.wordprocessingml.document": []byte("alpha-docx-exported"),
		})
		bin := h.srv.AddFile("Alpha.docx", "root",
			"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			[]byte("binary-docx-bytes"))
		h.syncOnce()

		if got := h.readLocal(myDriveRel("Alpha.odt")); got != "alpha-odt" {
			t.Fatalf("initial Alpha.odt = %q", got)
		}
		if got := h.readLocal(myDriveRel("Alpha.docx")); got != "binary-docx-bytes" {
			t.Fatalf("initial Alpha.docx = %q", got)
		}

		// Simultaneously switch Workspace export to OOXML (Alpha -> Alpha.docx) and rename binary Alpha.docx -> Alpha.odt!
		if _, err := h.client.MoveOrRenameFile(ctx, bin.ID, "Alpha.odt", "", ""); err != nil {
			t.Fatalf("rename bin -> Alpha.odt: %v", err)
		}
		cfg := model.Config{
			LocalRoot:           h.localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatOOXML,
			SyncAllMyDrive:      true,
		}
		h.engine.UpdateConfig(cfg)
		cc.reset()
		h.syncOnce()

		if got := h.readLocal(myDriveRel("Alpha.docx")); got != "alpha-docx-exported" {
			t.Fatalf("swapped Alpha.docx = %q, want alpha-docx-exported", got)
		}
		if got := h.readLocal(myDriveRel("Alpha.odt")); got != "binary-docx-bytes" {
			t.Fatalf("swapped Alpha.odt = %q, want binary-docx-bytes", got)
		}
		if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("*conflito*")))); len(m) != 0 {
			t.Fatalf("expected 0 spurious conflict copies on workspace format-switch swap, got %v", m)
		}
		assertNoSwapTempFiles(t, h.localRoot)
		if rf, _ := h.srv.GetStoredFile(doc.ID); rf == nil || rf.Trashed {
			t.Fatalf("expected doc alive")
		}
	})
}

func TestReconcile_ResolveConflictDownloadFailureLeavesLocalIntact(t *testing.T) {
	t.Run("regular_file_conflict_download_failure", func(t *testing.T) {
		h, hc, cc := newHookHarness(t, nil)
		ctx := context.Background()

		f := h.srv.AddFile("nota.txt", "root", "text/plain", []byte("v1"))
		h.syncOnce()

		h.writeLocal(myDriveRel("nota.txt"), "edicao-local-importante")
		h.srv.UpdateFileRemote(f.ID, []byte("edicao-remota"))

		hc.mu.Lock()
		hc.downloadHookFn = func(fileID string) error {
			return &drive.APIError{StatusCode: 500, Message: "internal error"}
		}
		hc.mu.Unlock()

		if err := h.engine.SyncOnce(ctx); err == nil {
			t.Fatalf("expected SyncOnce error on download failure")
		}
		if got := h.readLocal(myDriveRel("nota.txt")); got != "edicao-local-importante" {
			t.Fatalf("nota.txt must stay untouched on download failure, got %q", got)
		}
		if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("*conflito*")))); len(m) != 0 {
			t.Fatalf("expected 0 conflict files created when download failed, got %v", m)
		}
		assertNoSwapTempFiles(t, h.localRoot)

		// Recover network and advance past cooldown -> resolves conflict cleanly without trashing remote.
		hc.mu.Lock()
		hc.downloadHookFn = nil
		hc.mu.Unlock()
		h.advanceTime(2 * time.Minute)
		cc.reset()
		h.syncOnce()

		if cc.trashes != 0 {
			t.Fatalf("expected 0 TrashFile calls on recovery, got %d", cc.trashes)
		}
		if got := h.readLocal(myDriveRel("nota.txt")); got != "edicao-remota" {
			t.Fatalf("nota.txt = %q, want edicao-remota", got)
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("nota (conflito *).txt"))))
		if len(matches) != 1 {
			t.Fatalf("expected 1 conflict copy after recovery, got %v", matches)
		}
	})

	t.Run("workspace_download_only_export_failure_never_trashes_remote", func(t *testing.T) {
		h, hc, cc := newHookHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceDownloadOnly
			c.ExportFormat = model.FormatODF
		})
		ctx := context.Background()

		doc := h.srv.AddWorkspaceFile("Relatorio", "root", drive.DocMime, map[string][]byte{
			"application/vnd.oasis.opendocument.text": []byte("doc-v1"),
		})
		h.syncOnce()

		h.writeLocal(myDriveRel("Relatorio.odt"), "doc-local-edit")

		hc.mu.Lock()
		hc.exportHookFn = func(fileID string) error {
			return &drive.APIError{StatusCode: 500, Message: "export unavailable"}
		}
		hc.mu.Unlock()

		if err := h.engine.SyncOnce(ctx); err == nil {
			t.Fatalf("expected SyncOnce error on transient export failure")
		}
		if got := h.readLocal(myDriveRel("Relatorio.odt")); got != "doc-local-edit" {
			t.Fatalf("Relatorio.odt must stay untouched when export fails, got %q", got)
		}
		if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("*conflito*")))); len(m) != 0 {
			t.Fatalf("expected 0 conflict files when export failed, got %v", m)
		}
		assertNoSwapTempFiles(t, h.localRoot)

		// Next pass when export recovers must NOT treat Relatorio.odt as locally deleted.
		hc.mu.Lock()
		hc.exportHookFn = nil
		hc.mu.Unlock()
		h.advanceTime(2 * time.Minute)
		cc.reset()
		h.syncOnce()

		if cc.trashes != 0 {
			t.Fatalf("expected 0 TrashFile calls, got %d", cc.trashes)
		}
		storedDoc, _ := h.srv.GetStoredFile(doc.ID)
		if storedDoc.Trashed {
			t.Fatalf("Workspace doc must NOT be trashed on Drive")
		}
		if got := h.readLocal(myDriveRel("Relatorio.odt")); got != "doc-v1" {
			t.Fatalf("Relatorio.odt = %q, want doc-v1", got)
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("Relatorio (conflito *).odt"))))
		if len(matches) != 1 {
			t.Fatalf("expected 1 conflict copy preserving doc-local-edit, got %v", matches)
		}
	})
}

func TestReconcile_RemotelyTrashedScopeRootRecreatesLiveFolderForLocalEdits(t *testing.T) {
	h, cc := newCountingHarness(t, func(c *model.Config) {
		c.SyncAllMyDrive = false
		c.SyncRootFiles = false
	})
	ctx := context.Background()

	proj := h.srv.AddFolder("Projetos", "root")
	origPlano := h.srv.AddFile("plano.txt", proj.ID, "text/plain", []byte("plano-v1"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: proj.ID, Name: proj.Name, ParentID: "root", LocalSubdir: "Projetos", Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	// Trash Projetos remotely while user edits plano.txt and creates a new file inside Projetos.
	h.srv.TrashFileRemote(proj.ID)
	h.writeLocal(myDriveRel("Projetos/plano.txt"), "plano-v2-editado")
	h.writeLocal(myDriveRel("Projetos/novo.txt"), "novo-local")

	cc.reset()
	h.syncOnce()

	oldProj, _ := h.srv.GetStoredFile(proj.ID)
	if !oldProj.Trashed {
		t.Fatalf("expected old Projetos (%s) to remain trashed", proj.ID)
	}
	for _, f := range h.srv.ListAllStoredFiles() {
		if f.ID != origPlano.ID && !f.Trashed && len(f.Parents) > 0 && f.Parents[0] == proj.ID {
			t.Fatalf("uploaded file %q landed inside trashed folder %s!", f.Name, proj.ID)
		}
	}

	newProj := h.findRemoteByName("Projetos", false)
	if newProj == nil || newProj.ID == proj.ID || newProj.Trashed {
		t.Fatalf("expected live recreated Projetos folder, got %+v (old=%s)", newProj, proj.ID)
	}
	if len(newProj.Parents) == 0 || newProj.Parents[0] != "root" {
		t.Fatalf("expected recreated Projetos parent=root, got %+v", newProj.Parents)
	}

	uploadedPlano := h.findRemoteInFolder("plano.txt", newProj.ID)
	if uploadedPlano == nil || string(uploadedPlano.Content) != "plano-v2-editado" {
		t.Fatalf("expected plano.txt uploaded into live folder %s, got %+v", newProj.ID, uploadedPlano)
	}
	uploadedNovo := h.findRemoteInFolder("novo.txt", newProj.ID)
	if uploadedNovo == nil || string(uploadedNovo.Content) != "novo-local" {
		t.Fatalf("expected novo.txt uploaded into live folder %s, got %+v", newProj.ID, uploadedNovo)
	}

	selected, err := h.engine.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	if len(selected) != 1 || selected[0].DriveID != newProj.ID {
		t.Fatalf("expected selected_folders updated to live ID %s, got %+v", newProj.ID, selected)
	}

	cc.reset()
	h.syncOnce()
	if cc.creates != 0 || cc.uploads != 0 || cc.downloads != 0 || cc.trashes != 0 {
		t.Fatalf("expected no-op subsequent sync, got creates=%d uploads=%d downloads=%d trashes=%d",
			cc.creates, cc.uploads, cc.downloads, cc.trashes)
	}
}

func TestReconcile_UploadRaceDetectsMidUploadLocalEdit(t *testing.T) {
	t.Run("new_file_edited_mid_upload_reuploads_on_next_pass", func(t *testing.T) {
		h, hc, _ := newHookHarness(t, nil)
		ctx := context.Background()

		rel := myDriveRel("race_new.txt")
		h.writeLocal(rel, "v1-initial")

		hc.mu.Lock()
		hc.uploadHookFn = func(name string) {
			if name == "race_new.txt" {
				h.writeLocal(rel, "v2-edited-mid-upload")
			}
		}
		hc.mu.Unlock()

		h.syncOnce()

		hc.mu.Lock()
		hc.uploadHookFn = nil
		hc.mu.Unlock()

		rem := h.findRemoteByName("race_new.txt", false)
		if rem == nil || string(rem.Content) != "v1-initial" {
			t.Fatalf("expected initial upload v1-initial on Drive, got %+v", rem)
		}
		node, err := h.store.GetNodeByDriveID(ctx, rem.ID)
		if err != nil || node == nil {
			t.Fatalf("GetNodeByDriveID: %v", err)
		}
		v2Sum := fmt.Sprintf("%x", md5.Sum([]byte("v2-edited-mid-upload")))
		if node.LocalMD5 == v2Sum {
			t.Fatalf("baseline must NOT record post-race LocalMD5 %s as synced", v2Sum)
		}

		// Next sync pass must detect v2-edited-mid-upload and update the same DriveID.
		h.syncOnce()
		updated, _ := h.srv.GetStoredFile(rem.ID)
		if string(updated.Content) != "v2-edited-mid-upload" {
			t.Fatalf("expected remote updated to v2-edited-mid-upload, got %q", string(updated.Content))
		}
		if m, _ := filepath.Glob(filepath.Join(h.localRoot, filepath.FromSlash(myDriveRel("*conflito*")))); len(m) != 0 {
			t.Fatalf("expected 0 conflict copies on mid-upload edit, got %v", m)
		}
	})

	t.Run("existing_file_edited_mid_update_reuploads_on_next_pass", func(t *testing.T) {
		h, hc, _ := newHookHarness(t, nil)

		f := h.srv.AddFile("race_edit.txt", "root", "text/plain", []byte("v1"))
		h.syncOnce()

		rel := myDriveRel("race_edit.txt")
		h.writeLocal(rel, "v2-before-upload")

		hc.mu.Lock()
		hc.updateHookFn = func(fileID string) {
			if fileID == f.ID {
				h.writeLocal(rel, "v3-edited-mid-update")
			}
		}
		hc.mu.Unlock()

		h.syncOnce()

		hc.mu.Lock()
		hc.updateHookFn = nil
		hc.mu.Unlock()

		midRemote, _ := h.srv.GetStoredFile(f.ID)
		if string(midRemote.Content) != "v2-before-upload" {
			t.Fatalf("expected v2-before-upload on Drive after first pass, got %q", string(midRemote.Content))
		}

		h.syncOnce()
		finalRemote, _ := h.srv.GetStoredFile(f.ID)
		if string(finalRemote.Content) != "v3-edited-mid-update" {
			t.Fatalf("expected v3-edited-mid-update on Drive after second pass, got %q", string(finalRemote.Content))
		}
	})
}

func TestReconcile_RemotelyTrashedParentScopeAndLiveChildScope(t *testing.T) {
	h, cc := newCountingHarness(t, func(c *model.Config) {
		c.SyncAllMyDrive = false
		c.SyncRootFiles = false
	})
	ctx := context.Background()

	parent := h.srv.AddFolder("Pai", "root")
	child := h.srv.AddFolder("Filho", parent.ID)
	h.srv.AddFile("pai.txt", parent.ID, "text/plain", []byte("pai"))
	h.srv.AddFile("filho.txt", child.ID, "text/plain", []byte("filho"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: parent.ID, Name: parent.Name, ParentID: "root", LocalSubdir: "Pai", Recursive: false},
		{DriveID: child.ID, Name: child.Name, ParentID: parent.ID, LocalSubdir: "Pai/Filho", Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	// Trash Pai remotely, edit both files
	h.srv.TrashFileRemote(parent.ID)
	h.writeLocal(myDriveRel("Pai/pai.txt"), "pai-edit")
	h.writeLocal(myDriveRel("Pai/Filho/filho.txt"), "filho-edit")

	cc.reset()
	h.syncOnce()

	newPai := h.findRemoteByName("Pai", false)
	if newPai == nil || newPai.ID == parent.ID || newPai.Trashed {
		t.Fatalf("expected recreated Pai")
	}
	newFilho := h.findRemoteByName("Filho", false)
	if newFilho == nil || newFilho.Trashed {
		t.Fatalf("expected Filho to be alive")
	}
	if len(newFilho.Parents) == 0 || newFilho.Parents[0] != newPai.ID {
		t.Fatalf("expected Filho reparented to newPai %s, got %v", newPai.ID, newFilho.Parents)
	}
}

func TestReconcile_NestedTrashedAncestorSelectedSubfolder(t *testing.T) {
	assertLiveChainToRoot := func(t *testing.T, h *testHarness, startID string) []*fakedrive.StoredFile {
		t.Helper()
		var chain []*fakedrive.StoredFile
		curID := startID
		seen := make(map[string]bool)
		for hop := 0; hop < 32; hop++ {
			if curID == "root" {
				return chain
			}
			if seen[curID] {
				t.Fatalf("cycle detected in remote chain at %q", curID)
			}
			seen[curID] = true
			f, ok := h.srv.GetStoredFile(curID)
			if !ok {
				t.Fatalf("ancestor %q missing on Drive", curID)
			}
			if f.Trashed {
				t.Fatalf("ancestor %q (%s) must not be trashed", f.Name, f.ID)
			}
			chain = append(chain, f)
			if len(f.Parents) == 0 {
				t.Fatalf("ancestor %q (%s) has no parent (not reachable from root)", f.Name, f.ID)
			}
			curID = f.Parents[0]
		}
		t.Fatalf("chain from %q did not reach root", startID)
		return nil
	}

	countStoredByName := func(h *testHarness, name string, trashed bool) []*fakedrive.StoredFile {
		var out []*fakedrive.StoredFile
		for _, f := range h.srv.ListAllStoredFiles() {
			if f.Name == name && f.Trashed == trashed {
				out = append(out, f)
			}
		}
		return out
	}

	t.Run("live_unselected_ancestors_reuse_existing_parent_without_duplicates", func(t *testing.T) {
		h, cc := newCountingHarness(t, func(c *model.Config) {
			c.SyncAllMyDrive = false
			c.SyncRootFiles = false
		})
		ctx := context.Background()

		grandparent := h.srv.AddFolder("Grandparent", "root")
		parent := h.srv.AddFolder("Parent", grandparent.ID)
		sub := h.srv.AddFolder("Sub", parent.ID)
		origNotes := h.srv.AddFile("notes.txt", sub.ID, "text/plain", []byte("notes-v1"))

		if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
			{DriveID: sub.ID, Name: sub.Name, ParentID: parent.ID, LocalSubdir: "Grandparent/Parent/Sub", Recursive: true},
		}, false); err != nil {
			t.Fatalf("SetSelectedFolders: %v", err)
		}
		h.syncOnce()

		// Only Sub is trashed; unselected Grandparent and Parent remain live.
		h.srv.TrashFileRemote(sub.ID)
		h.writeLocal(myDriveRel("Grandparent/Parent/Sub/notes.txt"), "notes-v2-edited")
		h.writeLocal(myDriveRel("Grandparent/Parent/Sub/new.txt"), "new-local")

		cc.reset()
		h.syncOnce()

		if cc.creates != 1 {
			t.Fatalf("expected exactly 1 folder created (Sub only), got creates=%d", cc.creates)
		}
		if gps := countStoredByName(h, "Grandparent", false); len(gps) != 1 || gps[0].ID != grandparent.ID {
			t.Fatalf("expected single original Grandparent %s (no duplicates), got %+v", grandparent.ID, gps)
		}
		if ps := countStoredByName(h, "Parent", false); len(ps) != 1 || ps[0].ID != parent.ID {
			t.Fatalf("expected single original Parent %s (no duplicates), got %+v", parent.ID, ps)
		}

		newSub := h.findRemoteByName("Sub", false)
		if newSub == nil || newSub.ID == sub.ID || newSub.Trashed {
			t.Fatalf("expected recreated live Sub folder, got %+v (old=%s)", newSub, sub.ID)
		}
		if len(newSub.Parents) == 0 || newSub.Parents[0] != parent.ID {
			t.Fatalf("expected recreated Sub under existing Parent %s, got %+v", parent.ID, newSub.Parents)
		}

		for _, f := range h.srv.ListAllStoredFiles() {
			if f.ID != origNotes.ID && !f.Trashed && len(f.Parents) > 0 && f.Parents[0] == sub.ID {
				t.Fatalf("uploaded file %q landed inside trashed Sub %s!", f.Name, sub.ID)
			}
		}

		upNotes := h.findRemoteInFolder("notes.txt", newSub.ID)
		if upNotes == nil || string(upNotes.Content) != "notes-v2-edited" {
			t.Fatalf("expected notes.txt uploaded to %s, got %+v", newSub.ID, upNotes)
		}
		upNew := h.findRemoteInFolder("new.txt", newSub.ID)
		if upNew == nil || string(upNew.Content) != "new-local" {
			t.Fatalf("expected new.txt uploaded to %s, got %+v", newSub.ID, upNew)
		}

		selected, err := h.engine.GetSelectedFolders(ctx)
		if err != nil {
			t.Fatalf("GetSelectedFolders: %v", err)
		}
		if len(selected) != 1 || selected[0].DriveID != newSub.ID || selected[0].ParentID != parent.ID {
			t.Fatalf("expected selected_folders updated to (%s, parent=%s), got %+v", newSub.ID, parent.ID, selected)
		}

		cc.reset()
		h.syncOnce()
		if cc.creates != 0 || cc.uploads != 0 || cc.downloads != 0 || cc.trashes != 0 {
			t.Fatalf("expected no-op subsequent sync, got creates=%d uploads=%d downloads=%d trashes=%d",
				cc.creates, cc.uploads, cc.downloads, cc.trashes)
		}
	})

	t.Run("trashed_grandparent_with_live_parent_and_trashed_sub", func(t *testing.T) {
		h, cc := newCountingHarness(t, func(c *model.Config) {
			c.SyncAllMyDrive = false
			c.SyncRootFiles = false
		})
		ctx := context.Background()

		grandparent := h.srv.AddFolder("Grandparent", "root")
		parent := h.srv.AddFolder("Parent", grandparent.ID)
		sub := h.srv.AddFolder("Sub", parent.ID)
		origNotes := h.srv.AddFile("notes.txt", sub.ID, "text/plain", []byte("notes-v1"))

		if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
			{DriveID: sub.ID, Name: sub.Name, ParentID: parent.ID, LocalSubdir: "Grandparent/Parent/Sub", Recursive: true},
		}, false); err != nil {
			t.Fatalf("SetSelectedFolders: %v", err)
		}
		h.syncOnce()

		// Grandparent and Sub are trashed; Parent itself still has Trashed=false.
		h.srv.TrashFileRemote(grandparent.ID)
		h.srv.TrashFileRemote(sub.ID)
		h.writeLocal(myDriveRel("Grandparent/Parent/Sub/notes.txt"), "notes-v2-b1")

		cc.reset()
		h.syncOnce()

		newSub := h.findRemoteByName("Sub", false)
		if newSub == nil || newSub.ID == sub.ID || newSub.Trashed {
			t.Fatalf("expected recreated live Sub folder, got %+v (old=%s)", newSub, sub.ID)
		}
		chain := assertLiveChainToRoot(t, h, newSub.ID)
		if len(chain) != 3 {
			t.Fatalf("expected 3-folder chain (Sub -> Parent -> Grandparent), got %d", len(chain))
		}
		liveParent, liveGP := chain[1], chain[2]
		if liveParent.ID == parent.ID || liveParent.Name != "Parent" {
			t.Fatalf("expected new live Parent (not old %s under trashed Grandparent), got %+v", parent.ID, liveParent)
		}
		if liveGP.ID == grandparent.ID || liveGP.Name != "Grandparent" {
			t.Fatalf("expected new live Grandparent (not trashed %s), got %+v", grandparent.ID, liveGP)
		}

		for _, f := range h.srv.ListAllStoredFiles() {
			if f.ID != origNotes.ID && f.ID != parent.ID && !f.Trashed && len(f.Parents) > 0 {
				p := f.Parents[0]
				if p == grandparent.ID || p == parent.ID || p == sub.ID {
					t.Fatalf("created/uploaded item %q (%s) landed under old trashed chain parent %s", f.Name, f.ID, p)
				}
			}
		}

		upNotes := h.findRemoteInFolder("notes.txt", newSub.ID)
		if upNotes == nil || string(upNotes.Content) != "notes-v2-b1" {
			t.Fatalf("expected notes.txt uploaded to %s, got %+v", newSub.ID, upNotes)
		}

		selected, err := h.engine.GetSelectedFolders(ctx)
		if err != nil {
			t.Fatalf("GetSelectedFolders: %v", err)
		}
		if len(selected) != 1 || selected[0].DriveID != newSub.ID || selected[0].ParentID != liveParent.ID {
			t.Fatalf("expected selected_folders updated to (%s, parent=%s), got %+v", newSub.ID, liveParent.ID, selected)
		}

		cc.reset()
		h.syncOnce()
		if cc.creates != 0 || cc.uploads != 0 || cc.downloads != 0 || cc.trashes != 0 {
			t.Fatalf("expected no-op subsequent sync, got creates=%d uploads=%d downloads=%d trashes=%d",
				cc.creates, cc.uploads, cc.downloads, cc.trashes)
		}
	})

	t.Run("trashed_grandparent_only_with_parent_and_sub_untrashed", func(t *testing.T) {
		h, cc := newCountingHarness(t, func(c *model.Config) {
			c.SyncAllMyDrive = false
			c.SyncRootFiles = false
		})
		ctx := context.Background()

		grandparent := h.srv.AddFolder("Grandparent", "root")
		parent := h.srv.AddFolder("Parent", grandparent.ID)
		sub := h.srv.AddFolder("Sub", parent.ID)
		origNotes := h.srv.AddFile("notes.txt", sub.ID, "text/plain", []byte("notes-v1"))

		if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
			{DriveID: sub.ID, Name: sub.Name, ParentID: parent.ID, LocalSubdir: "Grandparent/Parent/Sub", Recursive: true},
		}, false); err != nil {
			t.Fatalf("SetSelectedFolders: %v", err)
		}
		h.syncOnce()

		// Only Grandparent is trashed; Parent and Sub have Trashed=false.
		h.srv.TrashFileRemote(grandparent.ID)
		h.writeLocal(myDriveRel("Grandparent/Parent/Sub/notes.txt"), "notes-v2-b2")
		h.writeLocal(myDriveRel("Grandparent/Parent/Sub/extra.txt"), "extra-b2")

		cc.reset()
		h.syncOnce()

		var newSub *fakedrive.StoredFile
		for _, f := range countStoredByName(h, "Sub", false) {
			if f.ID != sub.ID {
				newSub = f
				break
			}
		}
		if newSub == nil {
			t.Fatalf("expected newly recovered Sub folder outside trashed Grandparent")
		}
		chain := assertLiveChainToRoot(t, h, newSub.ID)
		if len(chain) != 3 {
			t.Fatalf("expected 3-folder chain (Sub -> Parent -> Grandparent), got %d", len(chain))
		}
		liveParent, liveGP := chain[1], chain[2]
		if liveParent.ID == parent.ID || liveGP.ID == grandparent.ID {
			t.Fatalf("expected new live Parent/Grandparent chain, got %+v", chain)
		}

		for _, f := range h.srv.ListAllStoredFiles() {
			if f.ID != origNotes.ID && f.ID != parent.ID && f.ID != sub.ID && !f.Trashed && len(f.Parents) > 0 {
				p := f.Parents[0]
				if p == grandparent.ID || p == parent.ID || p == sub.ID {
					t.Fatalf("created/uploaded item %q (%s) landed under old trashed chain parent %s", f.Name, f.ID, p)
				}
			}
		}

		upNotes := h.findRemoteInFolder("notes.txt", newSub.ID)
		if upNotes == nil || string(upNotes.Content) != "notes-v2-b2" {
			t.Fatalf("expected notes.txt uploaded to %s, got %+v", newSub.ID, upNotes)
		}
		upExtra := h.findRemoteInFolder("extra.txt", newSub.ID)
		if upExtra == nil || string(upExtra.Content) != "extra-b2" {
			t.Fatalf("expected extra.txt uploaded to %s, got %+v", newSub.ID, upExtra)
		}

		selected, err := h.engine.GetSelectedFolders(ctx)
		if err != nil {
			t.Fatalf("GetSelectedFolders: %v", err)
		}
		if len(selected) != 1 || selected[0].DriveID != newSub.ID || selected[0].ParentID != liveParent.ID {
			t.Fatalf("expected selected_folders updated to (%s, parent=%s), got %+v", newSub.ID, liveParent.ID, selected)
		}

		cc.reset()
		h.syncOnce()
		if cc.creates != 0 || cc.uploads != 0 || cc.downloads != 0 || cc.trashes != 0 {
			t.Fatalf("expected no-op subsequent sync, got creates=%d uploads=%d downloads=%d trashes=%d",
				cc.creates, cc.uploads, cc.downloads, cc.trashes)
		}
	})

	t.Run("live_grandparent_with_trashed_parent_and_trashed_sub", func(t *testing.T) {
		h, cc := newCountingHarness(t, func(c *model.Config) {
			c.SyncAllMyDrive = false
			c.SyncRootFiles = false
		})
		ctx := context.Background()

		grandparent := h.srv.AddFolder("Grandparent", "root")
		parent := h.srv.AddFolder("Parent", grandparent.ID)
		sub := h.srv.AddFolder("Sub", parent.ID)
		h.srv.AddFile("notes.txt", sub.ID, "text/plain", []byte("notes-v1"))

		if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
			{DriveID: sub.ID, Name: sub.Name, ParentID: parent.ID, LocalSubdir: "Grandparent/Parent/Sub", Recursive: true},
		}, false); err != nil {
			t.Fatalf("SetSelectedFolders: %v", err)
		}
		h.syncOnce()

		// Grandparent stays live; Parent and Sub are trashed.
		h.srv.TrashFileRemote(parent.ID)
		h.srv.TrashFileRemote(sub.ID)
		h.writeLocal(myDriveRel("Grandparent/Parent/Sub/notes.txt"), "notes-v2-b3")

		cc.reset()
		h.syncOnce()

		if gps := countStoredByName(h, "Grandparent", false); len(gps) != 1 || gps[0].ID != grandparent.ID {
			t.Fatalf("expected single existing Grandparent %s (no duplicates), got %+v", grandparent.ID, gps)
		}
		newSub := h.findRemoteByName("Sub", false)
		if newSub == nil || newSub.ID == sub.ID || newSub.Trashed {
			t.Fatalf("expected recreated live Sub folder, got %+v", newSub)
		}
		chain := assertLiveChainToRoot(t, h, newSub.ID)
		if len(chain) != 3 || chain[2].ID != grandparent.ID || chain[1].ID == parent.ID {
			t.Fatalf("expected chain (newSub -> newParent -> existingGrandparent %s), got %+v", grandparent.ID, chain)
		}
		upNotes := h.findRemoteInFolder("notes.txt", newSub.ID)
		if upNotes == nil || string(upNotes.Content) != "notes-v2-b3" {
			t.Fatalf("expected notes.txt uploaded to %s, got %+v", newSub.ID, upNotes)
		}

		cc.reset()
		h.syncOnce()
		if cc.creates != 0 || cc.uploads != 0 || cc.downloads != 0 || cc.trashes != 0 {
			t.Fatalf("expected no-op subsequent sync, got creates=%d uploads=%d downloads=%d trashes=%d",
				cc.creates, cc.uploads, cc.downloads, cc.trashes)
		}
	})
}
