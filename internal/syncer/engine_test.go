package syncer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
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
	if _, err := os.Stat(filepath.Join(localRoot, "boas_vindas.txt")); !os.IsNotExist(err) {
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

	data, err := os.ReadFile(filepath.Join(localRoot, "boas_vindas.txt"))
	if err != nil || string(data) != "ola mundo" {
		t.Fatalf("expected boas_vindas.txt downloaded, err=%v data=%q", err, string(data))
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

	// Wait for initial sync to finish downloading inicial.txt.
	waitFor(t, 5*time.Second, "initial sync", func() bool {
		snap := eng.Status()
		if snap.LastSyncAt == nil {
			return false
		}
		_, err := os.Stat(filepath.Join(localRoot, "inicial.txt"))
		return err == nil
	})

	// Write a brand-new local file and verify inotify triggers automatic upload!
	liveFile := filepath.Join(localRoot, "anotacao_ao_vivo.txt")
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
		"application/vnd.oasis.opendocument.spreadsheet":                        []byte("ods-bytes"),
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

	if b, err := os.ReadFile(filepath.Join(localRoot, "Planilha.ods")); err != nil || string(b) != "ods-bytes" {
		t.Fatalf("Planilha.ods = %q, err=%v", string(b), err)
	}

	// Switch ExportFormat from ODF to OOXML and sync -> should re-export as .xlsx and remove old .ods.
	cfg.ExportFormat = model.FormatOOXML
	eng.UpdateConfig(cfg)
	if err := eng.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce after format switch: %v", err)
	}

	if b, err := os.ReadFile(filepath.Join(localRoot, "Planilha.xlsx")); err != nil || string(b) != "xlsx-bytes" {
		t.Fatalf("Planilha.xlsx = %q, err=%v", string(b), err)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "Planilha.ods")); !os.IsNotExist(err) {
		t.Fatalf("expected old Planilha.ods removed after format switch, stat err=%v", err)
	}
	if pc := srv.PatchCount(sheet.ID); pc != 0 {
		t.Fatalf("format switch must not patch Drive, got %d patches", pc)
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
