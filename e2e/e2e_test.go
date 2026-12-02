package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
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
	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/ipc"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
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

func (e *e2eEnv) myDriveRel(rel string) string {
	return e.accountMyDriveRel(e2eAccountEmail, rel)
}

func (e *e2eEnv) sharedRel(rel string) string {
	return e.accountSharedRel(e2eAccountEmail, rel)
}

func (e *e2eEnv) accountMyDriveRel(email, rel string) string {
	base := email + "/Drive"
	if rel == "" {
		return base
	}
	return base + "/" + rel
}

func (e *e2eEnv) accountSharedRel(email, rel string) string {
	base := email + "/Shared"
	if rel == "" {
		return base
	}
	return base + "/" + rel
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
// nested hierarchy preservation without duplication on expansion, Shared With Me
// subfolders, folder shortcuts, and non-destructive deselection.
func TestE2E1_SelectiveSyncShortcutsAndSharedWithMe(t *testing.T) {
	notasFixture := readFixture(t, "files/notas.txt")
	fotoFixture := readFixture(t, "files/foto_familia.bin")
	viagemData := []byte("Roteiro de viagem da família: Serra Gaúcha.")
	boloV1 := []byte("Receita de bolo de cenoura v1")
	planoData := []byte("Plano detalhado do subprojeto")
	extraProjData := []byte("Resumo geral dos projetos")
	docesData := []byte("Pudim de leite condensado")

	var (
		docsFolder       *fakedrive.StoredFile
		projetosFolder   *fakedrive.StoredFile
		subProjetoFolder *fakedrive.StoredFile
		receitasFolder   *fakedrive.StoredFile
		docesFolder      *fakedrive.StoredFile
		boloFile         *fakedrive.StoredFile
	)

	env := startE2EEnv(t, envOptions{
		modifyCfg: func(c *model.Config) {
			c.SyncAllMyDrive = false
		},
		seedRemote: func(fake *fakedrive.Server) {
			docsFolder = fake.AddFolder("Documentos", "root")
			fake.AddFile("notas.txt", docsFolder.ID, "text/plain", notasFixture)
			fake.AddFile("foto_familia.bin", docsFolder.ID, "application/octet-stream", fotoFixture)

			projetosFolder = fake.AddFolder("Projetos", "root")
			fake.AddFile("resumo.txt", projetosFolder.ID, "text/plain", extraProjData)
			subProjetoFolder = fake.AddFolder("SubProjeto", projetosFolder.ID)
			fake.AddFile("plano.txt", subProjetoFolder.ID, "text/plain", planoData)

			unselected := fake.AddFolder("NaoSincronizar", "root")
			fake.AddFile("privado.txt", unselected.ID, "text/plain", []byte("não deve ser baixado"))

			familia := fake.AddSharedFolder("Familia")
			fake.AddFile("viagem.txt", familia.ID, "text/plain", viagemData)
			fake.AddShortcut("Familia", docsFolder.ID, familia.ID, drive.FolderMimeType)

			receitasFolder = fake.AddSharedFolder("Receitas")
			boloFile = fake.AddFile("bolo.txt", receitasFolder.ID, "text/plain", boloV1)
			docesFolder = fake.AddFolder("Doces", receitasFolder.ID)
			fake.AddFile("pudim.txt", docesFolder.ID, "text/plain", docesData)
		},
	})

	ctx, cancel := env.reqCtx()
	defer cancel()

	// Verify browsing remote folders over IPC for both My Drive and Shared With Me (including shared subfolders).
	rootFolders, err := env.client.ListRemoteFolders(ctx, "", false)
	if err != nil {
		t.Fatalf("ListRemoteFolders(root): %v", err)
	}
	if len(rootFolders) != 3 {
		t.Fatalf("expected 3 root folders (Documentos, NaoSincronizar, Projetos), got %+v", rootFolders)
	}

	sharedFolders, err := env.client.ListRemoteFolders(ctx, "", true)
	if err != nil {
		t.Fatalf("ListRemoteFolders(shared): %v", err)
	}
	if len(sharedFolders) != 2 {
		t.Fatalf("expected 2 shared folders (Familia, Receitas), got %+v", sharedFolders)
	}

	sharedKids, err := env.client.ListRemoteFolders(ctx, receitasFolder.ID, true)
	if err != nil {
		t.Fatalf("ListRemoteFolders(shared child): %v", err)
	}
	if len(sharedKids) != 1 || sharedKids[0].DriveID != docesFolder.ID || !sharedKids[0].IsShared {
		t.Fatalf("expected shared subfolder Doces with IsShared=true, got %+v", sharedKids)
	}

	// Select Documentos, nested My Drive subfolder SubProjeto (without LocalSubdir to verify hierarchy resolution),
	// and Shared With Me folder Receitas via IPC.
	selected := []model.SelectedFolder{
		{
			DriveID:   docsFolder.ID,
			Name:      "Documentos",
			ParentID:  "root",
			Recursive: true,
		},
		{
			DriveID:   subProjetoFolder.ID,
			Name:      "SubProjeto",
			ParentID:  projetosFolder.ID,
			Recursive: true,
		},
		{
			DriveID:   receitasFolder.ID,
			Name:      "Receitas",
			IsShared:  true,
			Recursive: true,
		},
	}
	if err := env.client.SetSelectedFolders(ctx, selected, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}

	// Wait for all selected files (including resolved shortcut, nested hierarchy, and shared subfolder) to arrive locally.
	env.waitFor(8*time.Second, "selected folders and shortcut synced locally", func() bool {
		for _, rel := range []string{
			env.myDriveRel("Documentos/notas.txt"),
			env.myDriveRel("Documentos/foto_familia.bin"),
			env.myDriveRel("Documentos/Familia/viagem.txt"),
			env.myDriveRel("Projetos/SubProjeto/plano.txt"),
			env.sharedRel("Receitas/bolo.txt"),
			env.sharedRel("Receitas/Doces/pudim.txt"),
		} {
			if _, err := os.Stat(env.localPath(rel)); err != nil {
				return false
			}
		}
		return true
	})

	env.assertLocalBytes(env.myDriveRel("Documentos/notas.txt"), notasFixture)
	env.assertLocalBytes(env.myDriveRel("Documentos/foto_familia.bin"), fotoFixture)
	env.assertLocalBytes(env.myDriveRel("Documentos/Familia/viagem.txt"), viagemData)
	env.assertLocalBytes(env.myDriveRel("Projetos/SubProjeto/plano.txt"), planoData)
	env.assertLocalBytes(env.sharedRel("Receitas/bolo.txt"), boloV1)
	env.assertLocalBytes(env.sharedRel("Receitas/Doces/pudim.txt"), docesData)
	env.assertLocalNotExists(env.myDriveRel("Projetos/resumo.txt"))
	env.assertLocalNotExists(env.myDriveRel("NaoSincronizar"))
	env.assertLocalNotExists(env.myDriveRel("NaoSincronizar/privado.txt"))

	// Expand selection from nested "Projetos/SubProjeto" to parent "Projetos" (while keeping SubProjeto in selection too):
	// must NOT duplicate files or create conflict copies, and must now sync sibling "Projetos/resumo.txt".
	expanded := []model.SelectedFolder{
		{DriveID: docsFolder.ID, Name: "Documentos", ParentID: "root", Recursive: true},
		{DriveID: projetosFolder.ID, Name: "Projetos", ParentID: "root", Recursive: true},
		{DriveID: subProjetoFolder.ID, Name: "SubProjeto", ParentID: projetosFolder.ID, Recursive: true},
		{DriveID: receitasFolder.ID, Name: "Receitas", IsShared: true, Recursive: true},
	}
	if err := env.client.SetSelectedFolders(ctx, expanded, false); err != nil {
		t.Fatalf("SetSelectedFolders(expand Projetos): %v", err)
	}
	if err := env.client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow after expanding Projetos: %v", err)
	}
	env.waitFor(8*time.Second, "expanded parent Projetos synced without duplication", func() bool {
		b, err := os.ReadFile(env.localPath(env.myDriveRel("Projetos/resumo.txt")))
		return err == nil && bytes.Equal(b, extraProjData)
	})
	env.assertLocalBytes(env.myDriveRel("Projetos/SubProjeto/plano.txt"), planoData)
	env.assertLocalNotExists(env.myDriveRel("SubProjeto"))
	if dups, _ := filepath.Glob(env.localPath(env.myDriveRel("Projetos/SubProjeto/*conflito*"))); len(dups) != 0 {
		t.Fatalf("unexpected conflict copies on selection expansion: %v", dups)
	}

	// Deselect Receitas with trashUnselected=false: local files must be preserved
	// and subsequent remote changes in Receitas must NOT overwrite local files.
	onlyMyDrive := []model.SelectedFolder{
		{DriveID: docsFolder.ID, Name: "Documentos", ParentID: "root", Recursive: true},
		{DriveID: projetosFolder.ID, Name: "Projetos", ParentID: "root", Recursive: true},
	}
	if err := env.client.SetSelectedFolders(ctx, onlyMyDrive, false); err != nil {
		t.Fatalf("SetSelectedFolders(deselect Receitas): %v", err)
	}
	env.assertLocalBytes(env.sharedRel("Receitas/bolo.txt"), boloV1)

	env.fake.UpdateFileRemote(boloFile.ID, []byte("Receita de bolo v2 remota"))
	env.fake.AddFile("torta.txt", receitasFolder.ID, "text/plain", []byte("nova receita remota"))
	env.fake.AddFile("marcador_sync.txt", docsFolder.ID, "text/plain", []byte("ciclo concluido"))

	if err := env.client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow after deselect: %v", err)
	}

	env.waitFor(8*time.Second, "post-deselect sync marker file", func() bool {
		b, err := os.ReadFile(env.localPath(env.myDriveRel("Documentos/marcador_sync.txt")))
		return err == nil && string(b) == "ciclo concluido"
	})

	env.assertLocalBytes(env.sharedRel("Receitas/bolo.txt"), boloV1)
	env.assertLocalNotExists(env.sharedRel("Receitas/torta.txt"))
}

