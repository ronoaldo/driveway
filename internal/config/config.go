// Package config resolves XDG paths, loads and validates configuration, and evaluates .drivewayignore rules.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/model"
)

const appName = "driveway"

// Paths holds all XDG-compliant directory and file paths used by driveway.
type Paths struct {
	ConfigDir       string
	DataDir         string
	RuntimeDir      string
	ConfigFile      string
	TokenFile       string
	CredentialsFile string
	DBFile          string
	AuditLogFile    string
	SocketFile      string
}

// AccountIDForEmail normalizes an email address (lowercase/trim) and returns a
// directory-safe slug with no path separators. Returns "" if no valid slug can
// be formed.
func AccountIDForEmail(email string) string {
	s := strings.ToLower(strings.TrimSpace(email))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
			lastDash = false
		default:
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" || out == "." || out == ".." {
		return ""
	}
	return out
}

func safeAccountSegment(accountID string) string {
	s := strings.TrimSpace(accountID)
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "\\", "-")
	if s == "" || s == "." || s == ".." {
		return "default"
	}
	return s
}

// AccountConfigDir returns the per-account configuration directory under <ConfigDir>/accounts/<accountID>.
func (p Paths) AccountConfigDir(accountID string) string {
	return filepath.Join(p.ConfigDir, "accounts", safeAccountSegment(accountID))
}

// AccountTokenFile returns the per-account OAuth token file path under <ConfigDir>/accounts/<accountID>/token.json.
func (p Paths) AccountTokenFile(accountID string) string {
	return filepath.Join(p.AccountConfigDir(accountID), "token.json")
}

// AccountDBFile returns the per-account SQLite state database path under <DataDir>/accounts/<accountID>/state.db.
func (p Paths) AccountDBFile(accountID string) string {
	return filepath.Join(p.DataDir, "accounts", safeAccountSegment(accountID), "state.db")
}

// ResolvePaths resolves XDG Base Directory paths for configuration, persistent data,
// and runtime files.
func ResolvePaths() (Paths, error) {
	var homeDir string
	getHome := func() (string, error) {
		if homeDir != "" {
			return homeDir, nil
		}
		h, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve user home directory: %w", err)
		}
		homeDir = h
		return homeDir, nil
	}

	configBase := os.Getenv("XDG_CONFIG_HOME")
	if configBase == "" || !filepath.IsAbs(configBase) {
		h, err := getHome()
		if err != nil {
			return Paths{}, err
		}
		configBase = filepath.Join(h, ".config")
	}

	dataBase := os.Getenv("XDG_DATA_HOME")
	if dataBase == "" || !filepath.IsAbs(dataBase) {
		h, err := getHome()
		if err != nil {
			return Paths{}, err
		}
		dataBase = filepath.Join(h, ".local", "share")
	}

	var runtimeDir string
	var socketFile string
	runtimeBase := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeBase != "" && filepath.IsAbs(runtimeBase) {
		runtimeDir = runtimeBase
		socketFile = filepath.Join(runtimeBase, "driveway.sock")
	} else {
		runtimeDir = filepath.Join("/tmp", fmt.Sprintf("driveway-%d", os.Getuid()))
		socketFile = filepath.Join(runtimeDir, "driveway.sock")
	}

	configDir := filepath.Join(configBase, appName)
	dataDir := filepath.Join(dataBase, appName)

	return Paths{
		ConfigDir:       configDir,
		DataDir:         dataDir,
		RuntimeDir:      runtimeDir,
		ConfigFile:      filepath.Join(configDir, "config.json"),
		TokenFile:       filepath.Join(configDir, "token.json"),
		CredentialsFile: filepath.Join(configDir, "credentials.json"),
		DBFile:          filepath.Join(dataDir, "state.db"),
		AuditLogFile:    filepath.Join(dataDir, "audit.log"),
		SocketFile:      socketFile,
	}, nil
}

// DefaultConfig returns the default user configuration.
func DefaultConfig() model.Config {
	localRoot := "~/Driveway"
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		localRoot = filepath.Join(h, "Driveway")
	}

	return model.Config{
		LocalRoot:           localRoot,
		PollIntervalSec:     30,
		FullScanIntervalMin: 360,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      false,
		DesktopNotify:       true,
	}
}

// Load reads and validates a JSON configuration file from path.
// If the file does not exist, DefaultConfig() is returned with a nil error.
// Missing or zero-valued non-boolean fields are populated from DefaultConfig().
func Load(path string) (model.Config, error) {
	def := DefaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return def, nil
		}
		return model.Config{}, fmt.Errorf("read config %q: %w", path, err)
	}

	// Start from defaults so omitted booleans (like DesktopNotify=true) keep their
	// default values while explicit JSON false values override them.
	cfg := def
	if err := json.Unmarshal(data, &cfg); err != nil {
		return model.Config{}, fmt.Errorf("decode config %q: %w", path, err)
	}

	if strings.TrimSpace(cfg.LocalRoot) == "" {
		cfg.LocalRoot = def.LocalRoot
	} else {
		cfg.LocalRoot = expandHome(cfg.LocalRoot)
	}
	if cfg.CredentialsPath != "" {
		cfg.CredentialsPath = expandHome(cfg.CredentialsPath)
	}
	if cfg.PollIntervalSec == 0 {
		cfg.PollIntervalSec = def.PollIntervalSec
	}
	if cfg.FullScanIntervalMin == 0 {
		cfg.FullScanIntervalMin = def.FullScanIntervalMin
	}
	if cfg.WorkspaceMode == "" {
		cfg.WorkspaceMode = def.WorkspaceMode
	}
	if cfg.ExportFormat == "" {
		cfg.ExportFormat = def.ExportFormat
	}
	cfg.Accounts = normalizeAccounts(cfg.Accounts)

	if err := Validate(cfg); err != nil {
		return model.Config{}, err
	}
	return cfg, nil
}

