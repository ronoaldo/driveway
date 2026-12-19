// Package store manages persistent synchronization state, selective folder
// configuration, and activity logs in a local SQLite database.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

//go:embed schema.sql
var schemaSQL string

const (
	maxActivityEntries        = 5000
	defaultActivityQueryLimit = 100
	maxActivityQueryLimit     = 500
	syncNodeColumns           = `drive_id, parent_drive_id, local_rel_path, name, mime_type,
		is_folder, is_workspace, exported_format, remote_md5, local_md5,
		local_size, local_mtime_unix, remote_mtime, remote_version,
		shortcut_target, last_synced_at`
)

// ActivityFilter specifies optional filtering and pagination parameters for QueryActivity.
type ActivityFilter struct {
	Action string
	Query  string
	Since  *time.Time
	Until  *time.Time
	Limit  int
	Offset int
}

// Store manages persistent sync state in a local SQLite database.
type Store struct {
	db *sql.DB
}

type rowScanner interface {
	Scan(dest ...any) error
}

// Open opens (or creates) the SQLite database at dbPath, configures pragmas,
// and applies the embedded schema. Use ":memory:" for an in-memory database.
func Open(dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("store: database path must not be empty")
	}

	inMemory := isMemoryDB(dbPath)
	fsPath := resolveSQLiteFSPath(dbPath, inMemory)
	if !inMemory {
		dirTarget := dbPath
		if fsPath != "" {
			dirTarget = fsPath
		}
		dir := filepath.Dir(dirTarget)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("store: create database directory: %w", err)
			}
			if info, err := os.Stat(dir); err == nil && info.Mode().Perm() != 0o700 {
				_ = os.Chmod(dir, 0o700)
			}
		}
		if fsPath != "" {
			f, err := os.OpenFile(fsPath, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return nil, fmt.Errorf("store: open database file: %w", err)
			}
			if err := f.Chmod(0o600); err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("store: chmod database file: %w", err)
			}
			if err := f.Close(); err != nil {
				return nil, fmt.Errorf("store: close database file: %w", err)
			}
		}
	}

	dsn := buildSQLiteDSN(dbPath, inMemory)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}

	// Pure-Go SQLite works best with a single writer connection managed by database/sql.
	// Keeping the idle connection alive also preserves ":memory:" databases.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping sqlite: %w", err)
	}

	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: apply schema: %w", err)
	}

	if err := runMigrations(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

func buildSQLiteDSN(dbPath string, inMemory bool) string {
	params := []string{
		"_pragma=busy_timeout(10000)",
		"_pragma=foreign_keys(1)",
		"_txlock=immediate",
	}
	if !inMemory {
		params = append(params, "_pragma=journal_mode(WAL)")
	}
	query := strings.Join(params, "&")

	if strings.HasPrefix(strings.ToLower(dbPath), "file:") {
		if strings.Contains(dbPath, "?") {
			return dbPath + "&" + query
		}
		return dbPath + "?" + query
	}
	if inMemory {
		return "file::memory:?" + query
	}
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(dbPath),
		RawQuery: query,
	}
	return u.String()
}

func runMigrations(db *sql.DB) error {
	if err := ensureColumn(db, "selected_folders", "recursive",
		`ALTER TABLE selected_folders ADD COLUMN recursive INTEGER NOT NULL DEFAULT 0`,
	); err != nil {
		return err
	}
	if err := ensureColumn(db, "activity_log", "account_email",
		`ALTER TABLE activity_log ADD COLUMN account_email TEXT NOT NULL DEFAULT ''`,
	); err != nil {
		return err
	}
	return nil
}

func ensureColumn(db *sql.DB, table, column, alterDDL string) error {
	if !isValidSQLIdentifier(table) || !isValidSQLIdentifier(column) {
		return fmt.Errorf("store: invalid SQL identifier %q.%q", table, column)
	}
	rows, err := db.Query(fmt.Sprintf(`PRAGMA table_info("%s")`, table))
	if err != nil {
		return fmt.Errorf("store: inspect table %s: %w", table, err)
	}

	var found bool
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: scan table_info(%s): %w", table, err)
		}
		if name == column {
			found = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("store: iterate table_info(%s): %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("store: close table_info(%s): %w", table, err)
	}
	if !found {
		if _, err := db.Exec(alterDDL); err != nil {
			return fmt.Errorf("store: migrate %s.%s: %w", table, column, err)
		}
	}
	return nil
}

func isValidSQLIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func resolveSQLiteFSPath(dbPath string, inMemory bool) string {
	if inMemory {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(dbPath), "file:") {
		u, err := url.Parse(dbPath)
		if err != nil || u.Path == "" {
			return ""
		}
		return filepath.FromSlash(u.Path)
	}
	return dbPath
}

// Close closes the underlying SQLite database connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// GetKV retrieves a value from state_kv. It returns ("", false, nil) if the key does not exist.
func (s *Store) GetKV(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM state_kv WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: get kv %q: %w", key, err)
	}
	return val, true, nil
}

// SetKV inserts or updates a key-value pair in state_kv.
func (s *Store) SetKV(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO state_kv (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	if err != nil {
		return fmt.Errorf("store: set kv %q: %w", key, err)
	}
	return nil
}

// DeleteKV deletes a key from state_kv. Deleting a missing key is a no-op.
func (s *Store) DeleteKV(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM state_kv WHERE key = ?`, key)
	if err != nil {
		return fmt.Errorf("store: delete kv %q: %w", key, err)
	}
	return nil
}

// ListSelectedFolders returns all configured remote folders for selective sync.
func (s *Store) ListSelectedFolders(ctx context.Context) ([]model.SelectedFolder, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT drive_id, name, parent_id, is_shared, shortcut_id, local_subdir, recursive
		 FROM selected_folders
		 ORDER BY local_subdir, name, drive_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list selected folders: %w", err)
	}
	defer rows.Close()

	var folders []model.SelectedFolder
	for rows.Next() {
		var (
			f         model.SelectedFolder
			isShared  int
			recursive int
		)
		if err := rows.Scan(&f.DriveID, &f.Name, &f.ParentID, &isShared, &f.ShortcutID, &f.LocalSubdir, &recursive); err != nil {
			return nil, fmt.Errorf("store: scan selected folder: %w", err)
		}
		f.IsShared = intToBool(isShared)
		f.Recursive = intToBool(recursive)
		folders = append(folders, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate selected folders: %w", err)
	}
	return folders, nil
}

// ReplaceSelectedFolders atomically replaces the entire selected_folders table.
func (s *Store) ReplaceSelectedFolders(ctx context.Context, folders []model.SelectedFolder) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin replace selected folders: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM selected_folders`); err != nil {
		return fmt.Errorf("store: clear selected folders: %w", err)
	}

	if len(folders) > 0 {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO selected_folders (drive_id, name, parent_id, is_shared, shortcut_id, local_subdir, recursive)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		)
		if err != nil {
			return fmt.Errorf("store: prepare insert selected folder: %w", err)
		}
		for _, f := range folders {
			if _, err := stmt.ExecContext(ctx,
				f.DriveID, f.Name, f.ParentID, boolToInt(f.IsShared), f.ShortcutID, f.LocalSubdir, boolToInt(f.Recursive),
			); err != nil {
				stmt.Close()
				return fmt.Errorf("store: insert selected folder %q: %w", f.DriveID, err)
			}
		}
		stmt.Close()
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit replace selected folders: %w", err)
	}
	return nil
}

// UpsertSelectedFolder inserts or updates a single selected_folders entry by drive_id.
func (s *Store) UpsertSelectedFolder(ctx context.Context, f model.SelectedFolder) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO selected_folders (drive_id, name, parent_id, is_shared, shortcut_id, local_subdir, recursive)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(drive_id) DO UPDATE SET
			name         = excluded.name,
			parent_id    = excluded.parent_id,
			is_shared    = excluded.is_shared,
			shortcut_id  = excluded.shortcut_id,
			local_subdir = excluded.local_subdir,
			recursive    = excluded.recursive`,
		f.DriveID, f.Name, f.ParentID, boolToInt(f.IsShared), f.ShortcutID, f.LocalSubdir, boolToInt(f.Recursive),
	)
	if err != nil {
		return fmt.Errorf("store: upsert selected folder %q: %w", f.DriveID, err)
	}
	return nil
}

// UpsertFolderConflict inserts or updates a pending manual folder conflict keyed by local_rel_path.
func (s *Store) UpsertFolderConflict(ctx context.Context, c model.FolderConflict) error {
	if c.DetectedAt.IsZero() {
		c.DetectedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO folder_conflicts (
			id, local_rel_path, local_subdir, folder_name, parent_drive_id,
			remote_drive_id, remote_shortcut_id, is_shared, detected_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(local_rel_path) DO UPDATE SET
			local_subdir       = excluded.local_subdir,
			folder_name        = excluded.folder_name,
			parent_drive_id    = excluded.parent_drive_id,
			remote_drive_id    = excluded.remote_drive_id,
			remote_shortcut_id = excluded.remote_shortcut_id,
			is_shared          = excluded.is_shared`,
		c.ID, c.LocalRelPath, c.LocalSubdir, c.FolderName, c.ParentDriveID,
		c.RemoteDriveID, c.RemoteShortcutID, boolToInt(c.IsShared), formatTime(c.DetectedAt),
	)
	if err != nil {
		return fmt.Errorf("store: upsert folder conflict %q: %w", c.LocalRelPath, err)
	}
	return nil
}

