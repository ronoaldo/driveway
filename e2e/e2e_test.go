package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/auth"
	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/daemon"
	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/ipc"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
	"github.com/ronoaldo/driveway/internal/webui"
)

const (
	e2eAccountEmail = "familia@exemplo.com"
	e2eAccessToken  = "e2e-valid-access-token"
	e2eRefreshToken = "e2e-valid-refresh-token"
	odsMimeType     = "application/vnd.oasis.opendocument.spreadsheet"
	odtMimeType     = "application/vnd.oasis.opendocument.text"
)

type envOptions struct {
	debounce    time.Duration
	execPath    string
	modifyCfg   func(*model.Config)
	seedRemote  func(*fakedrive.Server)
	prepareDisk func(localRoot string)
}

type e2eEnv struct {
	t          *testing.T
	configHome string
	dataHome   string
	paths      config.Paths
	localRoot  string
	trashHome  string
	fake       *fakedrive.Server
	daemon     *daemon.Daemon
	client     *ipc.Client
	cancel     context.CancelFunc
	errCh      <-chan error
}

func startE2EEnv(t *testing.T, opts envOptions) *e2eEnv {
	t.Helper()

	base := t.TempDir()
	configHome := filepath.Join(base, "config")
	dataHome := filepath.Join(base, "data")
	runHome := filepath.Join(base, "run")

	cfgDir := filepath.Join(configHome, "driveway")
	dataDir := filepath.Join(dataHome, "driveway")
	runDir := filepath.Join(runHome, "driveway")
	localRoot := filepath.Join(base, "Drive")
	trashHome := filepath.Join(base, "trash")

	paths := config.Paths{
		ConfigDir:       cfgDir,
		DataDir:         dataDir,
		RuntimeDir:      runDir,
		ConfigFile:      filepath.Join(cfgDir, "config.json"),
		TokenFile:       filepath.Join(cfgDir, "token.json"),
		CredentialsFile: filepath.Join(cfgDir, "credentials.json"),
		DBFile:          filepath.Join(dataDir, "state.db"),
		SocketFile:      filepath.Join(runDir, "driveway.sock"),
	}

	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		t.Fatalf("create local root: %v", err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("create config dir: %v", err)
	}

	rawCreds := readFixture(t, "credentials_fake.json")
	if _, err := auth.SaveCredentials(paths.CredentialsFile, rawCreds); err != nil {
		t.Fatalf("save fake credentials: %v", err)
	}
	if err := auth.SaveToken(paths.TokenFile, &auth.Token{
		AccessToken:  e2eAccessToken,
		RefreshToken: e2eRefreshToken,
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("save fake token: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	cfg.CredentialsPath = paths.CredentialsFile
	cfg.PollIntervalSec = 300
	cfg.FullScanIntervalMin = 60
	if opts.modifyCfg != nil {
		opts.modifyCfg(&cfg)
	}
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	fake := fakedrive.NewServer()
	t.Cleanup(fake.Close)
	fake.SetAccountEmail(e2eAccountEmail)
	fake.SetRequiredBearer(e2eAccessToken)

	if opts.seedRemote != nil {
		opts.seedRemote(fake)
	}
	if opts.prepareDisk != nil {
		opts.prepareDisk(localRoot)
	}

	debounce := opts.debounce
	if debounce <= 0 {
		debounce = 100 * time.Millisecond
	}
	execPath := opts.execPath
	if execPath == "" {
		execPath = "/usr/local/bin/driveway"
	}

	d, err := daemon.New(daemon.Options{
		Paths:                     paths,
		ExecPath:                  execPath,
		DriveBaseURL:              fake.URL() + "/drive/v3",
		DriveUploadURL:            fake.URL() + "/upload/drive/v3",
		TrashDataHome:             trashHome,
		Debounce:                  debounce,
		DisableAutostartSystemctl: true,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Start(runCtx)
	}()

	select {
	case <-d.Ready():
	case err := <-errCh:
		cancel()
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for daemon Ready()")
	}

	client := ipc.NewClient(d.SocketPath())

	env := &e2eEnv{
		t:          t,
		configHome: configHome,
		dataHome:   dataHome,
		paths:      paths,
		localRoot:  localRoot,
		trashHome:  trashHome,
		fake:       fake,
		daemon:     d,
		client:     client,
		cancel:     cancel,
		errCh:      errCh,
	}

	t.Cleanup(func() {
		_ = client.Close()
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("daemon exited with unexpected error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("timed out waiting for daemon shutdown")
		}
	})

	return env
}

func readFixture(t *testing.T, rel string) []byte {
	t.Helper()
	p := filepath.Join("..", "testdata", filepath.FromSlash(rel))
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read fixture %s: %v", p, err)
	}
	return data
}

func (e *e2eEnv) reqCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}

func (e *e2eEnv) waitFor(timeout time.Duration, desc string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cond() {
		return
	}
	ctx, cancel := e.reqCtx()
	defer cancel()
	snap, _ := e.client.Status(ctx)
	e.t.Fatalf("timed out waiting for %s (last status: state=%q err=%q)", desc, snap.State, snap.LastError)
}

func (e *e2eEnv) waitForState(timeout time.Duration, want model.SyncState) {
	e.t.Helper()
	e.waitFor(timeout, "daemon state "+string(want), func() bool {
		ctx, cancel := e.reqCtx()
		defer cancel()
		snap, err := e.client.Status(ctx)
		return err == nil && snap.State == want
	})
}

func (e *e2eEnv) localPath(rel string) string {
	return filepath.Join(e.localRoot, filepath.FromSlash(rel))
}

func (e *e2eEnv) writeLocal(rel string, data []byte) {
	e.t.Helper()
	abs := e.localPath(rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		e.t.Fatalf("mkdir %s: %v", filepath.Dir(abs), err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		e.t.Fatalf("write %s: %v", abs, err)
	}
}

func (e *e2eEnv) assertLocalBytes(rel string, want []byte) {
	e.t.Helper()
	abs := e.localPath(rel)
	got, err := os.ReadFile(abs)
	if err != nil {
		e.t.Fatalf("read local %s: %v", rel, err)
	}
	if !bytes.Equal(got, want) {
		e.t.Fatalf("local %s mismatch: got %d bytes (%q), want %d bytes (%q)", rel, len(got), string(got), len(want), string(want))
	}
}

func (e *e2eEnv) assertLocalNotExists(rel string) {
	e.t.Helper()
	abs := e.localPath(rel)
	if _, err := os.Lstat(abs); !os.IsNotExist(err) {
		e.t.Fatalf("expected %s not to exist locally, lstat err=%v", rel, err)
	}
}

func (e *e2eEnv) findRemoteByName(name string, includeTrashed bool) *fakedrive.StoredFile {
	for _, f := range e.fake.ListAllStoredFiles() {
		if f.Name == name && (includeTrashed || !f.Trashed) {
			return f
		}
	}
	return nil
}

func (e *e2eEnv) assertTrashContains(baseName string, wantContent []byte) {
	e.t.Helper()
	filesDir := filepath.Join(e.trashHome, "Trash", "files")
	infoDir := filepath.Join(e.trashHome, "Trash", "info")

	entries, err := os.ReadDir(filesDir)
	if err != nil {
		e.t.Fatalf("read trash files dir %s: %v", filesDir, err)
	}

	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	for _, entry := range entries {
		name := entry.Name()
		if name != baseName && !strings.HasPrefix(name, stem+".") {
			continue
		}

		if wantContent != nil {
			trashedData, err := os.ReadFile(filepath.Join(filesDir, name))
			if err != nil {
				e.t.Fatalf("read trashed file %s: %v", name, err)
			}
			if !bytes.Equal(trashedData, wantContent) {
				e.t.Fatalf("trashed file %s content mismatch: got %q, want %q", name, string(trashedData), string(wantContent))
			}
		}

		infoPath := filepath.Join(infoDir, name+".trashinfo")
		infoBytes, err := os.ReadFile(infoPath)
		if err != nil {
			e.t.Fatalf("expected matching trashinfo %s: %v", infoPath, err)
		}
		infoText := string(infoBytes)
		if !strings.Contains(infoText, "[Trash Info]") ||
			!strings.Contains(infoText, "Path=") ||
			!strings.Contains(infoText, "DeletionDate=") {
			e.t.Fatalf("invalid trashinfo %s content:\n%s", infoPath, infoText)
		}
		return
	}

	e.t.Fatalf("expected %q in %s, entries=%v", baseName, filesDir, entries)
}

// TestE2E1_SelectiveSyncShortcutsAndSharedWithMe verifies selective folder sync,
// nested folder shortcuts, Shared With Me folders, and non-destructive deselection.
func TestE2E1_SelectiveSyncShortcutsAndSharedWithMe(t *testing.T) {
	notasFixture := readFixture(t, "files/notas.txt")
	fotoFixture := readFixture(t, "files/foto_familia.bin")
	viagemData := []byte("Roteiro de viagem da família: Serra Gaúcha.")
	boloV1 := []byte("Receita de bolo de cenoura v1")

	var (
		docsFolder     *fakedrive.StoredFile
		receitasFolder *fakedrive.StoredFile
		boloFile       *fakedrive.StoredFile
	)

	env := startE2EEnv(t, envOptions{
		modifyCfg: func(c *model.Config) {
			c.SyncAllMyDrive = false
		},
		seedRemote: func(fake *fakedrive.Server) {
			docsFolder = fake.AddFolder("Documentos", "root")
			fake.AddFile("notas.txt", docsFolder.ID, "text/plain", notasFixture)
			fake.AddFile("foto_familia.bin", docsFolder.ID, "application/octet-stream", fotoFixture)

			unselected := fake.AddFolder("NaoSincronizar", "root")
			fake.AddFile("privado.txt", unselected.ID, "text/plain", []byte("não deve ser baixado"))

			familia := fake.AddSharedFolder("Familia")
			fake.AddFile("viagem.txt", familia.ID, "text/plain", viagemData)
			fake.AddShortcut("Familia", docsFolder.ID, familia.ID, drive.FolderMimeType)

			receitasFolder = fake.AddSharedFolder("Receitas")
			boloFile = fake.AddFile("bolo.txt", receitasFolder.ID, "text/plain", boloV1)
		},
	})

	ctx, cancel := env.reqCtx()
	defer cancel()

	// Verify browsing remote folders over IPC for both My Drive and Shared With Me.
	rootFolders, err := env.client.ListRemoteFolders(ctx, "", false)
	if err != nil {
		t.Fatalf("ListRemoteFolders(root): %v", err)
	}
	if len(rootFolders) != 2 {
		t.Fatalf("expected 2 root folders (Documentos, NaoSincronizar), got %+v", rootFolders)
	}

	sharedFolders, err := env.client.ListRemoteFolders(ctx, "", true)
	if err != nil {
		t.Fatalf("ListRemoteFolders(shared): %v", err)
	}
	if len(sharedFolders) != 2 {
		t.Fatalf("expected 2 shared folders (Familia, Receitas), got %+v", sharedFolders)
	}

	// Select Documentos and Shared With Me folder Receitas via IPC.
	selected := []model.SelectedFolder{
		{
			DriveID:     docsFolder.ID,
			Name:        "Documentos",
			ParentID:    "root",
			LocalSubdir: "Documentos",
		},
		{
			DriveID:     receitasFolder.ID,
			Name:        "Receitas",
			IsShared:    true,
			LocalSubdir: "Compartilhados/Receitas",
		},
	}
	if err := env.client.SetSelectedFolders(ctx, selected, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}

	// Wait for all selected files (including resolved shortcut) to arrive locally.
	env.waitFor(8*time.Second, "selected folders and shortcut synced locally", func() bool {
		for _, rel := range []string{
			"Documentos/notas.txt",
			"Documentos/foto_familia.bin",
			"Documentos/Familia/viagem.txt",
			"Compartilhados/Receitas/bolo.txt",
		} {
			if _, err := os.Stat(env.localPath(rel)); err != nil {
				return false
			}
		}
		return true
	})

	env.assertLocalBytes("Documentos/notas.txt", notasFixture)
	env.assertLocalBytes("Documentos/foto_familia.bin", fotoFixture)
	env.assertLocalBytes("Documentos/Familia/viagem.txt", viagemData)
	env.assertLocalBytes("Compartilhados/Receitas/bolo.txt", boloV1)
	env.assertLocalNotExists("NaoSincronizar")
	env.assertLocalNotExists("NaoSincronizar/privado.txt")

	// Deselect Receitas with trashUnselected=false: local files must be preserved
	// and subsequent remote changes in Receitas must NOT overwrite local files.
	onlyDocs := []model.SelectedFolder{
		{
			DriveID:     docsFolder.ID,
			Name:        "Documentos",
			ParentID:    "root",
			LocalSubdir: "Documentos",
		},
	}
	if err := env.client.SetSelectedFolders(ctx, onlyDocs, false); err != nil {
		t.Fatalf("SetSelectedFolders(deselect Receitas): %v", err)
	}
	env.assertLocalBytes("Compartilhados/Receitas/bolo.txt", boloV1)

	env.fake.UpdateFileRemote(boloFile.ID, []byte("Receita de bolo v2 remota"))
	env.fake.AddFile("torta.txt", receitasFolder.ID, "text/plain", []byte("nova receita remota"))
	env.fake.AddFile("marcador_sync.txt", docsFolder.ID, "text/plain", []byte("ciclo concluido"))

	if err := env.client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow after deselect: %v", err)
	}

	env.waitFor(8*time.Second, "post-deselect sync marker file", func() bool {
		b, err := os.ReadFile(env.localPath("Documentos/marcador_sync.txt"))
		return err == nil && string(b) == "ciclo concluido"
	})

	env.assertLocalBytes("Compartilhados/Receitas/bolo.txt", boloV1)
	env.assertLocalNotExists("Compartilhados/Receitas/torta.txt")
}

// TestE2E2_BidirectionalIncrementalAndIgnore verifies live inotify-driven local
// create/edit/rename, ignore patterns from .drivewayignore + defaults, and
// incremental remote pulls via Drive Changes API.
func TestE2E2_BidirectionalIncrementalAndIgnore(t *testing.T) {
	ignoreFixture := readFixture(t, "ignore/sample.drivewayignore")
	notasFixture := readFixture(t, "files/notas.txt")

	var (
		existingRemote *fakedrive.StoredFile
		renameRemote   *fakedrive.StoredFile
	)

	env := startE2EEnv(t, envOptions{
		debounce: 150 * time.Millisecond,
		modifyCfg: func(c *model.Config) {
			c.SyncAllMyDrive = true
		},
		seedRemote: func(fake *fakedrive.Server) {
			existingRemote = fake.AddFile("existente.txt", "root", "text/plain", []byte("conteudo inicial"))
			renameRemote = fake.AddFile("antigo.txt", "root", "text/plain", []byte("arquivo para renomear"))
		},
		prepareDisk: func(localRoot string) {
			if err := os.WriteFile(filepath.Join(localRoot, ".drivewayignore"), ignoreFixture, 0o644); err != nil {
				t.Fatalf("copy sample.drivewayignore: %v", err)
			}
		},
	})

	// Wait for initial sync to download seeded files and return to idle.
	env.waitFor(8*time.Second, "initial seeded files synced", func() bool {
		b1, err1 := os.ReadFile(env.localPath("existente.txt"))
		b2, err2 := os.ReadFile(env.localPath("antigo.txt"))
		if err1 != nil || err2 != nil {
			return false
		}
		if string(b1) != "conteudo inicial" || string(b2) != "arquivo para renomear" {
			return false
		}
		ctx, cancel := env.reqCtx()
		defer cancel()
		snap, err := env.client.Status(ctx)
		return err == nil && snap.State == model.StateIdle && snap.LastSyncAt != nil
	})

	// Allow post-download watcher suppression TTL (200ms) to expire before local edits.
	time.Sleep(250 * time.Millisecond)

	ctx, cancel := env.reqCtx()
	defer cancel()
	tokenBefore, hasToken, err := env.daemon.Store().GetKV(ctx, "start_page_token")
	if err != nil || !hasToken || tokenBefore == "" {
		t.Fatalf("expected start_page_token stored after initial sync, got (%q, %v, %v)", tokenBefore, hasToken, err)
	}

	// Local operations without calling SyncNow: live inotify must detect and sync them.
	// 1. Ignored files (default + sample.drivewayignore patterns).
	env.writeLocal(".~lock.notas.txt#", []byte("libreoffice lock"))
	env.writeLocal("temp.bak", []byte("backup ignorado"))
	env.writeLocal("rascunhos/teste.txt", []byte("pasta ignorada"))

	// 2. Real synced local changes: create, edit, rename.
	env.writeLocal("novo_local.txt", notasFixture)
	env.writeLocal("existente.txt", []byte("conteudo editado localmente"))
	if err := os.Rename(env.localPath("antigo.txt"), env.localPath("renomeado.txt")); err != nil {
		t.Fatalf("rename antigo.txt -> renomeado.txt: %v", err)
	}

	// Wait for live inotify-triggered sync to push all local changes to fakedrive.
	env.waitFor(8*time.Second, "live inotify sync of create, edit, and rename", func() bool {
		created := env.findRemoteByName("novo_local.txt", false)
		if created == nil || !bytes.Equal(created.Content, notasFixture) {
			return false
		}
		edited, ok := env.fake.GetStoredFile(existingRemote.ID)
		if !ok || string(edited.Content) != "conteudo editado localmente" {
			return false
		}
		renamed, ok := env.fake.GetStoredFile(renameRemote.ID)
		if !ok || renamed.Trashed || renamed.Name != "renomeado.txt" {
			return false
		}
		return true
	})

	// Verify ignored files were NEVER uploaded to fakedrive.
	for _, ignoredName := range []string{".~lock.notas.txt#", "temp.bak", "rascunhos", "teste.txt"} {
		if f := env.findRemoteByName(ignoredName, true); f != nil {
			t.Fatalf("ignored entry %q should never have been uploaded, found remote %+v", ignoredName, f)
		}
	}

	// Remote side: add & edit files in fakedrive, trigger incremental changes.list sync.
	remoteAddedData := []byte("arquivo criado remotamente na nuvem")
	remoteEditedData := []byte("conteudo atualizado remotamente v3")
	env.fake.AddFile("remoto_novo.txt", "root", "text/plain", remoteAddedData)
	env.fake.UpdateFileRemote(existingRemote.ID, remoteEditedData)

	if err := env.client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow for incremental remote changes: %v", err)
	}

	env.waitFor(8*time.Second, "incremental remote changes applied locally", func() bool {
		b1, err1 := os.ReadFile(env.localPath("remoto_novo.txt"))
		b2, err2 := os.ReadFile(env.localPath("existente.txt"))
		return err1 == nil && err2 == nil &&
			bytes.Equal(b1, remoteAddedData) &&
			bytes.Equal(b2, remoteEditedData)
	})

	env.assertLocalBytes("remoto_novo.txt", remoteAddedData)
	env.assertLocalBytes("existente.txt", remoteEditedData)

	// Verify start_page_token advanced and no stray atomic temp files remain.
	tokenAfter, _, err := env.daemon.Store().GetKV(ctx, "start_page_token")
	if err != nil {
		t.Fatalf("get start_page_token after incremental sync: %v", err)
	}
	if tokenAfter == tokenBefore {
		t.Fatalf("expected start_page_token to advance, still %q", tokenBefore)
	}
	strayTemps, _ := filepath.Glob(filepath.Join(env.localRoot, ".driveway.tmp.*"))
	if len(strayTemps) != 0 {
		t.Fatalf("unexpected leftover temp files after atomic write: %v", strayTemps)
	}
}

// TestE2E3_GoogleWorkspaceThreeModes verifies WorkspaceBidirectional,
// WorkspaceDownloadOnly, and WorkspaceShortcut modes end-to-end through Daemon + IPC.
func TestE2E3_GoogleWorkspaceThreeModes(t *testing.T) {
	odsFixture := readFixture(t, "workspace/orcamento_sample.ods")
	odtFixture := readFixture(t, "workspace/carta_sample.odt")

	var (
		sheetFile *fakedrive.StoredFile
		docFile   *fakedrive.StoredFile
	)

	env := startE2EEnv(t, envOptions{
		debounce: 100 * time.Millisecond,
		modifyCfg: func(c *model.Config) {
			c.SyncAllMyDrive = true
			c.WorkspaceMode = model.WorkspaceBidirectional
			c.ExportFormat = model.FormatODF
		},
		seedRemote: func(fake *fakedrive.Server) {
			sheetFile = fake.AddWorkspaceFile("Orcamento", "root", drive.SheetMime, map[string][]byte{
				odsMimeType: odsFixture,
			})
			docFile = fake.AddWorkspaceFile("Carta", "root", drive.DocMime, map[string][]byte{
				odtMimeType: odtFixture,
			})
		},
	})

	ctx, cancel := env.reqCtx()
	defer cancel()

	// Mode 1: WorkspaceBidirectional + FormatODF
	env.waitFor(8*time.Second, "workspace ODF files exported locally", func() bool {
		b1, err1 := os.ReadFile(env.localPath("Orcamento.ods"))
		b2, err2 := os.ReadFile(env.localPath("Carta.odt"))
		return err1 == nil && err2 == nil &&
			bytes.Equal(b1, odsFixture) &&
			bytes.Equal(b2, odtFixture)
	})
	env.waitForState(5*time.Second, model.StateIdle)

	editedODS := append(append([]byte(nil), odsFixture...), []byte("\nLOCAL-EDIT-ODS")...)
	env.writeLocal("Orcamento.ods", editedODS)
	if err := env.client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow (Mode 1): %v", err)
	}

	env.waitFor(8*time.Second, "bidirectional Orcamento.ods patched remotely", func() bool {
		if env.fake.PatchCount(sheetFile.ID) < 1 {
			return false
		}
		stored, ok := env.fake.GetStoredFile(sheetFile.ID)
		return ok && bytes.Equal(stored.Exports[odsMimeType], editedODS)
	})
	env.waitForState(5*time.Second, model.StateIdle)

	// Mode 2: WorkspaceDownloadOnly + FormatODF
	cfg, err := env.client.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig before Mode 2: %v", err)
	}
	cfg.WorkspaceMode = model.WorkspaceDownloadOnly
	cfg.ExportFormat = model.FormatODF
	if _, err := env.client.UpdateConfig(ctx, cfg); err != nil {
		t.Fatalf("UpdateConfig(WorkspaceDownloadOnly): %v", err)
	}

	// Pause while applying local edit to Carta.odt so the edit runs cleanly under DownloadOnly.
	if err := env.client.Pause(ctx); err != nil {
		t.Fatalf("Pause before Carta edit: %v", err)
	}
	env.waitForState(5*time.Second, model.StatePaused)

	editedODT := append(append([]byte(nil), odtFixture...), []byte("\nLOCAL-EDIT-CARTA")...)
	env.writeLocal("Carta.odt", editedODT)

	if err := env.client.Resume(ctx); err != nil {
		t.Fatalf("Resume for Mode 2 sync: %v", err)
	}

	var preservedCopy string
	env.waitFor(8*time.Second, "download-only local edit preserved and Carta.odt restored", func() bool {
		matches, _ := filepath.Glob(filepath.Join(env.localRoot, "Carta (edição local *).odt"))
		if len(matches) != 1 {
			return false
		}
		cur, err := os.ReadFile(env.localPath("Carta.odt"))
		if err != nil || !bytes.Equal(cur, odtFixture) {
			return false
		}
		preservedCopy = matches[0]
		return true
	})

	if pc := env.fake.PatchCount(docFile.ID); pc != 0 {
		t.Fatalf("expected 0 PATCHes on Carta in download_only mode, got %d", pc)
	}
	storedDoc, _ := env.fake.GetStoredFile(docFile.ID)
	if !bytes.Equal(storedDoc.Exports[odtMimeType], odtFixture) {
		t.Fatalf("expected remote Carta export unchanged in download_only mode")
	}
	savedBytes, err := os.ReadFile(preservedCopy)
	if err != nil {
		t.Fatalf("read preserved copy %s: %v", preservedCopy, err)
	}
	if !bytes.Equal(savedBytes, editedODT) {
		t.Fatalf("preserved copy content mismatch: got %q, want %q", string(savedBytes), string(editedODT))
	}
	env.assertLocalBytes("Carta.odt", odtFixture)
	env.waitForState(5*time.Second, model.StateIdle)

	// Mode 3: WorkspaceShortcut with a fresh Workspace doc "Ata"
	ataDoc := env.fake.AddWorkspaceFile("Ata", "root", drive.DocMime, nil)
	cfg, err = env.client.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig before Mode 3: %v", err)
	}
	cfg.WorkspaceMode = model.WorkspaceShortcut
	if _, err := env.client.UpdateConfig(ctx, cfg); err != nil {
		t.Fatalf("UpdateConfig(WorkspaceShortcut): %v", err)
	}
	if err := env.client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow (Mode 3): %v", err)
	}

	env.waitFor(8*time.Second, "Ata.desktop shortcut created", func() bool {
		_, err := os.Stat(env.localPath("Ata.desktop"))
		return err == nil
	})

	desktopBytes, err := os.ReadFile(env.localPath("Ata.desktop"))
	if err != nil {
		t.Fatalf("read Ata.desktop: %v", err)
	}
	gotURL := drive.ParseDesktopShortcutURL(desktopBytes)
	if gotURL == "" || gotURL != ataDoc.WebViewLink {
		t.Fatalf("Ata.desktop URL = %q, want %q (raw:\n%s)", gotURL, ataDoc.WebViewLink, string(desktopBytes))
	}
}

