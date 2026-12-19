// Package model defines the shared configuration, sync baseline, status, and
// activity types used across driveway packages.
package model

import "time"

// WorkspaceMode defines how native Google Workspace files (Docs, Sheets, Slides, Drawings) are synchronized.
type WorkspaceMode string

const (
	// WorkspaceBidirectional exports Google Workspace files to ODF/OOXML and re-uploads local edits back to Drive.
	WorkspaceBidirectional WorkspaceMode = "bidirectional"
	// WorkspaceDownloadOnly exports Google Workspace files as local backups without overwriting Drive on local edits.
	WorkspaceDownloadOnly WorkspaceMode = "download_only"
	// WorkspaceShortcut writes a FreeDesktop .desktop Link file pointing to the document's webViewLink.
	WorkspaceShortcut WorkspaceMode = "shortcut"
	// WorkspaceIgnore skips native Google Workspace files.
	WorkspaceIgnore WorkspaceMode = "ignore"
)

// ExportFormat defines the target file format family when exporting Google Workspace files.
type ExportFormat string

const (
	// FormatODF exports to OpenDocument formats (.odt, .ods, .odp, .svg).
	FormatODF ExportFormat = "odf"
	// FormatOOXML exports to Microsoft Office Open XML formats (.docx, .xlsx, .pptx, .png).
	FormatOOXML ExportFormat = "ooxml"
	// FormatPDF exports to PDF (.pdf). Always treated as download-only for Workspace files.
	FormatPDF ExportFormat = "pdf"
)

// SyncState represents the high-level runtime state of the synchronization engine.
type SyncState string

const (
	StateIdle    SyncState = "idle"
	StateSyncing SyncState = "syncing"
	StatePaused  SyncState = "paused"
	StateOffline SyncState = "offline"
	StateError   SyncState = "error"
	StateUnauth  SyncState = "unauthenticated"
)

// AccountConfig stores per-account persistent configuration for multi-account synchronization.
type AccountConfig struct {
	ID             string `json:"id"`
	Email          string `json:"email"`
	SyncAllMyDrive bool   `json:"sync_all_my_drive"`
	SyncRootFiles  bool   `json:"sync_root_files"`
	Paused         bool   `json:"paused,omitempty"`
}

// Config stores user-configurable settings for driveway.
type Config struct {
	LocalRoot           string          `json:"local_root"`
	CredentialsPath     string          `json:"credentials_path"`
	PollIntervalSec     int             `json:"poll_interval_sec"`
	FullScanIntervalMin int             `json:"full_scan_interval_min"`
	WorkspaceMode       WorkspaceMode   `json:"workspace_mode"`
	ExportFormat        ExportFormat    `json:"export_format"`
	SyncAllMyDrive      bool            `json:"sync_all_my_drive"`
	SyncRootFiles       bool            `json:"sync_root_files"`
	IgnorePatterns      []string        `json:"ignore_patterns"`
	DesktopNotify       bool            `json:"desktop_notify"`
	Accounts            []AccountConfig `json:"accounts,omitempty"`
}

// SelectedFolder represents a remote Drive folder selected for synchronization.
type SelectedFolder struct {
	DriveID     string `json:"drive_id"`
	Name        string `json:"name"`
	ParentID    string `json:"parent_id"`
	IsShared    bool   `json:"is_shared"`
	ShortcutID  string `json:"shortcut_id"`
	LocalSubdir string `json:"local_subdir"`
	Recursive   bool   `json:"recursive"`
}

// SyncNode represents the baseline state of a synchronized file or folder.
type SyncNode struct {
	DriveID        string    `json:"drive_id"`
	ParentDriveID  string    `json:"parent_drive_id"`
	LocalRelPath   string    `json:"local_rel_path"`
	Name           string    `json:"name"`
	MimeType       string    `json:"mime_type"`
	IsFolder       bool      `json:"is_folder"`
	IsWorkspace    bool      `json:"is_workspace"`
	ExportedFormat string    `json:"exported_format"`
	RemoteMD5      string    `json:"remote_md5"`
	LocalMD5       string    `json:"local_md5"`
	LocalSize      int64     `json:"local_size"`
	LocalMtimeUnix int64     `json:"local_mtime_unix"`
	RemoteMtime    time.Time `json:"remote_mtime"`
	RemoteVersion  int64     `json:"remote_version"`
	ShortcutTarget string    `json:"shortcut_target"`
	LastSyncedAt   time.Time `json:"last_synced_at"`
}

