CREATE TABLE IF NOT EXISTS state_kv (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS selected_folders (
    drive_id     TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    parent_id    TEXT NOT NULL DEFAULT '',
    is_shared    INTEGER NOT NULL DEFAULT 0,
    shortcut_id  TEXT NOT NULL DEFAULT '',
    local_subdir TEXT NOT NULL DEFAULT '',
    recursive    INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS sync_nodes (
    drive_id         TEXT PRIMARY KEY,
    parent_drive_id  TEXT NOT NULL DEFAULT '',
    local_rel_path   TEXT NOT NULL UNIQUE,
    name             TEXT NOT NULL,
    mime_type        TEXT NOT NULL DEFAULT '',
    is_folder        INTEGER NOT NULL DEFAULT 0,
    is_workspace     INTEGER NOT NULL DEFAULT 0,
    exported_format  TEXT NOT NULL DEFAULT '',
    remote_md5       TEXT NOT NULL DEFAULT '',
    local_md5        TEXT NOT NULL DEFAULT '',
    local_size       INTEGER NOT NULL DEFAULT 0,
    local_mtime_unix INTEGER NOT NULL DEFAULT 0,
    remote_mtime     TEXT NOT NULL DEFAULT '',
    remote_version   INTEGER NOT NULL DEFAULT 0,
    shortcut_target  TEXT NOT NULL DEFAULT '',
    last_synced_at   TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_sync_nodes_parent_drive_id ON sync_nodes (parent_drive_id);
CREATE INDEX IF NOT EXISTS idx_sync_nodes_local_rel_path ON sync_nodes (local_rel_path);

CREATE TABLE IF NOT EXISTS activity_log (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp     TEXT NOT NULL,
    account_email TEXT NOT NULL DEFAULT '',
    action        TEXT NOT NULL,
    path          TEXT NOT NULL DEFAULT '',
    detail        TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_activity_log_id_desc ON activity_log (id DESC);

CREATE TABLE IF NOT EXISTS folder_conflicts (
    id                 TEXT PRIMARY KEY,
    local_rel_path     TEXT NOT NULL UNIQUE,
    local_subdir       TEXT NOT NULL,
    folder_name        TEXT NOT NULL,
    parent_drive_id    TEXT NOT NULL,
    remote_drive_id    TEXT NOT NULL,
    remote_shortcut_id TEXT NOT NULL DEFAULT '',
    is_shared          INTEGER NOT NULL DEFAULT 0,
    detected_at        TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS ignored_local_folders (
    local_rel_path TEXT PRIMARY KEY,
    created_at     TEXT NOT NULL
);
