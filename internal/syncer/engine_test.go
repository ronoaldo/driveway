package syncer_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
	"github.com/ronoaldo/driveway/internal/syncer"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

func TestEngineAuthLifecycleAndPauseResume(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	srv.SetAccountEmail("familia@example.com")

	client := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	trashHome := t.TempDir()

	var statusMu sync.Mutex
	var states []model.SyncState
	var activities []model.ActivityEntry

	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
		},
		Drive:         nil, // start unauthenticated
		Store:         st,
		TrashDataHome: trashHome,
		Debounce:      50 * time.Millisecond,
		OnStatus: func(s model.StatusSnapshot) {
			statusMu.Lock()
			states = append(states, s.State)
			statusMu.Unlock()
		},
		OnActivity: func(a model.ActivityEntry) {
			statusMu.Lock()
			activities = append(activities, a)
			statusMu.Unlock()
		},
	})

	ctx := context.Background()

	// Unauthenticated state checks
	if got := eng.Status().State; got != model.StateUnauth {
		t.Fatalf("initial state = %q, want %q", got, model.StateUnauth)
	}
	if _, err := eng.ListRemoteFolders(ctx, "", false); !errors.Is(err, syncer.ErrUnauthenticated) {
		t.Fatalf("expected ErrUnauthenticated, got %v", err)
	}
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce while unauth should return nil, got %v", err)
	}

	// Attach authenticated Drive client
	srv.AddFile("boas_vindas.txt", "root", "text/plain", []byte("ola mundo"))
	eng.SetDriveClient(client, "familia@example.com")

	if snap := eng.Status(); snap.State != model.StateIdle || snap.AccountEmail != "familia@example.com" {
		t.Fatalf("unexpected status after SetDriveClient: %+v", snap)
	}

	// Pause -> SyncOnce must be a no-op
	eng.Pause()
	if !eng.IsPaused() || eng.Status().State != model.StatePaused {
		t.Fatalf("expected paused state, got paused=%v state=%q", eng.IsPaused(), eng.Status().State)
	}
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce while paused: %v", err)
	}
	myDriveFile := filepath.Join(localRoot, "familia@example.com", "Drive", "boas_vindas.txt")
	if _, err := os.Stat(myDriveFile); !os.IsNotExist(err) {
		t.Fatalf("file should not download while paused")
	}

	// Resume -> SyncOnce downloads file and updates LastSyncAt & RecentActivity
	eng.Resume()
	if eng.IsPaused() {
		t.Fatalf("expected resumed")
	}
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce after resume: %v", err)
	}

	data, err := os.ReadFile(myDriveFile)
	if err != nil || string(data) != "ola mundo" {
		t.Fatalf("expected boas_vindas.txt downloaded at %s, err=%v data=%q", myDriveFile, err, string(data))
	}

	snap := eng.Status()
	if snap.State != model.StateIdle {
		t.Fatalf("state after sync = %q, want idle", snap.State)
	}
	if snap.LastSyncAt == nil {
		t.Fatalf("expected LastSyncAt populated")
	}
	if len(snap.RecentActivity) == 0 {
		t.Fatalf("expected RecentActivity populated")
	}

	statusMu.Lock()
	actCount := len(activities)
	statusMu.Unlock()
	if actCount == 0 {
		t.Fatalf("expected OnActivity callback invoked")
	}

	// Logout -> clears client and transitions back to StateUnauth
	eng.SetDriveClient(nil, "")
	if snap := eng.Status(); snap.State != model.StateUnauth || snap.AccountEmail != "" {
		t.Fatalf("unexpected status after logout: %+v", snap)
	}
}

func TestEngineStartLiveInotifyWatcher(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()

	client := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	trashHome := t.TempDir()

	// Seed an initial remote file so startup sync downloads it (testing echo suppression too).
	srv.AddFile("inicial.txt", "root", "text/plain", []byte("do drive"))

	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     60, // long poll interval so upload MUST come from inotify watcher!
			FullScanIntervalMin: 60,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: trashHome,
		Debounce:      60 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- eng.Start(ctx)
	}()

	// Wait for initial sync to finish downloading inicial.txt under default fake account email.
	myDriveDir := filepath.Join(localRoot, "esposa@example.com", "Drive")
	waitFor(t, 5*time.Second, "initial sync", func() bool {
		snap := eng.Status()
		if snap.LastSyncAt == nil {
			return false
		}
		_, err := os.Stat(filepath.Join(myDriveDir, "inicial.txt"))
		return err == nil
	})

	// Write a brand-new local file and verify inotify triggers automatic upload!
	liveFile := filepath.Join(myDriveDir, "anotacao_ao_vivo.txt")
	if err := os.WriteFile(liveFile, []byte("escrito ao vivo"), 0o644); err != nil {
		t.Fatalf("write live file: %v", err)
	}

	var uploadedID string
	waitFor(t, 5*time.Second, "inotify upload of new file", func() bool {
		for _, f := range srv.ListAllStoredFiles() {
			if f.Name == "anotacao_ao_vivo.txt" && !f.Trashed && string(f.Content) == "escrito ao vivo" {
				uploadedID = f.ID
				return true
			}
		}
		return false
	})

	// Edit the same file after suppression window and verify inotify triggers automatic PATCH!
	time.Sleep(250 * time.Millisecond)
	if err := os.WriteFile(liveFile, []byte("escrito ao vivo v2"), 0o644); err != nil {
		t.Fatalf("update live file: %v", err)
	}

	waitFor(t, 5*time.Second, "inotify update of edited file", func() bool {
		f, ok := srv.GetStoredFile(uploadedID)
		return ok && string(f.Content) == "escrito ao vivo v2"
	})

	// Cancel context and ensure Start exits cleanly.
	cancel()
	select {
	case err := <-doneCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Start, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not shut down after context cancellation")
	}
}

func TestEngineConcurrentSyncOnceAndExportFormatSwitch(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()

	sheet := srv.AddWorkspaceFile("Planilha", "root", drive.SheetMime, map[string][]byte{
		"application/vnd.oasis.opendocument.spreadsheet":                    []byte("ods-bytes"),
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": []byte("xlsx-bytes"),
	})

	client := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 15,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      true,
	}

	eng := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
		Debounce:      50 * time.Millisecond,
	})

	// Run concurrent SyncOnce calls to verify serialization under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- eng.SyncOnce(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent SyncOnce error: %v", err)
		}
	}

	odsPath := filepath.Join(localRoot, "esposa@example.com", "Drive", "Planilha.ods")
	xlsxPath := filepath.Join(localRoot, "esposa@example.com", "Drive", "Planilha.xlsx")

	if b, err := os.ReadFile(odsPath); err != nil || string(b) != "ods-bytes" {
		t.Fatalf("Planilha.ods = %q, err=%v", string(b), err)
	}

	// Switch ExportFormat from ODF to OOXML and sync -> should re-export as .xlsx and remove old .ods.
	cfg.ExportFormat = model.FormatOOXML
	eng.UpdateConfig(cfg)
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce after format switch: %v", err)
	}

	if b, err := os.ReadFile(xlsxPath); err != nil || string(b) != "xlsx-bytes" {
		t.Fatalf("Planilha.xlsx = %q, err=%v", string(b), err)
	}
	if _, err := os.Stat(odsPath); !os.IsNotExist(err) {
		t.Fatalf("expected old Planilha.ods removed after format switch, stat err=%v", err)
	}
	if pc := srv.PatchCount(sheet.ID); pc != 0 {
		t.Fatalf("format switch must not patch Drive, got %d patches", pc)
	}
}