// ActivityEntry represents a single sync action recorded for user visibility.
type ActivityEntry struct {
	ID           int64     `json:"id"`
	Timestamp    time.Time `json:"timestamp"`
	AccountEmail string    `json:"account_email,omitempty"`
	Action       string    `json:"action"` // upload, download, export, trash_local, trash_remote, conflict, warning, error
	Path         string    `json:"path"`
	Detail       string    `json:"detail"`
}

// RemoteFolderInfo describes a remote Drive folder returned for selective sync browsing.
type RemoteFolderInfo struct {
	DriveID    string `json:"drive_id"`
	Name       string `json:"name"`
	ParentID   string `json:"parent_id"`
	IsShared   bool   `json:"is_shared"`
	ShortcutID string `json:"shortcut_id"`
	HasKids    bool   `json:"has_kids"`
}

// StorageQuota reports Google Drive cloud storage quota and usage in bytes.
type StorageQuota struct {
	Limit             int64 `json:"limit"`
	Usage             int64 `json:"usage"`
	UsageInDrive      int64 `json:"usage_in_drive"`
	UsageInDriveTrash int64 `json:"usage_in_drive_trash"`
}

// LocalStorageInfo reports local filesystem capacity and synced folder usage in bytes.
type LocalStorageInfo struct {
	TotalBytes      int64 `json:"total_bytes"`
	FreeBytes       int64 `json:"free_bytes"`
	UsedBytes       int64 `json:"used_bytes"`
	SyncFolderBytes int64 `json:"sync_folder_bytes"`
}

// FolderConflictAction specifies how a user resolves a local-vs-remote folder conflict.
type FolderConflictAction string

const (
	// FolderConflictRenameLocal renames the local directory so it syncs as a new folder on Drive.
	FolderConflictRenameLocal FolderConflictAction = "rename_local"
	// FolderConflictSyncExisting enables syncing of the already-existing remote folder on Drive.
	FolderConflictSyncExisting FolderConflictAction = "sync_existing"
)

// FolderConflict represents a local subfolder created inside a shallow-synced parent
// whose name collides with an already-existing unselected remote folder on Drive.
type FolderConflict struct {
	ID               string    `json:"id"`
	AccountID        string    `json:"account_id,omitempty"`
	AccountEmail     string    `json:"account_email,omitempty"`
	LocalRelPath     string    `json:"local_rel_path"`
	LocalSubdir      string    `json:"local_subdir"`
	FolderName       string    `json:"folder_name"`
	ParentDriveID    string    `json:"parent_drive_id"`
	RemoteDriveID    string    `json:"remote_drive_id"`
	RemoteShortcutID string    `json:"remote_shortcut_id,omitempty"`
	IsShared         bool      `json:"is_shared"`
	DetectedAt       time.Time `json:"detected_at"`
}

// AccountStatus reports the point-in-time status of a single connected Google account.
type AccountStatus struct {
	ID                     string           `json:"id"`
	Email                  string           `json:"email"`
	State                  SyncState        `json:"state"`
	CurrentFile            string           `json:"current_file,omitempty"`
	ProgressDone           int              `json:"progress_done"`
	ProgressTotal          int              `json:"progress_total"`
	PendingCount           int              `json:"pending_count"`
	LastSyncAt             *time.Time       `json:"last_sync_at,omitempty"`
	LastError              string           `json:"last_error,omitempty"`
	DiskSpaceWarning       bool             `json:"disk_space_warning,omitempty"`
	EstimatedDownloadBytes int64            `json:"estimated_download_bytes,omitempty"`
	AvailableDiskBytes     int64            `json:"available_disk_bytes,omitempty"`
	StorageQuota           *StorageQuota    `json:"storage_quota,omitempty"`
	SyncAllMyDrive         bool             `json:"sync_all_my_drive"`
	SyncRootFiles          bool             `json:"sync_root_files"`
	FolderConflicts        []FolderConflict `json:"folder_conflicts,omitempty"`
}

