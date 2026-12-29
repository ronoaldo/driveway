package syncer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

type staticToken string

func (t staticToken) AccessToken(context.Context) (string, error) {
	return string(t), nil
}

type flakyIncrementalClient struct {
	drive.Client
	batchCalls        atomic.Int32
	singleCalls       atomic.Int32
	bulkCalls         atomic.Int32
	dropBatch         bool
	dropListFolderIDs map[string]bool
	omitBulkIDs       map[string]bool
}

func (c *flakyIncrementalClient) ListFolderChildren(ctx context.Context, folderID string) ([]drive.RemoteFile, error) {
	c.singleCalls.Add(1)
	if c.dropListFolderIDs != nil && c.dropListFolderIDs[folderID] {
		return nil, nil
	}
	return c.Client.ListFolderChildren(ctx, folderID)
}

func (c *flakyIncrementalClient) ListMultiFolderChildren(ctx context.Context, folderIDs []string) ([]drive.RemoteFile, error) {
	c.batchCalls.Add(1)
	if c.dropBatch {
		return nil, nil
	}
	if bl, ok := c.Client.(drive.BatchFolderLister); ok {
		return bl.ListMultiFolderChildren(ctx, folderIDs)
	}
	var out []drive.RemoteFile
	for _, id := range folderIDs {
		kids, err := c.Client.ListFolderChildren(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, kids...)
	}
	return out, nil
}

func (c *flakyIncrementalClient) ListAllFiles(ctx context.Context, onPage func(loaded int)) ([]drive.RemoteFile, error) {
	c.bulkCalls.Add(1)
	bl, ok := c.Client.(drive.BulkLister)
	if !ok {
		return nil, errors.New("underlying client does not implement BulkLister")
	}
	files, err := bl.ListAllFiles(ctx, onPage)
	if err != nil {
		return nil, err
	}
	if len(c.omitBulkIDs) == 0 {
		return files, nil
	}
	filtered := make([]drive.RemoteFile, 0, len(files))
	for _, f := range files {
		if c.omitBulkIDs[f.ID] {
			continue
		}
		filtered = append(filtered, f)
	}
	return filtered, nil
}

func TestIncrementalCrawlAvoidsBatchAndMergesChanges(t *testing.T) {
	ctx := context.Background()
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	workspace := srv.AddSharedFolder("Workspace")
	baseClient := drive.NewHTTPClient(staticToken("tok"), drive.WithBaseURL(srv.URL()+"/drive/v3"), drive.WithUploadURL(srv.URL()+"/upload/drive/v3"))
	wrapper := &flakyIncrementalClient{
		Client:    baseClient,
		dropBatch: true,
	}

	localRoot := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     60,
		FullScanIntervalMin: 360,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
	}

	eng := NewEngine(Options{
		Config:        cfg,
		Drive:         wrapper,
		Store:         st,
		DataDir:       t.TempDir(),
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(wrapper, "alice@example.com")

	if err := eng.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: workspace.ID, Name: workspace.Name, IsShared: true, LocalSubdir: "Workspace", Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("initial SyncOnce: %v", err)
	}

	wrapper.batchCalls.Store(0)
	wrapper.singleCalls.Store(0)

	// Simulate the real incident: a new parent folder with 14 subfolders + nested
	// references/ folder and files created before the incremental poll runs.
	skills := srv.AddFolder("Skills", workspace.ID)
	var laggedSkill *fakedrive.StoredFile
	for i := 0; i < 14; i++ {
		name := fmt.Sprintf("skill_%02d", i)
		sub := srv.AddFolder(name, skills.ID)
		if i == 1 {
			laggedSkill = sub
		}
		srv.AddFile(".write-lock", sub.ID, "application/octet-stream", nil)
		srv.AddFile("SKILL.md", sub.ID, "text/markdown", []byte("doc-"+name))
		srv.AddFile("skill.yaml", sub.ID, "application/yaml", []byte("name: "+name))
		if i == 10 {
			refs := srv.AddFolder("references", sub.ID)
			srv.AddFile("style-guide.md", refs.ID, "text/markdown", []byte("guide"))
		}
	}

	// Simulate one subfolder whose single-parent ListFolderChildren temporarily lags
	// while ListChanges already returned its files (must still be merged!).
	wrapper.dropListFolderIDs = map[string]bool{laggedSkill.ID: true}

	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("incremental SyncOnce: %v", err)
	}

	if got := wrapper.batchCalls.Load(); got != 0 {
		t.Fatalf("expected 0 ListMultiFolderChildren calls during incremental crawl, got %d", got)
	}
	if wrapper.singleCalls.Load() < 15 {
		t.Fatalf("expected single-parent ListFolderChildren calls for Skills + 14 subfolders, got %d", wrapper.singleCalls.Load())
	}

	for i := 0; i < 14; i++ {
		name := fmt.Sprintf("skill_%02d", i)
		base := filepath.Join(localRoot, "alice@example.com", "Shared", "Workspace", "Skills", name)
		for _, f := range []string{".write-lock", "SKILL.md", "skill.yaml"} {
			if _, err := os.Stat(filepath.Join(base, f)); err != nil {
				t.Fatalf("expected %s/%s to exist locally: %v", name, f, err)
			}
		}
		if i == 10 {
			if b, err := os.ReadFile(filepath.Join(base, "references", "style-guide.md")); err != nil || string(b) != "guide" {
				t.Fatalf("expected references/style-guide.md synced, got err=%v data=%q", err, string(b))
			}
		}
	}
}

