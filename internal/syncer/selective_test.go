package syncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

func newTestClient(srv *fakedrive.Server) drive.Client {
	return drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
}

type cycleHierarchyClient struct {
	drive.Client
	files map[string]drive.RemoteFile
}

func (c *cycleHierarchyClient) GetFile(_ context.Context, fileID string) (*drive.RemoteFile, error) {
	rf, ok := c.files[fileID]
	if !ok {
		return nil, &drive.APIError{StatusCode: 404, Message: "not found"}
	}
	copyFile := rf
	return &copyFile, nil
}

func TestListRemoteFoldersSharedSubfolders(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()

	sharedRoot := srv.AddSharedFolder("Equipe")
	sharedSub := srv.AddFolder("Planejamento", sharedRoot.ID)
	sharedSub2 := srv.AddFolder("2026", sharedSub.ID)
	myFolder := srv.AddFolder("Pessoal", "root")
	mySub := srv.AddFolder("Viagens", myFolder.ID)
	target := srv.AddFolder("Alvo", "")
	scInShared := srv.AddShortcut("AtalhoCompartilhado", sharedRoot.ID, target.ID, drive.FolderMimeType)

	client := newTestClient(srv)
	ctx := context.Background()

	// Top-level shared folders (parentID == "")
	topShared, err := ListRemoteFolders(ctx, client, "", true)
	if err != nil {
		t.Fatalf("ListRemoteFolders(shared root): %v", err)
	}
	if len(topShared) != 1 || topShared[0].DriveID != sharedRoot.ID || !topShared[0].IsShared {
		t.Fatalf("unexpected top shared folders: %+v", topShared)
	}

	// Subfolders inside shared folder (shared == true && parentID != "")
	kids, err := ListRemoteFolders(ctx, client, sharedRoot.ID, true)
	if err != nil {
		t.Fatalf("ListRemoteFolders(shared child): %v", err)
	}
	if len(kids) != 2 {
		t.Fatalf("expected 2 children in sharedRoot, got %+v", kids)
	}
	byName := make(map[string]model.RemoteFolderInfo, len(kids))
	for _, k := range kids {
		byName[k.Name] = k
		if !k.IsShared {
			t.Fatalf("expected IsShared=true for %+v", k)
		}
		if k.ParentID != sharedRoot.ID {
			t.Fatalf("expected ParentID=%s, got %+v", sharedRoot.ID, k)
		}
	}
	if byName["Planejamento"].DriveID != sharedSub.ID {
		t.Fatalf("expected Planejamento DriveID=%s, got %+v", sharedSub.ID, byName["Planejamento"])
	}
	if byName["AtalhoCompartilhado"].ShortcutID != scInShared.ID || byName["AtalhoCompartilhado"].DriveID != target.ID {
		t.Fatalf("unexpected shortcut inside shared folder: %+v", byName["AtalhoCompartilhado"])
	}

	// Deeper level inside shared subfolder
	grandKids, err := ListRemoteFolders(ctx, client, sharedSub.ID, true)
	if err != nil {
		t.Fatalf("ListRemoteFolders(shared grandchild): %v", err)
	}
	if len(grandKids) != 1 || grandKids[0].DriveID != sharedSub2.ID || !grandKids[0].IsShared {
		t.Fatalf("unexpected grandkids: %+v", grandKids)
	}

	// My Drive subfolder listing still works cleanly
	myKids, err := ListRemoteFolders(ctx, client, myFolder.ID, false)
	if err != nil {
		t.Fatalf("ListRemoteFolders(myFolder child): %v", err)
	}
	if len(myKids) != 1 || myKids[0].DriveID != mySub.ID || myKids[0].IsShared {
		t.Fatalf("unexpected myKids: %+v", myKids)
	}
}

