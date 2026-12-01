package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

func openMemoryStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close() failed: %v", err)
		}
	})
	return st
}

func TestOpenInvalidPath(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("expected error for empty dbPath, got nil")
	}
	if _, err := Open("   "); err == nil {
		t.Fatal("expected error for whitespace dbPath, got nil")
	}
}

func TestCloseNilSafe(t *testing.T) {
	var st *Store
	if err := st.Close(); err != nil {
		t.Fatalf("nil Store.Close() returned error: %v", err)
	}
}

func TestKVOperations(t *testing.T) {
	ctx := context.Background()
	st := openMemoryStore(t)

	// Missing key.
	val, ok, err := st.GetKV(ctx, "start_page_token")
	if err != nil {
		t.Fatalf("GetKV missing: %v", err)
	}
	if ok || val != "" {
		t.Fatalf("expected (\"\", false), got (%q, %v)", val, ok)
	}

	// Set and get.
	if err := st.SetKV(ctx, "start_page_token", "12345"); err != nil {
		t.Fatalf("SetKV: %v", err)
	}
	val, ok, err = st.GetKV(ctx, "start_page_token")
	if err != nil {
		t.Fatalf("GetKV: %v", err)
	}
	if !ok || val != "12345" {
		t.Fatalf("expected (\"12345\", true), got (%q, %v)", val, ok)
	}

	// Update existing key.
	if err := st.SetKV(ctx, "start_page_token", "67890"); err != nil {
		t.Fatalf("SetKV update: %v", err)
	}
	val, ok, err = st.GetKV(ctx, "start_page_token")
	if err != nil {
		t.Fatalf("GetKV after update: %v", err)
	}
	if !ok || val != "67890" {
		t.Fatalf("expected (\"67890\", true), got (%q, %v)", val, ok)
	}

	// Delete existing key.
	if err := st.DeleteKV(ctx, "start_page_token"); err != nil {
		t.Fatalf("DeleteKV: %v", err)
	}
	val, ok, err = st.GetKV(ctx, "start_page_token")
	if err != nil {
		t.Fatalf("GetKV after delete: %v", err)
	}
	if ok || val != "" {
		t.Fatalf("expected (\"\", false) after delete, got (%q, %v)", val, ok)
	}

	// Delete non-existent key should not error.
	if err := st.DeleteKV(ctx, "does_not_exist"); err != nil {
		t.Fatalf("DeleteKV missing: %v", err)
	}
}

func TestSelectedFolders(t *testing.T) {
	ctx := context.Background()
	st := openMemoryStore(t)

	initial, err := st.ListSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("ListSelectedFolders empty: %v", err)
	}
	if len(initial) != 0 {
		t.Fatalf("expected 0 folders, got %d", len(initial))
	}

	firstSet := []model.SelectedFolder{
		{
			DriveID:     "drv-2",
			Name:        "Team Docs",
			ParentID:    "root",
			IsShared:    true,
			ShortcutID:  "sc-99",
			LocalSubdir: "Shared/Team Docs",
		},
		{
			DriveID:     "drv-1",
			Name:        "Projects",
			ParentID:    "root",
			IsShared:    false,
			ShortcutID:  "",
			LocalSubdir: "Projects",
		},
	}

	if err := st.ReplaceSelectedFolders(ctx, firstSet); err != nil {
		t.Fatalf("ReplaceSelectedFolders firstSet: %v", err)
	}

	got, err := st.ListSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("ListSelectedFolders: %v", err)
	}
	// Ordered by local_subdir, name, drive_id -> Projects before Shared/Team Docs.
	want := []model.SelectedFolder{firstSet[1], firstSet[0]}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("folders mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Transactional rollback on duplicate drive_id leaves previous set intact.
	badSet := []model.SelectedFolder{
		{DriveID: "dup", Name: "One", LocalSubdir: "One"},
		{DriveID: "dup", Name: "Two", LocalSubdir: "Two"},
	}
	if err := st.ReplaceSelectedFolders(ctx, badSet); err == nil {
		t.Fatal("expected error for duplicate drive_id in ReplaceSelectedFolders")
	}
	afterErr, err := st.ListSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("ListSelectedFolders after rollback: %v", err)
	}
	if !reflect.DeepEqual(afterErr, want) {
		t.Fatalf("rollback failed:\ngot:  %+v\nwant: %+v", afterErr, want)
	}

	// Replace with a single new folder.
	secondSet := []model.SelectedFolder{
		{DriveID: "drv-3", Name: "Notes", ParentID: "root", LocalSubdir: "Notes"},
	}
	if err := st.ReplaceSelectedFolders(ctx, secondSet); err != nil {
		t.Fatalf("ReplaceSelectedFolders secondSet: %v", err)
	}
	got, err = st.ListSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("ListSelectedFolders after replace: %v", err)
	}
	if !reflect.DeepEqual(got, secondSet) {
		t.Fatalf("expected %+v, got %+v", secondSet, got)
	}

	// Replace with empty slice clears table.
	if err := st.ReplaceSelectedFolders(ctx, nil); err != nil {
		t.Fatalf("ReplaceSelectedFolders empty: %v", err)
	}
	got, err = st.ListSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("ListSelectedFolders after clear: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 folders after clear, got %d", len(got))
	}
}