func TestEngineSelectiveHierarchySwitchAndZeroDuplication(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	srv.SetAccountEmail("conta@example.com")

	pastaA := srv.AddFolder("pasta a", "root")
	pastaB := srv.AddFolder("pasta b", pastaA.ID)
	srv.AddFile("arquivo.txt", pastaB.ID, "text/plain", []byte("conteudo b"))
	srv.AddFile("raiz_a.txt", pastaA.ID, "text/plain", []byte("conteudo a"))
	srv.AddFile("fora.txt", "root", "text/plain", []byte("fora do escopo"))

	client := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	trashHome := t.TempDir()
	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 15,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      false,
	}

	eng := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		TrashDataHome: trashHome,
		Debounce:      50 * time.Millisecond,
	})
	eng.SetDriveClient(client, "conta@example.com")

	ctx := context.Background()

	// Select only "pasta b" with empty LocalSubdir -> SetSelectedFolders must resolve "pasta a/pasta b".
	if err := eng.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: pastaB.ID, Name: "pasta b", ParentID: pastaA.ID},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders(pasta b): %v", err)
	}

	sel, err := eng.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	if len(sel) != 1 || sel[0].LocalSubdir != "pasta a/pasta b" {
		t.Fatalf("expected LocalSubdir=pasta a/pasta b, got %+v", sel)
	}

	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce(pasta b): %v", err)
	}

	bFile := filepath.Join(localRoot, "conta@example.com", "Drive", "pasta a", "pasta b", "arquivo.txt")
	aFile := filepath.Join(localRoot, "conta@example.com", "Drive", "pasta a", "raiz_a.txt")
	rootFile := filepath.Join(localRoot, "conta@example.com", "Drive", "fora.txt")

	if data, err := os.ReadFile(bFile); err != nil || string(data) != "conteudo b" {
		t.Fatalf("expected %s with 'conteudo b', got err=%v data=%q", bFile, err, string(data))
	}
	if _, err := os.Stat(aFile); !os.IsNotExist(err) {
		t.Fatalf("raiz_a.txt should not be synced yet")
	}
	if _, err := os.Stat(rootFile); !os.IsNotExist(err) {
		t.Fatalf("fora.txt should not be synced yet")
	}

	// Switch to recursive parent "pasta a" even with trashUnselected=true:
	// "pasta a/pasta b" is under "pasta a" so it must NOT be trashed or duplicated!
	if err := eng.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: pastaA.ID, Name: "pasta a", ParentID: "root", Recursive: true},
	}, true); err != nil {
		t.Fatalf("SetSelectedFolders(pasta a): %v", err)
	}
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce(pasta a): %v", err)
	}

	if data, err := os.ReadFile(bFile); err != nil || string(data) != "conteudo b" {
		t.Fatalf("expected %s preserved at exact same path, err=%v data=%q", bFile, err, string(data))
	}
	if data, err := os.ReadFile(aFile); err != nil || string(data) != "conteudo a" {
		t.Fatalf("expected %s downloaded, err=%v data=%q", aFile, err, string(data))
	}
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(bFile), "arquivo (*).txt")); len(matches) != 0 {
		t.Fatalf("expected zero conflict duplicates, got %v", matches)
	}
	// Verify no duplicate nested pasta a/pasta a exists
	if _, err := os.Stat(filepath.Join(localRoot, "conta@example.com", "Drive", "pasta a", "pasta a")); !os.IsNotExist(err) {
		t.Fatalf("unexpected duplicated nested directory pasta a/pasta a")
	}

	// Switch to SyncAllMyDrive=true -> keeps exact same path for pasta a and pasta b, plus syncs fora.txt.
	cfg.SyncAllMyDrive = true
	eng.UpdateConfig(cfg)
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce(SyncAllMyDrive): %v", err)
	}

	if data, err := os.ReadFile(bFile); err != nil || string(data) != "conteudo b" {
		t.Fatalf("expected %s unchanged after SyncAllMyDrive=true, err=%v data=%q", bFile, err, string(data))
	}
	if data, err := os.ReadFile(aFile); err != nil || string(data) != "conteudo a" {
		t.Fatalf("expected %s unchanged after SyncAllMyDrive=true, err=%v data=%q", aFile, err, string(data))
	}
	if data, err := os.ReadFile(rootFile); err != nil || string(data) != "fora do escopo" {
		t.Fatalf("expected %s synced under SyncAllMyDrive=true, err=%v data=%q", rootFile, err, string(data))
	}
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(bFile), "arquivo (*).txt")); len(matches) != 0 {
		t.Fatalf("expected zero conflict duplicates after SyncAllMyDrive=true, got %v", matches)
	}
}

func TestEngineSyncAllMyDriveIncludesSharedAndDeselectActivity(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	srv.SetAccountEmail("user@example.com")

	srv.AddFile("meu.txt", "root", "text/plain", []byte("meu arquivo"))
	sharedRoot := srv.AddSharedFolder("Compartilhada")
	srv.AddFile("shared_root.txt", sharedRoot.ID, "text/plain", []byte("raiz compartilhada"))
	sharedSub := srv.AddFolder("SubShared", sharedRoot.ID)
	srv.AddFile("shared_sub.txt", sharedSub.ID, "text/plain", []byte("sub compartilhada"))

	client := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var actMu sync.Mutex
	var recorded []model.ActivityEntry

	localRoot := t.TempDir()
	trashHome := t.TempDir()

	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: trashHome,
		Debounce:      50 * time.Millisecond,
		OnActivity: func(a model.ActivityEntry) {
			actMu.Lock()
			recorded = append(recorded, a)
			actMu.Unlock()
		},
	})
	eng.SetDriveClient(client, "user@example.com")

	ctx := context.Background()

	// Verify ListRemoteFolders(shared=true, parentID=sharedRoot.ID) lists SubShared with IsShared=true.
	subList, err := eng.ListRemoteFolders(ctx, sharedRoot.ID, true)
	if err != nil {
		t.Fatalf("ListRemoteFolders shared child: %v", err)
	}
	if len(subList) != 1 || subList[0].DriveID != sharedSub.ID || !subList[0].IsShared {
		t.Fatalf("unexpected shared children: %+v", subList)
	}

	// Select shared subfolder while SyncAllMyDrive=true.
	if err := eng.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: sharedSub.ID, Name: "SubShared", ParentID: sharedRoot.ID, IsShared: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders(sharedSub): %v", err)
	}

	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}

	myFile := filepath.Join(localRoot, "user@example.com", "Drive", "meu.txt")
	sharedSubFile := filepath.Join(localRoot, "user@example.com", "Shared", "Compartilhada", "SubShared", "shared_sub.txt")
	sharedRootFile := filepath.Join(localRoot, "user@example.com", "Shared", "Compartilhada", "shared_root.txt")

	if data, err := os.ReadFile(myFile); err != nil || string(data) != "meu arquivo" {
		t.Fatalf("expected %s synced, err=%v data=%q", myFile, err, string(data))
	}
	if data, err := os.ReadFile(sharedSubFile); err != nil || string(data) != "sub compartilhada" {
		t.Fatalf("expected %s synced even with SyncAllMyDrive=true, err=%v data=%q", sharedSubFile, err, string(data))
	}
	if _, err := os.Stat(sharedRootFile); !os.IsNotExist(err) {
		t.Fatalf("shared_root.txt should not be synced when only SubShared is selected")
	}

	// Deselect with trashUnselected=false -> records "sync" activity and keeps local file.
	actMu.Lock()
	recorded = nil
	actMu.Unlock()

	if err := eng.SetSelectedFolders(ctx, nil, false); err != nil {
		t.Fatalf("deselect keep local: %v", err)
	}

	actMu.Lock()
	keepActs := append([]model.ActivityEntry(nil), recorded...)
	recorded = nil
	actMu.Unlock()

	if len(keepActs) != 1 || keepActs[0].Action != "sync" || keepActs[0].Path != "user@example.com/Shared/Compartilhada/SubShared" || keepActs[0].AccountEmail != "user@example.com" {
		t.Fatalf("expected 1 sync deselection activity with account_email, got %+v", keepActs)
	}
	if _, err := os.Stat(sharedSubFile); err != nil {
		t.Fatalf("expected %s preserved on disk when trashUnselected=false, err=%v", sharedSubFile, err)
	}

	// Re-select sharedRoot, sync, then deselect with trashUnselected=true -> records "trash_local" and trashes folder.
	if err := eng.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: sharedRoot.ID, Name: "Compartilhada", IsShared: true},
	}, false); err != nil {
		t.Fatalf("re-select sharedRoot: %v", err)
	}
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce(sharedRoot): %v", err)
	}
	if _, err := os.Stat(sharedRootFile); err != nil {
		t.Fatalf("expected %s downloaded, err=%v", sharedRootFile, err)
	}

	actMu.Lock()
	recorded = nil
	actMu.Unlock()

	if err := eng.SetSelectedFolders(ctx, nil, true); err != nil {
		t.Fatalf("deselect with trash: %v", err)
	}

	actMu.Lock()
	trashActs := append([]model.ActivityEntry(nil), recorded...)
	actMu.Unlock()

	if len(trashActs) != 1 || trashActs[0].Action != "trash_local" || trashActs[0].Path != "user@example.com/Shared/Compartilhada" {
		t.Fatalf("expected 1 trash_local deselection activity, got %+v", trashActs)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "user@example.com", "Shared", "Compartilhada")); !os.IsNotExist(err) {
		t.Fatalf("expected Compartilhada moved to trash")
	}

	// Verify activity was also persisted in store.
	recent, err := st.ListRecentActivity(ctx, 10)
	if err != nil {
		t.Fatalf("ListRecentActivity: %v", err)
	}
	var sawTrashLocal bool
	for _, a := range recent {
		if a.Action == "trash_local" && a.Path == "user@example.com/Shared/Compartilhada" {
			sawTrashLocal = true
			break
		}
	}
	if !sawTrashLocal {
		t.Fatalf("expected trash_local entry persisted in store, got %+v", recent)
	}
}

func TestEngineSetSelectedFoldersCollisionDisambiguation(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	srv.SetAccountEmail("user@example.com")

	dup1 := srv.AddFolder("Projetos", "root")
	dup2 := srv.AddFolder("Projetos", "root")
	sharedDup := srv.AddSharedFolder("Projetos")

	client := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           t.TempDir(),
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
		},
		Drive: client,
		Store: st,
	})
	eng.SetDriveClient(client, "user@example.com")

	ctx := context.Background()
	if err := eng.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: dup1.ID, Name: "Projetos"},
		{DriveID: dup2.ID, Name: "Projetos"},
		{DriveID: sharedDup.ID, Name: "Projetos", IsShared: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}

	got, err := eng.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	byID := make(map[string]model.SelectedFolder, len(got))
	for _, sf := range got {
		byID[sf.DriveID] = sf
	}

	shortDup2 := dup2.ID
	if len(shortDup2) > 8 {
		shortDup2 = shortDup2[:8]
	}
	wantDup2 := "Projetos (" + shortDup2 + ")"

	if byID[dup1.ID].LocalSubdir != "Projetos" {
		t.Fatalf("dup1 LocalSubdir = %q, want Projetos", byID[dup1.ID].LocalSubdir)
	}
	if byID[dup2.ID].LocalSubdir != wantDup2 {
		t.Fatalf("dup2 LocalSubdir = %q, want %q", byID[dup2.ID].LocalSubdir, wantDup2)
	}
	// Shared folder has distinct origin so it must NOT be suffixed as a collision with My Drive!
	if byID[sharedDup.ID].LocalSubdir != "Projetos" {
		t.Fatalf("sharedDup LocalSubdir = %q, want Projetos", byID[sharedDup.ID].LocalSubdir)
	}
}

