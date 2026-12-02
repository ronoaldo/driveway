package fakedrive

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const emulatorSchemaSQL = `
CREATE TABLE IF NOT EXISTS accounts (
	email TEXT PRIMARY KEY,
	next_id INTEGER NOT NULL DEFAULT 0,
	next_session INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS files (
	account_email TEXT NOT NULL,
	id TEXT NOT NULL,
	sort_order INTEGER NOT NULL,
	name TEXT NOT NULL,
	mime_type TEXT NOT NULL,
	parents_json TEXT NOT NULL,
	md5_checksum TEXT NOT NULL,
	size INTEGER NOT NULL,
	modified_time TEXT NOT NULL,
	version INTEGER NOT NULL,
	trashed INTEGER NOT NULL,
	shared INTEGER NOT NULL,
	web_view_link TEXT NOT NULL,
	shortcut_target_id TEXT NOT NULL,
	shortcut_target_mime TEXT NOT NULL,
	exports_json TEXT NOT NULL,
	PRIMARY KEY (account_email, id)
);

CREATE TABLE IF NOT EXISTS changes (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	account_email TEXT NOT NULL,
	file_id TEXT NOT NULL,
	change_time TEXT NOT NULL,
	removed INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS tokens (
	token TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	account_email TEXT NOT NULL
);
`

type diskStorage struct {
	dataDir  string
	blobsDir string
	db       *sql.DB
}

func newDiskStorage(dataDir string) (*diskStorage, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("fakedrive: create data dir: %w", err)
	}
	blobsDir := filepath.Join(dataDir, "blobs")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		return nil, fmt.Errorf("fakedrive: create blobs dir: %w", err)
	}

	dbPath := filepath.Join(dataDir, "emulator.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("fakedrive: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("fakedrive: ping sqlite: %w", err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=OFF;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("fakedrive: configure pragmas: %w", err)
	}
	if _, err := db.Exec(emulatorSchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("fakedrive: apply schema: %w", err)
	}

	return &diskStorage{
		dataDir:  dataDir,
		blobsDir: blobsDir,
		db:       db,
	}, nil
}

func (st *diskStorage) close() error {
	if st == nil || st.db == nil {
		return nil
	}
	return st.db.Close()
}

type loadedState struct {
	accounts      map[string]*accountState
	accessTokens  map[string]string
	refreshTokens map[string]string
}

