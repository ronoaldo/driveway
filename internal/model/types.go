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

// AccountStatus reports the point-in-time status of a single connected Google account.
type AccountStatus struct {
	ID                     string     `json:"id"`
	Email                  string     `json:"email"`
	State                  SyncState  `json:"state"`
	CurrentFile            string     `json:"current_file,omitempty"`
	ProgressDone           int        `json:"progress_done"`
	ProgressTotal          int        `json:"progress_total"`
	PendingCount           int        `json:"pending_count"`
	LastSyncAt             *time.Time `json:"last_sync_at,omitempty"`
	LastError              string     `json:"last_error,omitempty"`
	DiskSpaceWarning       bool       `json:"disk_space_warning,omitempty"`
	EstimatedDownloadBytes int64      `json:"estimated_download_bytes,omitempty"`
	AvailableDiskBytes     int64      `json:"available_disk_bytes,omitempty"`
	SyncAllMyDrive         bool       `json:"sync_all_my_drive"`
	SyncRootFiles          bool       `json:"sync_root_files"`
}

// StatusSnapshot is the point-in-time daemon status broadcast to CLI, Tray, and Web UI.
type StatusSnapshot struct {
	State                  SyncState       `json:"state"`
	AccountEmail           string          `json:"account_email"`
	LocalRoot              string          `json:"local_root"`
	WebUIURL               string          `json:"webui_url"`
	HasCredentials         bool            `json:"has_credentials"`
	CurrentFile            string          `json:"current_file"`
	ProgressDone           int             `json:"progress_done"`
	ProgressTotal          int             `json:"progress_total"`
	PendingCount           int             `json:"pending_count"`
	LastSyncAt             *time.Time      `json:"last_sync_at,omitempty"`
	LastError              string          `json:"last_error,omitempty"`
	DiskSpaceWarning       bool            `json:"disk_space_warning,omitempty"`
	EstimatedDownloadBytes int64           `json:"estimated_download_bytes,omitempty"`
	AvailableDiskBytes     int64           `json:"available_disk_bytes,omitempty"`
	AutostartOn            bool            `json:"autostart_on"`
	UpdateAvailable        bool            `json:"update_available,omitempty"`
	Accounts               []AccountStatus `json:"accounts,omitempty"`
	RecentActivity         []ActivityEntry `json:"recent_activity"`
}
