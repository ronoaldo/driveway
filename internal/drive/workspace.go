// Package drive implements a standard-library Google Drive API v3 client
// and Google Workspace export and FreeDesktop shortcut helpers.
package drive

import (
	"bufio"
	"bytes"
	"fmt"
	"net/url"
	"strings"

	"github.com/ronoaldo/driveway/internal/model"
)

const (
	// FolderMimeType is the Google Drive MIME type for folders.
	FolderMimeType = "application/vnd.google-apps.folder"
	// ShortcutMimeType is the Google Drive MIME type for Drive shortcuts.
	ShortcutMimeType = "application/vnd.google-apps.shortcut"

	// DocMime is the Google Drive MIME type for Google Docs.
	DocMime = "application/vnd.google-apps.document"
	// SheetMime is the Google Drive MIME type for Google Sheets.
	SheetMime = "application/vnd.google-apps.spreadsheet"
	// SlideMime is the Google Drive MIME type for Google Slides.
	SlideMime = "application/vnd.google-apps.presentation"
	// DrawingMime is the Google Drive MIME type for Google Drawings.
	DrawingMime = "application/vnd.google-apps.drawing"

	googleAppsMimePrefix = "application/vnd.google-apps."
)

// ExportSpec describes how a native Google Workspace document is exported to a local file format.
type ExportSpec struct {
	ExportMime            string
	Extension             string
	SupportsBidirectional bool
}

// IsWorkspaceMime reports whether mime identifies a native Google Workspace document
// (application/vnd.google-apps.* excluding folders and Drive shortcuts).
func IsWorkspaceMime(mime string) bool {
	if !strings.HasPrefix(mime, googleAppsMimePrefix) {
		return false
	}
	return mime != FolderMimeType && mime != ShortcutMimeType
}

// ResolveExportSpec maps a Google Workspace MIME type and preferred ExportFormat to an ExportSpec.
// It returns false for non-exportable Workspace types (such as Forms or Sites) or unknown formats.
func ResolveExportSpec(driveMime string, format model.ExportFormat) (ExportSpec, bool) {
	switch driveMime {
	case DocMime:
		switch format {
		case model.FormatODF:
			return ExportSpec{
				ExportMime:            "application/vnd.oasis.opendocument.text",
				Extension:             ".odt",
				SupportsBidirectional: true,
			}, true
		case model.FormatOOXML:
			return ExportSpec{
				ExportMime:            "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
				Extension:             ".docx",
				SupportsBidirectional: true,
			}, true
		case model.FormatPDF:
			return ExportSpec{
				ExportMime:            "application/pdf",
				Extension:             ".pdf",
				SupportsBidirectional: false,
			}, true
		}

	case SheetMime:
		switch format {
		case model.FormatODF:
			return ExportSpec{
				ExportMime:            "application/vnd.oasis.opendocument.spreadsheet",
				Extension:             ".ods",
				SupportsBidirectional: true,
			}, true
		case model.FormatOOXML:
			return ExportSpec{
				ExportMime:            "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
				Extension:             ".xlsx",
				SupportsBidirectional: true,
			}, true
		case model.FormatPDF:
			return ExportSpec{
				ExportMime:            "application/pdf",
				Extension:             ".pdf",
				SupportsBidirectional: false,
			}, true
		}

	case SlideMime:
		switch format {
		case model.FormatODF:
			return ExportSpec{
				ExportMime:            "application/vnd.oasis.opendocument.presentation",
				Extension:             ".odp",
				SupportsBidirectional: true,
			}, true
		case model.FormatOOXML:
			return ExportSpec{
				ExportMime:            "application/vnd.openxmlformats-officedocument.presentationml.presentation",
				Extension:             ".pptx",
				SupportsBidirectional: true,
			}, true
		case model.FormatPDF:
			return ExportSpec{
				ExportMime:            "application/pdf",
				Extension:             ".pdf",
				SupportsBidirectional: false,
			}, true
		}

	case DrawingMime:
		switch format {
		case model.FormatODF:
			return ExportSpec{
				ExportMime:            "image/svg+xml",
				Extension:             ".svg",
				SupportsBidirectional: false,
			}, true
		case model.FormatOOXML:
			return ExportSpec{
				ExportMime:            "image/png",
				Extension:             ".png",
				SupportsBidirectional: false,
			}, true
		case model.FormatPDF:
			return ExportSpec{
				ExportMime:            "application/pdf",
				Extension:             ".pdf",
				SupportsBidirectional: false,
			}, true
		}
	}

	return ExportSpec{}, false
}