func (st *diskStorage) loadAll() (*loadedState, error) {
	out := &loadedState{
		accounts:      make(map[string]*accountState),
		accessTokens:  make(map[string]string),
		refreshTokens: make(map[string]string),
	}

	// 1. Load accounts.
	accRows, err := st.db.Query(`SELECT email, next_id, next_session FROM accounts`)
	if err != nil {
		return nil, fmt.Errorf("fakedrive: load accounts: %w", err)
	}
	for accRows.Next() {
		var email string
		var nextID, nextSession int64
		if err := accRows.Scan(&email, &nextID, &nextSession); err != nil {
			_ = accRows.Close()
			return nil, fmt.Errorf("fakedrive: scan account: %w", err)
		}
		email = normalizeEmail(email)
		if email == "" {
			continue
		}
		out.accounts[email] = &accountState{
			email:       email,
			files:       make(map[string]*StoredFile),
			sessions:    make(map[string]*uploadSession),
			patchCounts: make(map[string]int),
			nextID:      nextID,
			nextSession: nextSession,
		}
	}
	if err := accRows.Err(); err != nil {
		_ = accRows.Close()
		return nil, fmt.Errorf("fakedrive: iterate accounts: %w", err)
	}
	_ = accRows.Close()

	// 2. Load files in deterministic sort_order.
	fileRows, err := st.db.Query(`
		SELECT account_email, id, name, mime_type, parents_json, md5_checksum,
		       size, modified_time, version, trashed, shared, web_view_link,
		       shortcut_target_id, shortcut_target_mime, exports_json
		FROM files
		ORDER BY sort_order ASC, rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("fakedrive: load files: %w", err)
	}
	for fileRows.Next() {
		var (
			accEmail, id, name, mimeType, parentsJSON, md5Checksum string
			size, version                                          int64
			modTimeStr                                             string
			trashedInt, sharedInt                                  int
			webViewLink, shortcutID, shortcutMime, exportsJSON     string
		)
		if err := fileRows.Scan(
			&accEmail, &id, &name, &mimeType, &parentsJSON, &md5Checksum,
			&size, &modTimeStr, &version, &trashedInt, &sharedInt, &webViewLink,
			&shortcutID, &shortcutMime, &exportsJSON,
		); err != nil {
			_ = fileRows.Close()
			return nil, fmt.Errorf("fakedrive: scan file: %w", err)
		}
		accEmail = normalizeEmail(accEmail)
		acc, ok := out.accounts[accEmail]
		if !ok {
			acc = &accountState{
				email:       accEmail,
				files:       make(map[string]*StoredFile),
				sessions:    make(map[string]*uploadSession),
				patchCounts: make(map[string]int),
			}
			out.accounts[accEmail] = acc
		}

		var parents []string
		if parentsJSON != "" && parentsJSON != "null" {
			if err := json.Unmarshal([]byte(parentsJSON), &parents); err != nil {
				_ = fileRows.Close()
				return nil, fmt.Errorf("fakedrive: decode parents_json for %s/%s: %w", accEmail, id, err)
			}
		}

		var modTime time.Time
		if modTimeStr != "" {
			parsed, err := parseDriveTime(modTimeStr)
			if err != nil {
				_ = fileRows.Close()
				return nil, fmt.Errorf("fakedrive: parse modified_time for %s/%s: %w", accEmail, id, err)
			}
			modTime = parsed
		}

		content, err := st.readContentBlob(accEmail, id)
		if err != nil {
			_ = fileRows.Close()
			return nil, fmt.Errorf("fakedrive: read content blob for %s/%s: %w", accEmail, id, err)
		}

		exports, err := st.readExportsBlobs(accEmail, id, exportsJSON)
		if err != nil {
			_ = fileRows.Close()
			return nil, fmt.Errorf("fakedrive: read exports blobs for %s/%s: %w", accEmail, id, err)
		}

		f := &StoredFile{
			ID:                 id,
			Name:               name,
			MimeType:           mimeType,
			Parents:            parents,
			Content:            content,
			Exports:            exports,
			MD5Checksum:        md5Checksum,
			Size:               size,
			ModifiedTime:       modTime,
			Version:            version,
			Trashed:            trashedInt != 0,
			Shared:             sharedInt != 0,
			WebViewLink:        webViewLink,
			ShortcutTargetID:   shortcutID,
			ShortcutTargetMime: shortcutMime,
		}
		acc.files[id] = f
		acc.fileOrder = append(acc.fileOrder, id)
	}
	if err := fileRows.Err(); err != nil {
		_ = fileRows.Close()
		return nil, fmt.Errorf("fakedrive: iterate files: %w", err)
	}
	_ = fileRows.Close()

	// 3. Load changes in seq order.
	chgRows, err := st.db.Query(`SELECT account_email, file_id, change_time, removed FROM changes ORDER BY seq ASC`)
	if err != nil {
		return nil, fmt.Errorf("fakedrive: load changes: %w", err)
	}
	for chgRows.Next() {
		var accEmail, fileID, chgTimeStr string
		var removedInt int
		if err := chgRows.Scan(&accEmail, &fileID, &chgTimeStr, &removedInt); err != nil {
			_ = chgRows.Close()
			return nil, fmt.Errorf("fakedrive: scan change: %w", err)
		}
		accEmail = normalizeEmail(accEmail)
		acc, ok := out.accounts[accEmail]
		if !ok {
			continue
		}
		var chgTime time.Time
		if chgTimeStr != "" {
			parsed, err := parseDriveTime(chgTimeStr)
			if err != nil {
				_ = chgRows.Close()
				return nil, fmt.Errorf("fakedrive: parse change_time: %w", err)
			}
			chgTime = parsed
		}
		acc.changes = append(acc.changes, changeRecord{
			fileID:  fileID,
			time:    chgTime,
			removed: removedInt != 0,
		})
	}
	if err := chgRows.Err(); err != nil {
		_ = chgRows.Close()
		return nil, fmt.Errorf("fakedrive: iterate changes: %w", err)
	}
	_ = chgRows.Close()

	// 4. Load tokens.
	tokRows, err := st.db.Query(`SELECT token, kind, account_email FROM tokens`)
	if err != nil {
		return nil, fmt.Errorf("fakedrive: load tokens: %w", err)
	}
	for tokRows.Next() {
		var tok, kind, accEmail string
		if err := tokRows.Scan(&tok, &kind, &accEmail); err != nil {
			_ = tokRows.Close()
			return nil, fmt.Errorf("fakedrive: scan token: %w", err)
		}
		accEmail = normalizeEmail(accEmail)
		switch kind {
		case "access":
			out.accessTokens[tok] = accEmail
		case "refresh":
			out.refreshTokens[tok] = accEmail
		}
	}
	if err := tokRows.Err(); err != nil {
		_ = tokRows.Close()
		return nil, fmt.Errorf("fakedrive: iterate tokens: %w", err)
	}
	_ = tokRows.Close()

	return out, nil
}

func (st *diskStorage) saveAccount(acc *accountState) error {
	if st == nil || acc == nil {
		return nil
	}
	_, err := st.db.Exec(
		`INSERT INTO accounts (email, next_id, next_session) VALUES (?, ?, ?)
		 ON CONFLICT(email) DO UPDATE SET next_id = excluded.next_id, next_session = excluded.next_session`,
		acc.email, acc.nextID, acc.nextSession,
	)
	return err
}

func (st *diskStorage) saveToken(token, kind, accountEmail string) error {
	if st == nil || token == "" {
		return nil
	}
	_, err := st.db.Exec(
		`INSERT INTO tokens (token, kind, account_email) VALUES (?, ?, ?)
		 ON CONFLICT(token) DO UPDATE SET kind = excluded.kind, account_email = excluded.account_email`,
		token, kind, normalizeEmail(accountEmail),
	)
	return err
}

func (st *diskStorage) saveFileAndChange(acc *accountState, f *StoredFile, sortOrder int64, chg *changeRecord) error {
	if st == nil || acc == nil || f == nil {
		return nil
	}

	// Write content & export blobs atomically before committing metadata.
	contentPath := st.contentBlobPath(acc.email, f.ID)
	if len(f.Content) > 0 {
		if err := writeFileAtomic(contentPath, f.Content); err != nil {
			return fmt.Errorf("fakedrive: write content blob: %w", err)
		}
	} else {
		if err := removeIfExists(contentPath); err != nil {
			return fmt.Errorf("fakedrive: remove empty content blob: %w", err)
		}
	}

	exportPrefixes := make(map[string]string, len(f.Exports))
	for mimeType, payload := range f.Exports {
		prefix := exportShaPrefix(mimeType)
		expPath := st.exportBlobPath(acc.email, f.ID, prefix)
		if err := writeFileAtomic(expPath, payload); err != nil {
			return fmt.Errorf("fakedrive: write export blob: %w", err)
		}
		exportPrefixes[mimeType] = prefix
	}

	parentsBytes, err := json.Marshal(f.Parents)
	if err != nil {
		return err
	}
	exportsBytes, err := json.Marshal(exportPrefixes)
	if err != nil {
		return err
	}

	modTimeStr := ""
	if !f.ModifiedTime.IsZero() {
		modTimeStr = f.ModifiedTime.UTC().Format(time.RFC3339Nano)
	}

	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(
		`INSERT INTO accounts (email, next_id, next_session) VALUES (?, ?, ?)
		 ON CONFLICT(email) DO UPDATE SET next_id = excluded.next_id, next_session = excluded.next_session`,
		acc.email, acc.nextID, acc.nextSession,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(
		`INSERT INTO files (
			account_email, id, sort_order, name, mime_type, parents_json, md5_checksum,
			size, modified_time, version, trashed, shared, web_view_link,
			shortcut_target_id, shortcut_target_mime, exports_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_email, id) DO UPDATE SET
			name = excluded.name,
			mime_type = excluded.mime_type,
			parents_json = excluded.parents_json,
			md5_checksum = excluded.md5_checksum,
			size = excluded.size,
			modified_time = excluded.modified_time,
			version = excluded.version,
			trashed = excluded.trashed,
			shared = excluded.shared,
			web_view_link = excluded.web_view_link,
			shortcut_target_id = excluded.shortcut_target_id,
			shortcut_target_mime = excluded.shortcut_target_mime,
			exports_json = excluded.exports_json`,
		acc.email, f.ID, sortOrder, f.Name, f.MimeType, string(parentsBytes), f.MD5Checksum,
		f.Size, modTimeStr, f.Version, boolToInt(f.Trashed), boolToInt(f.Shared), f.WebViewLink,
		f.ShortcutTargetID, f.ShortcutTargetMime, string(exportsBytes),
	); err != nil {
		return err
	}

	if chg != nil {
		if err := insertChangeTx(tx, acc.email, chg); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (st *diskStorage) deleteFileAndChange(accountEmail, fileID string, chg *changeRecord) error {
	if st == nil {
		return nil
	}
	accountEmail = normalizeEmail(accountEmail)

	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM files WHERE account_email = ? AND id = ?`, accountEmail, fileID); err != nil {
		return err
	}
	if chg != nil {
		if err := insertChangeTx(tx, accountEmail, chg); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	// Best-effort cleanup of content and export blobs for the deleted file.
	_ = removeIfExists(st.contentBlobPath(accountEmail, fileID))
	dir := filepath.Join(st.blobsDir, accountSlug(accountEmail))
	prefix := safeFileID(fileID) + ".export."
	if entries, err := os.ReadDir(dir); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() && strings.HasPrefix(ent.Name(), prefix) {
				_ = os.Remove(filepath.Join(dir, ent.Name()))
			}
		}
	}
	return nil
}