func TestEngineAutomaticOriginMigrationAndSyncRootFilesUpdate(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	srv.SetAccountEmail("legacy@example.com")

	rootFile := srv.AddFile("root_doc.txt", "root", "text/plain", []byte("root v1"))
	sub := srv.AddFolder("Sub", "root")
	srv.AddFile("sub_doc.txt", sub.ID, "text/plain", []byte("sub v1"))

	client := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	email := "legacy@example.com"
	legacyDir := filepath.Join(localRoot, email, "Meu Drive")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("mkdir legacy: %v", err)
	}
	legacyPath := filepath.Join(legacyDir, "root_doc.txt")
	if err := os.WriteFile(legacyPath, []byte("root v1"), 0o644); err != nil {
		t.Fatalf("write legacy file: %v", err)
	}
	stInfo, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatalf("stat legacy file: %v", err)
	}
	if err := st.UpsertNode(context.Background(), model.SyncNode{
		DriveID:        rootFile.ID,
		ParentDriveID:  "root",
		LocalRelPath:   email + "/Meu Drive/root_doc.txt",
		Name:           "root_doc.txt",
		RemoteMD5:      rootFile.MD5Checksum,
		LocalMD5:       rootFile.MD5Checksum,
		LocalSize:      stInfo.Size(),
		LocalMtimeUnix: stInfo.ModTime().UnixNano(),
		RemoteMtime:    rootFile.ModifiedTime,
		RemoteVersion:  rootFile.Version,
	}); err != nil {
		t.Fatalf("upsert legacy node: %v", err)
	}

	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 15,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      false,
		SyncRootFiles:       false,
	}

	eng := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(client, email)

	ctx := context.Background()
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce initial: %v", err)
	}

	// Legacy directory and SQLite baseline path must be migrated to Drive automatically.
	if _, err := os.Stat(legacyDir); !os.IsNotExist(err) {
		t.Fatalf("expected legacy Meu Drive migrated away")
	}
	migratedPath := filepath.Join(localRoot, email, "Drive", "root_doc.txt")
	if data, err := os.ReadFile(migratedPath); err != nil || string(data) != "root v1" {
		t.Fatalf("expected migrated file at %s, err=%v data=%q", migratedPath, err, string(data))
	}
	node, err := st.GetNodeByDriveID(ctx, rootFile.ID)
	if err != nil || node == nil || node.LocalRelPath != email+"/Drive/root_doc.txt" {
		t.Fatalf("expected migrated node path, got %+v, err=%v", node, err)
	}

	// Enable SyncRootFiles via UpdateConfig -> syncs root files without downloading Sub.
	srv.AddFile("new_root.txt", "root", "text/plain", []byte("new root"))
	cfg.SyncRootFiles = true
	eng.UpdateConfig(cfg)
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce after SyncRootFiles=true: %v", err)
	}

	if data, err := os.ReadFile(filepath.Join(localRoot, email, "Drive", "new_root.txt")); err != nil || string(data) != "new root" {
		t.Fatalf("expected new_root.txt downloaded after SyncRootFiles=true, err=%v data=%q", err, string(data))
	}
	if _, err := os.Stat(filepath.Join(localRoot, email, "Drive", "Sub")); !os.IsNotExist(err) {
		t.Fatalf("expected Sub folder NOT downloaded under SyncRootFiles=true")
	}
}

type mockExportControlClient struct {
	drive.Client
	exportErr        error
	exportCalls      atomic.Int32
	exportStarted    chan struct{}
	exportRelease    chan struct{}
	exportLinkBytes  []byte
	exportLinkErr    error
	trashCalls       atomic.Int32
	slowDownloadOnce chan struct{}
	downloadStarted  chan struct{}
}