// TestE2E4_ConflictsAndSafeTrash verifies simultaneous conflict resolution
// (keeping remote at canonical path, preserving and uploading local conflict copy,
// recording conflict activity) and bidirectional safe trash (Drive Trash + FreeDesktop Trash).
func TestE2E4_ConflictsAndSafeTrash(t *testing.T) {
	var (
		relatorioFile *fakedrive.StoredFile
		localDelFile  *fakedrive.StoredFile
		remoteDelFile *fakedrive.StoredFile
	)

	env := startE2EEnv(t, envOptions{
		debounce: 100 * time.Millisecond,
		modifyCfg: func(c *model.Config) {
			c.SyncAllMyDrive = true
		},
		seedRemote: func(fake *fakedrive.Server) {
			relatorioFile = fake.AddFile("relatorio.txt", "root", "text/plain", []byte("relatorio v1"))
			localDelFile = fake.AddFile("deletar_local.txt", "root", "text/plain", []byte("remover localmente"))
			remoteDelFile = fake.AddFile("deletar_remoto.txt", "root", "text/plain", []byte("remover remotamente"))
		},
	})

	ctx, cancel := env.reqCtx()
	defer cancel()

	// Wait for initial sync of all 3 files.
	env.waitFor(8*time.Second, "initial files synced", func() bool {
		for _, name := range []string{"relatorio.txt", "deletar_local.txt", "deletar_remoto.txt"} {
			if _, err := os.Stat(env.localPath(name)); err != nil {
				return false
			}
		}
		snap, err := env.client.Status(ctx)
		return err == nil && snap.State == model.StateIdle
	})

	// Pause so both local and remote modifications happen deterministically before next sync.
	if err := env.client.Pause(ctx); err != nil {
		t.Fatalf("Pause before conflict setup: %v", err)
	}
	env.waitForState(5*time.Second, model.StatePaused)

	localConflictContent := []byte("relatorio editado localmente em conflito")
	remoteConflictContent := []byte("relatorio editado remotamente em conflito")
	env.writeLocal("relatorio.txt", localConflictContent)
	env.fake.UpdateFileRemote(relatorioFile.ID, remoteConflictContent)

	if err := env.client.Resume(ctx); err != nil {
		t.Fatalf("Resume to resolve conflict: %v", err)
	}

	var conflictCopyPath string
	env.waitFor(8*time.Second, "conflict resolved locally and uploaded remotely", func() bool {
		cur, err := os.ReadFile(env.localPath("relatorio.txt"))
		if err != nil || !bytes.Equal(cur, remoteConflictContent) {
			return false
		}
		matches, _ := filepath.Glob(filepath.Join(env.localRoot, "relatorio (conflito *).txt"))
		if len(matches) != 1 {
			return false
		}
		conflictName := filepath.Base(matches[0])
		remCopy := env.findRemoteByName(conflictName, false)
		if remCopy == nil || !bytes.Equal(remCopy.Content, localConflictContent) {
			return false
		}
		conflictCopyPath = matches[0]
		return true
	})

	env.assertLocalBytes("relatorio.txt", remoteConflictContent)
	localCopyBytes, err := os.ReadFile(conflictCopyPath)
	if err != nil {
		t.Fatalf("read conflict copy: %v", err)
	}
	if !bytes.Equal(localCopyBytes, localConflictContent) {
		t.Fatalf("conflict copy content = %q, want %q", string(localCopyBytes), string(localConflictContent))
	}

	// Verify conflict activity recorded.
	snap, err := env.client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after conflict: %v", err)
	}
	var sawConflictActivity bool
	for _, act := range snap.RecentActivity {
		if act.Action == "conflict" && act.Path == "relatorio.txt" {
			sawConflictActivity = true
			break
		}
	}
	if !sawConflictActivity {
		t.Fatalf("expected conflict activity for relatorio.txt, got %+v", snap.RecentActivity)
	}

	// Now test bidirectional safe trash:
	// 1. Delete deletar_local.txt locally -> trashed in Drive (NOT hard-deleted).
	// 2. Trash deletar_remoto.txt remotely -> moved to FreeDesktop Trash locally.
	env.waitForState(5*time.Second, model.StateIdle)
	if err := env.client.Pause(ctx); err != nil {
		t.Fatalf("Pause before deletion setup: %v", err)
	}
	env.waitForState(5*time.Second, model.StatePaused)

	if err := os.Remove(env.localPath("deletar_local.txt")); err != nil {
		t.Fatalf("remove deletar_local.txt: %v", err)
	}
	env.fake.TrashFileRemote(remoteDelFile.ID)

	if err := env.client.Resume(ctx); err != nil {
		t.Fatalf("Resume for trash sync: %v", err)
	}

	env.waitFor(8*time.Second, "local delete trashed remotely and remote trash moved to FreeDesktop Trash", func() bool {
		sf, ok := env.fake.GetStoredFile(localDelFile.ID)
		if !ok || !sf.Trashed {
			return false
		}
		if _, err := os.Lstat(env.localPath("deletar_remoto.txt")); !os.IsNotExist(err) {
			return false
		}
		return true
	})

	// Confirm remote file is in Drive Trash (still exists with Trashed == true).
	trashedRemote, ok := env.fake.GetStoredFile(localDelFile.ID)
	if !ok || !trashedRemote.Trashed {
		t.Fatalf("expected deletar_local.txt in Drive Trash (ok=%v, trashed=%v)", ok, trashedRemote != nil && trashedRemote.Trashed)
	}

	// Confirm remotely trashed file was moved to FreeDesktop Trash with valid .trashinfo.
	env.assertLocalNotExists("deletar_remoto.txt")
	env.assertTrashContains("deletar_remoto.txt", []byte("remover remotamente"))
}