func TestSyncNodesCRUDAndQueries(t *testing.T) {
	ctx := context.Background()
	st := openMemoryStore(t)

	// Missing lookups return (nil, nil).
	missing, err := st.GetNodeByDriveID(ctx, "nope")
	if err != nil || missing != nil {
		t.Fatalf("GetNodeByDriveID missing: got (%v, %v), want (nil, nil)", missing, err)
	}
	missing, err = st.GetNodeByPath(ctx, "nope/path")
	if err != nil || missing != nil {
		t.Fatalf("GetNodeByPath missing: got (%v, %v), want (nil, nil)", missing, err)
	}

	t1 := time.Date(2026, 5, 10, 14, 30, 15, 123456789, time.UTC)
	t2 := time.Date(2026, 5, 10, 15, 0, 0, 987654321, time.UTC)

	folderNode := model.SyncNode{
		DriveID:        "folder-1",
		ParentDriveID:  "root",
		LocalRelPath:   "Work",
		Name:           "Work",
		MimeType:       "application/vnd.google-apps.folder",
		IsFolder:       true,
		IsWorkspace:    false,
		LocalMtimeUnix: 1700000000,
		RemoteMtime:    t1,
		RemoteVersion:  1,
		LastSyncedAt:   t2,
	}
	fileNode := model.SyncNode{
		DriveID:        "file-1",
		ParentDriveID:  "folder-1",
		LocalRelPath:   "Work/report.odt",
		Name:           "report",
		MimeType:       "application/vnd.google-apps.document",
		IsFolder:       false,
		IsWorkspace:    true,
		ExportedFormat: "odf",
		RemoteMD5:      "rmd5-abc",
		LocalMD5:       "lmd5-def",
		LocalSize:      4096,
		LocalMtimeUnix: 1700000100,
		RemoteMtime:    t1,
		RemoteVersion:  7,
		ShortcutTarget: "https://docs.google.com/document/d/file-1",
		LastSyncedAt:   t2,
	}

	if err := st.UpsertNode(ctx, folderNode); err != nil {
		t.Fatalf("UpsertNode folder: %v", err)
	}
	if err := st.UpsertNode(ctx, fileNode); err != nil {
		t.Fatalf("UpsertNode file: %v", err)
	}

	gotByID, err := st.GetNodeByDriveID(ctx, "file-1")
	if err != nil {
		t.Fatalf("GetNodeByDriveID: %v", err)
	}
	if gotByID == nil || !reflect.DeepEqual(*gotByID, fileNode) {
		t.Fatalf("GetNodeByDriveID mismatch:\ngot:  %+v\nwant: %+v", gotByID, fileNode)
	}

	gotByPath, err := st.GetNodeByPath(ctx, "Work/report.odt")
	if err != nil {
		t.Fatalf("GetNodeByPath: %v", err)
	}
	if gotByPath == nil || !reflect.DeepEqual(*gotByPath, fileNode) {
		t.Fatalf("GetNodeByPath mismatch:\ngot:  %+v\nwant: %+v", gotByPath, fileNode)
	}

	// Update existing node (rename path and update metadata).
	fileNode.LocalRelPath = "Work/report-v2.odt"
	fileNode.RemoteVersion = 8
	fileNode.LocalSize = 8192
	if err := st.UpsertNode(ctx, fileNode); err != nil {
		t.Fatalf("UpsertNode update: %v", err)
	}
	oldPathNode, err := st.GetNodeByPath(ctx, "Work/report.odt")
	if err != nil || oldPathNode != nil {
		t.Fatalf("expected old path to be gone, got (%v, %v)", oldPathNode, err)
	}
	newPathNode, err := st.GetNodeByPath(ctx, "Work/report-v2.odt")
	if err != nil || newPathNode == nil || newPathNode.RemoteVersion != 8 || newPathNode.LocalSize != 8192 {
		t.Fatalf("unexpected updated node: %+v, err=%v", newPathNode, err)
	}

	// Conflict on local_rel_path with a different drive_id should fail cleanly.
	conflicting := model.SyncNode{
		DriveID:       "file-other",
		ParentDriveID: "folder-1",
		LocalRelPath:  "Work/report-v2.odt",
		Name:          "report-v2",
	}
	if err := st.UpsertNode(ctx, conflicting); err == nil {
		t.Fatal("expected UNIQUE constraint error when different drive_id uses same local_rel_path")
	}

	// Add second child to test ListChildren and ListAllNodes ordering.
	fileNode2 := model.SyncNode{
		DriveID:       "file-2",
		ParentDriveID: "folder-1",
		LocalRelPath:  "Work/alpha.txt",
		Name:          "alpha.txt",
	}
	if err := st.UpsertNode(ctx, fileNode2); err != nil {
		t.Fatalf("UpsertNode file-2: %v", err)
	}

	children, err := st.ListChildren(ctx, "folder-1")
	if err != nil {
		t.Fatalf("ListChildren: %v", err)
	}
	if len(children) != 2 || children[0].DriveID != "file-2" || children[1].DriveID != "file-1" {
		t.Fatalf("unexpected children order/contents: %+v", children)
	}

	all, err := st.ListAllNodes(ctx)
	if err != nil {
		t.Fatalf("ListAllNodes: %v", err)
	}
	if len(all) != 3 || all[0].DriveID != "folder-1" || all[1].DriveID != "file-2" || all[2].DriveID != "file-1" {
		t.Fatalf("unexpected ListAllNodes result: %+v", all)
	}

	// Delete single node by DriveID.
	if err := st.DeleteNodeByDriveID(ctx, "file-2"); err != nil {
		t.Fatalf("DeleteNodeByDriveID: %v", err)
	}
	gone, err := st.GetNodeByDriveID(ctx, "file-2")
	if err != nil || gone != nil {
		t.Fatalf("expected file-2 deleted, got (%v, %v)", gone, err)
	}
}

