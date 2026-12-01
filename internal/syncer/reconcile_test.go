package syncer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
	"github.com/ronoaldo/driveway/internal/syncer"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

type testHarness struct {
	t         *testing.T
	srv       *fakedrive.Server
	client    drive.Client
	store     *store.Store
	localRoot string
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
		trashHome: trashHome,
		now:       time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC),
	}

	h.engine = syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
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
	abs := filepath.Join(h.localRoot, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		h.t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(data), 0o644); err != nil {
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

	// Select Documentos, Familia (shared), and AtalhoProjetos (passing shortcut ID directly to test resolution)
	err = h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: docs.ID, Name: "Documentos", LocalSubdir: "Documentos"},
		{DriveID: shared.ID, Name: "Familia", IsShared: true, LocalSubdir: "Compartilhados/Familia"},
		{DriveID: sc.ID, Name: "AtalhoProjetos", LocalSubdir: "AtalhoProjetos"},
	}, false)
	if err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}

	h.syncOnce()

	// Verify selected folders + shortcuts + shared synced cleanly without cycle loop!
	if got := h.readLocal("Documentos/nota.txt"); got != "conteudo nota" {
		t.Fatalf("Documentos/nota.txt = %q", got)
	}
	if got := h.readLocal("Documentos/AtalhoSub/sub.txt"); got != "sub conteudo" {
		t.Fatalf("Documentos/AtalhoSub/sub.txt = %q", got)
	}
	if got := h.readLocal("Compartilhados/Familia/foto.txt"); got != "foto familia" {
		t.Fatalf("Compartilhados/Familia/foto.txt = %q", got)
	}
	if got := h.readLocal("AtalhoProjetos/plano.txt"); got != "plano secreto" {
		t.Fatalf("AtalhoProjetos/plano.txt = %q", got)
	}
	h.assertNotExists("NaoSelecionada/ignorado.txt")
	h.assertNotExists("NaoSelecionada")

	// Deselect Documentos with trashUnselected=false -> keep local files, stop syncing!
	err = h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: shared.ID, Name: "Familia", IsShared: true, LocalSubdir: "Compartilhados/Familia"},
		{DriveID: sc.ID, Name: "AtalhoProjetos", LocalSubdir: "AtalhoProjetos"},
	}, false)
	if err != nil {
		t.Fatalf("deselect Documentos: %v", err)
	}

	// Local files remain untouched
	if got := h.readLocal("Documentos/nota.txt"); got != "conteudo nota" {
		t.Fatalf("expected deselected local file to stay untouched, got %q", got)
	}
	// Baseline nodes for Documentos must be gone
	if node, _ := h.store.GetNodeByPath(ctx, "Documentos/nota.txt"); node != nil {
		t.Fatalf("expected baseline node for Documentos/nota.txt to be deleted")
	}

	// Remote addition inside deselected Documentos must NOT be downloaded
	h.srv.AddFile("nova_nota.txt", docs.ID, "text/plain", []byte("nao sincronizar"))
	h.syncOnce()
	h.assertNotExists("Documentos/nova_nota.txt")

	// Deselect Familia with trashUnselected=true -> move local folder to FreeDesktop Trash!
	err = h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: sc.ID, Name: "AtalhoProjetos", LocalSubdir: "AtalhoProjetos"},
	}, true)
	if err != nil {
		t.Fatalf("deselect Familia with trash: %v", err)
	}
	h.assertNotExists("Compartilhados/Familia")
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
	h.writeLocal(".~lock.planilha.ods#", "lock")
	h.writeLocal("draft.tmp", "temp")
	h.writeLocal(".drivewayignore", "*.bak\n")
	h.writeLocal("backup.bak", "ignored by .drivewayignore")

	// Local create subfolder + file
	h.writeLocal("Trabalho/relatorio.txt", "versao 1")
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
	if err := os.Chtimes(filepath.Join(h.localRoot, "Trabalho", "relatorio.txt"), future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	h.syncOnce()
	if pc := h.srv.PatchCount(rem.ID); pc != 0 {
		t.Fatalf("expected 0 patches for mtime-only touch, got %d", pc)
	}

	// Local edit -> PATCH existing file ID
	h.writeLocal("Trabalho/relatorio.txt", "versao 2 editada")
	h.syncOnce()
	updated, ok := h.srv.GetStoredFile(rem.ID)
	if !ok || string(updated.Content) != "versao 2 editada" {
		t.Fatalf("expected updated content on same Drive ID %s, got %+v", rem.ID, updated)
	}
	if pc := h.srv.PatchCount(rem.ID); pc != 1 {
		t.Fatalf("expected 1 patch, got %d", pc)
	}

	// Local rename + move to another folder -> MoveOrRenameFile (same Drive ID!)
	h.writeLocal("Arquivo/.keep", "keep")
	h.syncOnce()
	oldAbs := filepath.Join(h.localRoot, "Trabalho", "relatorio.txt")
	newAbs := filepath.Join(h.localRoot, "Arquivo", "relatorio_final.txt")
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

	if got := h.readLocal("Arquivo/relatorio_final.txt"); got != "versao 3 remota" {
		t.Fatalf("expected remote edit synced locally, got %q", got)
	}
	if got := h.readLocal("Arquivo/remoto_novo.txt"); got != "vindo da nuvem" {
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

		if got := h.readLocal("Orcamento.ods"); got != "ODS-v1" {
			t.Fatalf("Orcamento.ods = %q", got)
		}
		if got := h.readLocal("Diagrama.svg"); got != "<svg>v1</svg>" {
			t.Fatalf("Diagrama.svg = %q", got)
		}

		// Edit Sheet locally -> MUST patch the SAME Drive file ID!
		h.writeLocal("Orcamento.ods", "ODS-editado-localmente")
		// Edit Drawing locally -> Drawings are NOT bidirectional, so Drive MUST NOT be patched and local edit preserved!
		h.writeLocal("Diagrama.svg", "<svg>local-edit</svg>")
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
		if got := h.readLocal("Diagrama.svg"); got != "<svg>v1</svg>" {
			t.Fatalf("expected original Diagrama.svg restored, got %q", got)
		}
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, "Diagrama (edição local *).svg"))
		if len(matches) != 1 {
			t.Fatalf("expected local edit backup for drawing, got %v", matches)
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
		if got := h.readLocal("Financeiro.ods"); got != "ODS-original" {
			t.Fatalf("Financeiro.ods = %q", got)
		}

		// User edits Financeiro.ods locally in download_only mode
		h.writeLocal("Financeiro.ods", "ODS-modificado-usuario")
		h.syncOnce()

		// Drive MUST NOT be patched
		if pc := h.srv.PatchCount(sheet.ID); pc != 0 {
			t.Fatalf("expected 0 patches on Drive in download_only mode, got %d", pc)
		}
		// Original exported content is restored at canonical path
		if got := h.readLocal("Financeiro.ods"); got != "ODS-original" {
			t.Fatalf("Financeiro.ods = %q, want ODS-original", got)
		}
		// User's edit is safely preserved as "(edição local ...)"
		matches, _ := filepath.Glob(filepath.Join(h.localRoot, "Financeiro (edição local *).ods"))
		if len(matches) != 1 {
			t.Fatalf("expected 1 local edit copy, got %v", matches)
		}
		saved, _ := os.ReadFile(matches[0])
		if string(saved) != "ODS-modificado-usuario" {
			t.Fatalf("saved local edit = %q", string(saved))
		}

		// Verify warning activity recorded
		activities, _ := h.store.ListRecentActivity(context.Background(), 10)
		var sawWarning bool
		for _, a := range activities {
			if a.Action == "warning" && a.Path == "Financeiro.ods" {
				sawWarning = true
			}
		}
		if !sawWarning {
			t.Fatalf("expected warning activity for download_only local edit, got %+v", activities)
		}
	})

	t.Run("shortcut_mode_writes_desktop_file", func(t *testing.T) {
		h := newHarness(t, func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceShortcut
		})

		doc := h.srv.AddWorkspaceFile("Ata Reuniao", "root", drive.DocMime, nil)
		h.syncOnce()

		raw := h.readLocal("Ata Reuniao.desktop")
		gotURL := drive.ParseDesktopShortcutURL([]byte(raw))
		if gotURL != doc.WebViewLink || gotURL == "" {
			t.Fatalf("desktop URL = %q, want %q (raw=%q)", gotURL, doc.WebViewLink, raw)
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

		h.assertNotExists("IgnoradoDoc.odt")
		h.assertNotExists("IgnoradoDoc.desktop")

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
		if got := h.readLocal("IgnoradoDoc.odt"); got != "doc-data" {
			t.Fatalf("IgnoradoDoc.odt = %q", got)
		}

		cfg.WorkspaceMode = model.WorkspaceIgnore
		h.engine.UpdateConfig(cfg)
		h.syncOnce()
		if got := h.readLocal("IgnoradoDoc.odt"); got != "doc-data" {
			t.Fatalf("switching to WorkspaceIgnore must not delete local file, got %q", got)
		}
	})
}

