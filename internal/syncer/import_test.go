package syncer_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
	"github.com/ronoaldo/driveway/internal/syncer"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

type importCountingClient struct {
	drive.Client
	downloads atomic.Int32
	uploads   atomic.Int32
	exports   atomic.Int32

	mu              sync.Mutex
	downloadedFiles []string
	listedFolders   []string
}

func (c *importCountingClient) ListFolderChildren(ctx context.Context, folderID string) ([]drive.RemoteFile, error) {
	c.mu.Lock()
	c.listedFolders = append(c.listedFolders, folderID)
	c.mu.Unlock()
	return c.Client.ListFolderChildren(ctx, folderID)
}

func (c *importCountingClient) DownloadFile(ctx context.Context, fileID string, w io.Writer) error {
	c.downloads.Add(1)
	c.mu.Lock()
	c.downloadedFiles = append(c.downloadedFiles, fileID)
	c.mu.Unlock()
	return c.Client.DownloadFile(ctx, fileID, w)
}

func (c *importCountingClient) UploadNewFile(ctx context.Context, name, parentID, mimeType, description string, r io.Reader, size int64) (*drive.RemoteFile, error) {
	c.uploads.Add(1)
	return c.Client.UploadNewFile(ctx, name, parentID, mimeType, description, r, size)
}

func (c *importCountingClient) ExportFile(ctx context.Context, fileID, exportMime string, w io.Writer) error {
	c.exports.Add(1)
	return c.Client.ExportFile(ctx, fileID, exportMime, w)
}