func TestDeleteNodesByPathPrefix(t *testing.T) {
	ctx := context.Background()
	st := openMemoryStore(t)

	nodes := []model.SyncNode{
		{DriveID: "d1", LocalRelPath: "docs", Name: "docs", IsFolder: true},
		{DriveID: "d2", LocalRelPath: "docs/readme.md", Name: "readme.md"},
		{DriveID: "d3", LocalRelPath: "docs/sub/deep.txt", Name: "deep.txt"},
		{DriveID: "d4", LocalRelPath: "docs2", Name: "docs2", IsFolder: true},
		{DriveID: "d5", LocalRelPath: "docs2/keep.txt", Name: "keep.txt"},
		{DriveID: "d6", LocalRelPath: "dir_1", Name: "dir_1", IsFolder: true},
		{DriveID: "d7", LocalRelPath: "dir_1/a.txt", Name: "a.txt"},
		{DriveID: "d8", LocalRelPath: "dirX1/b.txt", Name: "b.txt"},
		{DriveID: "d9", LocalRelPath: "100%/c.txt", Name: "c.txt"},
		{DriveID: "d10", LocalRelPath: "1000/d.txt", Name: "d.txt"},
	}
	for _, n := range nodes {
		if err := st.UpsertNode(ctx, n); err != nil {
			t.Fatalf("UpsertNode %s: %v", n.DriveID, err)
		}
	}

	// Empty prefix is a safe no-op.
	if err := st.DeleteNodesByPathPrefix(ctx, ""); err != nil {
		t.Fatalf("DeleteNodesByPathPrefix empty: %v", err)
	}

	// Delete "docs" (with trailing slash) should remove docs, docs/readme.md, docs/sub/deep.txt,
	// while preserving docs2 and docs2/keep.txt.
	if err := st.DeleteNodesByPathPrefix(ctx, "docs/"); err != nil {
		t.Fatalf("DeleteNodesByPathPrefix docs/: %v", err)
	}

	// Delete "dir_1" must NOT match wildcard "dirX1/b.txt".
	if err := st.DeleteNodesByPathPrefix(ctx, "dir_1"); err != nil {
		t.Fatalf("DeleteNodesByPathPrefix dir_1: %v", err)
	}

	// Delete "100%" must NOT match wildcard "1000/d.txt".
	if err := st.DeleteNodesByPathPrefix(ctx, "100%"); err != nil {
		t.Fatalf("DeleteNodesByPathPrefix 100%%: %v", err)
	}

	remaining, err := st.ListAllNodes(ctx)
	if err != nil {
		t.Fatalf("ListAllNodes: %v", err)
	}

	gotPaths := make([]string, 0, len(remaining))
	for _, n := range remaining {
		gotPaths = append(gotPaths, n.LocalRelPath)
	}
	wantPaths := []string{"1000/d.txt", "dirX1/b.txt", "docs2", "docs2/keep.txt"}
	if !reflect.DeepEqual(gotPaths, wantPaths) {
		t.Fatalf("remaining paths mismatch:\ngot:  %v\nwant: %v", gotPaths, wantPaths)
	}
}