func (c *mockExportControlClient) ExportFile(ctx context.Context, fileID, exportMime string, w io.Writer) error {
	c.exportCalls.Add(1)
	if c.exportStarted != nil {
		select {
		case c.exportStarted <- struct{}{}:
		default:
		}
	}
	if c.exportRelease != nil {
		select {
		case <-c.exportRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if c.exportErr != nil {
		return c.exportErr
	}
	return c.Client.ExportFile(ctx, fileID, exportMime, w)
}

func (c *mockExportControlClient) ExportFileViaLink(ctx context.Context, fileID, exportMime string, w io.Writer) error {
	if c.exportLinkErr != nil {
		return c.exportLinkErr
	}
	_, err := w.Write(c.exportLinkBytes)
	return err
}

func (c *mockExportControlClient) TrashFile(ctx context.Context, fileID string) error {
	c.trashCalls.Add(1)
	return c.Client.TrashFile(ctx, fileID)
}

func (c *mockExportControlClient) DownloadFile(ctx context.Context, fileID string, w io.Writer) error {
	if c.slowDownloadOnce != nil {
		if c.downloadStarted != nil {
			select {
			case c.downloadStarted <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.slowDownloadOnce:
		}
	}
	return c.Client.DownloadFile(ctx, fileID, w)
}

func TestIgnoreMatcherRemoteAndBaselineNeverTrashesDirectoryFile(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	const email = "kde@example.com"
	srv.SetAccountEmail(email)

	dotDir := srv.AddFile(".directory", "root", "text/plain", []byte("[Desktop Entry]\nIcon=folder\n"))
	okFile := srv.AddFile("notes.txt", "root", "text/plain", []byte("hello"))

	baseClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &mockExportControlClient{Client: baseClient}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
			SyncRootFiles:       true,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(client, email)

	ctx := context.Background()
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce 1: %v", err)
	}

	// .directory must NOT be downloaded locally and must NOT enter baseline.
	if _, err := os.Stat(filepath.Join(localRoot, email, "Drive", ".directory")); !os.IsNotExist(err) {
		t.Fatalf("expected remote .directory to be ignored locally")
	}
	if node, _ := st.GetNodeByDriveID(ctx, dotDir.ID); node != nil {
		t.Fatalf("expected remote .directory NOT in baseline, got %+v", node)
	}
	if data, err := os.ReadFile(filepath.Join(localRoot, email, "Drive", "notes.txt")); err != nil || string(data) != "hello" {
		t.Fatalf("expected notes.txt synced, err=%v data=%q", err, string(data))
	}

	// Simulate a legacy baseline entry for .directory (from before this fix):
	// next sync must clean up the baseline without calling TrashFile on Drive.
	if err := st.UpsertNode(ctx, model.SyncNode{
		DriveID:      dotDir.ID,
		LocalRelPath: email + "/Drive/.directory",
		Name:         ".directory",
		MimeType:     "text/plain",
		RemoteMD5:    dotDir.MD5Checksum,
		LastSyncedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertNode(.directory): %v", err)
	}
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce 2: %v", err)
	}
	if got := client.trashCalls.Load(); got != 0 {
		t.Fatalf("expected 0 TrashFile calls for ignored .directory, got %d", got)
	}
	if node, _ := st.GetNodeByDriveID(ctx, dotDir.ID); node != nil {
		t.Fatalf("expected legacy .directory baseline cleaned up")
	}
	if got, gErr := baseClient.GetFile(ctx, dotDir.ID); gErr != nil || got == nil || got.Trashed {
		t.Fatalf("expected remote .directory untouched on Drive, got %+v (err=%v)", got, gErr)
	}
	if got, gErr := baseClient.GetFile(ctx, okFile.ID); gErr != nil || got == nil || got.Trashed {
		t.Fatalf("expected notes.txt untouched, got %+v (err=%v)", got, gErr)
	}
}

func TestItemErrorIsolationEndOfQueueAndCooldown(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	const email = "err@example.com"
	srv.SetAccountEmail(email)

	// A_big sorts before B_ok; without isolation, B_ok would be starved forever.
	srv.AddWorkspaceFile("A_big", "root", drive.SlideMime, map[string][]byte{
		"application/vnd.oasis.opendocument.presentation": []byte("unused"),
	})
	srv.AddFile("B_ok.txt", "root", "text/plain", []byte("ok-data"))

	baseClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &mockExportControlClient{
		Client: baseClient,
		exportErr: &drive.APIError{
			StatusCode: http.StatusForbidden,
			Message:    "This file is too large to be exported.",
		},
		exportLinkErr: errors.New("no export link"),
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	localRoot := t.TempDir()
	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
			SyncRootFiles:       true,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
		Now:           func() time.Time { return now },
	})
	eng.SetDriveClient(client, email)

	ctx := context.Background()
	err = eng.SyncOnce(ctx)
	if err == nil {
		t.Fatalf("expected SyncOnce to report item error for A_big")
	}
	// End-of-queue retry means ExportFile was attempted twice (initial + end of queue).
	if got := client.exportCalls.Load(); got != 2 {
		t.Fatalf("expected 2 export attempts (initial + end-of-queue), got %d", got)
	}
	// B_ok.txt MUST still be downloaded despite A_big failing!
	if data, rErr := os.ReadFile(filepath.Join(localRoot, email, "Drive", "B_ok.txt")); rErr != nil || string(data) != "ok-data" {
		t.Fatalf("expected B_ok.txt synced despite A_big failure, err=%v data=%q", rErr, string(data))
	}
	// Must NOT create .desktop for exportable format.
	if _, sErr := os.Stat(filepath.Join(localRoot, email, "Drive", "A_big.desktop")); !os.IsNotExist(sErr) {
		t.Fatalf("expected no .desktop fallback for exportable format")
	}

	// Next sync within cooldown (10s later): A_big is skipped, C_ok.txt syncs cleanly.
	now = now.Add(10 * time.Second)
	srv.AddFile("C_ok.txt", "root", "text/plain", []byte("c-data"))
	if err := eng.SyncOnce(ctx); err != nil {
		t.Fatalf("expected SyncOnce 2 to succeed while A_big is in cooldown, got %v", err)
	}
	if got := client.exportCalls.Load(); got != 2 {
		t.Fatalf("expected A_big skipped during cooldown (still 2 calls), got %d", got)
	}
	if data, rErr := os.ReadFile(filepath.Join(localRoot, email, "Drive", "C_ok.txt")); rErr != nil || string(data) != "c-data" {
		t.Fatalf("expected C_ok.txt synced, err=%v data=%q", rErr, string(data))
	}
}

func TestExportSizeLimitFallsBackToExportLinks(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	const email = "links@example.com"
	srv.SetAccountEmail(email)

	srv.AddWorkspaceFile("Deck", "root", drive.SlideMime, map[string][]byte{
		"application/vnd.oasis.opendocument.presentation": []byte("unused"),
	})

	baseClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &mockExportControlClient{
		Client: baseClient,
		exportErr: &drive.APIError{
			StatusCode: http.StatusForbidden,
			Message:    "This file is too large to be exported.",
		},
		exportLinkBytes: []byte("odp-via-export-links"),
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
			SyncRootFiles:       true,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(client, email)

	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce with exportLinks fallback failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(localRoot, email, "Drive", "Deck.odp")); err != nil || string(data) != "odp-via-export-links" {
		t.Fatalf("expected Deck.odp from exportLinks, err=%v data=%q", err, string(data))
	}
}

func TestPermanentExportFailureFallsBackToErrorDesktopShortcut(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	const email = "fallback@example.com"
	srv.SetAccountEmail(email)

	srv.AddWorkspaceFile("Deck", "root", drive.SlideMime, map[string][]byte{
		"application/vnd.oasis.opendocument.presentation":                           []byte("unused"),
		"application/vnd.openxmlformats-officedocument.presentationml.presentation": []byte("pptx-ok"),
	})

	baseClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &mockExportControlClient{
		Client: baseClient,
		exportErr: &drive.APIError{
			StatusCode: http.StatusBadRequest,
			Reason:     "badRequest",
			Message:    "Bad Request",
		},
		exportLinkErr: &drive.APIError{
			StatusCode: http.StatusBadRequest,
			Reason:     "badRequest",
			Message:    "Bad Request",
		},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 15,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      true,
		SyncRootFiles:       true,
	}
	eng := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		DataDir:       dataDir,
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(client, email)

	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 1 failed: %v", err)
	}

	desktopPath := filepath.Join(localRoot, email, "Drive", "Deck.desktop")
	desktopBytes, err := os.ReadFile(desktopPath)
	if err != nil {
		t.Fatalf("expected fallback Deck.desktop: %v", err)
	}
	if !strings.Contains(string(desktopBytes), "Icon=driveway-error\n") {
		t.Fatalf("expected Icon=driveway-error in Deck.desktop, got:\n%s", string(desktopBytes))
	}
	wantIconFile := filepath.Join(dataDir, "icons", "hicolor", "scalable", "apps", "driveway-error.svg")
	if _, err := os.Stat(wantIconFile); err != nil {
		t.Fatalf("expected %s to exist: %v", wantIconFile, err)
	}

	callsAfterFirst := client.exportCalls.Load()
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 2 failed: %v", err)
	}
	if got := client.exportCalls.Load(); got != callsAfterFirst {
		t.Fatalf("expected no retry of failing export while remote unchanged: got %d calls, want %d", got, callsAfterFirst)
	}

	// Switching to OOXML (.pptx) should re-attempt export and replace Deck.desktop with Deck.pptx.
	client.exportErr = nil
	cfg.ExportFormat = model.FormatOOXML
	eng.UpdateConfig(cfg)
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 3 (OOXML) failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(localRoot, email, "Drive", "Deck.pptx")); err != nil || string(data) != "pptx-ok" {
		t.Fatalf("expected Deck.pptx after format switch, err=%v data=%q", err, string(data))
	}
	if _, err := os.Stat(desktopPath); !os.IsNotExist(err) {
		t.Fatalf("expected Deck.desktop removed after successful pptx export, stat err=%v", err)
	}
}