// LocalFilename computes the local filename, exported format identifier, and whether the file
// should be skipped given the remote Drive name, MIME type, WorkspaceMode, and ExportFormat.
func LocalFilename(remoteName, driveMime string, mode model.WorkspaceMode, format model.ExportFormat) (filename string, exportedFormat string, skip bool) {
	if !IsWorkspaceMime(driveMime) {
		return remoteName, "", false
	}

	switch mode {
	case model.WorkspaceIgnore:
		return "", "", true
	case model.WorkspaceShortcut:
		return ensureExtension(remoteName, ".desktop"), "desktop", false
	case model.WorkspaceDownloadOnly, model.WorkspaceBidirectional:
		spec, ok := ResolveExportSpec(driveMime, format)
		if !ok {
			return ensureExtension(remoteName, ".desktop"), "desktop", false
		}
		return ensureExtension(remoteName, spec.Extension), strings.TrimPrefix(spec.Extension, "."), false
	default:
		return "", "", true
	}
}

func ensureExtension(name, ext string) string {
	if ext == "" {
		return name
	}
	if strings.HasSuffix(strings.ToLower(name), strings.ToLower(ext)) {
		return name
	}
	return name + ext
}

// SafeDesktopShortcutURL returns webViewLink when it is a valid HTTPS URL with
// a non-empty host and no unsafe control characters. Otherwise, if fileID is
// non-empty, it returns a safe fallback URL pointing to drive.google.com.
func SafeDesktopShortcutURL(webViewLink, fileID string) string {
	if isValidDesktopHTTPSURL(webViewLink) {
		return strings.TrimSpace(webViewLink)
	}
	if id := strings.TrimSpace(fileID); id != "" && !containsControlOrUnsafeRune(id) {
		return "https://drive.google.com/open?id=" + url.QueryEscape(id)
	}
	return ""
}

// FormatDesktopShortcut produces a valid FreeDesktop Type=Link .desktop entry pointing to webViewLink.
func FormatDesktopShortcut(name, webViewLink string) []byte {
	return FormatDesktopShortcutWithIcon(name, webViewLink, "")
}

// FormatDesktopShortcutWithIcon produces a valid FreeDesktop Type=Link .desktop entry
// pointing to webViewLink with a custom Icon value (defaulting to "text-html" when empty).
// Non-HTTPS or malformed URLs are omitted (written as empty URL=) to prevent scheme injection.
func FormatDesktopShortcutWithIcon(name, webViewLink, icon string) []byte {
	cleanName := sanitizeDesktopValue(name)
	cleanURL := ""
	if isValidDesktopHTTPSURL(webViewLink) {
		cleanURL = sanitizeDesktopValue(webViewLink)
	}
	cleanIcon := sanitizeDesktopValue(icon)
	if cleanIcon == "" {
		cleanIcon = "text-html"
	}
	content := fmt.Sprintf("[Desktop Entry]\nVersion=1.0\nType=Link\nName=%s\nURL=%s\nIcon=%s\n", cleanName, cleanURL, cleanIcon)
	return []byte(content)
}

func isValidDesktopHTTPSURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || containsControlOrUnsafeRune(trimmed) {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") && u.Host != "" && u.User == nil
}

func isUnsafeDesktopRune(r rune) bool {
	if r <= 0x1F || r == 0x7F {
		return true
	}
	if r == '\u2028' || r == '\u2029' {
		return true
	}
	if (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) {
		return true
	}
	return false
}

func containsControlOrUnsafeRune(s string) bool {
	for _, r := range s {
		if isUnsafeDesktopRune(r) {
			return true
		}
	}
	return false
}

func sanitizeDesktopValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	v = strings.Map(func(r rune) rune {
		if isUnsafeDesktopRune(r) {
			return -1
		}
		return r
	}, v)
	return strings.TrimSpace(v)
}

// ParseDesktopShortcutURL extracts the URL field from the [Desktop Entry] section of a .desktop file.
func ParseDesktopShortcutURL(data []byte) string {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	inDesktopEntry := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inDesktopEntry = line == "[Desktop Entry]"
			continue
		}
		if !inDesktopEntry {
			continue
		}
		if key, val, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "URL" {
			return strings.TrimSpace(val)
		}
	}
	return ""
}