func TestResolveRemoteHierarchyPath(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()

	pastaA := srv.AddFolder("pasta a", "root")
	pastaB := srv.AddFolder("pasta b", pastaA.ID)
	pastaC := srv.AddFolder("Relatórios / 2026", pastaB.ID)

	sharedRoot := srv.AddSharedFolder("Compartilhada")
	sharedSub := srv.AddFolder("SubPasta", sharedRoot.ID)

	target := srv.AddFolder("TargetDir", "")
	sc := srv.AddShortcut("AtalhoSub", pastaA.ID, target.ID, drive.FolderMimeType)

	client := newTestClient(srv)
	ctx := context.Background()

	gotMy, err := resolveRemoteHierarchyPath(ctx, client, model.SelectedFolder{
		DriveID: pastaC.ID,
		Name:    pastaC.Name,
	}, "root")
	if err != nil {
		t.Fatalf("resolve my drive hierarchy: %v", err)
	}
	if gotMy != "pasta a/pasta b/Relatórios _ 2026" {
		t.Fatalf("gotMy = %q, want %q", gotMy, "pasta a/pasta b/Relatórios _ 2026")
	}

	gotShared, err := resolveRemoteHierarchyPath(ctx, client, model.SelectedFolder{
		DriveID:  sharedSub.ID,
		Name:     sharedSub.Name,
		IsShared: true,
	}, "root")
	if err != nil {
		t.Fatalf("resolve shared hierarchy: %v", err)
	}
	if gotShared != "Compartilhada/SubPasta" {
		t.Fatalf("gotShared = %q, want %q", gotShared, "Compartilhada/SubPasta")
	}

	gotShortcut, err := resolveRemoteHierarchyPath(ctx, client, model.SelectedFolder{
		DriveID:    target.ID,
		ShortcutID: sc.ID,
		Name:       "AtalhoSub",
	}, "root")
	if err != nil {
		t.Fatalf("resolve shortcut hierarchy: %v", err)
	}
	if gotShortcut != "pasta a/AtalhoSub" {
		t.Fatalf("gotShortcut = %q, want %q", gotShortcut, "pasta a/AtalhoSub")
	}

	// Cycle protection & max depth 64
	cyclic := &cycleHierarchyClient{
		files: map[string]drive.RemoteFile{
			"f1": {ID: "f1", Name: "Um", MimeType: drive.FolderMimeType, Parents: []string{"f2"}},
			"f2": {ID: "f2", Name: "Dois", MimeType: drive.FolderMimeType, Parents: []string{"f1"}},
		},
	}
	gotCycle, err := resolveRemoteHierarchyPath(ctx, cyclic, model.SelectedFolder{
		DriveID: "f1",
		Name:    "Um",
	}, "root")
	if err != nil {
		t.Fatalf("resolve cycle hierarchy: %v", err)
	}
	if gotCycle != "Dois/Um" {
		t.Fatalf("gotCycle = %q, want %q", gotCycle, "Dois/Um")
	}

	deepFiles := make(map[string]drive.RemoteFile, 80)
	for i := 1; i <= 80; i++ {
		id := fmt.Sprintf("d%d", i)
		var parents []string
		if i > 1 {
			parents = []string{fmt.Sprintf("d%d", i-1)}
		}
		deepFiles[id] = drive.RemoteFile{
			ID:       id,
			Name:     fmt.Sprintf("N%d", i),
			MimeType: drive.FolderMimeType,
			Parents:  parents,
		}
	}
	gotDeep, err := resolveRemoteHierarchyPath(ctx, &cycleHierarchyClient{files: deepFiles}, model.SelectedFolder{
		DriveID: "d80",
		Name:    "N80",
	}, "root")
	if err != nil {
		t.Fatalf("resolve deep hierarchy: %v", err)
	}
	if segs := strings.Split(gotDeep, "/"); len(segs) != maxHierarchyDepth {
		t.Fatalf("expected capped depth %d, got %d (%q)", maxHierarchyDepth, len(segs), gotDeep)
	}
}