func TestSetSelectedFoldersAndPausePreemptActiveSync(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	const email = "preempt@example.com"
	srv.SetAccountEmail(email)

	sub := srv.AddFolder("Sub", "root")
	srv.AddFile("slow.bin", "root", "application/octet-stream", []byte("slow"))

	baseClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	client := &mockExportControlClient{
		Client:           baseClient,
		slowDownloadOnce: release,
		downloadStarted:  started,
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           t.TempDir(),
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
			SyncRootFiles:       true,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(client, email)

	syncDone := make(chan error, 1)
	go func() {
		syncDone <- eng.SyncOnce(context.Background())
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for slow download to start")
	}

	setDone := make(chan error, 1)
	go func() {
		setDone <- eng.SetSelectedFolders(context.Background(), []model.SelectedFolder{
			{DriveID: sub.ID, Name: sub.Name, Recursive: true},
		}, false)
	}()

	select {
	case err := <-setDone:
		if err != nil {
			t.Fatalf("SetSelectedFolders failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("SetSelectedFolders deadlocked/hung waiting on active SyncOnce")
	}

	select {
	case <-syncDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("SyncOnce did not exit promptly after preemption")
	}

	// Pause must also preempt an active sync without hanging.
	go func() {
		_ = eng.SyncOnce(context.Background())
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		// If SyncOnce is downloading slow.bin under new scope or skipped, ensure Pause still returns fast.
	}
	pauseDone := make(chan struct{})
	go func() {
		eng.Pause()
		close(pauseDone)
	}()
	select {
	case <-pauseDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Pause hung waiting on active SyncOnce")
	}
	close(release)
}

func TestEngine_UpdateConfigClearsStaleInFlightItemFailures(t *testing.T) {
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	srv.AddWorkspaceFile("Ata", "root", drive.DocMime, nil)

	httpClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	exportStarted := make(chan struct{}, 1)
	exportRelease := make(chan struct{})
	client := &mockExportControlClient{
		Client:        httpClient,
		exportStarted: exportStarted,
		exportRelease: exportRelease,
		exportErr:     &drive.APIError{StatusCode: 404, Message: "export not available"},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	email := "test@example.com"
	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 15,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      true,
	}

	eng := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(client, email)

	// Start a sync pass under WorkspaceDownloadOnly that will fail exporting Ata.
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- eng.SyncOnce(context.Background())
	}()

	select {
	case <-exportStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for in-flight ExportFile")
	}

	// Switch to WorkspaceShortcut while the old pass is still in flight.
	cfg.WorkspaceMode = model.WorkspaceShortcut
	eng.UpdateConfig(cfg)

	// Release the stale in-flight export failure.
	close(exportRelease)
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for first SyncOnce to finish")
	}

	// The next SyncOnce under WorkspaceShortcut must NOT skip Ata due to stale cooldown.
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce under WorkspaceShortcut failed: %v", err)
	}

	shortcutPath := filepath.Join(localRoot, email, "Drive", "Ata.desktop")
	if _, err := os.Stat(shortcutPath); err != nil {
		t.Fatalf("expected Ata.desktop to be created immediately after WorkspaceMode switch, stat err: %v", err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

type slowListClient struct {
	drive.Client
	delay       time.Duration
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (c *slowListClient) ListFolderChildren(ctx context.Context, folderID string) ([]drive.RemoteFile, error) {
	cur := c.inFlight.Add(1)
	for {
		prev := c.maxInFlight.Load()
		if cur <= prev || c.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer c.inFlight.Add(-1)

	select {
	case <-time.After(c.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return c.Client.ListFolderChildren(ctx, folderID)
}

type countingGetFileClient struct {
	drive.Client
	mu     sync.Mutex
	counts map[string]int
}

func (c *countingGetFileClient) GetFile(ctx context.Context, fileID string) (*drive.RemoteFile, error) {
	c.mu.Lock()
	if c.counts == nil {
		c.counts = make(map[string]int)
	}
	c.counts[fileID]++
	c.mu.Unlock()
	return c.Client.GetFile(ctx, fileID)
}

func (c *countingGetFileClient) count(fileID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[fileID]
}

func TestEngine_ConcurrentFolderScanAndProgress(t *testing.T) {
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	email := "scan@example.com"
	srv.SetAccountEmail(email)

	var selections []model.SelectedFolder
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("Folder%02d", i)
		top := srv.AddFolder(name, "root")
		sub := srv.AddFolder("Sub", top.ID)
		srv.AddFile("note.txt", sub.ID, "text/plain", []byte(name))
		selections = append(selections, model.SelectedFolder{
			DriveID:     top.ID,
			Name:        top.Name,
			LocalSubdir: top.Name,
			Recursive:   true,
		})
	}

	httpClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &slowListClient{
		Client: httpClient,
		delay:  25 * time.Millisecond,
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var (
		snapsMu sync.Mutex
		snaps   []model.StatusSnapshot
	)
	localRoot := t.TempDir()
	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      false,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
		OnStatus: func(snap model.StatusSnapshot) {
			snapsMu.Lock()
			snaps = append(snaps, snap)
			snapsMu.Unlock()
		},
	})
	eng.SetDriveClient(client, email)

	if err := eng.SetSelectedFolders(context.Background(), selections, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}

	if gotMax := client.maxInFlight.Load(); gotMax < 2 {
		t.Fatalf("expected concurrent ListFolderChildren (maxInFlight >= 2), got %d", gotMax)
	}

	snapsMu.Lock()
	sawScanProgress := false
	for _, s := range snaps {
		if s.State == model.StateSyncing && s.ProgressTotal > 0 && strings.HasPrefix(s.CurrentFile, "Verificando pasta") {
			sawScanProgress = true
			break
		}
	}
	snapsMu.Unlock()
	if !sawScanProgress {
		t.Fatalf("expected non-zero folder-scan progress snapshot during SyncOnce, got none")
	}

	for i := 0; i < 8; i++ {
		p := filepath.Join(localRoot, email, "Drive", fmt.Sprintf("Folder%02d", i), "Sub", "note.txt")
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected synced file %q: %v", p, err)
		}
	}
}

func TestEngine_SetSelectedFoldersCachesSharedAncestors(t *testing.T) {
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	email := "cache@example.com"
	srv.SetAccountEmail(email)

	sharedParent := srv.AddFolder("SharedParent", "root")
	var selections []model.SelectedFolder
	for i := 0; i < 10; i++ {
		child := srv.AddFolder(fmt.Sprintf("Child%02d", i), sharedParent.ID)
		selections = append(selections, model.SelectedFolder{
			DriveID:   child.ID,
			Name:      child.Name,
			Recursive: true,
		})
	}

	httpClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &countingGetFileClient{Client: httpClient}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot: t.TempDir(),
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(client, email)

	if err := eng.SetSelectedFolders(context.Background(), selections, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}

	if got := client.count(sharedParent.ID); got != 1 {
		t.Fatalf("expected GetFile(%q) to be called once due to caching, got %d", sharedParent.ID, got)
	}

	stored, err := eng.GetSelectedFolders(context.Background())
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	if len(stored) != 10 {
		t.Fatalf("expected 10 stored folders, got %d", len(stored))
	}
	for i, sf := range stored {
		want := fmt.Sprintf("SharedParent/Child%02d", i)
		if sf.LocalSubdir != want {
			t.Fatalf("stored[%d].LocalSubdir = %q, want %q", i, sf.LocalSubdir, want)
		}
	}
}

type bulkTrackingClient struct {
	drive.Client
	listAllCalls   atomic.Int32
	listBatchCalls atomic.Int32
	listChildCalls atomic.Int32
}

func (c *bulkTrackingClient) ListFolderChildren(ctx context.Context, folderID string) ([]drive.RemoteFile, error) {
	c.listChildCalls.Add(1)
	return c.Client.ListFolderChildren(ctx, folderID)
}

func (c *bulkTrackingClient) ListMultiFolderChildren(ctx context.Context, folderIDs []string) ([]drive.RemoteFile, error) {
	c.listBatchCalls.Add(1)
	if bl, ok := c.Client.(drive.BatchFolderLister); ok {
		return bl.ListMultiFolderChildren(ctx, folderIDs)
	}
	return nil, errors.New("underlying client does not implement BatchFolderLister")
}

func (c *bulkTrackingClient) ListAllFiles(ctx context.Context, onPage func(loaded int)) ([]drive.RemoteFile, error) {
	c.listAllCalls.Add(1)
	if bl, ok := c.Client.(drive.BulkLister); ok {
		return bl.ListAllFiles(ctx, onPage)
	}
	return nil, errors.New("underlying client does not implement BulkLister")
}

func TestEngine_BulkListTriggeredOnManySelectedFolders(t *testing.T) {
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	email := "bulk@example.com"
	srv.SetAccountEmail(email)

	// Create 1505 top-level folders (>= bulkListFolderThreshold) each with a nested subfolder and file,
	// plus an unselected folder that must NOT be synced.
	unselected := srv.AddFolder("Unselected", "root")
	srv.AddFile("secret.txt", unselected.ID, "text/plain", []byte("skip"))

	var selections []model.SelectedFolder
	for i := 0; i < 1505; i++ {
		name := fmt.Sprintf("Bulk%04d", i)
		top := srv.AddFolder(name, "root")
		sub := srv.AddFolder("Nested", top.ID)
		srv.AddFile("data.txt", sub.ID, "text/plain", []byte(name))
		selections = append(selections, model.SelectedFolder{
			DriveID:     top.ID,
			Name:        top.Name,
			LocalSubdir: top.Name,
			Recursive:   true,
		})
	}

	httpClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &bulkTrackingClient{Client: httpClient}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      false,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(client, email)

	if err := eng.SetSelectedFolders(context.Background(), selections, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}

	if gotAll := client.listAllCalls.Load(); gotAll != 1 {
		t.Fatalf("expected ListAllFiles to be called once, got %d", gotAll)
	}
	if gotChild := client.listChildCalls.Load(); gotChild != 0 {
		t.Fatalf("expected 0 ListFolderChildren calls when bulk listing triggers, got %d", gotChild)
	}

	for i := 0; i < 1505; i++ {
		p := filepath.Join(localRoot, email, "Drive", fmt.Sprintf("Bulk%04d", i), "Nested", "data.txt")
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("expected synced file %q: %v", p, err)
		}
		if string(b) != fmt.Sprintf("Bulk%04d", i) {
			t.Fatalf("file %q content = %q", p, string(b))
		}
	}
	if _, err := os.Stat(filepath.Join(localRoot, email, "Drive", "Unselected")); !os.IsNotExist(err) {
		t.Fatalf("expected Unselected folder not to be synced, stat err = %v", err)
	}
}

func TestEngine_BatchParentListingForMediumFolderCount(t *testing.T) {
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	email := "batch@example.com"
	srv.SetAccountEmail(email)

	// 200 selected folders (< bulkListFolderThreshold=1500) should use batched OR queries
	// instead of ListAllFiles or 400 individual ListFolderChildren calls.
	var selections []model.SelectedFolder
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("Batch%03d", i)
		top := srv.AddFolder(name, "root")
		sub := srv.AddFolder("Sub", top.ID)
		srv.AddFile("item.txt", sub.ID, "text/plain", []byte(name))
		selections = append(selections, model.SelectedFolder{
			DriveID:     top.ID,
			Name:        top.Name,
			LocalSubdir: top.Name,
			Recursive:   true,
		})
	}

	httpClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &bulkTrackingClient{Client: httpClient}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 360,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      false,
		},
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng.SetDriveClient(client, email)

	if err := eng.SetSelectedFolders(context.Background(), selections, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}

	if gotAll := client.listAllCalls.Load(); gotAll != 0 {
		t.Fatalf("expected 0 ListAllFiles calls for 200 folders, got %d", gotAll)
	}
	if gotBatch := client.listBatchCalls.Load(); gotBatch == 0 || gotBatch > 40 {
		t.Fatalf("expected batched ListMultiFolderChildren calls in [1..40], got %d", gotBatch)
	}
	if gotChild := client.listChildCalls.Load(); gotChild != 0 {
		t.Fatalf("expected 0 single-folder ListFolderChildren calls, got %d", gotChild)
	}
	for i := 0; i < 200; i++ {
		p := filepath.Join(localRoot, email, "Drive", fmt.Sprintf("Batch%03d", i), "Sub", "item.txt")
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected synced file %q: %v", p, err)
		}
	}
}

