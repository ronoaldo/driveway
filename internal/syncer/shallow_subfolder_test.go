package syncer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/syncer"
)

func TestShallowScope_NewLocalSubfolderAutoPromotedAndUploaded(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(cfg *model.Config) {
		cfg.SyncAllMyDrive = false
		cfg.SyncRootFiles = false
	})

	imgFolder := h.srv.AddFolder("Imagens", "")
	h.srv.AddFile("root-img.png", imgFolder.ID, "image/png", []byte("root-png"))
	unselectedSub := h.srv.AddFolder("Wallpapers", imgFolder.ID)
	h.srv.AddFile("bg.jpg", unselectedSub.ID, "image/jpeg", []byte("wallpaper-bytes"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{
			DriveID:     imgFolder.ID,
			Name:        "Imagens",
			LocalSubdir: "Imagens",
			Recursive:   false,
		},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	// Verify initial shallow sync: root-img.png downloaded, unselected Wallpapers not downloaded.
	if got := h.readLocal(myDriveRel("Imagens/root-img.png")); got != "root-png" {
		t.Fatalf("unexpected root-img.png content: %q", got)
	}
	h.assertNotExists(myDriveRel("Imagens/Wallpapers"))

	// User creates a brand-new local subfolder with nested subfolder and files.
	h.writeLocal(myDriveRel("Imagens/Personagens/heroi.png"), "hero-bytes")
	h.writeLocal(myDriveRel("Imagens/Personagens/Rascunhos/sketch.svg"), "<svg/>")

	h.syncOnce()

	// 1. Personagens must be created remotely under Imagens and added to selected_folders with Recursive=true.
	selected, err := h.store.ListSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("ListSelectedFolders: %v", err)
	}
	var promoted *model.SelectedFolder
	for i := range selected {
		if selected[i].LocalSubdir == "Imagens/Personagens" {
			promoted = &selected[i]
			break
		}
	}
	if promoted == nil {
		t.Fatalf("expected Imagens/Personagens in selected_folders, got %+v", selected)
	}
	if !promoted.Recursive {
		t.Fatalf("expected promoted Imagens/Personagens to have Recursive=true")
	}
	if promoted.ParentID != imgFolder.ID {
		t.Fatalf("expected promoted ParentID=%q, got %q", imgFolder.ID, promoted.ParentID)
	}

	// 2. Files and nested subfolders must be uploaded in the very same sync pass.
	remoteHero := h.findRemoteInFolder("heroi.png", promoted.DriveID)
	if remoteHero == nil {
		t.Fatalf("expected heroi.png uploaded inside remote Personagens (%s)", promoted.DriveID)
	}
	if got := string(remoteHero.Content); got != "hero-bytes" {
		t.Fatalf("unexpected remote heroi.png content: %q", got)
	}

	remoteRascunhos := h.findRemoteInFolder("Rascunhos", promoted.DriveID)
	if remoteRascunhos == nil || remoteRascunhos.MimeType != drive.FolderMimeType {
		t.Fatalf("expected nested folder Rascunhos created under Personagens")
	}
	remoteSketch := h.findRemoteInFolder("sketch.svg", remoteRascunhos.ID)
	if remoteSketch == nil {
		t.Fatalf("expected sketch.svg uploaded inside Rascunhos")
	}
	if got := string(remoteSketch.Content); got != "<svg/>" {
		t.Fatalf("unexpected remote sketch.svg content: %q", got)
	}

	// 3. No folder conflicts should exist, and subsequent remote additions inside Personagens sync down.
	if conflicts := h.engine.Status().FolderConflicts; len(conflicts) != 0 {
		t.Fatalf("expected no folder conflicts, got %+v", conflicts)
	}
	h.srv.AddFile("vilao.png", promoted.DriveID, "image/png", []byte("villain-bytes"))
	h.syncOnce()
	if got := h.readLocal(myDriveRel("Imagens/Personagens/vilao.png")); got != "villain-bytes" {
		t.Fatalf("unexpected vilao.png content: %q", got)
	}
}

