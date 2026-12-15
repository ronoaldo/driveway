package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ronoaldo/driveway/internal/model"
)

func TestResolvePaths_WithXDGEnv(t *testing.T) {
	base := t.TempDir()
	cfgHome := filepath.Join(base, "cfg")
	dataHome := filepath.Join(base, "data")
	runDir := filepath.Join(base, "run")

	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	paths, err := ResolvePaths()
	if err != nil {
		t.Fatalf("ResolvePaths() error = %v", err)
	}

	wantConfigDir := filepath.Join(cfgHome, "driveway")
	wantDataDir := filepath.Join(dataHome, "driveway")
	wantRuntimeDir := runDir

	if paths.ConfigDir != wantConfigDir {
		t.Errorf("ConfigDir = %q, want %q", paths.ConfigDir, wantConfigDir)
	}
	if paths.DataDir != wantDataDir {
		t.Errorf("DataDir = %q, want %q", paths.DataDir, wantDataDir)
	}
	if paths.RuntimeDir != wantRuntimeDir {
		t.Errorf("RuntimeDir = %q, want %q", paths.RuntimeDir, wantRuntimeDir)
	}
	if paths.ConfigFile != filepath.Join(wantConfigDir, "config.json") {
		t.Errorf("ConfigFile = %q, want %q", paths.ConfigFile, filepath.Join(wantConfigDir, "config.json"))
	}
	if paths.TokenFile != filepath.Join(wantConfigDir, "token.json") {
		t.Errorf("TokenFile = %q, want %q", paths.TokenFile, filepath.Join(wantConfigDir, "token.json"))
	}
	if paths.CredentialsFile != filepath.Join(wantConfigDir, "credentials.json") {
		t.Errorf("CredentialsFile = %q, want %q", paths.CredentialsFile, filepath.Join(wantConfigDir, "credentials.json"))
	}
	if paths.DBFile != filepath.Join(wantDataDir, "state.db") {
		t.Errorf("DBFile = %q, want %q", paths.DBFile, filepath.Join(wantDataDir, "state.db"))
	}
	if paths.AuditLogFile != filepath.Join(wantDataDir, "audit.log") {
		t.Errorf("AuditLogFile = %q, want %q", paths.AuditLogFile, filepath.Join(wantDataDir, "audit.log"))
	}
	if paths.SocketFile != filepath.Join(wantRuntimeDir, "driveway.sock") {
		t.Errorf("SocketFile = %q, want %q", paths.SocketFile, filepath.Join(wantRuntimeDir, "driveway.sock"))
	}
}

func TestResolvePaths_Fallbacks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "relative/path/ignored")
	t.Setenv("XDG_RUNTIME_DIR", "")

	paths, err := ResolvePaths()
	if err != nil {
		t.Fatalf("ResolvePaths() error = %v", err)
	}

	wantConfigDir := filepath.Join(home, ".config", "driveway")
	wantDataDir := filepath.Join(home, ".local", "share", "driveway")
	wantRuntimeDir := filepath.Join("/tmp", fmt.Sprintf("driveway-%d", os.Getuid()))
	wantSocketFile := filepath.Join(wantRuntimeDir, "driveway.sock")

	if paths.ConfigDir != wantConfigDir {
		t.Errorf("ConfigDir = %q, want %q", paths.ConfigDir, wantConfigDir)
	}
	if paths.DataDir != wantDataDir {
		t.Errorf("DataDir = %q, want %q", paths.DataDir, wantDataDir)
	}
	if paths.RuntimeDir != wantRuntimeDir {
		t.Errorf("RuntimeDir = %q, want %q", paths.RuntimeDir, wantRuntimeDir)
	}
	if paths.SocketFile != wantSocketFile {
		t.Errorf("SocketFile = %q, want %q", paths.SocketFile, wantSocketFile)
	}
	if paths.AuditLogFile != filepath.Join(wantDataDir, "audit.log") {
		t.Errorf("AuditLogFile = %q, want %q", paths.AuditLogFile, filepath.Join(wantDataDir, "audit.log"))
	}
}

func TestDefaultConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cfg := DefaultConfig()
	if err := Validate(cfg); err != nil {
		t.Fatalf("DefaultConfig() failed validation: %v", err)
	}

	wantRoot := filepath.Join(home, "Driveway")
	if cfg.LocalRoot != wantRoot {
		t.Errorf("LocalRoot = %q, want %q", cfg.LocalRoot, wantRoot)
	}
	if cfg.PollIntervalSec != 30 {
		t.Errorf("PollIntervalSec = %d, want 30", cfg.PollIntervalSec)
	}
	if cfg.FullScanIntervalMin != 360 {
		t.Errorf("FullScanIntervalMin = %d, want 360", cfg.FullScanIntervalMin)
	}
	if cfg.WorkspaceMode != model.WorkspaceDownloadOnly {
		t.Errorf("WorkspaceMode = %q, want %q", cfg.WorkspaceMode, model.WorkspaceDownloadOnly)
	}
	if cfg.ExportFormat != model.FormatODF {
		t.Errorf("ExportFormat = %q, want %q", cfg.ExportFormat, model.FormatODF)
	}
	if cfg.SyncAllMyDrive {
		t.Errorf("SyncAllMyDrive = true, want false")
	}
	if !cfg.DesktopNotify {
		t.Errorf("DesktopNotify = false, want true")
	}
}

func TestLoad_NonExistentReturnsDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	missing := filepath.Join(home, "nonexistent", "config.json")
	cfg, err := Load(missing)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := DefaultConfig()
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load() = %+v, want %+v", cfg, want)
	}
}

func TestSaveAndLoad_RoundTripAndPermissions(t *testing.T) {
	base := t.TempDir()
	cfgDir := filepath.Join(base, "nested", "driveway")
	cfgPath := filepath.Join(cfgDir, "config.json")

	want := model.Config{
		LocalRoot:           filepath.Join(base, "MyDrive"),
		CredentialsPath:     filepath.Join(base, "creds.json"),
		PollIntervalSec:     45,
		FullScanIntervalMin: 10,
		WorkspaceMode:       model.WorkspaceBidirectional,
		ExportFormat:        model.FormatOOXML,
		SyncAllMyDrive:      true,
		IgnorePatterns:      []string{"*.log", "node_modules/"},
		DesktopNotify:       false,
	}

	if err := Save(cfgPath, want); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	dirInfo, err := os.Stat(cfgDir)
	if err != nil {
		t.Fatalf("stat config dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("config dir perm = %#o, want 0700", perm)
	}

	fileInfo, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat config file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("config file perm = %#o, want 0600", perm)
	}

	// Ensure no temporary files remain in cfgDir.
	entries, err := os.ReadDir(cfgDir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Errorf("unexpected entries in config dir: %v", entries)
	}

	got, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() = %+v, want %+v", got, want)
	}
}