func TestEngine_DiskSpaceWarningPausesBeforeDownload(t *testing.T) {
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	email := "disk@example.com"
	srv.SetAccountEmail(email)
	payload := make([]byte, 4096)
	srv.AddFile("grande.bin", "root", "application/octet-stream", payload)

	httpClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var avail atomic.Int64
	avail.Store(1024) // 1 KiB available < 4 KiB required

	localRoot := t.TempDir()
	eng := syncer.NewEngine(syncer.Options{
		Config: model.Config{
			LocalRoot:           localRoot,
			PollIntervalSec:     30,
			FullScanIntervalMin: 15,
			WorkspaceMode:       model.WorkspaceDownloadOnly,
			ExportFormat:        model.FormatODF,
			SyncAllMyDrive:      true,
		},
		Drive:         httpClient,
		Store:         st,
		TrashDataHome: t.TempDir(),
		DiskSpaceFn: func(string) (int64, error) {
			return avail.Load(), nil
		},
	})
	eng.SetDriveClient(httpClient, email)

	err = eng.SyncOnce(context.Background())
	var diskErr *syncer.InsufficientDiskSpaceError
	if !errors.As(err, &diskErr) {
		t.Fatalf("expected InsufficientDiskSpaceError, got %v", err)
	}

	snap := eng.Status()
	if snap.State != model.StatePaused || !snap.DiskSpaceWarning {
		t.Fatalf("expected StatePaused with DiskSpaceWarning=true, got state=%q warning=%v", snap.State, snap.DiskSpaceWarning)
	}
	if snap.EstimatedDownloadBytes != 4096 || snap.AvailableDiskBytes != 1024 {
		t.Fatalf("unexpected byte counts: est=%d avail=%d", snap.EstimatedDownloadBytes, snap.AvailableDiskBytes)
	}
	if _, statErr := os.Stat(filepath.Join(localRoot, email, "Drive", "grande.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("expected grande.bin NOT to be downloaded when disk space is insufficient, statErr=%v", statErr)
	}

	// Free disk space and resume -> warning clears and file downloads cleanly.
	avail.Store(1 << 20)
	eng.Resume()
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce after Resume: %v", err)
	}
	snap = eng.Status()
	if snap.State != model.StateIdle || snap.DiskSpaceWarning {
		t.Fatalf("expected StateIdle with DiskSpaceWarning=false after Resume, got state=%q warning=%v", snap.State, snap.DiskSpaceWarning)
	}
	if _, statErr := os.Stat(filepath.Join(localRoot, email, "Drive", "grande.bin")); statErr != nil {
		t.Fatalf("expected grande.bin to be downloaded after Resume: %v", statErr)
	}
}

func TestEngine_RestartUsesIncrementalWhenTokenAndScopeExist(t *testing.T) {
	srv := fakedrive.NewServer()
	t.Cleanup(srv.Close)

	email := "inc@example.com"
	srv.SetAccountEmail(email)
	srv.AddFile("hello.txt", "root", "text/plain", []byte("hi"))

	httpClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &bulkTrackingClient{Client: httpClient}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	localRoot := t.TempDir()
	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 360,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      true,
	}

	eng1 := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng1.SetDriveClient(client, email)
	if err := eng1.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial SyncOnce: %v", err)
	}
	if client.listAllCalls.Load() != 1 {
		t.Fatalf("expected 1 ListAllFiles on initial sync, got %d", client.listAllCalls.Load())
	}

	// Simulate daemon restart with a fresh Engine sharing the persisted Store.
	client.listAllCalls.Store(0)
	client.listChildCalls.Store(0)
	eng2 := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
	})
	eng2.SetDriveClient(client, email)
	if err := eng2.SyncOnce(context.Background()); err != nil {
		t.Fatalf("restarted SyncOnce: %v", err)
	}
	if client.listAllCalls.Load() != 0 || client.listChildCalls.Load() != 0 {
		t.Fatalf("expected restarted SyncOnce to use incremental changes only, got listAll=%d listChild=%d",
			client.listAllCalls.Load(), client.listChildCalls.Load())
	}

	// Second explicit full scan must reuse persisted last_bulk_item_count for progressTotal.
	var (
		snapsMu sync.Mutex
		snaps   []model.StatusSnapshot
	)
	eng3 := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
		OnStatus: func(snap model.StatusSnapshot) {
			snapsMu.Lock()
			snaps = append(snaps, snap)
			snapsMu.Unlock()
		},
	})
	eng3.SetDriveClient(client, email)
	eng3.TriggerFullSync()
	if err := eng3.SyncOnce(context.Background()); err != nil {
		t.Fatalf("second full SyncOnce: %v", err)
	}
	snapsMu.Lock()
	sawRetainedTotal := false
	for _, s := range snaps {
		if strings.HasPrefix(s.CurrentFile, "Listando Drive") && s.ProgressTotal >= 1 && s.ProgressDone <= s.ProgressTotal {
			sawRetainedTotal = true
			break
		}
	}
	snapsMu.Unlock()
	if !sawRetainedTotal {
		t.Fatalf("expected second full scan to report progress against retained last_bulk_item_count")
	}
}

func TestEngineFormatSwitchCollisionWithBinaryHomonym(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	srv.SetAccountEmail("user@example.com")

	// Folder contains BOTH a Google Sheet ("Sales Force") and a binary Excel file ("Sales Force.xlsx").
	// Under ODF, they map to "Sales Force.ods" and "Sales Force.xlsx" with no collision.
	// Switching to OOXML makes the Google Sheet map to "Sales Force.xlsx", colliding with the binary file
	// which gets disambiguated to "Sales Force (<id>).xlsx".
	sheet := srv.AddWorkspaceFile("Sales Force", "root", drive.SheetMime, map[string][]byte{
		"application/vnd.oasis.opendocument.spreadsheet":                    []byte("sheet-ods-bytes"),
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": []byte("sheet-xlsx-bytes"),
	})
	binXlsx := srv.AddFile("Sales Force.xlsx", "root",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		[]byte("binary-xlsx-original"))

	client := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	localRoot := t.TempDir()

	cfg := model.Config{
		LocalRoot:           localRoot,
		SyncAllMyDrive:      true,
		WorkspaceMode:       model.WorkspaceBidirectional,
		ExportFormat:        model.FormatODF,
		PollIntervalSec:     60,
		FullScanIntervalMin: 360,
	}

	eng := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
		Debounce:      50 * time.Millisecond,
	})
	eng.SetDriveClient(client, "user@example.com")

	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial ODF SyncOnce: %v", err)
	}

	driveDir := filepath.Join(localRoot, "user@example.com", "Drive")
	odsPath := filepath.Join(driveDir, "Sales Force.ods")
	xlsxPath := filepath.Join(driveDir, "Sales Force.xlsx")

	if b, err := os.ReadFile(odsPath); err != nil || string(b) != "sheet-ods-bytes" {
		t.Fatalf("initial Sales Force.ods = %q, err=%v", string(b), err)
	}
	if b, err := os.ReadFile(xlsxPath); err != nil || string(b) != "binary-xlsx-original" {
		t.Fatalf("initial Sales Force.xlsx = %q, err=%v", string(b), err)
	}

	// Switch to OOXML and sync twice (second cycle catches any accidental local deletion / re-upload).
	cfg.ExportFormat = model.FormatOOXML
	eng.UpdateConfig(cfg)
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("OOXML SyncOnce #1: %v", err)
	}
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("OOXML SyncOnce #2: %v", err)
	}

	// Old .ods must be removed.
	if _, err := os.Stat(odsPath); !os.IsNotExist(err) {
		t.Fatalf("expected old Sales Force.ods removed, stat err=%v", err)
	}

	// Both files must exist on disk with their own distinct, uncorrupted contents.
	sheetNode, err := st.GetNodeByDriveID(context.Background(), sheet.ID)
	if err != nil || sheetNode == nil {
		t.Fatalf("GetNodeByDriveID(sheet): node=%v err=%v", sheetNode, err)
	}
	binNode, err := st.GetNodeByDriveID(context.Background(), binXlsx.ID)
	if err != nil || binNode == nil {
		t.Fatalf("GetNodeByDriveID(binXlsx): node=%v err=%v", binNode, err)
	}
	if sheetNode.LocalRelPath == binNode.LocalRelPath {
		t.Fatalf("expected distinct local paths after disambiguation, both got %q", sheetNode.LocalRelPath)
	}

	sheetAbs := filepath.Join(localRoot, filepath.FromSlash(sheetNode.LocalRelPath))
	binAbs := filepath.Join(localRoot, filepath.FromSlash(binNode.LocalRelPath))

	if b, err := os.ReadFile(sheetAbs); err != nil || string(b) != "sheet-xlsx-bytes" {
		t.Fatalf("sheet file (%s) = %q, err=%v; want sheet-xlsx-bytes", sheetNode.LocalRelPath, string(b), err)
	}
	if b, err := os.ReadFile(binAbs); err != nil || string(b) != "binary-xlsx-original" {
		t.Fatalf("binary file (%s) = %q, err=%v; want binary-xlsx-original", binNode.LocalRelPath, string(b), err)
	}

	// Neither file may have been patched/uploaded or trashed on Drive.
	if pc := srv.PatchCount(sheet.ID); pc != 0 {
		t.Fatalf("expected 0 patches on Google Sheet, got %d", pc)
	}
	if pc := srv.PatchCount(binXlsx.ID); pc != 0 {
		t.Fatalf("expected 0 patches on binary xlsx, got %d", pc)
	}
	if rf, err := client.GetFile(context.Background(), sheet.ID); err != nil || rf.Trashed {
		t.Fatalf("Google Sheet must not be trashed: rf=%+v err=%v", rf, err)
	}
	if rf, err := client.GetFile(context.Background(), binXlsx.ID); err != nil || rf.Trashed {
		t.Fatalf("binary xlsx must not be trashed: rf=%+v err=%v", rf, err)
	}
}