func TestShallowScope_ExistingRemoteSubfolderGeneratesConflictAndRenameResolves(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(cfg *model.Config) {
		cfg.SyncAllMyDrive = false
		cfg.SyncRootFiles = false
	})

	imgFolder := h.srv.AddFolder("Imagens", "")
	remoteFotos := h.srv.AddFolder("Fotos", imgFolder.ID)
	h.srv.AddFile("remote.jpg", remoteFotos.ID, "image/jpeg", []byte("remote-photo"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{
			DriveID:     imgFolder.ID,
			Name:        "Imagens",
			LocalSubdir: "Imagens",
			Recursive:   false,
		},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	// User creates a local folder with the same name as the unselected remote folder "Fotos".
	h.writeLocal(myDriveRel("Imagens/Fotos/local.jpg"), "local-photo")
	h.syncOnce()

	// Conflict must be reported, local file must NOT be uploaded, remote file must NOT be downloaded.
	conflicts := h.engine.Status().FolderConflicts
	if len(conflicts) != 1 {
		t.Fatalf("expected 1 folder conflict, got %+v", conflicts)
	}
	c := conflicts[0]
	if c.FolderName != "Fotos" || c.RemoteDriveID != remoteFotos.ID || c.ParentDriveID != imgFolder.ID {
		t.Fatalf("unexpected conflict metadata: %+v", c)
	}
	h.assertNotExists(myDriveRel("Imagens/Fotos/remote.jpg"))
	if f := h.findRemoteInFolder("local.jpg", remoteFotos.ID); f != nil {
		t.Fatalf("local.jpg must not be uploaded before manual conflict resolution")
	}

	// Attempting to rename to an already-existing remote name must return ErrFolderNameCollision.
	if err := h.engine.ResolveFolderConflict(ctx, c.ID, model.FolderConflictRenameLocal, "Fotos"); !errors.Is(err, syncer.ErrFolderNameCollision) {
		t.Fatalf("expected ErrFolderNameCollision, got %v", err)
	}

	// Resolving via rename_local renames locally and clears conflict; next sync creates & uploads new remote folder.
	if err := h.engine.ResolveFolderConflict(ctx, c.ID, model.FolderConflictRenameLocal, "Fotos Locais"); err != nil {
		t.Fatalf("ResolveFolderConflict(rename_local): %v", err)
	}
	if got := h.engine.Status().FolderConflicts; len(got) != 0 {
		t.Fatalf("expected conflicts cleared after rename_local, got %+v", got)
	}
	h.assertNotExists(myDriveRel("Imagens/Fotos"))
	if got := h.readLocal(myDriveRel("Imagens/Fotos Locais/local.jpg")); got != "local-photo" {
		t.Fatalf("unexpected renamed local.jpg content: %q", got)
	}

	h.syncOnce()

	remoteNew := h.findRemoteInFolder("Fotos Locais", imgFolder.ID)
	if remoteNew == nil || remoteNew.MimeType != drive.FolderMimeType {
		t.Fatalf("expected remote folder 'Fotos Locais' created under Imagens")
	}
	uploaded := h.findRemoteInFolder("local.jpg", remoteNew.ID)
	if uploaded == nil || string(uploaded.Content) != "local-photo" {
		t.Fatalf("expected local.jpg uploaded inside 'Fotos Locais'")
	}
	// Original remote "Fotos" stays untouched.
	if f := h.findRemoteInFolder("local.jpg", remoteFotos.ID); f != nil {
		t.Fatalf("original remote Fotos should remain untouched")
	}
}

func TestShallowScope_ExistingRemoteSubfolderConflictSyncExistingResolves(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(cfg *model.Config) {
		cfg.SyncAllMyDrive = false
		cfg.SyncRootFiles = false
	})

	imgFolder := h.srv.AddFolder("Imagens", "")
	remoteFotos := h.srv.AddFolder("Fotos", imgFolder.ID)
	h.srv.AddFile("remote.jpg", remoteFotos.ID, "image/jpeg", []byte("remote-photo"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{
			DriveID:     imgFolder.ID,
			Name:        "Imagens",
			LocalSubdir: "Imagens",
			Recursive:   false,
		},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	h.syncOnce()

	h.writeLocal(myDriveRel("Imagens/Fotos/local.jpg"), "local-photo")
	h.syncOnce()

	conflicts := h.engine.Status().FolderConflicts
	if len(conflicts) != 1 {
		t.Fatalf("expected 1 folder conflict, got %+v", conflicts)
	}

	// User chooses to sync the already existing remote folder.
	if err := h.engine.ResolveFolderConflict(ctx, conflicts[0].ID, model.FolderConflictSyncExisting, ""); err != nil {
		t.Fatalf("ResolveFolderConflict(sync_existing): %v", err)
	}
	if got := h.engine.Status().FolderConflicts; len(got) != 0 {
		t.Fatalf("expected conflicts cleared after sync_existing, got %+v", got)
	}

	h.syncOnce()

	// Both files should now be synchronized in the existing remote folder.
	if got := h.readLocal(myDriveRel("Imagens/Fotos/remote.jpg")); got != "remote-photo" {
		t.Fatalf("expected remote.jpg downloaded, got %q", got)
	}
	if got := h.readLocal(myDriveRel("Imagens/Fotos/local.jpg")); got != "local-photo" {
		t.Fatalf("expected local.jpg preserved, got %q", got)
	}
	uploaded := h.findRemoteInFolder("local.jpg", remoteFotos.ID)
	if uploaded == nil || string(uploaded.Content) != "local-photo" {
		t.Fatalf("expected local.jpg uploaded into existing remote Fotos (%s)", remoteFotos.ID)
	}
}

func TestShallowScope_DeselectedKeptLocalFolderDoesNotTriggerConflict(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(cfg *model.Config) {
		cfg.SyncAllMyDrive = false
		cfg.SyncRootFiles = false
	})

	imgFolder := h.srv.AddFolder("Imagens", "")
	wallFolder := h.srv.AddFolder("Wallpapers", imgFolder.ID)
	h.srv.AddFile("bg.jpg", wallFolder.ID, "image/jpeg", []byte("wallpaper"))

	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: imgFolder.ID, Name: "Imagens", LocalSubdir: "Imagens", Recursive: false},
		{DriveID: wallFolder.ID, Name: "Wallpapers", ParentID: imgFolder.ID, LocalSubdir: "Imagens/Wallpapers", Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders initial: %v", err)
	}
	h.syncOnce()
	if got := h.readLocal(myDriveRel("Imagens/Wallpapers/bg.jpg")); got != "wallpaper" {
		t.Fatalf("unexpected bg.jpg content: %q", got)
	}

	// User unchecks Wallpapers and chooses "keep local files" (trashUnselected=false).
	if err := h.engine.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: imgFolder.ID, Name: "Imagens", LocalSubdir: "Imagens", Recursive: false},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders deselect: %v", err)
	}
	h.syncOnce()

	// Must NOT trigger a folder conflict because the user intentionally kept it local.
	if conflicts := h.engine.Status().FolderConflicts; len(conflicts) != 0 {
		t.Fatalf("expected no folder conflict for intentionally kept-local deselected folder, got %+v", conflicts)
	}

	// If user deletes the kept local folder and later creates a new one with the same name,
	// the stale ignored entry is cleaned up and a conflict IS detected.
	if err := os.RemoveAll(filepath.Join(h.localRoot, myDriveRel("Imagens/Wallpapers"))); err != nil {
		t.Fatalf("remove local Wallpapers: %v", err)
	}
	h.syncOnce()

	h.writeLocal(myDriveRel("Imagens/Wallpapers/new.jpg"), "new-bg")
	h.syncOnce()
	if conflicts := h.engine.Status().FolderConflicts; len(conflicts) != 1 {
		t.Fatalf("expected 1 folder conflict after recreating removed folder, got %+v", conflicts)
	}
}