func TestLoad_PartialJSONAndBooleans(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	t.Run("omitted desktop_notify keeps default true", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "config.json")
		content := `{"local_root": "~/MySync", "poll_interval_sec": 0, "workspace_mode": ""}`
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.LocalRoot != filepath.Join(home, "MySync") {
			t.Errorf("LocalRoot = %q, want %q", cfg.LocalRoot, filepath.Join(home, "MySync"))
		}
		if cfg.PollIntervalSec != 30 {
			t.Errorf("PollIntervalSec = %d, want 30", cfg.PollIntervalSec)
		}
		if cfg.FullScanIntervalMin != 360 {
			t.Errorf("FullScanIntervalMin = %d, want 360", cfg.FullScanIntervalMin)
		}
		if cfg.WorkspaceMode != model.WorkspaceDownloadOnly {
			t.Errorf("WorkspaceMode = %q, want %q", cfg.WorkspaceMode, model.WorkspaceDownloadOnly)
		}
		if cfg.ExportFormat != model.FormatODF {
			t.Errorf("ExportFormat = %q, want %q", cfg.ExportFormat, model.FormatODF)
		}
		if !cfg.DesktopNotify {
			t.Errorf("DesktopNotify = false, want true when omitted")
		}
		if cfg.SyncAllMyDrive {
			t.Errorf("SyncAllMyDrive = true, want false when omitted")
		}
	})

	t.Run("explicit desktop_notify false is preserved", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "config.json")
		content := `{"desktop_notify": false, "sync_all_my_drive": true}`
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.DesktopNotify {
			t.Errorf("DesktopNotify = true, want false")
		}
		if !cfg.SyncAllMyDrive {
			t.Errorf("SyncAllMyDrive = false, want true")
		}
		if cfg.LocalRoot != filepath.Join(home, "Driveway") {
			t.Errorf("LocalRoot = %q, want default %q", cfg.LocalRoot, filepath.Join(home, "Driveway"))
		}
	})

	t.Run("invalid JSON returns error", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(p, []byte(`{not valid json`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatal("expected error for malformed JSON, got nil")
		}
	})

	t.Run("invalid poll interval in file returns error", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "bad_poll.json")
		if err := os.WriteFile(p, []byte(`{"poll_interval_sec": 2}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatal("expected error for poll_interval_sec=2, got nil")
		}
	})
}

func TestValidate(t *testing.T) {
	base := DefaultConfig()

	tests := []struct {
		name    string
		mutate  func(*model.Config)
		wantErr bool
	}{
		{name: "valid default", mutate: func(*model.Config) {}, wantErr: false},
		{name: "valid shortcut pdf", mutate: func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceShortcut
			c.ExportFormat = model.FormatPDF
		}, wantErr: false},
		{name: "valid ignore ooxml", mutate: func(c *model.Config) {
			c.WorkspaceMode = model.WorkspaceIgnore
			c.ExportFormat = model.FormatOOXML
		}, wantErr: false},
		{name: "empty local root", mutate: func(c *model.Config) { c.LocalRoot = "" }, wantErr: true},
		{name: "whitespace local root", mutate: func(c *model.Config) { c.LocalRoot = "   " }, wantErr: true},
		{name: "nul byte local root", mutate: func(c *model.Config) { c.LocalRoot = "/tmp/drive\x00way" }, wantErr: true},
		{name: "root slash local root", mutate: func(c *model.Config) { c.LocalRoot = "/" }, wantErr: true},
		{name: "relative local root", mutate: func(c *model.Config) { c.LocalRoot = "relative/drive" }, wantErr: true},
		{name: "poll interval too small", mutate: func(c *model.Config) { c.PollIntervalSec = 4 }, wantErr: true},
		{name: "poll interval too large", mutate: func(c *model.Config) { c.PollIntervalSec = 86401 }, wantErr: true},
		{name: "poll interval negative", mutate: func(c *model.Config) { c.PollIntervalSec = -1 }, wantErr: true},
		{name: "poll interval boundary 5", mutate: func(c *model.Config) { c.PollIntervalSec = 5 }, wantErr: false},
		{name: "poll interval boundary 86400", mutate: func(c *model.Config) { c.PollIntervalSec = 86400 }, wantErr: false},
		{name: "full scan interval zero", mutate: func(c *model.Config) { c.FullScanIntervalMin = 0 }, wantErr: true},
		{name: "full scan interval too large", mutate: func(c *model.Config) { c.FullScanIntervalMin = 10081 }, wantErr: true},
		{name: "full scan interval boundary 1", mutate: func(c *model.Config) { c.FullScanIntervalMin = 1 }, wantErr: false},
		{name: "full scan interval boundary 10080", mutate: func(c *model.Config) { c.FullScanIntervalMin = 10080 }, wantErr: false},
		{name: "invalid workspace mode", mutate: func(c *model.Config) { c.WorkspaceMode = "unknown" }, wantErr: true},
		{name: "invalid export format", mutate: func(c *model.Config) { c.ExportFormat = "rtf" }, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			err := Validate(cfg)
			if (err != nil) != tc.wantErr {
				t.Errorf("Validate() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestSave_RejectsInvalidConfig(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := DefaultConfig()
	cfg.PollIntervalSec = 1

	if err := Save(cfgPath, cfg); err == nil {
		t.Fatal("Save() expected error for invalid config, got nil")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("expected config file not to be created on validation failure, err = %v", err)
	}
}

func TestDefaultIgnorePatterns_ReturnsCopy(t *testing.T) {
	p1 := DefaultIgnorePatterns()
	if len(p1) == 0 {
		t.Fatal("DefaultIgnorePatterns() returned empty slice")
	}
	orig := p1[0]
	p1[0] = "mutated"

	p2 := DefaultIgnorePatterns()
	if p2[0] != orig {
		t.Errorf("DefaultIgnorePatterns() was mutated: got %q, want %q", p2[0], orig)
	}
}

func TestIgnoreMatcher_SampleDrivewayIgnoreAndDefaults(t *testing.T) {
	samplePath := filepath.Join("..", "..", "testdata", "ignore", "sample.drivewayignore")
	m, err := NewIgnoreMatcher([]string{"docs/*.draft", "/root-only.txt", "build/out/"}, samplePath)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher() error = %v", err)
	}

	tests := []struct {
		relPath string
		isDir   bool
		want    bool
	}{
		// Built-in default patterns
		{".~lock.report.odt#", false, true},
		{"work/.~lock.sheet.ods#", false, true},
		{"temp.tmp", false, true},
		{"downloads/movie.part", false, true},
		{"downloads/file.crdownload", false, true},
		{"notes/.readme.md.swp", false, true},
		{"notes/todo.txt~", false, true},
		{".DS_Store", false, true},
		{"photos/Thumbs.db", false, true},
		{".git", true, true},
		{".git/config", false, true},
		{"repo/.git", true, true},
		{"repo/.git/objects/ab/1234", false, true},
		{".git", false, false}, // directory-only pattern does not match regular file
		{".driveway.tmp.999", false, true},
		{"sub/.driveway.tmp.abc", false, true},

		// Patterns from testdata/ignore/sample.drivewayignore
		{"backup.bak", false, true},
		{"deep/dir/old.bak", false, true},
		{"app.cache", false, true},
		{"rascunhos", true, true},
		{"rascunhos/ideia.odt", false, true},
		{"docs/rascunhos", true, true},
		{"docs/rascunhos/v1/nota.txt", false, true},
		{"rascunhos", false, false}, // file named "rascunhos" does not match dir pattern "rascunhos/"
		{"secret-123.tmp", false, true},
		{"dir/secret-abc.tmp", false, true},

		// Extra relative path & anchored patterns
		{"docs/plan.draft", false, true},
		{"other/docs/plan.draft", false, false},
		{"root-only.txt", false, true},
		{"nested/root-only.txt", false, false},
		{"build/out", true, true},
		{"build/out/app.bin", false, true},
		{"build/out", false, false},
		{"x/build/out", true, false},

		// Normalization edge cases
		{"./rascunhos/a.txt", false, true},
		{"/backup.bak", false, true},
		{"", false, false},
		{".", true, false},

		// Regular non-ignored files
		{"document.odt", false, false},
		{"docs/report.pdf", false, false},
		{"photos/vacation.jpg", false, false},
		{"projects/app/main.go", false, false},
	}

	for _, tc := range tests {
		got := m.Match(tc.relPath, tc.isDir)
		if got != tc.want {
			t.Errorf("Match(%q, isDir=%v) = %v, want %v", tc.relPath, tc.isDir, got, tc.want)
		}
	}
}

func TestIgnoreMatcher_MissingFileAndErrors(t *testing.T) {
	// Missing ignore file should be silently skipped.
	m, err := NewIgnoreMatcher(nil, filepath.Join(t.TempDir(), "does-not-exist.drivewayignore"))
	if err != nil {
		t.Fatalf("NewIgnoreMatcher() unexpected error for missing file: %v", err)
	}
	if !m.Match("foo.tmp", false) {
		t.Error("expected default pattern *.tmp to still match")
	}

	// Nil matcher should safely return false.
	var nilMatcher *IgnoreMatcher
	if nilMatcher.Match("foo.tmp", false) {
		t.Error("nil IgnoreMatcher.Match() should return false")
	}

	// Invalid glob pattern should return error.
	if _, err := NewIgnoreMatcher([]string{"[unclosed"}, ""); err == nil {
		t.Error("expected error for malformed glob pattern, got nil")
	}
}

func TestAccountIDForEmailAndPaths(t *testing.T) {
	tests := []struct {
		email string
		want  string
	}{
		{"User@Example.COM", "user-example-com"},
		{"  alice.smith+work@gmail.com  ", "alice-smith-work-gmail-com"},
		{"foo_bar@domain.org", "foo_bar-domain-org"},
		{"../evil/path@test.com", "evil-path-test-com"},
		{"a\\b/c", "a-b-c"},
		{"", ""},
		{"   ///..  ", ""},
	}
	for _, tc := range tests {
		got := AccountIDForEmail(tc.email)
		if got != tc.want {
			t.Errorf("AccountIDForEmail(%q) = %q, want %q", tc.email, got, tc.want)
		}
		if strings.ContainsAny(got, "/\\") {
			t.Errorf("AccountIDForEmail(%q) = %q contains path separator", tc.email, got)
		}
	}

	paths := Paths{
		ConfigDir: "/tmp/cfg/driveway",
		DataDir:   "/tmp/data/driveway",
	}
	if got, want := paths.AccountConfigDir("user-example-com"), "/tmp/cfg/driveway/accounts/user-example-com"; got != want {
		t.Errorf("AccountConfigDir = %q, want %q", got, want)
	}
	if got, want := paths.AccountTokenFile("user-example-com"), "/tmp/cfg/driveway/accounts/user-example-com/token.json"; got != want {
		t.Errorf("AccountTokenFile = %q, want %q", got, want)
	}
	if got, want := paths.AccountDBFile("user-example-com"), "/tmp/data/driveway/accounts/user-example-com/state.db"; got != want {
		t.Errorf("AccountDBFile = %q, want %q", got, want)
	}
}

func TestSaveAndLoad_MultiAccountAndSyncRootFiles(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := DefaultConfig()
	cfg.SyncRootFiles = true
	cfg.Accounts = []model.AccountConfig{
		{
			Email:          "  Alice@Example.COM ",
			SyncAllMyDrive: true,
			SyncRootFiles:  true,
		},
		{
			ID:             "work",
			Email:          "bob@corp.com",
			SyncAllMyDrive: false,
			SyncRootFiles:  true,
			Paused:         true,
		},
	}

	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	got, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !got.SyncRootFiles {
		t.Fatalf("SyncRootFiles = false, want true")
	}
	if len(got.Accounts) != 2 {
		t.Fatalf("len(Accounts) = %d, want 2", len(got.Accounts))
	}
	if got.Accounts[0].ID != "alice-example-com" || got.Accounts[0].Email != "Alice@Example.COM" || !got.Accounts[0].SyncRootFiles || !got.Accounts[0].SyncAllMyDrive {
		t.Errorf("unexpected Accounts[0]: %+v", got.Accounts[0])
	}
	if got.Accounts[1].ID != "work" || !got.Accounts[1].Paused || !got.Accounts[1].SyncRootFiles {
		t.Errorf("unexpected Accounts[1]: %+v", got.Accounts[1])
	}

	// Duplicate account IDs must fail validation.
	dupCfg := DefaultConfig()
	dupCfg.Accounts = []model.AccountConfig{
		{ID: "dup", Email: "a@b.com"},
		{ID: "dup", Email: "c@d.com"},
	}
	if err := Validate(dupCfg); err == nil {
		t.Errorf("expected duplicate account id validation error")
	}

	// Path separator in account ID must fail validation.
	badIDCfg := DefaultConfig()
	badIDCfg.Accounts = []model.AccountConfig{
		{ID: "../escape", Email: "a@b.com"},
	}
	if err := Validate(badIDCfg); err == nil {
		t.Errorf("expected invalid account id validation error")
	}
}

func TestValidate_LocalRootOverlapWithXDGDirs(t *testing.T) {
	base := t.TempDir()
	cfgHome := filepath.Join(base, "cfg")
	dataHome := filepath.Join(base, "data")
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)

	paths, err := ResolvePaths()
	if err != nil {
		t.Fatalf("ResolvePaths: %v", err)
	}

	cases := []struct {
		name      string
		localRoot string
	}{
		{"parent of ConfigDir", base},
		{"equal to ConfigDir", paths.ConfigDir},
		{"child of ConfigDir", filepath.Join(paths.ConfigDir, "sync")},
		{"equal to DataDir", paths.DataDir},
		{"child of DataDir", filepath.Join(paths.DataDir, "sync")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.LocalRoot = tc.localRoot
			if err := Validate(cfg); err == nil {
				t.Errorf("expected Validate to reject overlapping LocalRoot %q", tc.localRoot)
			}
		})
	}
}

func TestEnsurePrivateDir(t *testing.T) {
	base := t.TempDir()

	// Creates non-existent directory with 0700.
	created := filepath.Join(base, "priv")
	if err := EnsurePrivateDir(created); err != nil {
		t.Fatalf("EnsurePrivateDir create: %v", err)
	}
	info, err := os.Lstat(created)
	if err != nil {
		t.Fatalf("Lstat created: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("created perm = %#o, want 0700", info.Mode().Perm())
	}

	// Succeeds on existing valid 0700 directory.
	if err := EnsurePrivateDir(created); err != nil {
		t.Fatalf("EnsurePrivateDir existing: %v", err)
	}

	// Rejects relative path.
	if err := EnsurePrivateDir("relative/dir"); err == nil {
		t.Fatal("expected error for relative path")
	}

	// Rejects symlink.
	link := filepath.Join(base, "link")
	if err := os.Symlink(created, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := EnsurePrivateDir(link); err == nil {
		t.Fatal("expected error for symlink dir")
	}

	// Rejects wrong permissions.
	badPerm := filepath.Join(base, "badperm")
	if err := os.Mkdir(badPerm, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	_ = os.Chmod(badPerm, 0o755)
	if err := EnsurePrivateDir(badPerm); err != nil {
		t.Fatalf("expected EnsurePrivateDir to fix 0755 dir, got err: %v", err)
	}
	if info, err := os.Stat(badPerm); err == nil && info.Mode().Perm() != 0o700 {
		t.Fatalf("expected permissions to be 0700, got %v", info.Mode().Perm())
	}

	// Rejects regular file.
	regFile := filepath.Join(base, "file")
	if err := os.WriteFile(regFile, []byte("x"), 0o700); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := EnsurePrivateDir(regFile); err == nil {
		t.Fatal("expected error for regular file")
	}
}

func TestIgnoreMatcher_Limits(t *testing.T) {
	t.Run("rejects too many rules", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), ".drivewayignore")
		var b strings.Builder
		for i := 0; i < maxIgnoreRules+5; i++ {
			b.WriteString(fmt.Sprintf("file-%d.tmp\n", i))
		}
		if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewIgnoreMatcher(nil, p); err == nil {
			t.Fatal("expected error when ignore file exceeds maxIgnoreRules")
		}
	})

	t.Run("rejects oversized file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), ".drivewayignore")
		// Write > 1 MiB of comments so it hits the byte limit before rule limit.
		line := "# " + strings.Repeat("x", 1000) + "\n"
		data := strings.Repeat(line, (maxIgnoreFileBytes/len(line))+10)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewIgnoreMatcher(nil, p); err == nil {
			t.Fatal("expected error when ignore file exceeds maxIgnoreFileBytes")
		}
	})
}