type failOnceDownloadClient struct {
	drive.Client
	mu     sync.Mutex
	failID string
	err    error
}

func (c *failOnceDownloadClient) DownloadFile(ctx context.Context, fileID string, w io.Writer) error {
	c.mu.Lock()
	shouldFail := c.failID == fileID && c.err != nil
	err := c.err
	c.mu.Unlock()
	if shouldFail {
		return err
	}
	return c.Client.DownloadFile(ctx, fileID, w)
}

func TestEngine_UpdateConfigNonSyncPreservesItemFailuresAndRetry(t *testing.T) {
	srv := fakedrive.NewServer()
	defer srv.Close()
	const email = "retry@example.com"
	srv.SetAccountEmail(email)

	badFile := srv.AddFile("bad.txt", "root", "text/plain", []byte("recovered-bytes"))
	srv.AddFile("ok.txt", "root", "text/plain", []byte("ok-bytes"))

	baseClient := drive.NewHTTPClient(nil,
		drive.WithBaseURL(srv.URL()+"/drive/v3"),
		drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
		drive.WithRetryBaseDelay(time.Millisecond),
	)
	client := &failOnceDownloadClient{
		Client: baseClient,
		failID: badFile.ID,
		err:    &drive.APIError{StatusCode: http.StatusInternalServerError, Message: "transient 500"},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	localRoot := t.TempDir()
	cfg := model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 360,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      true,
		DesktopNotify:       true,
	}

	eng := syncer.NewEngine(syncer.Options{
		Config:        cfg,
		Drive:         client,
		Store:         st,
		TrashDataHome: t.TempDir(),
		Now:           nowFn,
	})
	eng.SetDriveClient(client, email)

	// First pass fails on bad.txt (and advances start_page_token).
	if err := eng.SyncOnce(context.Background()); err == nil {
		t.Fatalf("expected SyncOnce to return error for failing bad.txt")
	}
	badLocal := filepath.Join(localRoot, email, "Drive", "bad.txt")
	if _, statErr := os.Stat(badLocal); !os.IsNotExist(statErr) {
		t.Fatalf("expected bad.txt absent after failed download, stat err=%v", statErr)
	}

	// Updating non-sync settings (PollIntervalSec, DesktopNotify) must NOT drop itemFailures.
	cfg.PollIntervalSec = 45
	cfg.DesktopNotify = false
	eng.UpdateConfig(cfg)

	// Clear transient error and advance past 1-minute failure cooldown without adding any Drive changes.
	client.mu.Lock()
	client.err = nil
	client.mu.Unlock()

	clockMu.Lock()
	now = now.Add(2 * time.Minute)
	clockMu.Unlock()

	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("expected retry SyncOnce to succeed, got %v", err)
	}
	if got, err := os.ReadFile(badLocal); err != nil || string(got) != "recovered-bytes" {
		t.Fatalf("expected bad.txt retried and downloaded after non-sync UpdateConfig, got=%q err=%v", string(got), err)
	}
}

type transientPassClient struct {
	drive.Client
	mu              sync.Mutex
	failListChanges bool
	listErr         error
	listErrOnce     bool
	probeFn         func(context.Context) error
}

func (c *transientPassClient) GetStartPageToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	shouldFail := c.failListChanges
	err := c.listErr
	once := c.listErrOnce
	if once && shouldFail {
		c.failListChanges = false
	}
	c.mu.Unlock()
	if shouldFail {
		if err == nil {
			err = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}
		return "", err
	}
	return c.Client.GetStartPageToken(ctx)
}

func (c *transientPassClient) ListChanges(ctx context.Context, pageToken string) ([]drive.Change, string, string, error) {
	c.mu.Lock()
	shouldFail := c.failListChanges
	err := c.listErr
	once := c.listErrOnce
	if once && shouldFail {
		c.failListChanges = false
	}
	c.mu.Unlock()
	if shouldFail {
		if err == nil {
			err = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}
		return nil, "", "", err
	}
	return c.Client.ListChanges(ctx, pageToken)
}

func (c *transientPassClient) ProbeOnline(ctx context.Context) error {
	c.mu.Lock()
	fn := c.probeFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	if p, ok := c.Client.(drive.OnlineProber); ok {
		return p.ProbeOnline(ctx)
	}
	return nil
}