func TestResolveScopesAccountOriginAndDeduplication(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()

	pastaA := srv.AddFolder("pasta a", "root")
	pastaB := srv.AddFolder("pasta b", pastaA.ID)
	pastaC := srv.AddFolder("pasta c", pastaB.ID)

	sharedRoot := srv.AddSharedFolder("Familia")
	sharedSub := srv.AddFolder("Fotos", sharedRoot.ID)

	client := newTestClient(srv)
	ctx := context.Background()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Seed overlapping My Drive and Shared selections (inserted out of order!).
	err = ApplySelectedFolders(ctx, st, "", "", "alice@example.com", []model.SelectedFolder{
		{DriveID: pastaC.ID, Name: "pasta c", LocalSubdir: "pasta a/pasta b/pasta c"},
		{DriveID: sharedSub.ID, Name: "Fotos", IsShared: true, LocalSubdir: "Familia/Fotos"},
		{DriveID: pastaA.ID, Name: "pasta a", LocalSubdir: "pasta a", Recursive: true},
		{DriveID: sharedRoot.ID, Name: "Familia", IsShared: true, LocalSubdir: "Compartilhados/Familia", Recursive: true},
		{DriveID: pastaB.ID, Name: "pasta b", LocalSubdir: "Meu Drive/pasta a/pasta b"},
	}, false)
	if err != nil {
		t.Fatalf("ApplySelectedFolders: %v", err)
	}

	// SyncAllMyDrive=false with accountEmail -> sorted & deduplicated to 1 My Drive + 1 Shared scope.
	scopes, err := resolveScopes(ctx, client, st, model.Config{SyncAllMyDrive: false}, "alice@example.com")
	if err != nil {
		t.Fatalf("resolveScopes(SyncAllMyDrive=false): %v", err)
	}
	if len(scopes) != 2 {
		t.Fatalf("expected 2 deduplicated scopes, got %d: %+v", len(scopes), scopes)
	}
	if scopes[0].DriveID != pastaA.ID || scopes[0].LocalSubdir != "alice@example.com/Drive/pasta a" || scopes[0].IsShared || !scopes[0].Recursive {
		t.Fatalf("unexpected first scope: %+v", scopes[0])
	}
	if scopes[1].DriveID != sharedRoot.ID || scopes[1].LocalSubdir != "alice@example.com/Shared/Familia" || !scopes[1].IsShared || !scopes[1].Recursive {
		t.Fatalf("unexpected second scope: %+v", scopes[1])
	}

	// SyncAllMyDrive=true -> includes My Drive root AND still includes Shared selection!
	scopesAll, err := resolveScopes(ctx, client, st, model.Config{SyncAllMyDrive: true}, "alice@example.com")
	if err != nil {
		t.Fatalf("resolveScopes(SyncAllMyDrive=true): %v", err)
	}
	if len(scopesAll) != 2 {
		t.Fatalf("expected 2 scopes (My Drive root + Shared), got %d: %+v", len(scopesAll), scopesAll)
	}
	if scopesAll[0].DriveID != "root" || scopesAll[0].LocalSubdir != "alice@example.com/Drive" || scopesAll[0].IsShared || !scopesAll[0].Recursive {
		t.Fatalf("unexpected SyncAllMyDrive root scope: %+v", scopesAll[0])
	}
	if scopesAll[1].DriveID != sharedRoot.ID || scopesAll[1].LocalSubdir != "alice@example.com/Shared/Familia" || !scopesAll[1].IsShared {
		t.Fatalf("unexpected Shared scope under SyncAllMyDrive=true: %+v", scopesAll[1])
	}

	// Empty accountEmail omits email directory prefix.
	scopesNoEmail, err := resolveScopes(ctx, client, st, model.Config{SyncAllMyDrive: true}, "")
	if err != nil {
		t.Fatalf("resolveScopes(empty email): %v", err)
	}
	if len(scopesNoEmail) != 2 ||
		scopesNoEmail[0].LocalSubdir != "Drive" ||
		scopesNoEmail[1].LocalSubdir != "Shared/Familia" {
		t.Fatalf("unexpected scopes with empty email: %+v", scopesNoEmail)
	}
}