// ListFolderConflicts returns all pending manual folder conflicts ordered by detection time.
func (s *Store) ListFolderConflicts(ctx context.Context) ([]model.FolderConflict, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, local_rel_path, local_subdir, folder_name, parent_drive_id,
		        remote_drive_id, remote_shortcut_id, is_shared, detected_at
		 FROM folder_conflicts
		 ORDER BY detected_at ASC, local_rel_path ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list folder conflicts: %w", err)
	}
	defer rows.Close()

	var out []model.FolderConflict
	for rows.Next() {
		var (
			c          model.FolderConflict
			isShared   int
			detectedAt string
		)
		if err := rows.Scan(
			&c.ID, &c.LocalRelPath, &c.LocalSubdir, &c.FolderName, &c.ParentDriveID,
			&c.RemoteDriveID, &c.RemoteShortcutID, &isShared, &detectedAt,
		); err != nil {
			return nil, fmt.Errorf("store: scan folder conflict: %w", err)
		}
		c.IsShared = intToBool(isShared)
		if ts, err := parseTime(detectedAt); err == nil {
			c.DetectedAt = ts
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate folder conflicts: %w", err)
	}
	return out, nil
}

// GetFolderConflict retrieves a single pending folder conflict by ID, returning (nil, nil) if not found.
func (s *Store) GetFolderConflict(ctx context.Context, id string) (*model.FolderConflict, error) {
	var (
		c          model.FolderConflict
		isShared   int
		detectedAt string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, local_rel_path, local_subdir, folder_name, parent_drive_id,
		        remote_drive_id, remote_shortcut_id, is_shared, detected_at
		 FROM folder_conflicts
		 WHERE id = ?`,
		id,
	).Scan(
		&c.ID, &c.LocalRelPath, &c.LocalSubdir, &c.FolderName, &c.ParentDriveID,
		&c.RemoteDriveID, &c.RemoteShortcutID, &isShared, &detectedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get folder conflict %q: %w", id, err)
	}
	c.IsShared = intToBool(isShared)
	if ts, err := parseTime(detectedAt); err == nil {
		c.DetectedAt = ts
	}
	return &c, nil
}

// DeleteFolderConflict deletes a folder conflict by its ID.
func (s *Store) DeleteFolderConflict(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM folder_conflicts WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete folder conflict %q: %w", id, err)
	}
	return nil
}

// DeleteFolderConflictByPath deletes a folder conflict by its local relative path.
func (s *Store) DeleteFolderConflictByPath(ctx context.Context, localRelPath string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM folder_conflicts WHERE local_rel_path = ?`, localRelPath)
	if err != nil {
		return fmt.Errorf("store: delete folder conflict by path %q: %w", localRelPath, err)
	}
	return nil
}

// AddIgnoredLocalFolder marks a deselected kept-local folder path so shallow-scope scanning
// does not immediately re-create or flag a conflict for it.
func (s *Store) AddIgnoredLocalFolder(ctx context.Context, localRelPath string) error {
	if strings.TrimSpace(localRelPath) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO ignored_local_folders (local_rel_path, created_at) VALUES (?, ?)
		 ON CONFLICT(local_rel_path) DO NOTHING`,
		localRelPath, formatTime(time.Now().UTC()),
	)
	if err != nil {
		return fmt.Errorf("store: add ignored local folder %q: %w", localRelPath, err)
	}
	return nil
}

// DeleteIgnoredLocalFolder removes an ignored local folder entry by exact path.
func (s *Store) DeleteIgnoredLocalFolder(ctx context.Context, localRelPath string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM ignored_local_folders WHERE local_rel_path = ?`, localRelPath)
	if err != nil {
		return fmt.Errorf("store: delete ignored local folder %q: %w", localRelPath, err)
	}
	return nil
}