func setupImportTestEnv(t *testing.T, workspaceMode model.WorkspaceMode, exportFmt model.ExportFormat, syncAll bool) (
	*fakedrive.Server,
	*importCountingClient,
	*store.Store,
	*syncer.Engine,
	string,
	string,
) {
	t.Helper()
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)
	srv.SetAccountEmail("migra@example.com")

	rawClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &importCountingClient{Client: rawClient}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	localRoot := t.TempDir()
	trashHome := t.TempDir()

	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 360,
			WorkspaceMode:       workspaceMode,
			ExportFormat:        exportFmt,
			SyncAllMyDrive:      syncAll,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: trashHome,
		Debounce:      30 * time.Millisecond,
	})
	eng.SetDriveClient(client, "migra@example.com")

	return srv, client, st, eng, localRoot, trashHome
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestEngineImportLocal_DryRunApplyAndSyncNoRedownload(t *testing.T) {
	srv, client, st, eng, localRoot, trashHome := setupImportTestEnv(t, model.WorkspaceDownloadOnly, model.FormatODF, false)
	ctx := context.Background()

	// Remote folder "Projetos" containing:
	// - foto.jpg (not yet in localRoot)
	// - sub/manual.pdf (already present identically in localRoot)
	// - falta.bin (only on Drive -> must be downloaded on sync)
	// - Ata (Google Doc -> Insync has Ata.docx & Ata.gddoc; Driveway must export Ata.odt)
	proj := srv.AddFolder("Projetos", "root")
	sub := srv.AddFolder("sub", proj.ID)
	fFoto := srv.AddFile("foto.jpg", proj.ID, "image/jpeg", []byte("jpeg-payload-12345"))
	fManual := srv.AddFile("manual.pdf", sub.ID, "application/pdf", []byte("pdf-payload-99999"))
	fFalta := srv.AddFile("falta.bin", proj.ID, "application/octet-stream", []byte("remote-only-bytes"))
	fAta := srv.AddWorkspaceFile("Ata", proj.ID, drive.DocMime, map[string][]byte{
		"application/vnd.oasis.opendocument.text": []byte("odt-exported-from-drive"),
	})

	// Seed already-synced copy of manual.pdf inside localRoot (and select nothing yet or pre-seed file).
	existingManual := filepath.Join(localRoot, "migra@example.com", "Drive", "Projetos", "sub", "manual.pdf")
	writeTestFile(t, existingManual, []byte("pdf-payload-99999"))

	// Seed Insync source directory.
	insyncDir := t.TempDir()
	writeTestFile(t, filepath.Join(insyncDir, "foto.jpg"), []byte("jpeg-payload-12345"))
	writeTestFile(t, filepath.Join(insyncDir, "sub", "manual.pdf"), []byte("pdf-payload-99999"))
	writeTestFile(t, filepath.Join(insyncDir, "Ata.docx"), []byte("insync-old-docx-export"))
	writeTestFile(t, filepath.Join(insyncDir, "Ata.gddoc"), []byte(`{"url":"https://docs.google.com"}`))
	writeTestFile(t, filepath.Join(insyncDir, "diverge.txt"), []byte("local-edit"))
	// Add diverge.txt on Drive with different content.
	srv.AddFile("diverge.txt", proj.ID, "text/plain", []byte("remote-different"))
	writeTestFile(t, filepath.Join(insyncDir, "so-local", "rascunho.txt"), []byte("untracked"))

	// Local-only empty dir must NOT be removed; matched-and-emptied dir ("sub") WILL be removed.
	localEmpty := filepath.Join(insyncDir, "vazia-nao-remota")
	if err := os.MkdirAll(localEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink inside Insync source must be skipped cleanly.
	if err := os.Symlink(filepath.Join(insyncDir, "foto.jpg"), filepath.Join(insyncDir, "atalho-sym")); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run: must make zero filesystem or DB changes.
	dryReport, err := eng.ImportLocal(ctx, model.ImportRequest{
		SourceDir:      insyncDir,
		TargetPath:     "Projetos",
		Apply:          false,
		SelectFolder:   true,
		CleanEmptyDirs: true,
	})
	if err != nil {
		t.Fatalf("dry-run ImportLocal: %v", err)
	}
	if dryReport.Applied || dryReport.MovedCount != 1 || dryReport.TrashedDuplicateCount != 1 ||
		dryReport.WorkspaceIgnoredCount != 2 || dryReport.ChecksumMismatchCount != 1 ||
		dryReport.LocalOnlyCount != 1 || dryReport.SymlinkSkippedCount != 1 {
		t.Fatalf("unexpected dry-run report: %+v", dryReport)
	}
	if _, err := os.Stat(filepath.Join(insyncDir, "foto.jpg")); err != nil {
		t.Fatalf("dry-run must not move foto.jpg: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "migra@example.com", "Drive", "Projetos", "foto.jpg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run must not write into localRoot")
	}

	// 2. Apply import.
	applyReport, err := eng.ImportLocal(ctx, model.ImportRequest{
		SourceDir:      insyncDir,
		TargetPath:     "Projetos",
		Apply:          true,
		SelectFolder:   true,
		CleanEmptyDirs: true,
	})
	if err != nil {
		t.Fatalf("apply ImportLocal: %v", err)
	}
	if !applyReport.Applied || !applyReport.FolderSelected || !applyReport.SyncTriggered ||
		applyReport.MovedCount != 1 || applyReport.TrashedDuplicateCount != 1 ||
		applyReport.TrashedWorkspaceCount != 2 || applyReport.ChecksumMismatchCount != 1 ||
		applyReport.LocalOnlyCount != 1 || applyReport.SymlinkSkippedCount != 1 ||
		applyReport.CleanedEmptyDirCount != 1 {
		t.Fatalf("unexpected apply report: %+v", applyReport)
	}

	// foto.jpg moved into localRoot and removed from Insync.
	dstFoto := filepath.Join(localRoot, "migra@example.com", "Drive", "Projetos", "foto.jpg")
	if data, err := os.ReadFile(dstFoto); err != nil || string(data) != "jpeg-payload-12345" {
		t.Fatalf("moved foto.jpg = %q, err=%v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(insyncDir, "foto.jpg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected Insync foto.jpg removed after move")
	}

	// Duplicate manual.pdf, Ata.docx, and Ata.gddoc moved to XDG Trash.
	for _, trashed := range []string{"manual.pdf", "Ata.docx", "Ata.gddoc"} {
		if _, err := os.Lstat(filepath.Join(trashHome, "Trash", "files", trashed)); err != nil {
			t.Fatalf("expected %s in Trash/files: %v", trashed, err)
		}
	}

	// "sub" became empty and was removed; local-only empty dir and remaining files are untouched.
	if _, err := os.Lstat(filepath.Join(insyncDir, "sub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected emptied sub/ removed, got err=%v", err)
	}
	if _, err := os.Stat(localEmpty); err != nil {
		t.Fatalf("expected unrelated local empty dir kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(insyncDir, "diverge.txt")); err != nil {
		t.Fatalf("expected divergent file kept in source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(insyncDir, "so-local", "rascunho.txt")); err != nil {
		t.Fatalf("expected local-only file kept in source: %v", err)
	}

	// Baseline sync_nodes populated for foto.jpg and manual.pdf.
	for _, id := range []string{fFoto.ID, fManual.ID} {
		n, err := st.GetNodeByDriveID(ctx, id)
		if err != nil || n == nil {
			t.Fatalf("expected SyncNode for %s, node=%v err=%v", id, n, err)
		}
		if n.LocalMD5 == "" || n.LocalMD5 != n.RemoteMD5 {
			t.Fatalf("unexpected node MD5s for %s: %+v", id, n)
		}
	}

	// 3. Run SyncOnce: must NOT re-download foto.jpg or manual.pdf, must NOT upload anything,
	//    must download falta.bin & diverge.txt and export Ata.odt cleanly!
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce after import: %v", err)
	}
	if got := client.uploads.Load(); got != 0 {
		t.Fatalf("expected 0 uploads after import, got %d", got)
	}
	if got := client.exports.Load(); got != 1 {
		t.Fatalf("expected 1 Workspace export (Ata.odt), got %d", got)
	}
	if got := client.downloads.Load(); got != 2 {
		t.Fatalf("expected 2 downloads (falta.bin + diverge.txt), got %d (files=%v)", got, client.downloadedFiles)
	}
	for _, dlID := range client.downloadedFiles {
		if dlID == fFoto.ID || dlID == fManual.ID {
			t.Fatalf("imported binary %s should NOT be downloaded!", dlID)
		}
	}

	if data, err := os.ReadFile(filepath.Join(localRoot, "migra@example.com", "Drive", "Projetos", "falta.bin")); err != nil || string(data) != "remote-only-bytes" {
		t.Fatalf("expected falta.bin downloaded: err=%v data=%q", err, data)
	}
	if data, err := os.ReadFile(filepath.Join(localRoot, "migra@example.com", "Drive", "Projetos", "Ata.odt")); err != nil || string(data) != "odt-exported-from-drive" {
		t.Fatalf("expected Ata.odt exported: err=%v data=%q", err, data)
	}
	if n, err := st.GetNodeByDriveID(ctx, fFalta.ID); err != nil || n == nil {
		t.Fatalf("expected SyncNode for falta.bin: node=%v err=%v", n, err)
	}
	if n, err := st.GetNodeByDriveID(ctx, fAta.ID); err != nil || n == nil {
		t.Fatalf("expected SyncNode for Ata: node=%v err=%v", n, err)
	}
}

func TestEngineImportLocal_ResumeAfterInterruption(t *testing.T) {
	srv, client, st, eng, localRoot, _ := setupImportTestEnv(t, model.WorkspaceShortcut, model.FormatODF, false)

	proj := srv.AddFolder("Backup", "root")
	f1 := srv.AddFile("a.bin", proj.ID, "application/octet-stream", []byte("alpha-1"))
	f2 := srv.AddFile("b.bin", proj.ID, "application/octet-stream", []byte("bravo-2"))

	insyncDir := t.TempDir()
	writeTestFile(t, filepath.Join(insyncDir, "a.bin"), []byte("alpha-1"))
	writeTestFile(t, filepath.Join(insyncDir, "b.bin"), []byte("bravo-2"))

	// Cancel context right after the first file is saved to store? We can simulate
	// cancellation cleanly by cancelling via a custom wrapper on Drive/Store or pre-cancelling:
	// Here let's test pre-cancelled context AND partial state resume:
	// First run cancels via a cancellable client on second hash? Simpler: move a.bin directly or
	// wrap client? Actually let's test partial state where a.bin was moved + recorded, b.bin wasn't,
	// AND test ctx.Canceled mid-walk!
	cancelCtx, cancel := context.WithCancel(context.Background())
	// Cancel immediately when buildRemoteTree starts? Wait: let's cancel via a wrapper on Download/List or
	// test that cancelling ctx right before walk (after GetFile) returns Cancelled=true safely.
	cancel()
	if _, err := eng.ImportLocal(cancelCtx, model.ImportRequest{
		SourceDir: insyncDir,
		FolderID:  proj.ID,
		Apply:     true,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on pre-cancelled context, got %v", err)
	}

	// Simulate an interrupted import where a.bin was already moved to localRoot (even without SyncNode yet!)
	// while b.bin is still in insyncDir (or both a.bin and b.bin existed when interrupted right after rename).
	dstA := filepath.Join(localRoot, "migra@example.com", "Drive", "Backup", "a.bin")
	writeTestFile(t, dstA, []byte("alpha-1"))

	// Resume by running the exact same command again!
	resumed, err := eng.ImportLocal(context.Background(), model.ImportRequest{
		SourceDir:      insyncDir,
		FolderID:       proj.ID,
		Apply:          true,
		SelectFolder:   true,
		CleanEmptyDirs: true,
	})
	if err != nil {
		t.Fatalf("resume ImportLocal: %v", err)
	}
	if resumed.TrashedDuplicateCount != 1 || resumed.MovedCount != 1 || !resumed.FolderSelected {
		t.Fatalf("unexpected resumed report: %+v", resumed)
	}

	for _, id := range []string{f1.ID, f2.ID} {
		if n, err := st.GetNodeByDriveID(context.Background(), id); err != nil || n == nil {
			t.Fatalf("expected SyncNode for %s after resume: node=%v err=%v", id, n, err)
		}
	}
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce after resume: %v", err)
	}
	if client.downloads.Load() != 0 || client.uploads.Load() != 0 {
		t.Fatalf("expected 0 downloads and 0 uploads after resumed import, got dl=%d up=%d",
			client.downloads.Load(), client.uploads.Load())
	}
}

func TestEngineImportLocal_ValidationGuards(t *testing.T) {
	_, _, _, eng, localRoot, _ := setupImportTestEnv(t, model.WorkspaceDownloadOnly, model.FormatODF, false)
	ctx := context.Background()

	// Source == LocalRoot must be rejected.
	if _, err := eng.ImportLocal(ctx, model.ImportRequest{SourceDir: localRoot}); err == nil {
		t.Fatal("expected error when SourceDir == LocalRoot")
	}

	// Source inside LocalRoot must be rejected.
	inside := filepath.Join(localRoot, "sub")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ImportLocal(ctx, model.ImportRequest{SourceDir: inside}); err == nil {
		t.Fatal("expected error when SourceDir is inside LocalRoot")
	}

	// Symlink SourceDir must be rejected.
	realDir := t.TempDir()
	symSrc := filepath.Join(t.TempDir(), "sym-src")
	if err := os.Symlink(realDir, symSrc); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ImportLocal(ctx, model.ImportRequest{SourceDir: symSrc}); err == nil {
		t.Fatal("expected error when SourceDir is a symlink")
	}

	// Unknown remote folder returns clean error.
	if _, err := eng.ImportLocal(ctx, model.ImportRequest{
		SourceDir:  realDir,
		TargetPath: "NaoExiste",
	}); err == nil || !strings.Contains(err.Error(), "não encontrada") {
		t.Fatalf("expected not-found error for unknown remote folder, got %v", err)
	}
}

func TestEngineImportLocal_RootAndSharedFolder(t *testing.T) {
	srv, client, _, eng, localRoot, _ := setupImportTestEnv(t, model.WorkspaceShortcut, model.FormatODF, false)
	ctx := context.Background()

	// My Drive root file + Shared folder file.
	srv.AddFile("raiz.bin", "root", "application/octet-stream", []byte("root-bytes"))
	sharedDir := srv.AddSharedFolder("Equipe")
	srv.AddFile("ata.bin", sharedDir.ID, "application/octet-stream", []byte("shared-bytes"))

	rootSrc := t.TempDir()
	writeTestFile(t, filepath.Join(rootSrc, "raiz.bin"), []byte("root-bytes"))

	rootRep, err := eng.ImportLocal(ctx, model.ImportRequest{
		SourceDir:    rootSrc,
		TargetPath:   "/",
		Apply:        true,
		SelectFolder: true,
	})
	if err != nil {
		t.Fatalf("import root: %v", err)
	}
	if rootRep.MovedCount != 1 || rootRep.FolderSelected || len(rootRep.Warnings) == 0 {
		t.Fatalf("unexpected root import report: %+v", rootRep)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "migra@example.com", "Drive", "raiz.bin")); err != nil {
		t.Fatalf("expected raiz.bin moved to Drive root: %v", err)
	}

	sharedSrc := t.TempDir()
	writeTestFile(t, filepath.Join(sharedSrc, "ata.bin"), []byte("shared-bytes"))

	sharedRep, err := eng.ImportLocal(ctx, model.ImportRequest{
		SourceDir:    sharedSrc,
		TargetPath:   "Shared/Equipe",
		Apply:        true,
		SelectFolder: true,
	})
	if err != nil {
		t.Fatalf("import shared folder: %v", err)
	}
	if sharedRep.MovedCount != 1 || !sharedRep.FolderSelected {
		t.Fatalf("unexpected shared import report: %+v", sharedRep)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "migra@example.com", "Shared", "Equipe", "ata.bin")); err != nil {
		t.Fatalf("expected ata.bin moved to Shared/Equipe: %v", err)
	}

	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce after root+shared import: %v", err)
	}
	if client.downloads.Load() != 0 || client.uploads.Load() != 0 {
		t.Fatalf("expected 0 downloads and 0 uploads, got dl=%d up=%d", client.downloads.Load(), client.uploads.Load())
	}
}

func TestEngineImportLocal_PrunesAbsentRemoteFoldersAndResolvesSharedInMyDrive(t *testing.T) {
	srv, client, st, eng, localRoot, _ := setupImportTestEnv(t, model.WorkspaceShortcut, model.FormatODF, false)
	ctx := context.Background()

	// Remote folders:
	// - PresentLocal (exists in SourceDir)
	// - AbsentRemote (does NOT exist in SourceDir -> BFS must NOT list its children)
	// - OrcamentoShared (in My Drive root AND already selected with IsShared=true)
	present := srv.AddFolder("PresentLocal", "root")
	srv.AddFile("ok.bin", present.ID, "application/octet-stream", []byte("ok-bytes"))
	absent := srv.AddFolder("AbsentRemote", "root")
	absentChild := srv.AddFolder("DeepIgnored", absent.ID)
	srv.AddFile("huge.bin", absentChild.ID, "application/octet-stream", []byte("huge"))

	orcamento := srv.AddFolder("OrcamentoShared", "root")
	srv.AddFile("plan.bin", orcamento.ID, "application/octet-stream", []byte("plan-bytes"))
	if err := st.ReplaceSelectedFolders(ctx, []model.SelectedFolder{{
		DriveID:     orcamento.ID,
		Name:        "OrcamentoShared",
		IsShared:    true,
		LocalSubdir: "OrcamentoShared",
		Recursive:   true,
	}}); err != nil {
		t.Fatal(err)
	}

	rootSrc := t.TempDir()
	writeTestFile(t, filepath.Join(rootSrc, "PresentLocal", "ok.bin"), []byte("ok-bytes"))

	client.mu.Lock()
	client.listedFolders = nil
	client.mu.Unlock()

	rep, err := eng.ImportLocal(ctx, model.ImportRequest{
		SourceDir:  rootSrc,
		TargetPath: "/",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("ImportLocal pruned root: %v", err)
	}
	if rep.MovedCount != 1 {
		t.Fatalf("MovedCount = %d, want 1", rep.MovedCount)
	}
	client.mu.Lock()
	listed := append([]string(nil), client.listedFolders...)
	client.mu.Unlock()
	for _, id := range listed {
		if id == absent.ID || id == absentChild.ID {
			t.Fatalf("remote folder %s absent from SourceDir must not be listed (listed=%v)", id, listed)
		}
	}

	// Verify "Shared/OrcamentoShared" resolves via My Drive root fallback when selected as IsShared=true.
	orcSrc := t.TempDir()
	writeTestFile(t, filepath.Join(orcSrc, "plan.bin"), []byte("plan-bytes"))
	orcRep, err := eng.ImportLocal(ctx, model.ImportRequest{
		SourceDir:  orcSrc,
		TargetPath: "Shared/OrcamentoShared",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("ImportLocal Shared/OrcamentoShared: %v", err)
	}
	if orcRep.MovedCount != 1 || orcRep.TargetLocalRel != "migra@example.com/Shared/OrcamentoShared" {
		t.Fatalf("unexpected OrcamentoShared report: %+v", orcRep)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "migra@example.com", "Shared", "OrcamentoShared", "plan.bin")); err != nil {
		t.Fatalf("expected plan.bin in Shared/OrcamentoShared: %v", err)
	}
}