func TestApplySelectedFoldersMultiSegmentAndPrefixClearing(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	trashHome := t.TempDir()
	email := "alice@example.com"

	// Select "pasta a/pasta b"
	if err := ApplySelectedFolders(ctx, st, localRoot, trashHome, email, []model.SelectedFolder{
		{DriveID: "id-b", Name: "pasta b", LocalSubdir: "pasta a/pasta b"},
	}, false); err != nil {
		t.Fatalf("ApplySelectedFolders initial: %v", err)
	}

	stored, err := st.ListSelectedFolders(ctx)
	if err != nil || len(stored) != 1 || stored[0].LocalSubdir != "pasta a/pasta b" {
		t.Fatalf("expected multi-segment LocalSubdir preserved, got %+v, err=%v", stored, err)
	}

	// Seed disk file & baseline node at account-prefixed path.
	prefixedSub := filepath.Join(localRoot, email, "Drive", "pasta a", "pasta b")
	if err := os.MkdirAll(prefixedSub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(prefixedSub, "doc.txt"), []byte("oi"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := st.UpsertNode(ctx, model.SyncNode{
		DriveID:      "file-1",
		LocalRelPath: "alice@example.com/Drive/pasta a/pasta b/doc.txt",
		Name:         "doc.txt",
	}); err != nil {
		t.Fatalf("upsert node: %v", err)
	}

	// Switching to recursive parent "pasta a" with trashUnselected=true must NOT trash "pasta a/pasta b".
	if err := ApplySelectedFolders(ctx, st, localRoot, trashHome, email, []model.SelectedFolder{
		{DriveID: "id-a", Name: "pasta a", LocalSubdir: "pasta a", Recursive: true},
	}, true); err != nil {
		t.Fatalf("ApplySelectedFolders switch to parent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(prefixedSub, "doc.txt")); err != nil {
		t.Fatalf("expected doc.txt preserved when switching to ancestor, err=%v", err)
	}
	if node, _ := st.GetNodeByDriveID(ctx, "file-1"); node == nil {
		t.Fatalf("expected baseline node preserved when covered by ancestor")
	}

	// Deselecting "pasta a" completely with trashUnselected=true clears baseline & trashes prefixed dir.
	if err := ApplySelectedFolders(ctx, st, localRoot, trashHome, email, nil, true); err != nil {
		t.Fatalf("ApplySelectedFolders clear all: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localRoot, email, "Drive", "pasta a")); !os.IsNotExist(err) {
		t.Fatalf("expected pasta a moved to trash, stat err=%v", err)
	}
	if node, _ := st.GetNodeByDriveID(ctx, "file-1"); node != nil {
		t.Fatalf("expected baseline node cleared after full deselection")
	}
}

func TestShallowScopesAndSyncRootFilesDeduplication(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()

	pastaA := srv.AddFolder("pasta a", "root")
	pastaB := srv.AddFolder("pasta b", pastaA.ID)

	client := newTestClient(srv)
	ctx := context.Background()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Shallow parent pastaA + selected child pastaB must BOTH remain as scopes!
	if err := ApplySelectedFolders(ctx, st, "", "", "alice@example.com", []model.SelectedFolder{
		{DriveID: pastaA.ID, Name: "pasta a", LocalSubdir: "pasta a", Recursive: false},
		{DriveID: pastaB.ID, Name: "pasta b", LocalSubdir: "pasta a/pasta b", Recursive: false},
	}, false); err != nil {
		t.Fatalf("ApplySelectedFolders: %v", err)
	}

	scopes, err := resolveScopes(ctx, client, st, model.Config{
		SyncAllMyDrive: false,
		SyncRootFiles:  true,
	}, "alice@example.com")
	if err != nil {
		t.Fatalf("resolveScopes: %v", err)
	}
	if len(scopes) != 3 {
		t.Fatalf("expected 3 scopes (shallow root + shallow pastaA + shallow pastaB), got %d: %+v", len(scopes), scopes)
	}
	if scopes[0].DriveID != "root" || scopes[0].LocalSubdir != "alice@example.com/Drive" || scopes[0].Recursive {
		t.Fatalf("unexpected root shallow scope: %+v", scopes[0])
	}
	if scopes[1].DriveID != pastaA.ID || scopes[1].LocalSubdir != "alice@example.com/Drive/pasta a" || scopes[1].Recursive {
		t.Fatalf("unexpected pastaA shallow scope: %+v", scopes[1])
	}
	if scopes[2].DriveID != pastaB.ID || scopes[2].LocalSubdir != "alice@example.com/Drive/pasta a/pasta b" || scopes[2].Recursive {
		t.Fatalf("unexpected pastaB shallow scope: %+v", scopes[2])
	}

	// Duplicate DriveID prioritizing Recursive: true.
	deduped := deduplicateScopes([]syncScope{
		{DriveID: "same", LocalSubdir: "alice@example.com/Drive/X", Recursive: false},
		{DriveID: "same", LocalSubdir: "alice@example.com/Drive/X", Recursive: true},
	})
	if len(deduped) != 1 || !deduped[0].Recursive {
		t.Fatalf("expected deduplicateScopes to prioritize Recursive=true, got %+v", deduped)
	}
}

func TestStripOriginPrefixLegacyAndMigrateOriginPrefixes(t *testing.T) {
	if got := stripOriginPrefix("alice@example.com/Meu Drive/Sub", "alice@example.com", false); got != "Sub" {
		t.Fatalf("strip legacy My Drive = %q, want Sub", got)
	}
	if got := stripOriginPrefix("alice@example.com/Compartilhados/Team", "alice@example.com", true); got != "Team" {
		t.Fatalf("strip legacy Shared = %q, want Team", got)
	}
	if got := stripOriginPrefix("Drive/Work", "alice@example.com", false); got != "Work" {
		t.Fatalf("strip Drive = %q, want Work", got)
	}
	if got := stripOriginPrefix("Shared/Team", "alice@example.com", true); got != "Team" {
		t.Fatalf("strip Shared = %q, want Team", got)
	}

	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	email := "alice@example.com"
	legacyMyDrive := filepath.Join(localRoot, email, "Meu Drive")
	legacyShared := filepath.Join(localRoot, email, "Compartilhados")
	if err := os.MkdirAll(filepath.Join(legacyMyDrive, "Docs"), 0o755); err != nil {
		t.Fatalf("mkdir legacy mydrive: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(legacyShared, "Team"), 0o755); err != nil {
		t.Fatalf("mkdir legacy shared: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyMyDrive, "Docs", "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyShared, "Team", "b.txt"), []byte("shared"), 0o644); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}

	if err := st.UpsertNode(ctx, model.SyncNode{
		DriveID:      "n-my",
		LocalRelPath: email + "/Meu Drive/Docs/a.txt",
		Name:         "a.txt",
	}); err != nil {
		t.Fatalf("upsert n-my: %v", err)
	}
	if err := st.UpsertNode(ctx, model.SyncNode{
		DriveID:      "n-sh",
		LocalRelPath: email + "/Compartilhados/Team/b.txt",
		Name:         "b.txt",
	}); err != nil {
		t.Fatalf("upsert n-sh: %v", err)
	}

	if err := MigrateOriginPrefixes(ctx, st, localRoot, email); err != nil {
		t.Fatalf("MigrateOriginPrefixes: %v", err)
	}
	// Run a second time to verify idempotency.
	if err := MigrateOriginPrefixes(ctx, st, localRoot, email); err != nil {
		t.Fatalf("MigrateOriginPrefixes second pass: %v", err)
	}

	if _, err := os.Stat(legacyMyDrive); !os.IsNotExist(err) {
		t.Fatalf("expected legacy Meu Drive renamed away, stat err=%v", err)
	}
	if _, err := os.Stat(legacyShared); !os.IsNotExist(err) {
		t.Fatalf("expected legacy Compartilhados renamed away, stat err=%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(localRoot, email, "Drive", "Docs", "a.txt")); err != nil || string(data) != "hello" {
		t.Fatalf("migrated Drive file mismatch: err=%v data=%q", err, string(data))
	}
	if data, err := os.ReadFile(filepath.Join(localRoot, email, "Shared", "Team", "b.txt")); err != nil || string(data) != "shared" {
		t.Fatalf("migrated Shared file mismatch: err=%v data=%q", err, string(data))
	}

	nMy, _ := st.GetNodeByDriveID(ctx, "n-my")
	if nMy == nil || nMy.LocalRelPath != email+"/Drive/Docs/a.txt" {
		t.Fatalf("migrated n-my = %+v", nMy)
	}
	nSh, _ := st.GetNodeByDriveID(ctx, "n-sh")
	if nSh == nil || nSh.LocalRelPath != email+"/Shared/Team/b.txt" {
		t.Fatalf("migrated n-sh = %+v", nSh)
	}
}

func TestApplySelectedFoldersShallowDeselectAndRecursiveDowngrade(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	trashHome := t.TempDir()
	email := "alice@example.com"

	// Initial selection: Parent (Recursive: true) and Child Sub1 (Recursive: false).
	if err := ApplySelectedFolders(ctx, st, localRoot, trashHome, email, []model.SelectedFolder{
		{DriveID: "p-id", Name: "Parent", LocalSubdir: "Parent", Recursive: true},
		{DriveID: "sub1-id", Name: "Sub1", LocalSubdir: "Parent/Sub1", Recursive: false},
	}, false); err != nil {
		t.Fatalf("initial ApplySelectedFolders: %v", err)
	}

	// Seed baseline nodes and local files.
	for _, n := range []model.SyncNode{
		{DriveID: "p-id", LocalRelPath: email + "/Drive/Parent", Name: "Parent", IsFolder: true},
		{DriveID: "p-file", ParentDriveID: "p-id", LocalRelPath: email + "/Drive/Parent/direct.txt", Name: "direct.txt"},
		{DriveID: "sub1-id", ParentDriveID: "p-id", LocalRelPath: email + "/Drive/Parent/Sub1", Name: "Sub1", IsFolder: true},
		{DriveID: "sub1-file", ParentDriveID: "sub1-id", LocalRelPath: email + "/Drive/Parent/Sub1/keep.txt", Name: "keep.txt"},
		{DriveID: "sub2-id", ParentDriveID: "p-id", LocalRelPath: email + "/Drive/Parent/Sub2", Name: "Sub2", IsFolder: true},
		{DriveID: "sub2-file", ParentDriveID: "sub2-id", LocalRelPath: email + "/Drive/Parent/Sub2/deep.txt", Name: "deep.txt"},
	} {
		if err := st.UpsertNode(ctx, n); err != nil {
			t.Fatalf("UpsertNode %s: %v", n.DriveID, err)
		}
	}
	sub1File := filepath.Join(localRoot, email, "Drive", "Parent", "Sub1", "keep.txt")
	sub2File := filepath.Join(localRoot, email, "Drive", "Parent", "Sub2", "deep.txt")
	if err := os.MkdirAll(filepath.Dir(sub1File), 0o755); err != nil {
		t.Fatalf("mkdir sub1: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(sub2File), 0o755); err != nil {
		t.Fatalf("mkdir sub2: %v", err)
	}
	if err := os.WriteFile(sub1File, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write sub1File: %v", err)
	}
	if err := os.WriteFile(sub2File, []byte("deep"), 0o644); err != nil {
		t.Fatalf("write sub2File: %v", err)
	}

	// 1. Downgrade Parent Recursive: true -> false (keep Sub1 selected, trashUnselected=false).
	if err := ApplySelectedFolders(ctx, st, localRoot, trashHome, email, []model.SelectedFolder{
		{DriveID: "p-id", Name: "Parent", LocalSubdir: "Parent", Recursive: false},
		{DriveID: "sub1-id", Name: "Sub1", LocalSubdir: "Parent/Sub1", Recursive: false},
	}, false); err != nil {
		t.Fatalf("downgrade Parent to shallow: %v", err)
	}

	// Direct file, Parent, Sub1, and Sub1/keep.txt must remain in baseline; Sub2 and deep.txt must be cleared.
	for _, keepID := range []string{"p-id", "p-file", "sub1-id", "sub1-file"} {
		if n, _ := st.GetNodeByDriveID(ctx, keepID); n == nil {
			t.Fatalf("expected %s preserved after recursive->shallow downgrade", keepID)
		}
	}
	for _, dropID := range []string{"sub2-id", "sub2-file"} {
		if n, _ := st.GetNodeByDriveID(ctx, dropID); n != nil {
			t.Fatalf("expected %s cleared after recursive->shallow downgrade, got %+v", dropID, n)
		}
	}
	if _, err := os.Stat(sub2File); err != nil {
		t.Fatalf("expected local sub2File untouched when trashUnselected=false, err=%v", err)
	}

	// 2. Deselect shallow Parent while Sub1 remains selected -> clears p-id and direct.txt only!
	if err := ApplySelectedFolders(ctx, st, localRoot, trashHome, email, []model.SelectedFolder{
		{DriveID: "sub1-id", Name: "Sub1", LocalSubdir: "Parent/Sub1", Recursive: false},
	}, true); err != nil {
		t.Fatalf("deselect shallow Parent while Sub1 kept: %v", err)
	}

	if n, _ := st.GetNodeByDriveID(ctx, "p-id"); n != nil {
		t.Fatalf("expected p-id cleared")
	}
	if n, _ := st.GetNodeByDriveID(ctx, "p-file"); n != nil {
		t.Fatalf("expected direct file p-file cleared via DeleteDirectFileNodes")
	}
	for _, keepID := range []string{"sub1-id", "sub1-file"} {
		if n, _ := st.GetNodeByDriveID(ctx, keepID); n == nil {
			t.Fatalf("expected %s preserved when shallow parent deselected", keepID)
		}
	}
	if _, err := os.Stat(sub1File); err != nil {
		t.Fatalf("expected sub1File preserved on disk, err=%v", err)
	}
}

func TestSafeAbsPath_AndSanitizedDisambiguation(t *testing.T) {
	root := t.TempDir()

	// Reject empty, traversal, absolute, NUL, and symlinks.
	for _, bad := range []string{"", ".", "..", "a/../b", "/etc/passwd", "a\x00b", "dir//file"} {
		if _, err := safeAbsPath(root, bad); err == nil {
			t.Errorf("safeAbsPath(%q) expected error, got nil", bad)
		}
	}

	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := safeAbsPath(root, "escape/secret.txt"); err == nil {
		t.Fatal("safeAbsPath must reject intermediate symlink component")
	}

	// Leaf symlink must also be rejected.
	if err := os.Symlink(filepath.Join(outside, "target.txt"), filepath.Join(root, "leafsym.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := safeAbsPath(root, "leafsym.txt"); err == nil {
		t.Fatal("safeAbsPath must reject leaf symlink")
	}

	// disambiguateSelectedSubdirs sanitizes driveID suffixes.
	disamb := disambiguateSelectedSubdirs([]model.SelectedFolder{
		{DriveID: "id-1", Name: "Docs", LocalSubdir: "Docs"},
		{DriveID: "../../escape", Name: "Docs", LocalSubdir: "Docs"},
	})
	if len(disamb) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(disamb))
	}
	if strings.Contains(disamb[1].LocalSubdir, "/") {
		t.Fatalf("unsafe disambiguated subdir contains '/': %q", disamb[1].LocalSubdir)
	}
	if _, err := safeAbsPath(root, disamb[1].LocalSubdir); err != nil {
		t.Fatalf("disambiguated subdir rejected by safeAbsPath: %v", err)
	}
}

func TestWriteStreamAtomicAndBaselineAndCloneConfig(t *testing.T) {
	ctx := context.Background()

	// writeStreamAtomic prefers underlying writeErr over io.ErrClosedPipe.
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := writeStreamAtomic(filepath.Join(blocker, "child.txt"), 0o644, func(w io.Writer) error {
		for i := 0; i < 100; i++ {
			if _, wErr := w.Write([]byte("chunk-data-0123456789")); wErr != nil {
				return wErr
			}
		}
		return nil
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected underlying write error, got masked io.ErrClosedPipe: %v", err)
	}

	// upsertBaseline cleans stale r.baseByID when replacing duplicate local_rel_path.
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	r := &reconciler{
		ctx:        ctx,
		store:      st,
		baseByID:   make(map[string]*model.SyncNode),
		baseByPath: make(map[string]*model.SyncNode),
	}
	n1 := model.SyncNode{DriveID: "id-1", LocalRelPath: "a/b.txt", Name: "b.txt"}
	if err := r.upsertBaseline(n1); err != nil {
		t.Fatal(err)
	}
	n2 := model.SyncNode{DriveID: "id-2", LocalRelPath: "a/b.txt", Name: "b.txt"}
	if err := r.upsertBaseline(n2); err != nil {
		t.Fatal(err)
	}
	if _, stillPresent := r.baseByID["id-1"]; stillPresent {
		t.Fatalf("expected stale id-1 removed from r.baseByID")
	}
	if r.baseByID["id-2"] == nil || r.baseByPath["a/b.txt"].DriveID != "id-2" {
		t.Fatalf("expected id-2 active in baseline maps")
	}

	// cloneConfig clones Accounts slice without aliasing.
	orig := model.Config{
		IgnorePatterns: []string{"*.tmp"},
		Accounts:       []model.AccountConfig{{ID: "a1", Email: "a@example.com"}},
	}
	cloned := cloneConfig(orig)
	cloned.Accounts[0].Email = "mutated@example.com"
	if orig.Accounts[0].Email != "a@example.com" {
		t.Fatalf("cloneConfig aliased Accounts slice")
	}

	// resolveRemoteWebViewLink falls back to safe drive.google.com URL when WebViewLink is unsafe.
	srv := fakedrive.NewServer()
	defer srv.Close()
	rSafe := &reconciler{ctx: ctx, client: newTestClient(srv), dataDir: dir}
	rem := &remoteItem{
		File: drive.RemoteFile{
			ID:          "doc-phish-1",
			Name:        "Phish",
			MimeType:    drive.DocMime,
			WebViewLink: "file:///etc/passwd",
		},
	}
	shortcutAbs := filepath.Join(dir, "Phish.desktop")
	if _, _, err := rSafe.writeWorkspaceDesktopShortcut(rem, shortcutAbs); err != nil {
		t.Fatalf("writeWorkspaceDesktopShortcut: %v", err)
	}
	rawShortcut, err := os.ReadFile(shortcutAbs)
	if err != nil {
		t.Fatal(err)
	}
	if got := drive.ParseDesktopShortcutURL(rawShortcut); got != "https://drive.google.com/open?id=doc-phish-1" {
		t.Fatalf("shortcut URL = %q, want safe fallback", got)
	}
}

func TestListRemoteFoldersMyDriveSharedByOwnerStaysNotShared(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()

	// Create a folder in My Drive root with shared=true (simulating a folder owned by
	// the user and shared with someone else, e.g. spouse), plus a true Shared-with-me folder.
	resp, err := http.Post(srv.URL()+"/_admin/files", "application/json", strings.NewReader(
		`{"name":"Orcamento Familiar","parentId":"root","mimeType":"application/vnd.google-apps.folder","shared":true}`,
	))
	if err != nil {
		t.Fatalf("POST /_admin/files: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /_admin/files status = %d, want 200", resp.StatusCode)
	}
	sharedWithMe := srv.AddSharedFolder("Externo")

	client := newTestClient(srv)
	ctx := context.Background()

	myRoot, err := ListRemoteFolders(ctx, client, "", false)
	if err != nil {
		t.Fatalf("ListRemoteFolders(myDrive): %v", err)
	}
	if len(myRoot) != 1 || myRoot[0].Name != "Orcamento Familiar" {
		t.Fatalf("unexpected My Drive folders: %+v", myRoot)
	}
	if myRoot[0].IsShared {
		t.Fatalf("My Drive folder shared out by owner must have IsShared=false, got %+v", myRoot[0])
	}

	sharedList, err := ListRemoteFolders(ctx, client, "", true)
	if err != nil {
		t.Fatalf("ListRemoteFolders(shared): %v", err)
	}
	foundExterno := false
	for _, item := range sharedList {
		if item.DriveID == sharedWithMe.ID {
			foundExterno = true
			if !item.IsShared {
				t.Fatalf("expected Externo IsShared=true, got %+v", item)
			}
		}
	}
	if !foundExterno {
		t.Fatalf("expected %s in Shared-with-me folders: %+v", sharedWithMe.ID, sharedList)
	}
}