func TestEngine_TransientNetworkErrorOfflineAndRecovery(t *testing.T) {
	t.Run("offline_sets_StateOffline_with_zero_error_logs", func(t *testing.T) {
		srv := fakedrive.NewServer()
		defer srv.Close()
		const email = "offline@example.com"
		srv.SetAccountEmail(email)

		baseClient := drive.NewHTTPClient(nil,
			drive.WithBaseURL(srv.URL()+"/drive/v3"),
			drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
			drive.WithRetryBaseDelay(time.Millisecond),
		)

		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()

		var actMu sync.Mutex
		var errorActs []model.ActivityEntry

		eng := syncer.NewEngine(syncer.Options{
			Config: model.Config{
				LocalRoot:           t.TempDir(),
				PollIntervalSec:     30,
				FullScanIntervalMin: 360,
				WorkspaceMode:       model.WorkspaceDownloadOnly,
				ExportFormat:        model.FormatODF,
				SyncAllMyDrive:      true,
			},
			Drive:         baseClient,
			Store:         st,
			TrashDataHome: t.TempDir(),
			OnActivity: func(a model.ActivityEntry) {
				if a.Action == "error" {
					actMu.Lock()
					errorActs = append(errorActs, a)
					actMu.Unlock()
				}
			},
		})
		eng.SetDriveClient(baseClient, email)

		// Initial sync establishes baseline & start_page_token.
		if err := eng.SyncOnce(context.Background()); err != nil {
			t.Fatalf("initial SyncOnce: %v", err)
		}

		// Close server to simulate full network loss.
		srv.Close()

		if err := eng.SyncOnce(context.Background()); err != nil {
			t.Fatalf("expected SyncOnce while offline to return nil, got %v", err)
		}
		snap := eng.Status()
		if snap.State != model.StateOffline {
			t.Fatalf("State = %q, want %q", snap.State, model.StateOffline)
		}
		if snap.LastError != "" {
			t.Fatalf("LastError = %q, want empty while offline", snap.LastError)
		}

		actMu.Lock()
		gotErrCount := len(errorActs)
		actMu.Unlock()
		if gotErrCount != 0 {
			t.Fatalf("expected 0 error activities while offline, got %d (%+v)", gotErrCount, errorActs)
		}
		if recent, listErr := st.ListRecentActivity(context.Background(), 20); listErr == nil {
			for _, act := range recent {
				if act.Action == "error" {
					t.Fatalf("unexpected persisted error activity while offline: %+v", act)
				}
			}
		}
	})

	t.Run("ephemeral_blip_with_online_probe_retries_and_succeeds_without_error", func(t *testing.T) {
		srv := fakedrive.NewServer()
		defer srv.Close()
		const email = "blip@example.com"
		srv.SetAccountEmail(email)

		baseClient := drive.NewHTTPClient(nil,
			drive.WithBaseURL(srv.URL()+"/drive/v3"),
			drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
			drive.WithRetryBaseDelay(time.Millisecond),
		)
		tc := &transientPassClient{Client: baseClient}

		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()

		var actMu sync.Mutex
		var errorActs []model.ActivityEntry

		eng := syncer.NewEngine(syncer.Options{
			Config: model.Config{
				LocalRoot:           t.TempDir(),
				PollIntervalSec:     30,
				FullScanIntervalMin: 360,
				WorkspaceMode:       model.WorkspaceDownloadOnly,
				ExportFormat:        model.FormatODF,
				SyncAllMyDrive:      true,
			},
			Drive:         tc,
			Store:         st,
			TrashDataHome: t.TempDir(),
			OnActivity: func(a model.ActivityEntry) {
				if a.Action == "error" {
					actMu.Lock()
					errorActs = append(errorActs, a)
					actMu.Unlock()
				}
			},
		})
		eng.SetDriveClient(tc, email)
		if err := eng.SyncOnce(context.Background()); err != nil {
			t.Fatalf("initial SyncOnce: %v", err)
		}

		// Simulate post-connection DNS blip on first ListChanges call, while probe succeeds.
		tc.mu.Lock()
		tc.failListChanges = true
		tc.listErrOnce = true
		tc.listErr = &net.DNSError{Err: "no such host", Name: "www.googleapis.com"}
		tc.mu.Unlock()

		if err := eng.SyncOnce(context.Background()); err != nil {
			t.Fatalf("expected SyncOnce to recover silently after online probe, got %v", err)
		}
		snap := eng.Status()
		if snap.State != model.StateIdle {
			t.Fatalf("State = %q, want %q", snap.State, model.StateIdle)
		}
		if snap.LastError != "" {
			t.Fatalf("LastError = %q, want empty", snap.LastError)
		}
		actMu.Lock()
		gotErrCount := len(errorActs)
		actMu.Unlock()
		if gotErrCount != 0 {
			t.Fatalf("expected 0 error activities on ephemeral blip, got %d", gotErrCount)
		}
	})

	t.Run("confirmed_online_persistent_failure_logs_error", func(t *testing.T) {
		srv := fakedrive.NewServer()
		defer srv.Close()
		const email = "realerr@example.com"
		srv.SetAccountEmail(email)

		baseClient := drive.NewHTTPClient(nil,
			drive.WithBaseURL(srv.URL()+"/drive/v3"),
			drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
			drive.WithRetryBaseDelay(time.Millisecond),
		)
		tc := &transientPassClient{Client: baseClient}

		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()

		var actMu sync.Mutex
		var errorActs []model.ActivityEntry

		eng := syncer.NewEngine(syncer.Options{
			Config: model.Config{
				LocalRoot:           t.TempDir(),
				PollIntervalSec:     30,
				FullScanIntervalMin: 360,
				WorkspaceMode:       model.WorkspaceDownloadOnly,
				ExportFormat:        model.FormatODF,
				SyncAllMyDrive:      true,
			},
			Drive:         tc,
			Store:         st,
			TrashDataHome: t.TempDir(),
			OnActivity: func(a model.ActivityEntry) {
				if a.Action == "error" {
					actMu.Lock()
					errorActs = append(errorActs, a)
					actMu.Unlock()
				}
			},
		})
		eng.SetDriveClient(tc, email)
		if err := eng.SyncOnce(context.Background()); err != nil {
			t.Fatalf("initial SyncOnce: %v", err)
		}

		// ListChanges keeps failing even though ProbeOnline succeeds.
		tc.mu.Lock()
		tc.failListChanges = true
		tc.listErrOnce = false
		tc.listErr = &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
		tc.mu.Unlock()

		if err := eng.SyncOnce(context.Background()); err == nil {
			t.Fatal("expected SyncOnce error when confirmed online and failing persistently")
		}
		if snap := eng.Status(); snap.State != model.StateError {
			t.Fatalf("State = %q, want %q", snap.State, model.StateError)
		}
		actMu.Lock()
		gotErrCount := len(errorActs)
		actMu.Unlock()
		if gotErrCount == 0 {
			t.Fatal("expected error activity when confirmed online and persistently failing")
		}
	})

	t.Run("start_loop_probes_with_backoff_and_recovers_automatically", func(t *testing.T) {
		srv := fakedrive.NewServer()
		defer srv.Close()
		const email = "backoff@example.com"
		srv.SetAccountEmail(email)

		baseClient := drive.NewHTTPClient(nil,
			drive.WithBaseURL(srv.URL()+"/drive/v3"),
			drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
			drive.WithRetryBaseDelay(time.Millisecond),
		)

		var online atomic.Bool
		var probeCalls atomic.Int32
		tc := &transientPassClient{
			Client:          baseClient,
			failListChanges: true,
			listErr:         &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ENETUNREACH},
			probeFn: func(context.Context) error {
				probeCalls.Add(1)
				if !online.Load() {
					return &net.OpError{Op: "probe", Net: "ip", Err: syscall.ENETUNREACH}
				}
				return nil
			},
		}

		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()

		localRoot := t.TempDir()
		var stateMu sync.Mutex
		var observedStates []model.SyncState
		var errorActs int

		eng := syncer.NewEngine(syncer.Options{
			Config: model.Config{
				LocalRoot:           localRoot,
				PollIntervalSec:     60,
				FullScanIntervalMin: 360,
				WorkspaceMode:       model.WorkspaceDownloadOnly,
				ExportFormat:        model.FormatODF,
				SyncAllMyDrive:      true,
			},
			Drive:                 tc,
			Store:                 st,
			TrashDataHome:         t.TempDir(),
			OfflineRetryBaseDelay: 15 * time.Millisecond,
			OnStatus: func(s model.StatusSnapshot) {
				stateMu.Lock()
				observedStates = append(observedStates, s.State)
				stateMu.Unlock()
			},
			OnActivity: func(a model.ActivityEntry) {
				if a.Action == "error" {
					stateMu.Lock()
					errorActs++
					stateMu.Unlock()
				}
			},
		})
		eng.SetDriveClient(tc, email)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- eng.Start(ctx)
		}()

		// Wait until engine enters StateOffline and runs at least 2 backoff probes.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if eng.Status().State == model.StateOffline && probeCalls.Load() >= 2 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if eng.Status().State != model.StateOffline || probeCalls.Load() < 2 {
			cancel()
			<-done
			t.Fatalf("expected StateOffline with >=2 probes, got state=%q probes=%d", eng.Status().State, probeCalls.Load())
		}

		// Record how many StateSyncing transitions happened so far; offline probes must NOT flash StateSyncing.
		stateMu.Lock()
		syncingCountBefore := 0
		for _, s := range observedStates {
			if s == model.StateSyncing {
				syncingCountBefore++
			}
		}
		stateMu.Unlock()
		time.Sleep(40 * time.Millisecond)
		stateMu.Lock()
		syncingCountAfterWait := 0
		for _, s := range observedStates {
			if s == model.StateSyncing {
				syncingCountAfterWait++
			}
		}
		stateMu.Unlock()
		if syncingCountAfterWait != syncingCountBefore {
			cancel()
			<-done
			t.Fatalf("offline backoff probes must not flash StateSyncing: before=%d after=%d", syncingCountBefore, syncingCountAfterWait)
		}

		// Bring network back online and add a remote file.
		srv.AddFile("recuperado.txt", "root", "text/plain", []byte("online again"))
		tc.mu.Lock()
		tc.failListChanges = false
		tc.mu.Unlock()
		online.Store(true)

		deadline = time.Now().Add(3 * time.Second)
		targetPath := filepath.Join(localRoot, email, "Drive", "recuperado.txt")
		for time.Now().Before(deadline) {
			if eng.Status().State == model.StateIdle {
				if data, readErr := os.ReadFile(targetPath); readErr == nil && string(data) == "online again" {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
		}

		cancel()
		<-done

		got, readErr := os.ReadFile(targetPath)
		if readErr != nil || string(got) != "online again" {
			t.Fatalf("expected automatic recovery sync of recuperado.txt, got=%q err=%v", string(got), readErr)
		}
		stateMu.Lock()
		gotErrs := errorActs
		stateMu.Unlock()
		if gotErrs != 0 {
			t.Fatalf("expected 0 error activities across offline -> online recovery, got %d", gotErrs)
		}
	})

	t.Run("transient_download_item_error_while_offline_defers_without_cooldown_or_error_log", func(t *testing.T) {
		srv := fakedrive.NewServer()
		defer srv.Close()
		const email = "itemoffline@example.com"
		srv.SetAccountEmail(email)
		f := srv.AddFile("doc.txt", "root", "text/plain", []byte("hello world"))

		baseClient := drive.NewHTTPClient(nil,
			drive.WithBaseURL(srv.URL()+"/drive/v3"),
			drive.WithUploadURL(srv.URL()+"/upload/drive/v3"),
			drive.WithRetryBaseDelay(time.Millisecond),
		)
		var online atomic.Bool
		fc := &failOnceDownloadClient{
			Client: baseClient,
			failID: f.ID,
			err:    &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
		}

		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()

		localRoot := t.TempDir()
		var actMu sync.Mutex
		var errorActs int

		eng := syncer.NewEngine(syncer.Options{
			Config: model.Config{
				LocalRoot:           localRoot,
				PollIntervalSec:     30,
				FullScanIntervalMin: 360,
				WorkspaceMode:       model.WorkspaceDownloadOnly,
				ExportFormat:        model.FormatODF,
				SyncAllMyDrive:      true,
			},
			Drive:         fc,
			Store:         st,
			TrashDataHome: t.TempDir(),
			OnlineProbeFn: func(context.Context) error {
				if !online.Load() {
					return &net.OpError{Op: "probe", Net: "ip", Err: syscall.ENETUNREACH}
				}
				return nil
			},
			OnActivity: func(a model.ActivityEntry) {
				if a.Action == "error" {
					actMu.Lock()
					errorActs++
					actMu.Unlock()
				}
			},
		})
		eng.SetDriveClient(fc, email)

		if err := eng.SyncOnce(context.Background()); err != nil {
			t.Fatalf("expected SyncOnce to enter StateOffline cleanly, got %v", err)
		}
		if snap := eng.Status(); snap.State != model.StateOffline || snap.LastError != "" {
			t.Fatalf("expected StateOffline with empty LastError, got state=%q err=%q", snap.State, snap.LastError)
		}

		// Recover immediately (without advancing fake clock past 1m cooldown).
		fc.mu.Lock()
		fc.err = nil
		fc.mu.Unlock()
		online.Store(true)

		if err := eng.SyncOnce(context.Background()); err != nil {
			t.Fatalf("recovery SyncOnce failed: %v", err)
		}
		if snap := eng.Status(); snap.State != model.StateIdle {
			t.Fatalf("expected StateIdle after recovery, got %q", snap.State)
		}
		got, readErr := os.ReadFile(filepath.Join(localRoot, email, "Drive", "doc.txt"))
		if readErr != nil || string(got) != "hello world" {
			t.Fatalf("expected doc.txt downloaded immediately on recovery, got=%q err=%v", string(got), readErr)
		}
		actMu.Lock()
		gotErrs := errorActs
		actMu.Unlock()
		if gotErrs != 0 {
			t.Fatalf("expected 0 error activities, got %d", gotErrs)
		}
	})
}