func TestActivityLogAndRetention(t *testing.T) {
	ctx := context.Background()
	st := openMemoryStore(t)

	// Zero timestamp defaults to UTC now.
	added, err := st.AddActivity(ctx, model.ActivityEntry{
		Action: "upload",
		Path:   "notes.txt",
		Detail: "uploaded 128 bytes",
	})
	if err != nil {
		t.Fatalf("AddActivity: %v", err)
	}
	if added.ID != 1 {
		t.Fatalf("expected ID=1, got %d", added.ID)
	}
	if added.Timestamp.IsZero() || added.Timestamp.Location() != time.UTC {
		t.Fatalf("expected non-zero UTC timestamp, got %v", added.Timestamp)
	}

	// Insert 524 more entries (total 525) to verify pruning to latest 500.
	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := 2; i <= 525; i++ {
		e, err := st.AddActivity(ctx, model.ActivityEntry{
			Timestamp: baseTime.Add(time.Duration(i) * time.Second),
			Action:    "download",
			Path:      fmt.Sprintf("file-%03d.txt", i),
			Detail:    fmt.Sprintf("entry %d", i),
		})
		if err != nil {
			t.Fatalf("AddActivity %d: %v", i, err)
		}
		if e.ID != int64(i) {
			t.Fatalf("expected ID=%d, got %d", i, e.ID)
		}
	}

	// Request all (limit=600) -> should return exactly 500, ordered newest first (525..26).
	all, err := st.ListRecentActivity(ctx, 600)
	if err != nil {
		t.Fatalf("ListRecentActivity(600): %v", err)
	}
	if len(all) != 500 {
		t.Fatalf("expected 500 retained entries, got %d", len(all))
	}
	if all[0].ID != 525 || all[0].Path != "file-525.txt" {
		t.Fatalf("unexpected newest entry: %+v", all[0])
	}
	if all[499].ID != 26 || all[499].Path != "file-026.txt" {
		t.Fatalf("unexpected oldest retained entry: %+v", all[499])
	}

	// Request limited subset.
	top5, err := st.ListRecentActivity(ctx, 5)
	if err != nil {
		t.Fatalf("ListRecentActivity(5): %v", err)
	}
	if len(top5) != 5 || top5[0].ID != 525 || top5[4].ID != 521 {
		t.Fatalf("unexpected top5: %+v", top5)
	}

	// limit <= 0 defaults to up to 500.
	defaultList, err := st.ListRecentActivity(ctx, 0)
	if err != nil {
		t.Fatalf("ListRecentActivity(0): %v", err)
	}
	if len(defaultList) != 500 {
		t.Fatalf("expected 500 entries for limit<=0, got %d", len(defaultList))
	}
}