func TestSimultaneousConflictPreservesBothVersions(t *testing.T) {
	h := newHarness(t, nil)

	f := h.srv.AddFile("contrato.txt", "root", "text/plain", []byte("versao inicial"))
	h.syncOnce()
	if got := h.readLocal("contrato.txt"); got != "versao inicial" {
		t.Fatalf("initial contrato.txt = %q", got)
	}

	// Simultaneous local and remote edits!
	h.writeLocal("contrato.txt", "edicao local concorrente")
	h.srv.UpdateFileRemote(f.ID, []byte("edicao remota concorrente"))
	h.syncOnce()

	// Canonical local path gets remote version
	if got := h.readLocal("contrato.txt"); got != "edicao remota concorrente" {
		t.Fatalf("contrato.txt = %q, want remote version", got)
	}

	// Local conflict copy exists with local edits
	matches, _ := filepath.Glob(filepath.Join(h.localRoot, "contrato (conflito *).txt"))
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
		if a.Action == "conflict" && a.Path == "contrato.txt" {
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
	if err := os.Remove(filepath.Join(h.localRoot, "apagar_local.txt")); err != nil {
		t.Fatalf("remove apagar_local.txt: %v", err)
	}

	// 2. Trash remotely (local unchanged) -> move local to FreeDesktop Trash
	h.srv.TrashFileRemote(fRemoteDel.ID)

	// 3. Delete locally + edit remotely -> restore remote locally!
	if err := os.Remove(filepath.Join(h.localRoot, "conflito_del_local.txt")); err != nil {
		t.Fatalf("remove conflito_del_local.txt: %v", err)
	}
	h.srv.UpdateFileRemote(fLocalDelRemoteEdit.ID, []byte("c2-remoto-salvo"))

	// 4. Trash remotely + edit locally -> re-upload local edit to Drive!
	h.srv.TrashFileRemote(fRemoteDelLocalEdit.ID)
	h.writeLocal("conflito_del_remoto.txt", "d2-local-salvo")

	h.syncOnce()

	// Verify 1: Drive file is trashed
	sf1, _ := h.srv.GetStoredFile(fLocalDel.ID)
	if !sf1.Trashed {
		t.Fatalf("expected apagar_local.txt to be trashed in Drive")
	}

	// Verify 2: Local file moved to FreeDesktop Trash
	h.assertNotExists("apagar_remoto.txt")
	h.assertTrashContains("apagar_remoto.txt")

	// Verify 3: Remote edit restored locally
	if got := h.readLocal("conflito_del_local.txt"); got != "c2-remoto-salvo" {
		t.Fatalf("expected remote edit restored locally, got %q", got)
	}

	// Verify 4: Local edit re-uploaded as new file in Drive
	if got := h.readLocal("conflito_del_remoto.txt"); got != "d2-local-salvo" {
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
	if err := os.RemoveAll(filepath.Join(h.localRoot, "PastaLocalDel")); err != nil {
		t.Fatalf("remove PastaLocalDel: %v", err)
	}
	// Trash dirB remotely -> moved to FreeDesktop Trash locally
	h.srv.TrashFileRemote(dirB.ID)
	// Trash dirC remotely BUT edit c.txt locally -> preserved & re-uploaded!
	h.srv.TrashFileRemote(dirC.ID)
	h.writeLocal("PastaRemoteDelLocalEdit/c.txt", "ccc-editado")

	h.syncOnce()

	remA, _ := h.srv.GetStoredFile(dirA.ID)
	if !remA.Trashed {
		t.Fatalf("expected PastaLocalDel to be trashed remotely")
	}

	h.assertNotExists("PastaRemoteDel")
	h.assertTrashContains("PastaRemoteDel")

	if got := h.readLocal("PastaRemoteDelLocalEdit/c.txt"); got != "ccc-editado" {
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
	h.writeLocal("igual.txt", "mesmo conteudo")

	h.srv.AddFile("diferente.txt", "root", "text/plain", []byte("conteudo remoto"))
	h.writeLocal("diferente.txt", "conteudo local")

	// Folder & file that will be renamed remotely.
	dir := h.srv.AddFolder("AntigaPasta", "root")
	rf := h.srv.AddFile("antigo.txt", dir.ID, "text/plain", []byte("dados"))

	// Bidirectional workspace sheet for remote edit test.
	sheet := h.srv.AddWorkspaceFile("Metas", "root", drive.SheetMime, map[string][]byte{
		"application/vnd.oasis.opendocument.spreadsheet": []byte("ods-v1"),
	})

	h.syncOnce()

	// igual.txt adopted with zero conflict files
	if got := h.readLocal("igual.txt"); got != "mesmo conteudo" {
		t.Fatalf("igual.txt = %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(h.localRoot, "igual (conflito *).txt")); len(m) != 0 {
		t.Fatalf("expected no conflict copy for identical files, got %v", m)
	}

	// diferente.txt produced a conflict copy preserving both
	if got := h.readLocal("diferente.txt"); got != "conteudo remoto" {
		t.Fatalf("diferente.txt = %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(h.localRoot, "diferente (conflito *).txt")); len(m) != 1 {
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

	h.assertNotExists("AntigaPasta")
	if got := h.readLocal("NovaPasta/novo.txt"); got != "dados" {
		t.Fatalf("NovaPasta/novo.txt = %q", got)
	}
	if got := h.readLocal("Metas.ods"); got != "ods-v2-remoto" {
		t.Fatalf("Metas.ods = %q", got)
	}
}