// TestE2E2_BidirectionalIncrementalAndIgnore verifies live inotify-driven local
// create/edit/rename (files and folders preserving Drive IDs), ignore patterns
// from .drivewayignore + defaults, and incremental remote pulls via Drive Changes API.
func TestE2E2_BidirectionalIncrementalAndIgnore(t *testing.T) {
	ignoreFixture := readFixture(t, "ignore/sample.drivewayignore")
	notasFixture := readFixture(t, "files/notas.txt")

	var (
		existingRemote *fakedrive.StoredFile
		renameRemote   *fakedrive.StoredFile
		pastaRemote    *fakedrive.StoredFile
		pastaItem      *fakedrive.StoredFile
	)

	env := startE2EEnv(t, envOptions{
		debounce: 150 * time.Millisecond,
		modifyCfg: func(c *model.Config) {
			c.SyncAllMyDrive = true
		},
		seedRemote: func(fake *fakedrive.Server) {
			existingRemote = fake.AddFile("existente.txt", "root", "text/plain", []byte("conteudo inicial"))
			renameRemote = fake.AddFile("antigo.txt", "root", "text/plain", []byte("arquivo para renomear"))
			pastaRemote = fake.AddFolder("PastaOrigem", "root")
			pastaItem = fake.AddFile("item_pasta.txt", pastaRemote.ID, "text/plain", []byte("conteudo na pasta"))
		},
		prepareDisk: func(localRoot string) {
			if err := os.WriteFile(filepath.Join(localRoot, ".drivewayignore"), ignoreFixture, 0o644); err != nil {
				t.Fatalf("copy sample.drivewayignore: %v", err)
			}
		},
	})

	// Wait for initial sync to download seeded files and return to idle.
	env.waitFor(8*time.Second, "initial seeded files synced", func() bool {
		b1, err1 := os.ReadFile(env.localPath(env.myDriveRel("existente.txt")))
		b2, err2 := os.ReadFile(env.localPath(env.myDriveRel("antigo.txt")))
		b3, err3 := os.ReadFile(env.localPath(env.myDriveRel("PastaOrigem/item_pasta.txt")))
		if err1 != nil || err2 != nil || err3 != nil {
			return false
		}
		if string(b1) != "conteudo inicial" || string(b2) != "arquivo para renomear" || string(b3) != "conteudo na pasta" {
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
	env.writeLocal(env.myDriveRel(".~lock.notas.txt#"), []byte("libreoffice lock"))
	env.writeLocal(env.myDriveRel("temp.bak"), []byte("backup ignorado"))
	env.writeLocal(env.myDriveRel("rascunhos/teste.txt"), []byte("pasta ignorada"))

	// 2. Real synced local changes: create, edit, file rename, and folder rename.
	env.writeLocal(env.myDriveRel("novo_local.txt"), notasFixture)
	env.writeLocal(env.myDriveRel("existente.txt"), []byte("conteudo editado localmente"))
	if err := os.Rename(env.localPath(env.myDriveRel("antigo.txt")), env.localPath(env.myDriveRel("renomeado.txt"))); err != nil {
		t.Fatalf("rename antigo.txt -> renomeado.txt: %v", err)
	}
	if err := os.Rename(env.localPath(env.myDriveRel("PastaOrigem")), env.localPath(env.myDriveRel("PastaRenomeada"))); err != nil {
		t.Fatalf("rename PastaOrigem -> PastaRenomeada: %v", err)
	}

	// Wait for live inotify-triggered sync to push all local changes to fakedrive.
	env.waitFor(8*time.Second, "live inotify sync of create, edit, file rename, and folder rename", func() bool {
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
		renamedFolder, ok := env.fake.GetStoredFile(pastaRemote.ID)
		if !ok || renamedFolder.Trashed || renamedFolder.Name != "PastaRenomeada" {
			return false
		}
		childItem, ok := env.fake.GetStoredFile(pastaItem.ID)
		if !ok || childItem.Trashed || len(childItem.Parents) == 0 || childItem.Parents[0] != pastaRemote.ID {
			return false
		}
		return true
	})

	// Verify local folder rename preserved the exact Drive ID without trashing or duplicating.
	if gotFolder, ok := env.fake.GetStoredFile(pastaRemote.ID); !ok || gotFolder.Trashed || gotFolder.Name != "PastaRenomeada" {
		t.Fatalf("expected PastaOrigem Drive ID %s renamed without trashing, got %+v", pastaRemote.ID, gotFolder)
	}
	if oldFolder := env.findRemoteByName("PastaOrigem", true); oldFolder != nil {
		t.Fatalf("expected no leftover PastaOrigem remote entry after rename, got %+v", oldFolder)
	}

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

	env.waitFor(8*time.Second, "incremental remote changes applied locally and start_page_token advanced", func() bool {
		b1, err1 := os.ReadFile(env.localPath(env.myDriveRel("remoto_novo.txt")))
		b2, err2 := os.ReadFile(env.localPath(env.myDriveRel("existente.txt")))
		if err1 != nil || err2 != nil ||
			!bytes.Equal(b1, remoteAddedData) ||
			!bytes.Equal(b2, remoteEditedData) {
			return false
		}
		tokenNow, _, err := env.daemon.Store().GetKV(ctx, "start_page_token")
		return err == nil && tokenNow != tokenBefore
	})

	env.assertLocalBytes(env.myDriveRel("remoto_novo.txt"), remoteAddedData)
	env.assertLocalBytes(env.myDriveRel("existente.txt"), remoteEditedData)

	// Verify start_page_token advanced and no stray atomic temp files remain.
	tokenAfter, _, err := env.daemon.Store().GetKV(ctx, "start_page_token")
	if err != nil {
		t.Fatalf("get start_page_token after incremental sync: %v", err)
	}
	if tokenAfter == tokenBefore {
		t.Fatalf("expected start_page_token to advance, still %q", tokenBefore)
	}
	strayTemps, _ := filepath.Glob(filepath.Join(env.localPath(env.myDriveRel("")), ".driveway.tmp.*"))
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
		b1, err1 := os.ReadFile(env.localPath(env.myDriveRel("Orcamento.ods")))
		b2, err2 := os.ReadFile(env.localPath(env.myDriveRel("Carta.odt")))
		return err1 == nil && err2 == nil &&
			bytes.Equal(b1, odsFixture) &&
			bytes.Equal(b2, odtFixture)
	})
	env.waitForState(5*time.Second, model.StateIdle)

	editedODS := append(append([]byte(nil), odsFixture...), []byte("\nLOCAL-EDIT-ODS")...)
	env.writeLocal(env.myDriveRel("Orcamento.ods"), editedODS)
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
	env.writeLocal(env.myDriveRel("Carta.odt"), editedODT)

	if err := env.client.Resume(ctx); err != nil {
		t.Fatalf("Resume for Mode 2 sync: %v", err)
	}

	var preservedCopy string
	env.waitFor(8*time.Second, "download-only local edit preserved and Carta.odt restored", func() bool {
		matches, _ := filepath.Glob(filepath.Join(env.localPath(env.myDriveRel("")), "Carta (edição local *).odt"))
		if len(matches) != 1 {
			return false
		}
		cur, err := os.ReadFile(env.localPath(env.myDriveRel("Carta.odt")))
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
	env.assertLocalBytes(env.myDriveRel("Carta.odt"), odtFixture)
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
		_, err := os.Stat(env.localPath(env.myDriveRel("Ata.desktop")))
		return err == nil
	})

	desktopBytes, err := os.ReadFile(env.localPath(env.myDriveRel("Ata.desktop")))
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
			if _, err := os.Stat(env.localPath(env.myDriveRel(name))); err != nil {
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
	env.writeLocal(env.myDriveRel("relatorio.txt"), localConflictContent)
	env.fake.UpdateFileRemote(relatorioFile.ID, remoteConflictContent)

	if err := env.client.Resume(ctx); err != nil {
		t.Fatalf("Resume to resolve conflict: %v", err)
	}

	var conflictCopyPath string
	env.waitFor(8*time.Second, "conflict resolved locally and uploaded remotely", func() bool {
		cur, err := os.ReadFile(env.localPath(env.myDriveRel("relatorio.txt")))
		if err != nil || !bytes.Equal(cur, remoteConflictContent) {
			return false
		}
		matches, _ := filepath.Glob(filepath.Join(env.localPath(env.myDriveRel("")), "relatorio (conflito *).txt"))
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

	env.assertLocalBytes(env.myDriveRel("relatorio.txt"), remoteConflictContent)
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
		if act.Action == "conflict" && act.Path == env.myDriveRel("relatorio.txt") {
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

	if err := os.Remove(env.localPath(env.myDriveRel("deletar_local.txt"))); err != nil {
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
		if _, err := os.Lstat(env.localPath(env.myDriveRel("deletar_remoto.txt"))); !os.IsNotExist(err) {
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
	env.assertLocalNotExists(env.myDriveRel("deletar_remoto.txt"))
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
		b, err := os.ReadFile(env.localPath(env.myDriveRel("boas_vindas.txt")))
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
				ev.Activity.Path == env.myDriveRel("evento_sse.txt")
		})
	})

	// Verify audit.log file creation and GET /v1/activity filtering over IPC.
	wantAuditPath := filepath.Join(env.paths.DataDir, "audit.log")
	env.waitFor(5*time.Second, "audit.log contains evento_sse.txt", func() bool {
		raw, err := os.ReadFile(wantAuditPath)
		return err == nil && strings.Contains(string(raw), "evento_sse.txt")
	})
	auditInfo, err := os.Stat(wantAuditPath)
	if err != nil {
		t.Fatalf("stat audit.log: %v", err)
	}
	if perm := auditInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("audit.log perm = %#o, want 0600", perm)
	}

	ipcAct, err := env.client.ListActivity(ctx, "download", "evento_sse", 10, 0)
	if err != nil {
		t.Fatalf("ListActivity(download, evento_sse): %v", err)
	}
	if ipcAct.AuditLogPath != wantAuditPath {
		t.Fatalf("ListActivity AuditLogPath = %q, want %q", ipcAct.AuditLogPath, wantAuditPath)
	}
	if ipcAct.Total != 1 || len(ipcAct.Entries) != 1 || ipcAct.Entries[0].Path != env.myDriveRel("evento_sse.txt") {
		t.Fatalf("unexpected filtered IPC ListActivity result: %+v", ipcAct)
	}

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
	for _, wantText := range []string{"<title>driveway</title>", "driveway", "Estado da Sincronização", "Pastas e Sincronização Seletiva"} {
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

	// Fetch GET /api/v1/activity with session cookie and verify query filtering.
	actResp, err := webClient.Get(baseURL + "/api/v1/activity?action=download&q=boas_vindas&limit=10&offset=0")
	if err != nil {
		t.Fatalf("GET authenticated /api/v1/activity: %v", err)
	}
	var webAct ipc.ActivityListResponse
	decodeErr = json.NewDecoder(actResp.Body).Decode(&webAct)
	_ = actResp.Body.Close()
	if actResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/v1/activity status = %d, want 200", actResp.StatusCode)
	}
	if decodeErr != nil {
		t.Fatalf("decode /api/v1/activity JSON: %v", decodeErr)
	}
	if webAct.Total != 1 || len(webAct.Entries) != 1 || webAct.Entries[0].Path != env.myDriveRel("boas_vindas.txt") {
		t.Fatalf("unexpected Web UI /api/v1/activity response: %+v", webAct)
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

// TestE2E6_ShallowSelectionExpansionAndRootFiles verifies QA Wave 2 selective sync rules:
// 1. Shallow parent folder (Recursive: false) downloads direct files only without creating subfolders.
// 2. Shallow parent + explicit subfolder syncs the selected subfolder while leaving siblings absent.
// 3. Switching parent to Recursive: true (+ Subpastas) syncs the full nested hierarchy.
// 4. SyncRootFiles: true with SyncAllMyDrive: false syncs loose root files without pulling root folders.
func TestE2E6_ShallowSelectionExpansionAndRootFiles(t *testing.T) {
	rootFileData := []byte("arquivo solto na raiz")
	diretoData := []byte("arquivo direto em DrivewayTest")
	subAData := []byte("conteudo exclusivo de SubA")
	subBData := []byte("conteudo exclusivo de SubB")
	netoData := []byte("conteudo no nivel neto")

	var (
		drivewayTestFolder *fakedrive.StoredFile
		subAFolder         *fakedrive.StoredFile
		subBFolder         *fakedrive.StoredFile
		netoFolder         *fakedrive.StoredFile
	)

	env := startE2EEnv(t, envOptions{
		debounce: 100 * time.Millisecond,
		modifyCfg: func(c *model.Config) {
			c.SyncAllMyDrive = false
			c.SyncRootFiles = false
		},
		seedRemote: func(fake *fakedrive.Server) {
			fake.AddFile("raiz_solta.txt", "root", "text/plain", rootFileData)
			ignoredRootFolder := fake.AddFolder("PastaRaizNaoSelecionada", "root")
			fake.AddFile("ignorado.txt", ignoredRootFolder.ID, "text/plain", []byte("nao deve baixar"))

			drivewayTestFolder = fake.AddFolder("DrivewayTest", "root")
			fake.AddFile("direto.txt", drivewayTestFolder.ID, "text/plain", diretoData)

			subAFolder = fake.AddFolder("SubA", drivewayTestFolder.ID)
			fake.AddFile("sub_a.txt", subAFolder.ID, "text/plain", subAData)

			subBFolder = fake.AddFolder("SubB", drivewayTestFolder.ID)
			fake.AddFile("sub_b.txt", subBFolder.ID, "text/plain", subBData)

			netoFolder = fake.AddFolder("Neto", subBFolder.ID)
			fake.AddFile("neto.txt", netoFolder.ID, "text/plain", netoData)
		},
	})

	ctx, cancel := env.reqCtx()
	defer cancel()

	// 1. Shallow parent selection (Recursive: false).
	if err := env.client.SetSelectedFolders(ctx, []model.SelectedFolder{
		{
			DriveID:   drivewayTestFolder.ID,
			Name:      "DrivewayTest",
			ParentID:  "root",
			Recursive: false,
		},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders(shallow DrivewayTest): %v", err)
	}

	env.waitFor(8*time.Second, "shallow DrivewayTest/direto.txt synced", func() bool {
		b, err := os.ReadFile(env.localPath(env.myDriveRel("DrivewayTest/direto.txt")))
		if err != nil || !bytes.Equal(b, diretoData) {
			return false
		}
		snap, err := env.client.Status(ctx)
		return err == nil && snap.State == model.StateIdle
	})

	env.assertLocalBytes(env.myDriveRel("DrivewayTest/direto.txt"), diretoData)
	env.assertLocalNotExists(env.myDriveRel("DrivewayTest/SubA"))
	env.assertLocalNotExists(env.myDriveRel("DrivewayTest/SubB"))
	env.assertLocalNotExists(env.myDriveRel("raiz_solta.txt"))
	env.assertLocalNotExists(env.myDriveRel("PastaRaizNaoSelecionada"))

	// 2. Shallow parent + explicit subfolder (SubA selected with empty LocalSubdir to verify hierarchy resolution).
	if err := env.client.SetSelectedFolders(ctx, []model.SelectedFolder{
		{
			DriveID:   drivewayTestFolder.ID,
			Name:      "DrivewayTest",
			ParentID:  "root",
			Recursive: false,
		},
		{
			DriveID:   subAFolder.ID,
			Name:      "SubA",
			ParentID:  drivewayTestFolder.ID,
			Recursive: false,
		},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders(shallow DrivewayTest + SubA): %v", err)
	}

	env.waitFor(8*time.Second, "explicit SubA synced under shallow parent", func() bool {
		b, err := os.ReadFile(env.localPath(env.myDriveRel("DrivewayTest/SubA/sub_a.txt")))
		if err != nil || !bytes.Equal(b, subAData) {
			return false
		}
		snap, err := env.client.Status(ctx)
		return err == nil && snap.State == model.StateIdle
	})

	env.assertLocalBytes(env.myDriveRel("DrivewayTest/direto.txt"), diretoData)
	env.assertLocalBytes(env.myDriveRel("DrivewayTest/SubA/sub_a.txt"), subAData)
	env.assertLocalNotExists(env.myDriveRel("DrivewayTest/SubB"))

	gotSel, err := env.client.GetSelectedFolders(ctx)
	if err != nil {
		t.Fatalf("GetSelectedFolders: %v", err)
	}
	if len(gotSel) != 2 || gotSel[0].Recursive || gotSel[1].Recursive {
		t.Fatalf("expected both selected folders persisted with Recursive=false, got %+v", gotSel)
	}

	// 3. Activate "+ Subpastas" (Recursive: true) on DrivewayTest -> SubB and nested Neto must sync.
	if err := env.client.SetSelectedFolders(ctx, []model.SelectedFolder{
		{
			DriveID:   drivewayTestFolder.ID,
			Name:      "DrivewayTest",
			ParentID:  "root",
			Recursive: true,
		},
		{
			DriveID:   subAFolder.ID,
			Name:      "SubA",
			ParentID:  drivewayTestFolder.ID,
			Recursive: false,
		},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders(recursive DrivewayTest): %v", err)
	}

	env.waitFor(8*time.Second, "recursive DrivewayTest synced SubB and Neto", func() bool {
		b1, err1 := os.ReadFile(env.localPath(env.myDriveRel("DrivewayTest/SubB/sub_b.txt")))
		b2, err2 := os.ReadFile(env.localPath(env.myDriveRel("DrivewayTest/SubB/Neto/neto.txt")))
		if err1 != nil || err2 != nil || !bytes.Equal(b1, subBData) || !bytes.Equal(b2, netoData) {
			return false
		}
		snap, err := env.client.Status(ctx)
		return err == nil && snap.State == model.StateIdle
	})

	env.assertLocalBytes(env.myDriveRel("DrivewayTest/direto.txt"), diretoData)
	env.assertLocalBytes(env.myDriveRel("DrivewayTest/SubA/sub_a.txt"), subAData)
	env.assertLocalBytes(env.myDriveRel("DrivewayTest/SubB/sub_b.txt"), subBData)
	env.assertLocalBytes(env.myDriveRel("DrivewayTest/SubB/Neto/neto.txt"), netoData)
	if dups, _ := filepath.Glob(env.localPath(env.myDriveRel("DrivewayTest/*conflito*"))); len(dups) != 0 {
		t.Fatalf("unexpected conflict copies on recursive expansion: %v", dups)
	}

	// 4. Enable shallow root files (SyncRootFiles: true, SyncAllMyDrive: false).
	accounts, err := env.client.ListAccounts(ctx)
	if err != nil || len(accounts) != 1 {
		t.Fatalf("ListAccounts: got %+v err=%v", accounts, err)
	}
	updatedAcct, err := env.client.UpdateAccountSyncSettings(ctx, accounts[0].ID, false, true)
	if err != nil {
		t.Fatalf("UpdateAccountSyncSettings(SyncRootFiles=true): %v", err)
	}
	if updatedAcct.SyncAllMyDrive || !updatedAcct.SyncRootFiles {
		t.Fatalf("unexpected updated account sync settings: %+v", updatedAcct)
	}

	env.waitFor(8*time.Second, "shallow root file raiz_solta.txt synced", func() bool {
		b, err := os.ReadFile(env.localPath(env.myDriveRel("raiz_solta.txt")))
		if err != nil || !bytes.Equal(b, rootFileData) {
			return false
		}
		snap, err := env.client.Status(ctx)
		return err == nil && snap.State == model.StateIdle
	})

	env.assertLocalBytes(env.myDriveRel("raiz_solta.txt"), rootFileData)
	env.assertLocalNotExists(env.myDriveRel("PastaRaizNaoSelecionada"))
	env.assertLocalNotExists(env.myDriveRel("PastaRaizNaoSelecionada/ignorado.txt"))
}

// TestE2E7_AutoDetectCredentialsAndLegacyOriginMigration verifies:
// 1. Daemon auto-detects credentials.json in ConfigDir even when credentials_path is empty in config.json.
// 2. Legacy local directories ("Meu Drive", "Compartilhados") and baseline sync_nodes migrate cleanly
//    to "Drive" and "Shared" without duplicating or creating conflict copies.
func TestE2E7_AutoDetectCredentialsAndLegacyOriginMigration(t *testing.T) {
	base := t.TempDir()
	cfgDir := filepath.Join(base, "config", "driveway")
	dataDir := filepath.Join(base, "data", "driveway")
	runDir := filepath.Join(base, "run", "driveway")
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

	for _, dir := range []string{localRoot, cfgDir, dataDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	// Write credentials.json in ConfigDir while leaving CredentialsPath empty in config.json.
	rawCreds := readFixture(t, "credentials_fake.json")
	if _, err := auth.SaveCredentials(paths.CredentialsFile, rawCreds); err != nil {
		t.Fatalf("save credentials: %v", err)
	}
	if err := auth.SaveToken(paths.TokenFile, &auth.Token{
		AccessToken:  e2eAccessToken,
		RefreshToken: e2eRefreshToken,
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("save legacy token: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	cfg.CredentialsPath = ""
	cfg.SyncAllMyDrive = false
	cfg.SyncRootFiles = false
	cfg.PollIntervalSec = 300
	cfg.FullScanIntervalMin = 60
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	docBytes := []byte("documento legado no Meu Drive")
	notaBytes := []byte("nota legada em Compartilhados")

	fake := fakedrive.NewServer()
	t.Cleanup(fake.Close)
	fake.SetAccountEmail(e2eAccountEmail)
	fake.SetRequiredBearer(e2eAccessToken)

	legadoFolder := fake.AddFolder("Legado", "root")
	docFile := fake.AddFile("doc.txt", legadoFolder.ID, "text/plain", docBytes)
	equipeFolder := fake.AddSharedFolder("Equipe")
	notaFile := fake.AddFile("nota.txt", equipeFolder.ID, "text/plain", notaBytes)

	// Prepare legacy local directory layout ("Meu Drive" and "Compartilhados") + baseline DB.
	legacyDocAbs := filepath.Join(localRoot, e2eAccountEmail, "Meu Drive", "Legado", "doc.txt")
	legacyNotaAbs := filepath.Join(localRoot, e2eAccountEmail, "Compartilhados", "Equipe", "nota.txt")
	for p, content := range map[string][]byte{
		legacyDocAbs:  docBytes,
		legacyNotaAbs: notaBytes,
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir legacy %s: %v", p, err)
		}
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatalf("write legacy %s: %v", p, err)
		}
	}

	docMD5, docSize, err := fsutil.HashFileMD5(legacyDocAbs)
	if err != nil {
		t.Fatalf("hash legacy doc: %v", err)
	}
	docInfo, _ := os.Stat(legacyDocAbs)
	notaMD5, notaSize, err := fsutil.HashFileMD5(legacyNotaAbs)
	if err != nil {
		t.Fatalf("hash legacy nota: %v", err)
	}
	notaInfo, _ := os.Stat(legacyNotaAbs)

	st, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatalf("open legacy store: %v", err)
	}
	bgCtx := context.Background()
	_ = st.SetKV(bgCtx, "account_email", e2eAccountEmail)
	if err := st.ReplaceSelectedFolders(bgCtx, []model.SelectedFolder{
		{DriveID: legadoFolder.ID, Name: "Legado", ParentID: "root", LocalSubdir: "Legado", Recursive: true},
		{DriveID: equipeFolder.ID, Name: "Equipe", IsShared: true, LocalSubdir: "Equipe", Recursive: true},
	}); err != nil {
		t.Fatalf("seed legacy selected folders: %v", err)
	}
	for _, node := range []model.SyncNode{
		{
			DriveID:       legadoFolder.ID,
			LocalRelPath:  e2eAccountEmail + "/Meu Drive/Legado",
			Name:          "Legado",
			MimeType:      drive.FolderMimeType,
			IsFolder:      true,
			RemoteMtime:   legadoFolder.ModifiedTime,
			RemoteVersion: legadoFolder.Version,
			LastSyncedAt:  time.Now().UTC(),
		},
		{
			DriveID:        docFile.ID,
			ParentDriveID:  legadoFolder.ID,
			LocalRelPath:   e2eAccountEmail + "/Meu Drive/Legado/doc.txt",
			Name:           "doc.txt",
			MimeType:       "text/plain",
			RemoteMD5:      docFile.MD5Checksum,
			LocalMD5:       docMD5,
			LocalSize:      docSize,
			LocalMtimeUnix: docInfo.ModTime().UnixNano(),
			RemoteMtime:    docFile.ModifiedTime,
			RemoteVersion:  docFile.Version,
			LastSyncedAt:   time.Now().UTC(),
		},
		{
			DriveID:       equipeFolder.ID,
			LocalRelPath:  e2eAccountEmail + "/Compartilhados/Equipe",
			Name:          "Equipe",
			MimeType:      drive.FolderMimeType,
			IsFolder:      true,
			RemoteMtime:   equipeFolder.ModifiedTime,
			RemoteVersion: equipeFolder.Version,
			LastSyncedAt:  time.Now().UTC(),
		},
		{
			DriveID:        notaFile.ID,
			ParentDriveID:  equipeFolder.ID,
			LocalRelPath:   e2eAccountEmail + "/Compartilhados/Equipe/nota.txt",
			Name:           "nota.txt",
			MimeType:       "text/plain",
			RemoteMD5:      notaFile.MD5Checksum,
			LocalMD5:       notaMD5,
			LocalSize:      notaSize,
			LocalMtimeUnix: notaInfo.ModTime().UnixNano(),
			RemoteMtime:    notaFile.ModifiedTime,
			RemoteVersion:  notaFile.Version,
			LastSyncedAt:   time.Now().UTC(),
		},
	} {
		if err := st.UpsertNode(bgCtx, node); err != nil {
			t.Fatalf("seed legacy node %s: %v", node.LocalRelPath, err)
		}
	}
	_ = st.Close()

	d, err := daemon.New(daemon.Options{
		Paths:                     paths,
		ExecPath:                  "/usr/local/bin/driveway",
		DriveBaseURL:              fake.URL() + "/drive/v3",
		DriveUploadURL:            fake.URL() + "/upload/drive/v3",
		TrashDataHome:             trashHome,
		Debounce:                  100 * time.Millisecond,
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
	t.Cleanup(func() {
		_ = client.Close()
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("daemon exited with error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("timed out waiting for daemon shutdown")
		}
	})

	ctx, reqCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer reqCancel()

	// Verify credentials.json auto-detection without credentials_path in config.json.
	gotCfg, err := client.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if gotCfg.CredentialsPath != paths.CredentialsFile {
		t.Fatalf("GetConfig().CredentialsPath = %q, want %q", gotCfg.CredentialsPath, paths.CredentialsFile)
	}
	snap, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !snap.HasCredentials {
		t.Fatalf("Status().HasCredentials = false, want true")
	}

	// Wait for initial sync pass (which triggers MigrateOriginPrefixes) to complete cleanly.
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		s, err := client.Status(ctx)
		if err == nil && s.State == model.StateIdle && s.LastSyncAt != nil {
			if _, statErr := os.Stat(filepath.Join(localRoot, e2eAccountEmail, "Drive", "Legado", "doc.txt")); statErr == nil {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}

	migratedDocAbs := filepath.Join(localRoot, e2eAccountEmail, "Drive", "Legado", "doc.txt")
	migratedNotaAbs := filepath.Join(localRoot, e2eAccountEmail, "Shared", "Equipe", "nota.txt")
	if got, err := os.ReadFile(migratedDocAbs); err != nil || !bytes.Equal(got, docBytes) {
		t.Fatalf("expected migrated doc at %s with %q, got %q err=%v", migratedDocAbs, docBytes, got, err)
	}
	if got, err := os.ReadFile(migratedNotaAbs); err != nil || !bytes.Equal(got, notaBytes) {
		t.Fatalf("expected migrated nota at %s with %q, got %q err=%v", migratedNotaAbs, notaBytes, got, err)
	}
	if _, err := os.Lstat(filepath.Join(localRoot, e2eAccountEmail, "Meu Drive")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy Meu Drive directory to be migrated away, lstat err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(localRoot, e2eAccountEmail, "Compartilhados")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy Compartilhados directory to be migrated away, lstat err=%v", err)
	}
	if dups, _ := filepath.Glob(filepath.Join(localRoot, e2eAccountEmail, "Drive", "Legado", "*conflito*")); len(dups) != 0 {
		t.Fatalf("unexpected conflict copies after legacy migration: %v", dups)
	}

	migratedNode, err := d.Store().GetNodeByPath(ctx, e2eAccountEmail+"/Drive/Legado/doc.txt")
	if err != nil || migratedNode == nil {
		t.Fatalf("expected migrated sync_node at Drive/Legado/doc.txt, got node=%+v err=%v", migratedNode, err)
	}
	oldNode, err := d.Store().GetNodeByPath(ctx, e2eAccountEmail+"/Meu Drive/Legado/doc.txt")
	if err != nil || oldNode != nil {
		t.Fatalf("expected old sync_node path cleared, got node=%+v err=%v", oldNode, err)
	}
}

// TestE2E8_MultiAccountSimultaneous verifies two distinct Google accounts connected to the same daemon:
// - Independent directory trees under <localRoot>/<email>/Drive and Shared (including shared folders of same name without SQLite collision)
// - Per-account selective sync, UpdateAccountSyncSettings, PauseAccount/ResumeAccount, and ListAccountActivity filtering
// - RemoveAccount disconnects only one account while keeping the other operational and preserving local files.
func TestE2E8_MultiAccountSimultaneous(t *testing.T) {
	base := t.TempDir()
	cfgDir := filepath.Join(base, "config", "driveway")
	dataDir := filepath.Join(base, "data", "driveway")
	runDir := filepath.Join(base, "run", "driveway")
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
		t.Fatalf("mkdir localRoot: %v", err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir cfgDir: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.LocalRoot = localRoot
	cfg.SyncAllMyDrive = false
	cfg.SyncRootFiles = false
	cfg.PollIntervalSec = 300
	cfg.FullScanIntervalMin = 60
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	aliceEmail := "alice@example.com"
	bobEmail := "bob@example.com"

	fakeAlice := fakedrive.NewServer()
	t.Cleanup(fakeAlice.Close)
	fakeAlice.SetAccountEmail(aliceEmail)
	fakeAlice.SetRequiredBearer("token-code-alice")
	aliceDocs := fakeAlice.AddFolder("AliceDocs", "root")
	fakeAlice.AddFile("alice.txt", aliceDocs.ID, "text/plain", []byte("dados da alice"))
	fakeAlice.AddFile("alice_root.txt", "root", "text/plain", []byte("raiz da alice"))
	aliceShared := fakeAlice.AddSharedFolder("EquipeComum")
	fakeAlice.AddFile("ata.txt", aliceShared.ID, "text/plain", []byte("ata compartilhada alice"))

	fakeBob := fakedrive.NewServer()
	t.Cleanup(fakeBob.Close)
	fakeBob.SetAccountEmail(bobEmail)
	fakeBob.SetRequiredBearer("token-code-bob")
	bobDocs := fakeBob.AddFolder("BobDocs", "root")
	fakeBob.AddFile("bob.txt", bobDocs.ID, "text/plain", []byte("dados do bob"))
	fakeBob.AddFile("bob_root.txt", "root", "text/plain", []byte("raiz do bob"))
	bobShared := fakeBob.AddSharedFolder("EquipeComum")
	fakeBob.AddFile("ata.txt", bobShared.ID, "text/plain", []byte("ata compartilhada bob"))

	aliceURL, _ := url.Parse(fakeAlice.URL())
	bobURL, _ := url.Parse(fakeBob.URL())
	aliceProxy := httputil.NewSingleHostReverseProxy(aliceURL)
	bobProxy := httputil.NewSingleHostReverseProxy(bobURL)

	driveRouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), "token-code-bob") {
			bobProxy.ServeHTTP(w, r)
			return
		}
		aliceProxy.ServeHTTP(w, r)
	}))
	t.Cleanup(driveRouter.Close)

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			code := r.FormValue("code")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "token-" + code,
				"refresh_token": "refresh-" + code,
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(oauthSrv.Close)

	d, err := daemon.New(daemon.Options{
		Paths:                     paths,
		ExecPath:                  "/usr/local/bin/driveway",
		DriveBaseURL:              driveRouter.URL + "/drive/v3",
		DriveUploadURL:            driveRouter.URL + "/upload/drive/v3",
		TrashDataHome:             trashHome,
		Debounce:                  80 * time.Millisecond,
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
		t:         t,
		paths:     paths,
		localRoot: localRoot,
		trashHome: trashHome,
		daemon:    d,
		client:    client,
		cancel:    cancel,
		errCh:     errCh,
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

	ctx, reqCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer reqCancel()

	rawCreds := []byte(`{"installed":{"client_id":"cid","client_secret":"csec","auth_uri":"` + oauthSrv.URL + `/auth","token_uri":"` + oauthSrv.URL + `/token"}}`)
	if err := client.SaveCredentials(ctx, rawCreds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}

	connectAccount := func(code string) {
		t.Helper()
		authURL, err := client.StartAuth(ctx)
		if err != nil {
			t.Fatalf("StartAuth(%s): %v", code, err)
		}
		parsed, err := url.Parse(authURL)
		if err != nil {
			t.Fatalf("parse authURL: %v", err)
		}
		cbURL := parsed.Query().Get("redirect_uri") + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(parsed.Query().Get("state"))
		resp, err := http.Get(cbURL)
		if err != nil {
			t.Fatalf("OAuth callback(%s): %v", code, err)
		}
		_ = resp.Body.Close()
	}

	aliceID := config.AccountIDForEmail(aliceEmail)
	bobID := config.AccountIDForEmail(bobEmail)

	connectAccount("code-alice")
	env.waitFor(8*time.Second, "alice registered", func() bool {
		accts, err := client.ListAccounts(ctx)
		return err == nil && len(accts) == 1 && accts[0].ID == aliceID
	})

	connectAccount("code-bob")
	env.waitFor(8*time.Second, "bob registered alongside alice", func() bool {
		accts, err := client.ListAccounts(ctx)
		return err == nil && len(accts) == 2
	})

	snap, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(snap.Accounts) != 2 || snap.Accounts[0].Email != aliceEmail || snap.Accounts[1].Email != bobEmail {
		t.Fatalf("expected Status().Accounts with alice and bob, got %+v", snap.Accounts)
	}

	// Configure selective folders independently for Alice and Bob (both syncing a Shared folder named "EquipeComum").
	if err := client.SetAccountSelectedFolders(ctx, aliceID, []model.SelectedFolder{
		{DriveID: aliceDocs.ID, Name: "AliceDocs", ParentID: "root", Recursive: true},
		{DriveID: aliceShared.ID, Name: "EquipeComum", IsShared: true, Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetAccountSelectedFolders(alice): %v", err)
	}
	if err := client.SetAccountSelectedFolders(ctx, bobID, []model.SelectedFolder{
		{DriveID: bobDocs.ID, Name: "BobDocs", ParentID: "root", Recursive: true},
		{DriveID: bobShared.ID, Name: "EquipeComum", IsShared: true, Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetAccountSelectedFolders(bob): %v", err)
	}

	// Also enable shallow root files on Alice only via UpdateAccountSyncSettings.
	updatedAlice, err := client.UpdateAccountSyncSettings(ctx, aliceID, false, true)
	if err != nil {
		t.Fatalf("UpdateAccountSyncSettings(alice): %v", err)
	}
	if updatedAlice.SyncAllMyDrive || !updatedAlice.SyncRootFiles {
		t.Fatalf("unexpected updatedAlice settings: %+v", updatedAlice)
	}

	env.waitFor(10*time.Second, "alice and bob synced independently without SQLite collision", func() bool {
		checks := []struct {
			rel  string
			want string
		}{
			{env.accountMyDriveRel(aliceEmail, "AliceDocs/alice.txt"), "dados da alice"},
			{env.accountMyDriveRel(aliceEmail, "alice_root.txt"), "raiz da alice"},
			{env.accountSharedRel(aliceEmail, "EquipeComum/ata.txt"), "ata compartilhada alice"},
			{env.accountMyDriveRel(bobEmail, "BobDocs/bob.txt"), "dados do bob"},
			{env.accountSharedRel(bobEmail, "EquipeComum/ata.txt"), "ata compartilhada bob"},
		}
		for _, c := range checks {
			b, err := os.ReadFile(env.localPath(c.rel))
			if err != nil || string(b) != c.want {
				return false
			}
		}
		accts, err := client.ListAccounts(ctx)
		return err == nil && len(accts) == 2 && accts[0].State == model.StateIdle && accts[1].State == model.StateIdle
	})
	env.assertLocalNotExists(env.accountMyDriveRel(bobEmail, "bob_root.txt"))

	// Pause Bob only: Alice continues syncing while Bob stays paused.
	if err := client.PauseAccount(ctx, bobID); err != nil {
		t.Fatalf("PauseAccount(bob): %v", err)
	}
	accts, err := client.ListAccounts(ctx)
	if err != nil || len(accts) != 2 || accts[0].State == model.StatePaused || accts[1].State != model.StatePaused {
		t.Fatalf("expected only bob paused, got %+v (err=%v)", accts, err)
	}

	fakeAlice.AddFile("alice_enquanto_bob_pausado.txt", aliceDocs.ID, "text/plain", []byte("alice ativa"))
	fakeBob.AddFile("bob_enquanto_pausado.txt", bobDocs.ID, "text/plain", []byte("bob pausado"))
	if err := client.SyncAccount(ctx, aliceID); err != nil {
		t.Fatalf("SyncAccount(alice): %v", err)
	}

	env.waitFor(8*time.Second, "alice synced while bob remained paused", func() bool {
		b, err := os.ReadFile(env.localPath(env.accountMyDriveRel(aliceEmail, "AliceDocs/alice_enquanto_bob_pausado.txt")))
		return err == nil && string(b) == "alice ativa"
	})
	env.assertLocalNotExists(env.accountMyDriveRel(bobEmail, "BobDocs/bob_enquanto_pausado.txt"))

	// Resume Bob -> pending Bob file syncs.
	if err := client.ResumeAccount(ctx, bobID); err != nil {
		t.Fatalf("ResumeAccount(bob): %v", err)
	}
	env.waitFor(8*time.Second, "bob synced after resume", func() bool {
		b, err := os.ReadFile(env.localPath(env.accountMyDriveRel(bobEmail, "BobDocs/bob_enquanto_pausado.txt")))
		return err == nil && string(b) == "bob pausado"
	})

	// ListAccountActivity filters strictly by account.
	aliceAct, err := client.ListAccountActivity(ctx, aliceID, "", "", 50, 0)
	if err != nil || aliceAct.Total == 0 {
		t.Fatalf("ListAccountActivity(alice) failed: total=%d err=%v", aliceAct.Total, err)
	}
	for _, entry := range aliceAct.Entries {
		if entry.AccountEmail != aliceEmail || !strings.HasPrefix(entry.Path, aliceEmail+"/") {
			t.Fatalf("alice activity leaked non-alice entry: %+v", entry)
		}
	}

	bobAct, err := client.ListAccountActivity(ctx, bobID, "", "", 50, 0)
	if err != nil || bobAct.Total == 0 {
		t.Fatalf("ListAccountActivity(bob) failed: total=%d err=%v", bobAct.Total, err)
	}
	for _, entry := range bobAct.Entries {
		if entry.AccountEmail != bobEmail || !strings.HasPrefix(entry.Path, bobEmail+"/") {
			t.Fatalf("bob activity leaked non-bob entry: %+v", entry)
		}
	}

	// RemoveAccount disconnects Bob while keeping Alice operational and preserving Bob's local files.
	if err := client.RemoveAccount(ctx, bobID); err != nil {
		t.Fatalf("RemoveAccount(bob): %v", err)
	}
	accts, err = client.ListAccounts(ctx)
	if err != nil || len(accts) != 1 || accts[0].ID != aliceID {
		t.Fatalf("expected only alice remaining after RemoveAccount(bob), got %+v (err=%v)", accts, err)
	}
	env.assertLocalBytes(env.accountMyDriveRel(bobEmail, "BobDocs/bob.txt"), []byte("dados do bob"))
	env.assertLocalBytes(env.accountSharedRel(bobEmail, "EquipeComum/ata.txt"), []byte("ata compartilhada bob"))

	fakeAlice.AddFile("alice_pos_remocao.txt", aliceDocs.ID, "text/plain", []byte("alice operacional"))
	if err := client.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow after removing bob: %v", err)
	}
	env.waitFor(8*time.Second, "alice still operational after bob removal", func() bool {
		b, err := os.ReadFile(env.localPath(env.accountMyDriveRel(aliceEmail, "AliceDocs/alice_pos_remocao.txt")))
		return err == nil && string(b) == "alice operacional"
	})
}