// TestE2E5_DaemonIPCWebUICLIAndSSE verifies live IPC controls, SSE event streaming,
// authenticated local Web UI session cookies & API routes, and autostart file lifecycle.
func TestE2E5_DaemonIPCWebUICLIAndSSE(t *testing.T) {
	env := startE2EEnv(t, envOptions{
		debounce: 100 * time.Millisecond,
		execPath: "/usr/local/bin/driveway",
		modifyCfg: func(c *model.Config) {
			c.SyncAllMyDrive = true
		},
		seedRemote: func(fake *fakedrive.Server) {
			fake.AddFile("boas_vindas.txt", "root", "text/plain", []byte("bem-vindo"))
		},
	})

	ctx, cancel := env.reqCtx()
	defer cancel()

	// Wait for initial sync to finish.
	env.waitFor(8*time.Second, "initial boas_vindas.txt synced", func() bool {
		b, err := os.ReadFile(env.localPath("boas_vindas.txt"))
		if err != nil || string(b) != "bem-vindo" {
			return false
		}
		snap, err := env.client.Status(ctx)
		return err == nil && snap.State == model.StateIdle
	})

	// Subscribe to SSE stream over IPC.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()

	evCh, err := env.client.SubscribeEvents(sseCtx)
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}

	var (
		sseMu     sync.Mutex
		sseEvents []ipc.Event
	)
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		for ev := range evCh {
			sseMu.Lock()
			sseEvents = append(sseEvents, ev)
			sseMu.Unlock()
		}
	}()
	defer func() {
		sseCancel()
		<-sseDone
	}()

	hasEvent := func(pred func(ipc.Event) bool) bool {
		sseMu.Lock()
		defer sseMu.Unlock()
		for _, ev := range sseEvents {
			if pred(ev) {
				return true
			}
		}
		return false
	}

	// Initial SSE status event arrives promptly.
	env.waitFor(5*time.Second, "initial SSE status event", func() bool {
		return hasEvent(func(ev ipc.Event) bool {
			return ev.Type == ipc.EventTypeStatus && ev.Status != nil
		})
	})

	// Verify IPC Status, Pause, Resume, UpdateConfig, and SyncNow.
	snap, err := env.client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if snap.AccountEmail != e2eAccountEmail {
		t.Fatalf("AccountEmail = %q, want %q", snap.AccountEmail, e2eAccountEmail)
	}
	if snap.LocalRoot != env.localRoot {
		t.Fatalf("LocalRoot = %q, want %q", snap.LocalRoot, env.localRoot)
	}
	if snap.WebUIURL != env.daemon.WebUIURL() {
		t.Fatalf("WebUIURL = %q, want %q", snap.WebUIURL, env.daemon.WebUIURL())
	}

	if err := env.client.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	env.waitFor(5*time.Second, "SSE paused status event", func() bool {
		return hasEvent(func(ev ipc.Event) bool {
			return ev.Type == ipc.EventTypeStatus && ev.Status != nil && ev.Status.State == model.StatePaused
		})
	})

	if err := env.client.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	env.waitForState(5*time.Second, model.StateIdle)

	cfg, err := env.client.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	cfg.PollIntervalSec = 120
	cfg.ExportFormat = model.FormatOOXML
	updatedCfg, err := env.client.UpdateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if updatedCfg.PollIntervalSec != 120 || updatedCfg.ExportFormat != model.FormatOOXML {
		t.Fatalf("unexpected updated config: %+v", updatedCfg)
	}

	// Seed a new remote file and trigger SyncNow -> expect live SSE activity event.
	env.fake.AddFile("evento_sse.txt", "root", "text/plain", []byte("atividade em tempo real"))
	if err := env.client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}
	env.waitFor(8*time.Second, "SSE activity event for evento_sse.txt", func() bool {
		return hasEvent(func(ev ipc.Event) bool {
			return ev.Type == ipc.EventTypeActivity &&
				ev.Activity != nil &&
				ev.Activity.Action == "download" &&
				ev.Activity.Path == "evento_sse.txt"
		})
	})

	// Test live local Web UI authentication, HTML rendering, and authenticated JSON APIs.
	authURL := env.daemon.WebUIURL()
	parsedAuthURL, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse WebUIURL %q: %v", authURL, err)
	}
	baseURL := parsedAuthURL.Scheme + "://" + parsedAuthURL.Host

	unauthClient := &http.Client{Timeout: 5 * time.Second}
	unauthResp, err := unauthClient.Get(baseURL + "/api/v1/status")
	if err != nil {
		t.Fatalf("GET unauthenticated /api/v1/status: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/v1/status status = %d, want 401", unauthResp.StatusCode)
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	webClient := &http.Client{Jar: jar, Timeout: 5 * time.Second}

	// Follow /auth?token=... redirect -> lands on / 200 OK with PT-BR HTML and zero inline style=.
	landingResp, err := webClient.Get(authURL)
	if err != nil {
		t.Fatalf("GET %s: %v", authURL, err)
	}
	htmlBytes, err := io.ReadAll(landingResp.Body)
	_ = landingResp.Body.Close()
	if err != nil {
		t.Fatalf("read Web UI landing body: %v", err)
	}
	if landingResp.StatusCode != http.StatusOK {
		t.Fatalf("Web UI landing status = %d, want 200", landingResp.StatusCode)
	}
	if landingResp.Request.URL.Path != "/" {
		t.Fatalf("expected redirect to /, landed on %q", landingResp.Request.URL.Path)
	}
	html := string(htmlBytes)
	for _, wantText := range []string{"<title>driveway</title>", "driveway", "Estado da Sincronização", "Pastas (Sync Seletivo)"} {
		if !strings.Contains(html, wantText) {
			t.Fatalf("expected PT-BR UI text %q in Web UI HTML", wantText)
		}
	}
	if strings.Contains(strings.ToLower(html), "style=") {
		t.Fatalf("Web UI HTML must not contain inline style= attributes")
	}
	hasSessionCookie := false
	for _, c := range jar.Cookies(parsedAuthURL) {
		if c.Name == "driveway_session" && c.Value != "" {
			hasSessionCookie = true
			break
		}
	}
	if !hasSessionCookie {
		t.Fatalf("expected non-empty driveway_session cookie in cookie jar, got %+v", jar.Cookies(parsedAuthURL))
	}

	// Fetch GET /api/v1/status with session cookie.
	apiStatusResp, err := webClient.Get(baseURL + "/api/v1/status")
	if err != nil {
		t.Fatalf("GET authenticated /api/v1/status: %v", err)
	}
	var webSnap model.StatusSnapshot
	decodeErr := json.NewDecoder(apiStatusResp.Body).Decode(&webSnap)
	_ = apiStatusResp.Body.Close()
	if apiStatusResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/v1/status status = %d, want 200", apiStatusResp.StatusCode)
	}
	if decodeErr != nil {
		t.Fatalf("decode /api/v1/status JSON: %v", decodeErr)
	}
	if webSnap.AccountEmail != e2eAccountEmail {
		t.Fatalf("Web UI status AccountEmail = %q, want %q", webSnap.AccountEmail, e2eAccountEmail)
	}

	// Fetch GET /api/local-dirs with session cookie.
	dirsURL := baseURL + "/api/local-dirs?path=" + url.QueryEscape(env.localRoot)
	dirsResp, err := webClient.Get(dirsURL)
	if err != nil {
		t.Fatalf("GET /api/local-dirs: %v", err)
	}
	var browse webui.LocalBrowseResponse
	decodeErr = json.NewDecoder(dirsResp.Body).Decode(&browse)
	_ = dirsResp.Body.Close()
	if dirsResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/local-dirs status = %d, want 200", dirsResp.StatusCode)
	}
	if decodeErr != nil {
		t.Fatalf("decode /api/local-dirs JSON: %v", decodeErr)
	}
	if browse.Current != env.localRoot {
		t.Fatalf("/api/local-dirs Current = %q, want %q", browse.Current, env.localRoot)
	}

	// Verify SetAutostart(true) creates unit/desktop files and SetAutostart(false) removes them.
	serviceFile := filepath.Join(env.configHome, "systemd", "user", "drivewayd.service")
	trayDesktopFile := filepath.Join(env.configHome, "autostart", "driveway-tray.desktop")
	appDesktopFile := filepath.Join(env.dataHome, "applications", "driveway.desktop")

	if err := env.client.SetAutostart(ctx, true); err != nil {
		t.Fatalf("SetAutostart(true): %v", err)
	}
	snap, err = env.client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after SetAutostart(true): %v", err)
	}
	if !snap.AutostartOn {
		t.Fatalf("expected AutostartOn=true after SetAutostart(true)")
	}
	for _, f := range []string{serviceFile, trayDesktopFile, appDesktopFile} {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("expected autostart file %s to exist: %v", f, err)
		}
		if !strings.Contains(string(data), "/usr/local/bin/driveway") {
			t.Fatalf("expected ExecPath in %s, got:\n%s", f, string(data))
		}
	}

	if err := env.client.SetAutostart(ctx, false); err != nil {
		t.Fatalf("SetAutostart(false): %v", err)
	}
	snap, err = env.client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after SetAutostart(false): %v", err)
	}
	if snap.AutostartOn {
		t.Fatalf("expected AutostartOn=false after SetAutostart(false)")
	}
	for _, f := range []string{serviceFile, trayDesktopFile} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("expected autostart file %s to be removed, stat err=%v", f, err)
		}
	}
}
