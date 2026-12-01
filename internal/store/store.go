package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

//go:embed schema.sql
var schemaSQL string

const (
	maxActivityEntries = 500
	syncNodeColumns    = `drive_id, parent_drive_id, local_rel_path, name, mime_type,
		is_folder, is_workspace, exported_format, remote_md5, local_md5,
		local_size, local_mtime_unix, remote_mtime, remote_version,
		shortcut_target, last_synced_at`
)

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
	if !inMemory {
		dir := filepath.Dir(dbPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("store: create database directory: %w", err)
			}
		}
	}

	db, err := sql.Open("sqlite", dbPath)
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

	if !inMemory {
		if _, err := db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("store: set WAL journal mode: %w", err)
		}
	}

	if _, err := db.Exec(`PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: configure pragmas: %w", err)
	}

	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: apply schema: %w", err)
	}

	return &Store{db: db}, nil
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
		`SELECT drive_id, name, parent_id, is_shared, shortcut_id, local_subdir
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
			f        model.SelectedFolder
			isShared int
		)
		if err := rows.Scan(&f.DriveID, &f.Name, &f.ParentID, &isShared, &f.ShortcutID, &f.LocalSubdir); err != nil {
			return nil, fmt.Errorf("store: scan selected folder: %w", err)
		}
		f.IsShared = intToBool(isShared)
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
			`INSERT INTO selected_folders (drive_id, name, parent_id, is_shared, shortcut_id, local_subdir)
			 VALUES (?, ?, ?, ?, ?, ?)`,
		)
		if err != nil {
			return fmt.Errorf("store: prepare insert selected folder: %w", err)
		}
		defer stmt.Close()

		for _, f := range folders {
			if _, err := stmt.ExecContext(ctx,
				f.DriveID, f.Name, f.ParentID, boolToInt(f.IsShared), f.ShortcutID, f.LocalSubdir,
			); err != nil {
				return fmt.Errorf("store: insert selected folder %q: %w", f.DriveID, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit replace selected folders: %w", err)
	}
	return nil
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

// AddActivity records a new activity entry and prunes older rows beyond the latest 500 entries.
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
		`INSERT INTO activity_log (timestamp, action, path, detail) VALUES (?, ?, ?, ?)`,
		formatTime(entry.Timestamp), entry.Action, entry.Path, entry.Detail,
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
		 WHERE id NOT IN (
			SELECT id FROM activity_log ORDER BY id DESC LIMIT ?
		 )`,
		maxActivityEntries,
	); err != nil {
		return model.ActivityEntry{}, fmt.Errorf("store: prune activity log: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return model.ActivityEntry{}, fmt.Errorf("store: commit add activity: %w", err)
	}
	return entry, nil
}

// ListRecentActivity returns up to limit activity entries ordered newest first.
// If limit <= 0, up to 500 recent entries are returned.
func (s *Store) ListRecentActivity(ctx context.Context, limit int) ([]model.ActivityEntry, error) {
	if limit <= 0 {
		limit = maxActivityEntries
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, timestamp, action, path, detail
		 FROM activity_log
		 ORDER BY id DESC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list recent activity: %w", err)
	}
	defer rows.Close()

	var entries []model.ActivityEntry
	for rows.Next() {
		var (
			e     model.ActivityEntry
			tsStr string
		)
		if err := rows.Scan(&e.ID, &tsStr, &e.Action, &e.Path, &e.Detail); err != nil {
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
		n                model.SyncNode
		isFolder         int
		isWorkspace      int
		remoteMtimeStr   string
		lastSyncedAtStr  string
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

func escapeLikePattern(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(s)
}