// DeleteIgnoredLocalFoldersByPrefix removes ignored local folder entries matching prefix or under prefix/.
func (s *Store) DeleteIgnoredLocalFoldersByPrefix(ctx context.Context, prefix string) error {
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM ignored_local_folders
		 WHERE local_rel_path = ? OR local_rel_path LIKE ? ESCAPE '\'`,
		prefix, escapeLikePattern(prefix)+"/%",
	)
	if err != nil {
		return fmt.Errorf("store: delete ignored local folders by prefix %q: %w", prefix, err)
	}
	return nil
}

// ListIgnoredLocalFolders returns the set of ignored kept-local folder paths.
func (s *Store) ListIgnoredLocalFolders(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT local_rel_path FROM ignored_local_folders`)
	if err != nil {
		return nil, fmt.Errorf("store: list ignored local folders: %w", err)
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("store: scan ignored local folder: %w", err)
		}
		out[p] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate ignored local folders: %w", err)
	}
	return out, nil
}

// UpsertNode inserts a new SyncNode or updates an existing one matched by drive_id.
// If a different drive_id already occupies local_rel_path, the UNIQUE constraint returns an error.
func (s *Store) UpsertNode(ctx context.Context, node model.SyncNode) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sync_nodes (`+syncNodeColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(drive_id) DO UPDATE SET
			parent_drive_id  = excluded.parent_drive_id,
			local_rel_path   = excluded.local_rel_path,
			name             = excluded.name,
			mime_type        = excluded.mime_type,
			is_folder        = excluded.is_folder,
			is_workspace     = excluded.is_workspace,
			exported_format  = excluded.exported_format,
			remote_md5       = excluded.remote_md5,
			local_md5        = excluded.local_md5,
			local_size       = excluded.local_size,
			local_mtime_unix = excluded.local_mtime_unix,
			remote_mtime     = excluded.remote_mtime,
			remote_version   = excluded.remote_version,
			shortcut_target  = excluded.shortcut_target,
			last_synced_at   = excluded.last_synced_at`,
		node.DriveID,
		node.ParentDriveID,
		node.LocalRelPath,
		node.Name,
		node.MimeType,
		boolToInt(node.IsFolder),
		boolToInt(node.IsWorkspace),
		node.ExportedFormat,
		node.RemoteMD5,
		node.LocalMD5,
		node.LocalSize,
		node.LocalMtimeUnix,
		formatTime(node.RemoteMtime),
		node.RemoteVersion,
		node.ShortcutTarget,
		formatTime(node.LastSyncedAt),
	)
	if err != nil {
		return fmt.Errorf("store: upsert node %q (%q): %w", node.DriveID, node.LocalRelPath, err)
	}
	return nil
}

// GetNodeByDriveID retrieves a SyncNode by its Drive ID, returning (nil, nil) if not found.
func (s *Store) GetNodeByDriveID(ctx context.Context, driveID string) (*model.SyncNode, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+syncNodeColumns+` FROM sync_nodes WHERE drive_id = ?`,
		driveID,
	)
	node, err := scanSyncNode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get node by drive_id %q: %w", driveID, err)
	}
	return &node, nil
}

// GetNodeByPath retrieves a SyncNode by its local relative path, returning (nil, nil) if not found.
func (s *Store) GetNodeByPath(ctx context.Context, relPath string) (*model.SyncNode, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+syncNodeColumns+` FROM sync_nodes WHERE local_rel_path = ?`,
		relPath,
	)
	node, err := scanSyncNode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get node by path %q: %w", relPath, err)
	}
	return &node, nil
}

// ListAllNodes returns all SyncNodes ordered by local_rel_path.
func (s *Store) ListAllNodes(ctx context.Context) ([]model.SyncNode, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+syncNodeColumns+` FROM sync_nodes ORDER BY local_rel_path, drive_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list all nodes: %w", err)
	}
	defer rows.Close()

	return scanSyncNodes(rows)
}

// ListChildren returns all direct child SyncNodes of parentDriveID ordered by local_rel_path.
func (s *Store) ListChildren(ctx context.Context, parentDriveID string) ([]model.SyncNode, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+syncNodeColumns+` FROM sync_nodes WHERE parent_drive_id = ? ORDER BY local_rel_path, drive_id`,
		parentDriveID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list children of %q: %w", parentDriveID, err)
	}
	defer rows.Close()

	return scanSyncNodes(rows)
}