func (st *diskStorage) resetAccount(acc *accountState, root *StoredFile) error {
	if st == nil || acc == nil {
		return nil
	}
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM files WHERE account_email = ?`, acc.email); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM changes WHERE account_email = ?`, acc.email); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO accounts (email, next_id, next_session) VALUES (?, ?, ?)
		 ON CONFLICT(email) DO UPDATE SET next_id = excluded.next_id, next_session = excluded.next_session`,
		acc.email, acc.nextID, acc.nextSession,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	_ = os.RemoveAll(filepath.Join(st.blobsDir, accountSlug(acc.email)))
	if root != nil {
		return st.saveFileAndChange(acc, root, 0, nil)
	}
	return nil
}

func (st *diskStorage) resetAll(defaultAcc *accountState, root *StoredFile) error {
	if st == nil {
		return nil
	}
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, stmt := range []string{
		`DELETE FROM tokens`,
		`DELETE FROM changes`,
		`DELETE FROM files`,
		`DELETE FROM accounts`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	if err := os.RemoveAll(st.blobsDir); err != nil {
		return err
	}
	if err := os.MkdirAll(st.blobsDir, 0o755); err != nil {
		return err
	}
	if defaultAcc != nil && root != nil {
		return st.saveFileAndChange(defaultAcc, root, 0, nil)
	}
	return nil
}

func (st *diskStorage) renameAccount(oldEmail, newEmail string) error {
	if st == nil {
		return nil
	}
	oldEmail = normalizeEmail(oldEmail)
	newEmail = normalizeEmail(newEmail)
	if oldEmail == newEmail || oldEmail == "" || newEmail == "" {
		return nil
	}

	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, query := range []string{
		`UPDATE accounts SET email = ? WHERE email = ?`,
		`UPDATE files SET account_email = ? WHERE account_email = ?`,
		`UPDATE changes SET account_email = ? WHERE account_email = ?`,
		`UPDATE tokens SET account_email = ? WHERE account_email = ?`,
	} {
		if _, err := tx.Exec(query, newEmail, oldEmail); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	oldDir := filepath.Join(st.blobsDir, accountSlug(oldEmail))
	newDir := filepath.Join(st.blobsDir, accountSlug(newEmail))
	if _, err := os.Stat(oldDir); err == nil {
		_ = os.RemoveAll(newDir)
		if err := os.Rename(oldDir, newDir); err != nil {
			return err
		}
	}
	return nil
}

func insertChangeTx(tx *sql.Tx, accountEmail string, chg *changeRecord) error {
	chgTimeStr := ""
	if !chg.time.IsZero() {
		chgTimeStr = chg.time.UTC().Format(time.RFC3339Nano)
	}
	_, err := tx.Exec(
		`INSERT INTO changes (account_email, file_id, change_time, removed) VALUES (?, ?, ?, ?)`,
		accountEmail, chg.fileID, chgTimeStr, boolToInt(chg.removed),
	)
	return err
}

func (st *diskStorage) readContentBlob(accountEmail, fileID string) ([]byte, error) {
	p := st.contentBlobPath(accountEmail, fileID)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return data, nil
}

func (st *diskStorage) readExportsBlobs(accountEmail, fileID, exportsJSON string) (map[string][]byte, error) {
	if exportsJSON == "" || exportsJSON == "{}" || exportsJSON == "null" {
		return nil, nil
	}
	var prefixes map[string]string
	if err := json.Unmarshal([]byte(exportsJSON), &prefixes); err != nil {
		return nil, err
	}
	if len(prefixes) == 0 {
		return nil, nil
	}
	exports := make(map[string][]byte, len(prefixes))
	for mimeType, prefix := range prefixes {
		p := st.exportBlobPath(accountEmail, fileID, prefix)
		data, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		exports[mimeType] = data
	}
	return exports, nil
}

func (st *diskStorage) contentBlobPath(accountEmail, fileID string) string {
	return filepath.Join(st.blobsDir, accountSlug(accountEmail), safeFileID(fileID)+".bin")
}

func (st *diskStorage) exportBlobPath(accountEmail, fileID, shaPrefix string) string {
	return filepath.Join(st.blobsDir, accountSlug(accountEmail), fmt.Sprintf("%s.export.%s.bin", safeFileID(fileID), shaPrefix))
}

func accountSlug(email string) string {
	norm := normalizeEmail(email)
	sum := sha256.Sum256([]byte(norm))
	hashSuffix := hex.EncodeToString(sum[:])[:8]

	var b strings.Builder
	for _, r := range norm {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 32 {
			break
		}
	}
	prefix := strings.Trim(b.String(), "_")
	if prefix == "" {
		prefix = "account"
	}
	return prefix + "_" + hashSuffix
}

func safeFileID(id string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", "..", "_")
	safe := r.Replace(id)
	if safe == "" {
		return "empty"
	}
	return safe
}

func exportShaPrefix(mimeType string) string {
	sum := sha256.Sum256([]byte(mimeType))
	return hex.EncodeToString(sum[:])[:16]
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func removeIfExists(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