// Save validates cfg and writes it atomically to path with mode 0600,
// creating parent directories with mode 0700 if needed.
func Save(path string, cfg model.Config) error {
	cfg.Accounts = normalizeAccounts(cfg.Accounts)
	if err := Validate(cfg); err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory %q: %w", dir, err)
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	data = append(data, '\n')

	if _, _, err := fsutil.WriteFileAtomic(path, bytes.NewReader(data), 0o600); err != nil {
		return fmt.Errorf("write config %q: %w", path, err)
	}
	return nil
}

// EnsurePrivateDir creates dir (with mode 0700) if missing and verifies via Lstat
// that dir is a real directory (not a symlink) owned by the current user with mode 0700.
func EnsurePrivateDir(dir string) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("config: private directory must be absolute: %q", dir)
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return fmt.Errorf("config: create private directory %q: %w", dir, mkErr)
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return fmt.Errorf("config: stat private directory %q: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("config: private directory %q must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("config: private directory %q is not a directory", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		if int(st.Uid) != os.Getuid() {
			return fmt.Errorf("config: private directory %q owned by uid %d, expected %d", dir, st.Uid, os.Getuid())
		}
	}
	if info.Mode().Perm() != 0o700 || info.Mode()&os.ModeSticky != 0 {
		if chmodErr := os.Chmod(dir, 0o700); chmodErr != nil {
			return fmt.Errorf("config: restrict private directory %q mode to 0700: %w", dir, chmodErr)
		}
	}
	return nil
}

const (
	minPollIntervalSec     = 5
	maxPollIntervalSec     = 86400
	minFullScanIntervalMin = 1
	maxFullScanIntervalMin = 10080
)

// Validate checks that cfg contains valid values for all required settings.
func Validate(cfg model.Config) error {
	rawRoot := strings.TrimSpace(cfg.LocalRoot)
	if rawRoot == "" {
		return errors.New("config: local_root must not be empty")
	}
	if strings.ContainsRune(rawRoot, '\x00') {
		return errors.New("config: local_root must not contain NUL bytes")
	}
	cleanRoot := filepath.Clean(expandHome(rawRoot))
	if !filepath.IsAbs(cleanRoot) {
		return fmt.Errorf("config: local_root must be an absolute path (got %q)", cfg.LocalRoot)
	}
	if cleanRoot == "/" {
		return errors.New("config: local_root must not be \"/\"")
	}
	if paths, err := ResolvePaths(); err == nil {
		if pathsOverlap(cleanRoot, filepath.Clean(paths.ConfigDir)) {
			return fmt.Errorf("config: local_root %q must not overlap config directory %q", cleanRoot, paths.ConfigDir)
		}
		if pathsOverlap(cleanRoot, filepath.Clean(paths.DataDir)) {
			return fmt.Errorf("config: local_root %q must not overlap data directory %q", cleanRoot, paths.DataDir)
		}
	}
	if cfg.PollIntervalSec < minPollIntervalSec || cfg.PollIntervalSec > maxPollIntervalSec {
		return fmt.Errorf("config: poll_interval_sec must be between %d and %d (got %d)", minPollIntervalSec, maxPollIntervalSec, cfg.PollIntervalSec)
	}
	if cfg.FullScanIntervalMin < minFullScanIntervalMin || cfg.FullScanIntervalMin > maxFullScanIntervalMin {
		return fmt.Errorf("config: full_scan_interval_min must be between %d and %d (got %d)", minFullScanIntervalMin, maxFullScanIntervalMin, cfg.FullScanIntervalMin)
	}
	switch cfg.WorkspaceMode {
	case model.WorkspaceBidirectional,
		model.WorkspaceDownloadOnly,
		model.WorkspaceShortcut,
		model.WorkspaceIgnore:
	default:
		return fmt.Errorf("config: invalid workspace_mode %q", cfg.WorkspaceMode)
	}
	switch cfg.ExportFormat {
	case model.FormatODF,
		model.FormatOOXML,
		model.FormatPDF:
	default:
		return fmt.Errorf("config: invalid export_format %q", cfg.ExportFormat)
	}
	seenAccounts := make(map[string]struct{}, len(cfg.Accounts))
	for i, acct := range cfg.Accounts {
		id := strings.TrimSpace(acct.ID)
		if id == "" {
			id = AccountIDForEmail(acct.Email)
		}
		if id == "" {
			return fmt.Errorf("config: account[%d] id and email must not both be empty", i)
		}
		if strings.ContainsAny(id, "/\\") || id == "." || id == ".." {
			return fmt.Errorf("config: invalid account[%d] id %q", i, id)
		}
		if _, dup := seenAccounts[id]; dup {
			return fmt.Errorf("config: duplicate account id %q", id)
		}
		seenAccounts[id] = struct{}{}
	}
	return nil
}

func normalizeAccounts(accounts []model.AccountConfig) []model.AccountConfig {
	if len(accounts) == 0 {
		return accounts
	}
	out := make([]model.AccountConfig, len(accounts))
	for i, acct := range accounts {
		acct.Email = strings.TrimSpace(acct.Email)
		acct.ID = strings.TrimSpace(acct.ID)
		if acct.ID == "" && acct.Email != "" {
			acct.ID = AccountIDForEmail(acct.Email)
		}
		out[i] = acct
	}
	return out
}

func expandHome(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p
	}
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return p
	}
	if p == "~" {
		return h
	}
	return filepath.Join(h, p[2:])
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return isSubpathOrEqual(a, b) || isSubpathOrEqual(b, a)
}

func isSubpathOrEqual(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