func TestFilePersistenceReopen(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "nested", "state", "sync.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open file db: %v", err)
	}

	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected db file to exist at %s: %v", dbPath, err)
	}

	if err := st.SetKV(ctx, "account_email", "user@example.com"); err != nil {
		t.Fatalf("SetKV: %v", err)
	}

	folders := []model.SelectedFolder{
		{DriveID: "f1", Name: "Docs", ParentID: "root", LocalSubdir: "Docs"},
	}
	if err := st.ReplaceSelectedFolders(ctx, folders); err != nil {
		t.Fatalf("ReplaceSelectedFolders: %v", err)
	}

	ts := time.Date(2026, 7, 15, 8, 45, 0, 0, time.UTC)
	node := model.SyncNode{
		DriveID:      "n1",
		LocalRelPath: "Docs/hello.txt",
		Name:         "hello.txt",
		RemoteMtime:  ts,
		LastSyncedAt: ts,
	}
	if err := st.UpsertNode(ctx, node); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}

	act, err := st.AddActivity(ctx, model.ActivityEntry{
		Timestamp: ts,
		Action:    "download",
		Path:      "Docs/hello.txt",
		Detail:    "initial sync",
	})
	if err != nil {
		t.Fatalf("AddActivity: %v", err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify all persisted records.
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st2.Close()

	email, ok, err := st2.GetKV(ctx, "account_email")
	if err != nil || !ok || email != "user@example.com" {
		t.Fatalf("reopened KV mismatch: (%q, %v, %v)", email, ok, err)
	}

	gotFolders, err := st2.ListSelectedFolders(ctx)
	if err != nil || !reflect.DeepEqual(gotFolders, folders) {
		t.Fatalf("reopened folders mismatch: %+v, err=%v", gotFolders, err)
	}

	gotNode, err := st2.GetNodeByDriveID(ctx, "n1")
	if err != nil || gotNode == nil || !reflect.DeepEqual(*gotNode, node) {
		t.Fatalf("reopened node mismatch: %+v, err=%v", gotNode, err)
	}

	gotActs, err := st2.ListRecentActivity(ctx, 10)
	if err != nil || len(gotActs) != 1 || !reflect.DeepEqual(gotActs[0], act) {
		t.Fatalf("reopened activity mismatch: %+v, err=%v", gotActs, err)
	}
}

func TestConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const workers = 8
	const iters = 25

	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters*4)

	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				key := fmt.Sprintf("k-%d", w)
				val := fmt.Sprintf("v-%d-%d", w, i)
				if err := st.SetKV(ctx, key, val); err != nil {
					errCh <- fmt.Errorf("SetKV: %w", err)
					return
				}
				if _, _, err := st.GetKV(ctx, key); err != nil {
					errCh <- fmt.Errorf("GetKV: %w", err)
					return
				}

				nodeID := fmt.Sprintf("node-%d-%d", w, i)
				if err := st.UpsertNode(ctx, model.SyncNode{
					DriveID:       nodeID,
					ParentDriveID: "root",
					LocalRelPath:  fmt.Sprintf("w%d/file-%d.txt", w, i),
					Name:          fmt.Sprintf("file-%d.txt", i),
				}); err != nil {
					errCh <- fmt.Errorf("UpsertNode: %w", err)
					return
				}
				if _, err := st.GetNodeByDriveID(ctx, nodeID); err != nil {
					errCh <- fmt.Errorf("GetNodeByDriveID: %w", err)
					return
				}

				if _, err := st.AddActivity(ctx, model.ActivityEntry{
					Action: "upload",
					Path:   fmt.Sprintf("w%d/file-%d.txt", w, i),
				}); err != nil {
					errCh <- fmt.Errorf("AddActivity: %w", err)
					return
				}
				if _, err := st.ListRecentActivity(ctx, 10); err != nil {
					errCh <- fmt.Errorf("ListRecentActivity: %w", err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent access error: %v", err)
	}

	nodes, err := st.ListAllNodes(ctx)
	if err != nil {
		t.Fatalf("ListAllNodes: %v", err)
	}
	if len(nodes) != workers*iters {
		t.Fatalf("expected %d nodes, got %d", workers*iters, len(nodes))
	}

	acts, err := st.ListRecentActivity(ctx, 500)
	if err != nil {
		t.Fatalf("ListRecentActivity: %v", err)
	}
	if len(acts) != workers*iters {
		t.Fatalf("expected %d activities, got %d", workers*iters, len(acts))
	}
}