// DeleteNodeByDriveID removes a single SyncNode by its Drive ID.
func (s *Store) DeleteNodeByDriveID(ctx context.Context, driveID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sync_nodes WHERE drive_id = ?`, driveID)
	if err != nil {
		return fmt.Errorf("store: delete node %q: %w", driveID, err)
	}
	return nil
}

// DeleteNodesByPathPrefix removes the node at relPrefix and all descendants under relPrefix/.
func (s *Store) DeleteNodesByPathPrefix(ctx context.Context, relPrefix string) error {
	prefix := strings.TrimSuffix(relPrefix, "/")
	if prefix == "" {
		return nil
	}
	likePattern := escapeLikePattern(prefix) + "/%"
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM sync_nodes WHERE local_rel_path = ? OR local_rel_path LIKE ? ESCAPE '\'`,
		prefix, likePattern,
	)
	if err != nil {
		return fmt.Errorf("store: delete nodes by prefix %q: %w", relPrefix, err)
	}
	return nil
}

// DeleteDirectFileNodes removes only non-folder direct children of parentDriveID.
func (s *Store) DeleteDirectFileNodes(ctx context.Context, parentDriveID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM sync_nodes WHERE is_folder = 0 AND parent_drive_id = ?`,
		parentDriveID,
	)
	if err != nil {
		return fmt.Errorf("store: delete direct file nodes for %q: %w", parentDriveID, err)
	}
	return nil
}

// MigrateNodePathPrefix atomically updates local_rel_path in sync_nodes from oldPrefix(/...)
// to newPrefix(/...) within a transaction.
func (s *Store) MigrateNodePathPrefix(ctx context.Context, oldPrefix, newPrefix string) error {
	oldClean := strings.TrimSuffix(oldPrefix, "/")
	newClean := strings.TrimSuffix(newPrefix, "/")
	if oldClean == "" || newClean == "" || oldClean == newClean {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin migrate node path prefix: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	likePattern := escapeLikePattern(oldClean) + "/%"
	if _, err := tx.ExecContext(ctx,
		`UPDATE sync_nodes
		 SET local_rel_path = ? || substr(local_rel_path, length(?) + 1)
		 WHERE local_rel_path = ? OR local_rel_path LIKE ? ESCAPE '\'`,
		newClean, oldClean, oldClean, likePattern,
	); err != nil {
		return fmt.Errorf("store: migrate node prefix %q -> %q: %w", oldPrefix, newPrefix, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit migrate node path prefix: %w", err)
	}
	return nil
}

// AddActivity records a new activity entry and prunes older rows beyond maxActivityEntries.
func (s *Store) AddActivity(ctx context.Context, entry model.ActivityEntry) (model.ActivityEntry, error) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	} else {
		entry.Timestamp = entry.Timestamp.UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.ActivityEntry{}, fmt.Errorf("store: begin add activity: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO activity_log (timestamp, account_email, action, path, detail) VALUES (?, ?, ?, ?, ?)`,
		formatTime(entry.Timestamp), entry.AccountEmail, entry.Action, entry.Path, entry.Detail,
	)
	if err != nil {
		return model.ActivityEntry{}, fmt.Errorf("store: insert activity: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return model.ActivityEntry{}, fmt.Errorf("store: activity last insert id: %w", err)
	}
	entry.ID = id

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM activity_log
		 WHERE id < COALESCE(
			(SELECT id FROM activity_log ORDER BY id DESC LIMIT 1 OFFSET ?),
			0
		 )`,
		maxActivityEntries-1,
	); err != nil {
		return model.ActivityEntry{}, fmt.Errorf("store: prune activity log: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return model.ActivityEntry{}, fmt.Errorf("store: commit add activity: %w", err)
	}
	return entry, nil
}

// ListRecentActivity returns up to limit activity entries ordered newest first.
// If limit <= 0, up to maxActivityEntries recent entries are returned.
func (s *Store) ListRecentActivity(ctx context.Context, limit int) ([]model.ActivityEntry, error) {
	if limit <= 0 {
		limit = maxActivityEntries
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, timestamp, account_email, action, path, detail
		 FROM activity_log
		 ORDER BY id DESC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list recent activity: %w", err)
	}
	defer rows.Close()

	return scanActivityEntries(rows)
}

// QueryActivity returns matching activity entries ordered newest first along with
// the total number of matching rows across all pages.
func (s *Store) QueryActivity(ctx context.Context, filter ActivityFilter) ([]model.ActivityEntry, int, error) {
	var (
		whereClauses []string
		args         []any
	)
	if filter.Action != "" {
		whereClauses = append(whereClauses, "action = ?")
		args = append(args, filter.Action)
	}
	if filter.Query != "" {
		pattern := "%" + escapeLikePattern(strings.ToLower(filter.Query)) + "%"
		whereClauses = append(whereClauses, `(LOWER(path) LIKE ? ESCAPE '\' OR LOWER(detail) LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern)
	}
	if filter.Since != nil {
		whereClauses = append(whereClauses, "timestamp >= ?")
		args = append(args, filter.Since.UTC().Format(time.RFC3339Nano))
	}
	if filter.Until != nil {
		whereClauses = append(whereClauses, "timestamp < ?")
		args = append(args, filter.Until.UTC().Format(time.RFC3339Nano))
	}

	whereSQL := ""
	if len(whereClauses) > 0 {
		whereSQL = " WHERE " + strings.Join(whereClauses, " AND ")
	}

	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM activity_log`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count activity: %w", err)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultActivityQueryLimit
	} else if limit > maxActivityQueryLimit {
		limit = maxActivityQueryLimit
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	queryArgs := make([]any, 0, len(args)+2)
	queryArgs = append(queryArgs, args...)
	queryArgs = append(queryArgs, limit, offset)

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, timestamp, account_email, action, path, detail
		 FROM activity_log`+whereSQL+`
		 ORDER BY id DESC
		 LIMIT ? OFFSET ?`,
		queryArgs...,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("store: query activity: %w", err)
	}
	defer rows.Close()

	entries, err := scanActivityEntries(rows)
	if err != nil {
		return nil, 0, err
	}
	return entries, total, nil
}