func TestIncrementalOrphanChangeAndFolderVersionRefresh(t *testing.T) {
	ctx := context.Background()
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	workspace := srv.AddSharedFolder("Workspace")
	existingSub := srv.AddFolder("Existing", workspace.ID)

	baseClient := drive.NewHTTPClient(staticToken("tok"), drive.WithBaseURL(srv.URL()+"/drive/v3"), drive.WithUploadURL(srv.URL()+"/upload/drive/v3"))
	wrapper := &flakyIncrementalClient{Client: baseClient}

	localRoot := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     60,
		FullScanIntervalMin: 360,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
	}

	eng := NewEngine(Options{
		Config:        cfg,
		Drive:         wrapper,
		Store:         st,
		DataDir:       t.TempDir(),
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(wrapper, "alice@example.com")
	if err := eng.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: workspace.ID, Name: workspace.Name, IsShared: true, LocalSubdir: "Workspace", Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("initial SyncOnce: %v", err)
	}

	// Case 1: Orphaned file whose intermediate folder was missed earlier (not in sync_nodes
	// and not in this changes batch).
	missedDir := srv.AddFolder("MissedDir", workspace.ID)
	missedFile := srv.AddFile("orphan.txt", missedDir.ID, "text/plain", []byte("orphan-payload"))
	missedRemote, err := baseClient.GetFile(ctx, missedFile.ID)
	if err != nil {
		t.Fatalf("GetFile(missedFile): %v", err)
	}

	// Case 2: Existing folder receives a version bump with a file absent from changes.list.
	existingNode, err := st.GetNodeByDriveID(ctx, existingSub.ID)
	if err != nil || existingNode == nil {
		t.Fatalf("GetNodeByDriveID(existingSub): node=%+v err=%v", existingNode, err)
	}
	srv.AddFile("hidden.txt", existingSub.ID, "text/plain", []byte("hidden-payload"))

	scopes, err := resolveScopes(ctx, wrapper, st, cfg, "alice@example.com")
	if err != nil {
		t.Fatalf("resolveScopes: %v", err)
	}

	changes := []drive.Change{
		{FileID: missedFile.ID, File: missedRemote},
		{
			FileID: existingSub.ID,
			File: &drive.RemoteFile{
				ID:           existingSub.ID,
				Name:         existingSub.Name,
				MimeType:     drive.FolderMimeType,
				Parents:      []string{workspace.ID},
				ModifiedTime: existingNode.RemoteMtime,
				Version:      existingNode.RemoteVersion + 1,
			},
		},
	}

	res, err := reconcileWithResult(ctx, reconcileParams{
		Client:        wrapper,
		Store:         st,
		Config:        cfg,
		AccountEmail:  "alice@example.com",
		Scopes:        scopes,
		DataDir:       t.TempDir(),
		TrashDataHome: t.TempDir(),
		Changes:       changes,
		FullScan:      false,
	})
	if err != nil || len(res.ItemErrors) > 0 {
		t.Fatalf("reconcileWithResult: err=%v itemErrors=%+v", err, res.ItemErrors)
	}

	orphanPath := filepath.Join(localRoot, "alice@example.com", "Shared", "Workspace", "MissedDir", "orphan.txt")
	if b, err := os.ReadFile(orphanPath); err != nil || string(b) != "orphan-payload" {
		t.Fatalf("expected recovered orphan file, err=%v data=%q", err, string(b))
	}
	hiddenPath := filepath.Join(localRoot, "alice@example.com", "Shared", "Workspace", "Existing", "hidden.txt")
	if b, err := os.ReadFile(hiddenPath); err != nil || string(b) != "hidden-payload" {
		t.Fatalf("expected version-refreshed folder file, err=%v data=%q", err, string(b))
	}
}

func TestFullScanSyncAllMyDriveWalksSharedScopesExplicitly(t *testing.T) {
	ctx := context.Background()
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	srv.AddFile("mydrive.txt", "root", "text/plain", []byte("mine"))
	sharedFolder := srv.AddSharedFolder("SharedProj")
	sharedFile := srv.AddFile("shared.txt", sharedFolder.ID, "text/plain", []byte("theirs"))

	baseClient := drive.NewHTTPClient(staticToken("tok"), drive.WithBaseURL(srv.URL()+"/drive/v3"), drive.WithUploadURL(srv.URL()+"/upload/drive/v3"))
	wrapper := &flakyIncrementalClient{
		Client: baseClient,
		omitBulkIDs: map[string]bool{
			sharedFolder.ID: true,
			sharedFile.ID:   true,
		},
	}

	localRoot := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     60,
		FullScanIntervalMin: 360,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      true,
	}

	eng := NewEngine(Options{
		Config:        cfg,
		Drive:         wrapper,
		Store:         st,
		DataDir:       t.TempDir(),
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(wrapper, "alice@example.com")
	if err := eng.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: sharedFolder.ID, Name: sharedFolder.Name, IsShared: true, LocalSubdir: "SharedProj", Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}

	if wrapper.bulkCalls.Load() != 1 {
		t.Fatalf("expected My Drive to still use ListAllFiles once, got %d", wrapper.bulkCalls.Load())
	}
	if b, err := os.ReadFile(filepath.Join(localRoot, "alice@example.com", "Drive", "mydrive.txt")); err != nil || string(b) != "mine" {
		t.Fatalf("expected mydrive.txt synced, err=%v data=%q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(localRoot, "alice@example.com", "Shared", "SharedProj", "shared.txt")); err != nil || string(b) != "theirs" {
		t.Fatalf("expected shared.txt synced despite omission from ListAllFiles, err=%v data=%q", err, string(b))
	}
	sel, err := eng.GetSelectedFolders(ctx)
	if err != nil || len(sel) != 1 || sel[0].DriveID != sharedFolder.ID {
		t.Fatalf("shared folder must remain selected (not marked trashed), got sel=%+v err=%v", sel, err)
	}
}