// StatusSnapshot is the point-in-time daemon status broadcast to CLI, Tray, and Web UI.
type StatusSnapshot struct {
	State                  SyncState         `json:"state"`
	AccountEmail           string            `json:"account_email"`
	LocalRoot              string            `json:"local_root"`
	WebUIURL               string            `json:"webui_url"`
	HasCredentials         bool              `json:"has_credentials"`
	CurrentFile            string            `json:"current_file"`
	ProgressDone           int               `json:"progress_done"`
	ProgressTotal          int               `json:"progress_total"`
	PendingCount           int               `json:"pending_count"`
	LastSyncAt             *time.Time        `json:"last_sync_at,omitempty"`
	LastError              string            `json:"last_error,omitempty"`
	DiskSpaceWarning       bool              `json:"disk_space_warning,omitempty"`
	EstimatedDownloadBytes int64             `json:"estimated_download_bytes,omitempty"`
	AvailableDiskBytes     int64             `json:"available_disk_bytes,omitempty"`
	LocalStorage           *LocalStorageInfo `json:"local_storage,omitempty"`
	AutostartOn            bool              `json:"autostart_on"`
	UpdateAvailable        bool              `json:"update_available,omitempty"`
	Version                string            `json:"version,omitempty"`
	Commit                 string            `json:"commit,omitempty"`
	BuildDate              string            `json:"build_date,omitempty"`
	Accounts               []AccountStatus   `json:"accounts,omitempty"`
	FolderConflicts        []FolderConflict  `json:"folder_conflicts,omitempty"`
	RecentActivity         []ActivityEntry   `json:"recent_activity"`
}

// ImportRequest configures importing an already-downloaded local directory into an account's sync root.
type ImportRequest struct {
	SourceDir      string `json:"source_dir"`
	TargetPath     string `json:"target_path,omitempty"`
	FolderID       string `json:"folder_id,omitempty"`
	Shared         bool   `json:"shared,omitempty"`
	Apply          bool   `json:"apply,omitempty"`
	SelectFolder   bool   `json:"select_folder,omitempty"`
	CleanEmptyDirs bool   `json:"clean_empty_dirs,omitempty"`
}

// ImportReport summarizes the dry-run plan or applied outcome of a local folder import.
type ImportReport struct {
	AccountEmail           string   `json:"account_email"`
	SourceDir              string   `json:"source_dir"`
	TargetFolderID         string   `json:"target_folder_id"`
	TargetFolderName       string   `json:"target_folder_name"`
	TargetLocalRel         string   `json:"target_local_rel"`
	Applied                bool     `json:"applied"`
	Cancelled              bool     `json:"cancelled,omitempty"`
	FolderSelected         bool     `json:"folder_selected,omitempty"`
	SyncTriggered          bool     `json:"sync_triggered,omitempty"`
	BytesSaved             int64    `json:"bytes_saved"`
	MovedCount             int      `json:"moved_count"`
	TrashedDuplicateCount  int      `json:"trashed_duplicate_count"`
	TrashedWorkspaceCount  int      `json:"trashed_workspace_count"`
	WorkspaceIgnoredCount  int      `json:"workspace_ignored_count"`
	ConflictExistingCount  int      `json:"conflict_existing_count"`
	ChecksumMismatchCount  int      `json:"checksum_mismatch_count"`
	LocalOnlyCount         int      `json:"local_only_count"`
	SymlinkSkippedCount    int      `json:"symlink_skipped_count"`
	CleanedEmptyDirCount   int      `json:"cleaned_empty_dir_count"`
	SampleMoved            []string `json:"sample_moved,omitempty"`
	SampleTrashedDuplicate []string `json:"sample_trashed_duplicate,omitempty"`
	SampleWorkspaceIgnored []string `json:"sample_workspace_ignored,omitempty"`
	SampleConflictExisting []string `json:"sample_conflict_existing,omitempty"`
	SampleChecksumMismatch []string `json:"sample_checksum_mismatch,omitempty"`
	SampleLocalOnly        []string `json:"sample_local_only,omitempty"`
	SampleSymlinkSkipped   []string `json:"sample_symlink_skipped,omitempty"`
	Warnings               []string `json:"warnings,omitempty"`
}