func scanActivityEntries(rows *sql.Rows) ([]model.ActivityEntry, error) {
	entries := make([]model.ActivityEntry, 0)
	for rows.Next() {
		var (
			e     model.ActivityEntry
			tsStr string
		)
		if err := rows.Scan(&e.ID, &tsStr, &e.AccountEmail, &e.Action, &e.Path, &e.Detail); err != nil {
			return nil, fmt.Errorf("store: scan activity entry: %w", err)
		}
		ts, err := parseTime(tsStr)
		if err != nil {
			return nil, fmt.Errorf("store: parse activity timestamp %q: %w", tsStr, err)
		}
		e.Timestamp = ts
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate activity log: %w", err)
	}
	return entries, nil
}

func scanSyncNode(s rowScanner) (model.SyncNode, error) {
	var (
		n               model.SyncNode
		isFolder        int
		isWorkspace     int
		remoteMtimeStr  string
		lastSyncedAtStr string
	)
	err := s.Scan(
		&n.DriveID,
		&n.ParentDriveID,
		&n.LocalRelPath,
		&n.Name,
		&n.MimeType,
		&isFolder,
		&isWorkspace,
		&n.ExportedFormat,
		&n.RemoteMD5,
		&n.LocalMD5,
		&n.LocalSize,
		&n.LocalMtimeUnix,
		&remoteMtimeStr,
		&n.RemoteVersion,
		&n.ShortcutTarget,
		&lastSyncedAtStr,
	)
	if err != nil {
		return model.SyncNode{}, err
	}

	n.IsFolder = intToBool(isFolder)
	n.IsWorkspace = intToBool(isWorkspace)

	remoteMtime, err := parseTime(remoteMtimeStr)
	if err != nil {
		return model.SyncNode{}, fmt.Errorf("parse remote_mtime %q: %w", remoteMtimeStr, err)
	}
	n.RemoteMtime = remoteMtime

	lastSyncedAt, err := parseTime(lastSyncedAtStr)
	if err != nil {
		return model.SyncNode{}, fmt.Errorf("parse last_synced_at %q: %w", lastSyncedAtStr, err)
	}
	n.LastSyncedAt = lastSyncedAt

	return n, nil
}

func scanSyncNodes(rows *sql.Rows) ([]model.SyncNode, error) {
	var nodes []model.SyncNode
	for rows.Next() {
		n, err := scanSyncNode(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan sync node: %w", err)
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate sync nodes: %w", err)
	}
	return nodes, nil
}

func isMemoryDB(dbPath string) bool {
	return dbPath == ":memory:" || strings.HasPrefix(dbPath, "file::memory:")
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func intToBool(v int) bool {
	return v != 0
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

var likePatternReplacer = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLikePattern(s string) string {
	return likePatternReplacer.Replace(s)
}
