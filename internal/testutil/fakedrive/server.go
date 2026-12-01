package fakedrive

import (
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	mimeFolder       = "application/vnd.google-apps.folder"
	mimeShortcut     = "application/vnd.google-apps.shortcut"
	googleAppsPrefix = "application/vnd.google-apps."
	defaultEmail     = "esposa@example.com"
	defaultPageSize  = 100
)

// StoredFile represents a file, folder, shortcut, or Google Workspace document stored in the fake Drive server.
type StoredFile struct {
	ID                 string
	Name               string
	MimeType           string
	Parents            []string
	Content            []byte
	Exports            map[string][]byte
	MD5Checksum        string
	Size               int64
	ModifiedTime       time.Time
	Version            int64
	Trashed            bool
	Shared             bool
	WebViewLink        string
	ShortcutTargetID   string
	ShortcutTargetMime string
}

type changeRecord struct {
	fileID  string
	time    time.Time
	removed bool
}

type uploadSession struct {
	id            string
	isUpdate      bool
	targetFileID  string
	metadata      fileMetadataRequest
	contentType   string
	totalSize     int64
	buf           []byte
	received      int64
	addParents    string
	removeParents string
}

// Server is a thread-safe, in-memory Google Drive API v3 and OAuth2 mock server.
type Server struct {
	mu             sync.RWMutex
	httpServer     *httptest.Server
	accountEmail   string
	requiredBearer string
	files          map[string]*StoredFile
	fileOrder      []string
	changes        []changeRecord
	sessions       map[string]*uploadSession
	patchCounts    map[string]int
	nextID         int64
	nextSession    int64
	nextTokenSeq   int64
}

// NewServer creates and starts a new in-memory fake Google Drive API v3 server.
func NewServer() *Server {
	now := time.Now().UTC().Truncate(time.Millisecond)
	s := &Server{
		accountEmail: defaultEmail,
		files:        make(map[string]*StoredFile),
		sessions:     make(map[string]*uploadSession),
		patchCounts:  make(map[string]int),
	}

	root := &StoredFile{
		ID:           "root",
		Name:         "Meu Drive",
		MimeType:     mimeFolder,
		ModifiedTime: now,
		Version:      1,
		WebViewLink:  "https://drive.google.com/drive/my-drive",
	}
	s.files[root.ID] = root
	s.fileOrder = append(s.fileOrder, root.ID)

	s.httpServer = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s
}

// Close shuts down the underlying httptest.Server.
func (s *Server) Close() {
	s.httpServer.Close()
}

// URL returns the base URL of the mock server (e.g. "http://127.0.0.1:12345").
func (s *Server) URL() string {
	return s.httpServer.URL
}

// SetAccountEmail sets the email returned by GET /drive/v3/about.
func (s *Server) SetAccountEmail(email string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accountEmail = email
}

// SetRequiredBearer configures optional Bearer token enforcement for all Drive/upload endpoints.
// Passing an empty string disables auth enforcement.
func (s *Server) SetRequiredBearer(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requiredBearer = token
}

// AddFolder seeds a folder under parentID (or without parents if parentID is empty).
func (s *Server) AddFolder(name, parentID string) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	var parents []string
	if parentID != "" {
		parents = []string{parentID}
	}
	f := s.createFileLocked(&StoredFile{
		Name:     name,
		MimeType: mimeFolder,
		Parents:  parents,
	})
	return cloneFile(f)
}

// AddSharedFolder seeds a shared folder (Shared=true, no My Drive parent).
func (s *Server) AddSharedFolder(name string) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	f := s.createFileLocked(&StoredFile{
		Name:     name,
		MimeType: mimeFolder,
		Shared:   true,
	})
	return cloneFile(f)
}

// AddShortcut seeds a Google Drive shortcut pointing to targetID.
func (s *Server) AddShortcut(name, parentID, targetID, targetMime string) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	var parents []string
	if parentID != "" {
		parents = []string{parentID}
	}
	f := s.createFileLocked(&StoredFile{
		Name:               name,
		MimeType:           mimeShortcut,
		Parents:            parents,
		ShortcutTargetID:   targetID,
		ShortcutTargetMime: targetMime,
	})
	return cloneFile(f)
}

// AddFile seeds a binary/regular file under parentID.
func (s *Server) AddFile(name, parentID, mimeType string, content []byte) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	var parents []string
	if parentID != "" {
		parents = []string{parentID}
	}
	data := cloneBytes(content)
	f := s.createFileLocked(&StoredFile{
		Name:     name,
		MimeType: mimeType,
		Parents:  parents,
		Content:  data,
	})
	return cloneFile(f)
}

// AddWorkspaceFile seeds a native Google Workspace file with pre-populated export formats.
func (s *Server) AddWorkspaceFile(name, parentID, workspaceMime string, exports map[string][]byte) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	var parents []string
	if parentID != "" {
		parents = []string{parentID}
	}
	f := s.createFileLocked(&StoredFile{
		Name:     name,
		MimeType: workspaceMime,
		Parents:  parents,
		Exports:  cloneExports(exports),
	})
	return cloneFile(f)
}

// UpdateFileRemote simulates a remote binary content edit on an existing file.
func (s *Server) UpdateFileRemote(id string, content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	f, ok := s.files[id]
	if !ok {
		return
	}
	data := cloneBytes(content)
	f.Content = data
	if isBinaryMime(f.MimeType) {
		f.MD5Checksum = computeMD5(data)
		f.Size = int64(len(data))
	}
	f.Version++
	f.ModifiedTime = nextModTime(f.ModifiedTime)
	s.recordChangeLocked(f.ID, f.ModifiedTime, false)
}

// UpdateWorkspaceRemote simulates a remote edit on a Google Workspace document for exportMime.
func (s *Server) UpdateWorkspaceRemote(id string, exportMime string, content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	f, ok := s.files[id]
	if !ok {
		return
	}
	data := cloneBytes(content)
	if f.Exports == nil {
		f.Exports = make(map[string][]byte)
	}
	f.Exports[exportMime] = data
	f.Content = cloneBytes(data)
	f.Version++
	f.ModifiedTime = nextModTime(f.ModifiedTime)
	s.recordChangeLocked(f.ID, f.ModifiedTime, false)
}

// TrashFileRemote marks a file as trashed and records a remote change.
func (s *Server) TrashFileRemote(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	f, ok := s.files[id]
	if !ok {
		return
	}
	f.Trashed = true
	f.Version++
	f.ModifiedTime = nextModTime(f.ModifiedTime)
	s.recordChangeLocked(f.ID, f.ModifiedTime, false)
}

// GetStoredFile returns a deep copy of the stored file with the given ID.
func (s *Server) GetStoredFile(id string) (*StoredFile, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	f, ok := s.files[id]
	if !ok {
		return nil, false
	}
	return cloneFile(f), true
}

// ListAllStoredFiles returns deep copies of all stored files in deterministic creation order.
func (s *Server) ListAllStoredFiles() []*StoredFile {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]*StoredFile, 0, len(s.fileOrder))
	for _, id := range s.fileOrder {
		if f, ok := s.files[id]; ok {
			out = append(out, cloneFile(f))
		}
	}
	return out
}

// PatchCount returns the number of HTTP PATCH/update operations committed against file id.
func (s *Server) PatchCount(id string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.patchCounts[id]
}

// --- Internal state helpers (caller must hold s.mu.Lock) ---

func (s *Server) createFileLocked(f *StoredFile) *StoredFile {
	s.nextID++
	if f.ID == "" {
		f.ID = fmt.Sprintf("file-%d", s.nextID)
	}
	if f.ModifiedTime.IsZero() {
		f.ModifiedTime = time.Now().UTC().Truncate(time.Millisecond)
	}
	if f.Version == 0 {
		f.Version = 1
	}
	if f.WebViewLink == "" {
		f.WebViewLink = defaultWebViewLink(f.ID, f.MimeType)
	}
	if isBinaryMime(f.MimeType) {
		f.MD5Checksum = computeMD5(f.Content)
		f.Size = int64(len(f.Content))
	} else {
		f.MD5Checksum = ""
		f.Size = 0
	}

	s.files[f.ID] = f
	s.fileOrder = append(s.fileOrder, f.ID)
	s.recordChangeLocked(f.ID, f.ModifiedTime, false)
	return f
}

func (s *Server) recordChangeLocked(fileID string, at time.Time, removed bool) {
	s.changes = append(s.changes, changeRecord{
		fileID:  fileID,
		time:    at,
		removed: removed,
	})
}

func (s *Server) applyContentUpdateLocked(f *StoredFile, data []byte, contentMime string) {
	copied := cloneBytes(data)
	if isWorkspaceMime(f.MimeType) {
		f.Content = copied
		if f.Exports == nil {
			f.Exports = make(map[string][]byte)
		}
		cleanMime := normalizeMime(contentMime)
		if cleanMime != "" && cleanMime != "application/octet-stream" {
			f.Exports[cleanMime] = cloneBytes(copied)
		} else {
			for k := range f.Exports {
				f.Exports[k] = cloneBytes(copied)
			}
		}
		f.MD5Checksum = ""
		f.Size = 0
	} else {
		f.Content = copied
		if isBinaryMime(f.MimeType) {
			f.MD5Checksum = computeMD5(copied)
			f.Size = int64(len(copied))
		}
	}
}

func (s *Server) applyMetadataUpdateLocked(f *StoredFile, req *fileMetadataRequest, addParents, removeParents string) error {
	var explicitModTime bool
	if req != nil {
		if req.Name != "" {
			f.Name = req.Name
		}
		if req.MimeType != "" && !isWorkspaceMime(f.MimeType) {
			f.MimeType = req.MimeType
		}
		if req.Trashed != nil {
			f.Trashed = *req.Trashed
		}
		if req.ModifiedTime != "" {
			parsed, err := parseDriveTime(req.ModifiedTime)
			if err != nil {
				return err
			}
			f.ModifiedTime = parsed
			explicitModTime = true
		}
		if req.ShortcutDetails != nil {
			f.ShortcutTargetID = req.ShortcutDetails.TargetID
			f.ShortcutTargetMime = req.ShortcutDetails.TargetMimeType
		}
	}
	if addParents != "" || removeParents != "" {
		f.Parents = applyParentChanges(f.Parents, addParents, removeParents)
	}
	f.Version++
	if !explicitModTime {
		f.ModifiedTime = nextModTime(f.ModifiedTime)
	}
	return nil
}

// --- HTTP Routing & Handlers ---

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	if path == "/oauth/token" {
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "POST required")
			return
		}
		s.handleOAuthToken(w, r)
		return
	}

	if !s.checkAuth(r) {
		writeAPIError(w, http.StatusUnauthorized, "authError", "Invalid Credentials")
		return
	}

	switch {
	case path == "/drive/v3/about":
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
			return
		}
		s.handleAbout(w, r)

	case path == "/drive/v3/changes/startPageToken":
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
			return
		}
		s.handleChangesStartPageToken(w, r)

	case path == "/drive/v3/changes":
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
			return
		}
		s.handleChangesList(w, r)

	case path == "/drive/v3/files":
		switch r.Method {
		case http.MethodGet:
			s.handleFilesList(w, r)
		case http.MethodPost:
			s.handleFilesCreateMetadata(w, r)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET or POST required")
		}

	case strings.HasPrefix(path, "/drive/v3/files/"):
		rest := strings.TrimPrefix(path, "/drive/v3/files/")
		if strings.HasSuffix(rest, "/export") {
			id := strings.TrimSuffix(rest, "/export")
			if id == "" || strings.Contains(id, "/") {
				writeAPIError(w, http.StatusNotFound, "notFound", "Not found")
				return
			}
			if r.Method != http.MethodGet {
				writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
				return
			}
			s.handleFileExport(w, r, id)
			return
		}
		if rest == "" || strings.Contains(rest, "/") {
			writeAPIError(w, http.StatusNotFound, "notFound", "Not found")
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.handleFileGet(w, r, rest)
		case http.MethodPatch:
			s.handleFilePatchMetadata(w, r, rest)
		case http.MethodDelete:
			s.handleFileDelete(w, r, rest)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "unsupported method")
		}

	case path == "/upload/drive/v3/files":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "POST required")
			return
		}
		s.handleUploadCreate(w, r)

	case strings.HasPrefix(path, "/upload/drive/v3/files/"):
		id := strings.TrimPrefix(path, "/upload/drive/v3/files/")
		if id == "" || strings.Contains(id, "/") {
			writeAPIError(w, http.StatusNotFound, "notFound", "Not found")
			return
		}
		if r.Method != http.MethodPatch {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "PATCH required")
			return
		}
		s.handleUploadUpdate(w, r, id)

	case strings.HasPrefix(path, "/upload/session/"):
		sid := strings.TrimPrefix(path, "/upload/session/")
		if sid == "" || strings.Contains(sid, "/") {
			writeAPIError(w, http.StatusNotFound, "notFound", "Session not found")
			return
		}
		if r.Method != http.MethodPut {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "PUT required")
			return
		}
		s.handleUploadSessionPut(w, r, sid)

	default:
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Endpoint not found: %s", path))
	}
}

func (s *Server) checkAuth(r *http.Request) bool {
	s.mu.RLock()
	required := s.requiredBearer
	s.mu.RUnlock()

	if required == "" {
		return true
	}
	return r.Header.Get("Authorization") == "Bearer "+required
}

func (s *Server) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	var grantType, code, refreshToken string
	ct := normalizeMime(r.Header.Get("Content-Type"))
	if ct == "application/json" {
		var body struct {
			GrantType    string `json:"grant_type"`
			Code         string `json:"code"`
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_request",
				"error_description": "invalid JSON body",
			})
			return
		}
		grantType = body.GrantType
		code = body.Code
		refreshToken = body.RefreshToken
	} else {
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_request",
				"error_description": "invalid form body",
			})
			return
		}
		grantType = r.FormValue("grant_type")
		code = r.FormValue("code")
		refreshToken = r.FormValue("refresh_token")
	}

	s.mu.Lock()
	s.nextTokenSeq++
	seq := s.nextTokenSeq
	required := s.requiredBearer
	s.mu.Unlock()

	accessToken := fmt.Sprintf("fake-access-token-%d", seq)
	if required != "" {
		accessToken = required
	}

	switch grantType {
	case "authorization_code":
		if code == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_grant",
				"error_description": "missing authorization code",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token":  accessToken,
			"refresh_token": fmt.Sprintf("fake-refresh-token-%d", seq),
			"token_type":    "Bearer",
			"expires_in":    3600,
			"scope":         "https://www.googleapis.com/auth/drive",
		})
	case "refresh_token":
		if refreshToken == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_grant",
				"error_description": "missing refresh token",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token":  accessToken,
			"refresh_token": refreshToken,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"scope":         "https://www.googleapis.com/auth/drive",
		})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":             "unsupported_grant_type",
			"error_description": fmt.Sprintf("unsupported grant_type %q", grantType),
		})
	}
}

func (s *Server) handleAbout(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	email := s.accountEmail
	s.mu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"kind": "drive#about",
		"user": map[string]any{
			"kind":         "drive#user",
			"displayName":  "Fake Drive User",
			"emailAddress": email,
		},
	})
}

func (s *Server) handleFilesList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	matcher, err := compileQuery(q.Get("q"))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid query: %v", err))
		return
	}

	pageSize := defaultPageSize
	if ps := q.Get("pageSize"); ps != "" {
		n, err := strconv.Atoi(ps)
		if err != nil || n <= 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid", "Invalid pageSize")
			return
		}
		pageSize = n
	}

	offset := 0
	if pt := q.Get("pageToken"); pt != "" {
		n, err := strconv.Atoi(pt)
		if err != nil || n < 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid", "Invalid pageToken")
			return
		}
		offset = n
	}

	s.mu.RLock()
	matched := make([]driveFileJSON, 0)
	for _, id := range s.fileOrder {
		if id == "root" {
			continue
		}
		f, ok := s.files[id]
		if !ok {
			continue
		}
		if matcher(f) {
			matched = append(matched, toDriveFileJSON(f))
		}
	}
	s.mu.RUnlock()

	if offset > len(matched) {
		offset = len(matched)
	}
	end := min(offset+pageSize, len(matched))
	page := matched[offset:end]

	resp := struct {
		Kind          string          `json:"kind"`
		Files         []driveFileJSON `json:"files"`
		NextPageToken string          `json:"nextPageToken,omitempty"`
	}{
		Kind:  "drive#fileList",
		Files: page,
	}
	if end < len(matched) {
		resp.NextPageToken = strconv.Itoa(end)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleFileGet(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.RLock()
	f, ok := s.files[id]
	if !ok {
		s.mu.RUnlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("File not found: %s", id))
		return
	}
	snapshot := cloneFile(f)
	s.mu.RUnlock()

	if r.URL.Query().Get("alt") == "media" {
		ct := snapshot.MimeType
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Length", strconv.Itoa(len(snapshot.Content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(snapshot.Content)
		return
	}

	writeJSON(w, http.StatusOK, toDriveFileJSON(snapshot))
}

func (s *Server) handleFileExport(w http.ResponseWriter, r *http.Request, id string) {
	exportMime := r.URL.Query().Get("mimeType")
	if exportMime == "" {
		writeAPIError(w, http.StatusBadRequest, "required", "Missing required parameter: mimeType")
		return
	}

	s.mu.RLock()
	f, ok := s.files[id]
	if !ok {
		s.mu.RUnlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("File not found: %s", id))
		return
	}
	var payload []byte
	var found bool
	if f.Exports != nil {
		if data, exists := f.Exports[exportMime]; exists {
			payload = cloneBytes(data)
			found = true
		}
	}
	if !found && len(f.Content) > 0 {
		payload = cloneBytes(f.Content)
		found = true
	}
	s.mu.RUnlock()

	if !found {
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Export format %s not available for file %s", exportMime, id))
		return
	}

	w.Header().Set("Content-Type", exportMime)
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func (s *Server) handleFilesCreateMetadata(w http.ResponseWriter, r *http.Request) {
	var req fileMetadataRequest
	if err := decodeOptionalJSON(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid metadata JSON: %v", err))
		return
	}

	f, err := s.createFromMetadataAndContent(&req, nil, "")
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toDriveFileJSON(f))
}

func (s *Server) handleFilePatchMetadata(w http.ResponseWriter, r *http.Request, id string) {
	var req fileMetadataRequest
	if err := decodeOptionalJSON(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid metadata JSON: %v", err))
		return
	}

	q := r.URL.Query()
	addParents := q.Get("addParents")
	removeParents := q.Get("removeParents")

	s.mu.Lock()
	f, ok := s.files[id]
	if !ok {
		s.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("File not found: %s", id))
		return
	}
	if err := s.applyMetadataUpdateLocked(f, &req, addParents, removeParents); err != nil {
		s.mu.Unlock()
		writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	s.patchCounts[id]++
	s.recordChangeLocked(f.ID, f.ModifiedTime, false)
	snapshot := cloneFile(f)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, toDriveFileJSON(snapshot))
}

func (s *Server) handleFileDelete(w http.ResponseWriter, _ *http.Request, id string) {
	s.mu.Lock()
	if _, ok := s.files[id]; !ok {
		s.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("File not found: %s", id))
		return
	}
	delete(s.files, id)
	s.recordChangeLocked(id, time.Now().UTC().Truncate(time.Millisecond), true)
	s.mu.Unlock()

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUploadCreate(w http.ResponseWriter, r *http.Request) {
	uploadType := r.URL.Query().Get("uploadType")
	switch uploadType {
	case "multipart":
		req, data, partMime, err := parseMultipartUpload(r)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		f, err := s.createFromMetadataAndContent(req, data, partMime)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, toDriveFileJSON(f))

	case "media":
		data, err := io.ReadAll(r.Body)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Failed to read body: %v", err))
			return
		}
		contentMime := normalizeMime(r.Header.Get("Content-Type"))
		req := &fileMetadataRequest{
			Name:     "Untitled",
			MimeType: contentMime,
		}
		f, err := s.createFromMetadataAndContent(req, data, contentMime)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, toDriveFileJSON(f))

	case "resumable":
		var req fileMetadataRequest
		if err := decodeOptionalJSON(r.Body, &req); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid metadata JSON: %v", err))
			return
		}
		totalSize := int64(-1)
		if v := r.Header.Get("X-Upload-Content-Length"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				writeAPIError(w, http.StatusBadRequest, "invalid", "Invalid X-Upload-Content-Length")
				return
			}
			totalSize = n
		}
		s.mu.Lock()
		s.nextSession++
		sid := fmt.Sprintf("sess-%d", s.nextSession)
		s.sessions[sid] = &uploadSession{
			id:          sid,
			isUpdate:    false,
			metadata:    req,
			contentType: normalizeMime(r.Header.Get("X-Upload-Content-Type")),
			totalSize:   totalSize,
		}
		s.mu.Unlock()

		w.Header().Set("Location", s.httpServer.URL+"/upload/session/"+sid)
		w.WriteHeader(http.StatusOK)

	default:
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Unsupported uploadType: %q", uploadType))
	}
}

func (s *Server) handleUploadUpdate(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.RLock()
	_, exists := s.files[id]
	s.mu.RUnlock()
	if !exists {
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("File not found: %s", id))
		return
	}

	q := r.URL.Query()
	uploadType := q.Get("uploadType")
	addParents := q.Get("addParents")
	removeParents := q.Get("removeParents")

	switch uploadType {
	case "multipart":
		req, data, partMime, err := parseMultipartUpload(r)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		contentMime := partMime
		if contentMime == "" && req != nil {
			contentMime = req.MimeType
		}
		snapshot, status, err := s.commitUpdate(id, req, data, contentMime, addParents, removeParents)
		if err != nil {
			writeAPIError(w, status, "invalid", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, toDriveFileJSON(snapshot))

	case "media":
		data, err := io.ReadAll(r.Body)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Failed to read body: %v", err))
			return
		}
		contentMime := normalizeMime(r.Header.Get("Content-Type"))
		snapshot, status, err := s.commitUpdate(id, nil, data, contentMime, addParents, removeParents)
		if err != nil {
			writeAPIError(w, status, "invalid", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, toDriveFileJSON(snapshot))

	case "resumable":
		var req fileMetadataRequest
		if err := decodeOptionalJSON(r.Body, &req); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid metadata JSON: %v", err))
			return
		}
		totalSize := int64(-1)
		if v := r.Header.Get("X-Upload-Content-Length"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				writeAPIError(w, http.StatusBadRequest, "invalid", "Invalid X-Upload-Content-Length")
				return
			}
			totalSize = n
		}
		s.mu.Lock()
		s.nextSession++
		sid := fmt.Sprintf("sess-%d", s.nextSession)
		s.sessions[sid] = &uploadSession{
			id:            sid,
			isUpdate:      true,
			targetFileID:  id,
			metadata:      req,
			contentType:   normalizeMime(r.Header.Get("X-Upload-Content-Type")),
			totalSize:     totalSize,
			addParents:    addParents,
			removeParents: removeParents,
		}
		s.mu.Unlock()

		w.Header().Set("Location", s.httpServer.URL+"/upload/session/"+sid)
		w.WriteHeader(http.StatusOK)

	default:
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Unsupported uploadType: %q", uploadType))
	}
}

func (s *Server) handleUploadSessionPut(w http.ResponseWriter, r *http.Request, sid string) {
	chunk, err := io.ReadAll(r.Body)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Failed to read upload body: %v", err))
		return
	}

	reqContentType := normalizeMime(r.Header.Get("Content-Type"))
	contentRangeHeader := strings.TrimSpace(r.Header.Get("Content-Range"))

	s.mu.Lock()
	sess, ok := s.sessions[sid]
	if !ok {
		s.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Upload session not found: %s", sid))
		return
	}

	if sess.contentType == "" && reqContentType != "" {
		sess.contentType = reqContentType
	}

	complete := false
	if contentRangeHeader == "" {
		// Single-shot PUT upload containing the full payload.
		sess.buf = cloneBytes(chunk)
		sess.received = int64(len(chunk))
		sess.totalSize = sess.received
		complete = true
	} else {
		cr, err := parseContentRange(contentRangeHeader)
		if err != nil {
			s.mu.Unlock()
			writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}

		if cr.isStatusQuery {
			if cr.total == 0 && sess.received == 0 {
				sess.totalSize = 0
				complete = true
			} else {
				received := sess.received
				s.mu.Unlock()
				if received > 0 {
					w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", received-1))
				}
				w.WriteHeader(http.StatusPermanentRedirect) // 308 Resume Incomplete
				return
			}
		} else {
			if cr.start != sess.received {
				s.mu.Unlock()
				writeAPIError(w, http.StatusRequestedRangeNotSatisfiable, "invalidRange",
					fmt.Sprintf("Expected range start %d, got %d", sess.received, cr.start))
				return
			}
			expectedLen := cr.end - cr.start + 1
			if int64(len(chunk)) != expectedLen {
				s.mu.Unlock()
				writeAPIError(w, http.StatusBadRequest, "invalid",
					fmt.Sprintf("Chunk length %d does not match Content-Range length %d", len(chunk), expectedLen))
				return
			}
			sess.buf = append(sess.buf, chunk...)
			sess.received = cr.end + 1
			if cr.total >= 0 {
				sess.totalSize = cr.total
			}
			if sess.totalSize >= 0 && sess.received >= sess.totalSize {
				complete = true
			}
		}
	}

	if !complete {
		received := sess.received
		s.mu.Unlock()
		if received > 0 {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", received-1))
		}
		w.WriteHeader(http.StatusPermanentRedirect) // 308 Resume Incomplete
		return
	}

	// Upload complete: finalize session and commit file creation or update.
	delete(s.sessions, sid)
	data := sess.buf
	meta := sess.metadata
	contentMime := sess.contentType
	isUpdate := sess.isUpdate
	targetID := sess.targetFileID
	addParents := sess.addParents
	removeParents := sess.removeParents
	s.mu.Unlock()

	if isUpdate {
		if contentMime == "" {
			contentMime = meta.MimeType
		}
		snapshot, status, err := s.commitUpdate(targetID, &meta, data, contentMime, addParents, removeParents)
		if err != nil {
			writeAPIError(w, status, "invalid", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, toDriveFileJSON(snapshot))
		return
	}

	f, err := s.createFromMetadataAndContent(&meta, data, contentMime)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toDriveFileJSON(f))
}

func (s *Server) createFromMetadataAndContent(req *fileMetadataRequest, data []byte, contentMime string) (*StoredFile, error) {
	if req == nil {
		req = &fileMetadataRequest{}
	}
	mimeType := req.MimeType
	if mimeType == "" {
		mimeType = normalizeMime(contentMime)
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	parents := slices.Clone(req.Parents)
	if len(parents) == 0 {
		parents = []string{"root"}
	}

	var modTime time.Time
	if req.ModifiedTime != "" {
		parsed, err := parseDriveTime(req.ModifiedTime)
		if err != nil {
			return nil, err
		}
		modTime = parsed
	}

	f := &StoredFile{
		Name:         req.Name,
		MimeType:     mimeType,
		Parents:      parents,
		Content:      cloneBytes(data),
		ModifiedTime: modTime,
	}
	if req.Trashed != nil {
		f.Trashed = *req.Trashed
	}
	if req.ShortcutDetails != nil {
		f.ShortcutTargetID = req.ShortcutDetails.TargetID
		f.ShortcutTargetMime = req.ShortcutDetails.TargetMimeType
	}
	if isWorkspaceMime(mimeType) && len(data) > 0 {
		clean := normalizeMime(contentMime)
		if clean != "" {
			f.Exports = map[string][]byte{clean: cloneBytes(data)}
		}
	}

	s.mu.Lock()
	created := s.createFileLocked(f)
	snapshot := cloneFile(created)
	s.mu.Unlock()
	return snapshot, nil
}

func (s *Server) commitUpdate(id string, req *fileMetadataRequest, data []byte, contentMime, addParents, removeParents string) (*StoredFile, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	f, ok := s.files[id]
	if !ok {
		return nil, http.StatusNotFound, fmt.Errorf("File not found: %s", id)
	}
	s.applyContentUpdateLocked(f, data, contentMime)
	if err := s.applyMetadataUpdateLocked(f, req, addParents, removeParents); err != nil {
		return nil, http.StatusBadRequest, err
	}
	s.patchCounts[id]++
	s.recordChangeLocked(f.ID, f.ModifiedTime, false)
	return cloneFile(f), http.StatusOK, nil
}

func (s *Server) handleChangesStartPageToken(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	token := strconv.Itoa(len(s.changes) + 1)
	s.mu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]string{
		"kind":           "drive#startPageToken",
		"startPageToken": token,
	})
}

func (s *Server) handleChangesList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pt := q.Get("pageToken")
	if pt == "" {
		writeAPIError(w, http.StatusBadRequest, "required", "Missing required parameter: pageToken")
		return
	}
	tokenNum, err := strconv.Atoi(pt)
	if err != nil || tokenNum < 1 {
		writeAPIError(w, http.StatusBadRequest, "invalid", "Invalid pageToken")
		return
	}

	pageSize := defaultPageSize
	if ps := q.Get("pageSize"); ps != "" {
		n, err := strconv.Atoi(ps)
		if err != nil || n <= 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid", "Invalid pageSize")
			return
		}
		pageSize = n
	}

	s.mu.RLock()
	totalChanges := len(s.changes)
	startIdx := tokenNum - 1
	if startIdx > totalChanges {
		startIdx = totalChanges
	}
	endIdx := min(startIdx+pageSize, totalChanges)

	out := make([]driveChangeJSON, 0, endIdx-startIdx)
	for _, rec := range s.changes[startIdx:endIdx] {
		item := driveChangeJSON{
			Kind:       "drive#change",
			Type:       "file",
			ChangeType: "file",
			Time:       rec.time.UTC().Format(time.RFC3339Nano),
			Removed:    rec.removed,
			FileID:     rec.fileID,
		}
		if !rec.removed {
			if f, ok := s.files[rec.fileID]; ok {
				fj := toDriveFileJSON(f)
				item.File = &fj
			} else {
				item.Removed = true
			}
		}
		out = append(out, item)
	}
	s.mu.RUnlock()

	resp := struct {
		Kind              string            `json:"kind"`
		Changes           []driveChangeJSON `json:"changes"`
		NextPageToken     string            `json:"nextPageToken,omitempty"`
		NewStartPageToken string            `json:"newStartPageToken,omitempty"`
	}{
		Kind:    "drive#changeList",
		Changes: out,
	}
	if endIdx < totalChanges {
		resp.NextPageToken = strconv.Itoa(endIdx + 1)
	} else {
		resp.NewStartPageToken = strconv.Itoa(totalChanges + 1)
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- JSON DTOs ---

type fileMetadataRequest struct {
	Name            string               `json:"name"`
	MimeType        string               `json:"mimeType"`
	Parents         []string             `json:"parents"`
	Trashed         *bool                `json:"trashed"`
	ModifiedTime    string               `json:"modifiedTime"`
	ShortcutDetails *shortcutDetailsJSON `json:"shortcutDetails"`
}

type shortcutDetailsJSON struct {
	TargetID       string `json:"targetId,omitempty"`
	TargetMimeType string `json:"targetMimeType,omitempty"`
}

type driveFileJSON struct {
	Kind            string               `json:"kind,omitempty"`
	ID              string               `json:"id"`
	Name            string               `json:"name"`
	MimeType        string               `json:"mimeType"`
	Parents         []string             `json:"parents,omitempty"`
	MD5Checksum     string               `json:"md5Checksum,omitempty"`
	Size            string               `json:"size,omitempty"`
	ModifiedTime    string               `json:"modifiedTime,omitempty"`
	Version         string               `json:"version,omitempty"`
	Trashed         bool                 `json:"trashed"`
	Shared          bool                 `json:"shared,omitempty"`
	WebViewLink     string               `json:"webViewLink,omitempty"`
	ShortcutDetails *shortcutDetailsJSON `json:"shortcutDetails,omitempty"`
}

type driveChangeJSON struct {
	Kind       string         `json:"kind"`
	Type       string         `json:"type"`
	ChangeType string         `json:"changeType"`
	Time       string         `json:"time"`
	Removed    bool           `json:"removed"`
	FileID     string         `json:"fileId"`
	File       *driveFileJSON `json:"file,omitempty"`
}

func toDriveFileJSON(f *StoredFile) driveFileJSON {
	out := driveFileJSON{
		Kind:        "drive#file",
		ID:          f.ID,
		Name:        f.Name,
		MimeType:    f.MimeType,
		Parents:     slices.Clone(f.Parents),
		MD5Checksum: f.MD5Checksum,
		Trashed:     f.Trashed,
		Shared:      f.Shared,
		WebViewLink: f.WebViewLink,
	}
	if isBinaryMime(f.MimeType) {
		out.Size = strconv.FormatInt(f.Size, 10)
	}
	if !f.ModifiedTime.IsZero() {
		out.ModifiedTime = f.ModifiedTime.UTC().Format(time.RFC3339Nano)
	}
	if f.Version > 0 {
		out.Version = strconv.FormatInt(f.Version, 10)
	}
	if f.ShortcutTargetID != "" || f.MimeType == mimeShortcut {
		out.ShortcutDetails = &shortcutDetailsJSON{
			TargetID:       f.ShortcutTargetID,
			TargetMimeType: f.ShortcutTargetMime,
		}
	}
	return out
}

// --- Parsing & Utility Helpers ---

type parsedContentRange struct {
	isStatusQuery bool
	start         int64
	end           int64
	total         int64 // -1 if "*"
}

func parseContentRange(header string) (parsedContentRange, error) {
	if !strings.HasPrefix(header, "bytes ") {
		return parsedContentRange{}, fmt.Errorf("invalid Content-Range %q", header)
	}
	rest := strings.TrimSpace(strings.TrimPrefix(header, "bytes "))
	rangePart, totalPart, ok := strings.Cut(rest, "/")
	if !ok {
		return parsedContentRange{}, fmt.Errorf("invalid Content-Range %q", header)
	}

	var total int64 = -1
	if totalPart != "*" {
		n, err := strconv.ParseInt(totalPart, 10, 64)
		if err != nil || n < 0 {
			return parsedContentRange{}, fmt.Errorf("invalid Content-Range total %q", totalPart)
		}
		total = n
	}

	if rangePart == "*" {
		return parsedContentRange{isStatusQuery: true, total: total}, nil
	}

	startStr, endStr, ok := strings.Cut(rangePart, "-")
	if !ok {
		return parsedContentRange{}, fmt.Errorf("invalid Content-Range span %q", rangePart)
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return parsedContentRange{}, fmt.Errorf("invalid Content-Range start %q", startStr)
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return parsedContentRange{}, fmt.Errorf("invalid Content-Range end %q", endStr)
	}
	return parsedContentRange{start: start, end: end, total: total}, nil
}

func parseMultipartUpload(r *http.Request) (*fileMetadataRequest, []byte, string, error) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return nil, nil, "", fmt.Errorf("invalid multipart Content-Type: %w", err)
	}
	if !strings.HasPrefix(mediaType, "multipart/") {
		return nil, nil, "", fmt.Errorf("expected multipart Content-Type, got %q", mediaType)
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, nil, "", errors.New("missing multipart boundary")
	}

	mr := multipart.NewReader(r.Body, boundary)

	// Part 1: JSON metadata
	metaPart, err := mr.NextPart()
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed reading metadata part: %w", err)
	}
	var meta fileMetadataRequest
	if err := decodeOptionalJSON(metaPart, &meta); err != nil {
		_ = metaPart.Close()
		return nil, nil, "", fmt.Errorf("invalid multipart metadata JSON: %w", err)
	}
	_ = metaPart.Close()

	// Part 2: Media bytes
	mediaPart, err := mr.NextPart()
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed reading media part: %w", err)
	}
	data, err := io.ReadAll(mediaPart)
	partMime := normalizeMime(mediaPart.Header.Get("Content-Type"))
	_ = mediaPart.Close()
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed reading media bytes: %w", err)
	}

	return &meta, data, partMime, nil
}

func decodeOptionalJSON(r io.Reader, dst any) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func applyParentChanges(parents []string, addCSV, removeCSV string) []string {
	removeSet := make(map[string]struct{})
	for _, p := range strings.Split(removeCSV, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			removeSet[p] = struct{}{}
		}
	}

	result := make([]string, 0, len(parents))
	for _, p := range parents {
		if _, drop := removeSet[p]; !drop {
			result = append(result, p)
		}
	}

	for _, p := range strings.Split(addCSV, ",") {
		p = strings.TrimSpace(p)
		if p != "" && !slices.Contains(result, p) {
			result = append(result, p)
		}
	}
	return result
}

func parseDriveTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid RFC3339 timestamp %q", s)
}

func nextModTime(prev time.Time) time.Time {
	now := time.Now().UTC().Truncate(time.Millisecond)
	if !now.After(prev) {
		return prev.Add(time.Millisecond)
	}
	return now
}

func isGoogleAppsMime(m string) bool {
	return strings.HasPrefix(m, googleAppsPrefix)
}

func isWorkspaceMime(m string) bool {
	return isGoogleAppsMime(m) && m != mimeFolder && m != mimeShortcut
}

func isBinaryMime(m string) bool {
	return !isGoogleAppsMime(m)
}

func normalizeMime(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return raw
	}
	return mediaType
}

func computeMD5(data []byte) string {
	return fmt.Sprintf("%x", md5.Sum(data))
}

func defaultWebViewLink(id, mimeType string) string {
	switch mimeType {
	case mimeFolder:
		return "https://drive.google.com/drive/folders/" + id
	case "application/vnd.google-apps.document":
		return "https://docs.google.com/document/d/" + id + "/edit"
	case "application/vnd.google-apps.spreadsheet":
		return "https://docs.google.com/spreadsheets/d/" + id + "/edit"
	case "application/vnd.google-apps.presentation":
		return "https://docs.google.com/presentation/d/" + id + "/edit"
	default:
		return "https://drive.google.com/file/d/" + id + "/view"
	}
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return slices.Clone(b)
}

func cloneExports(m map[string][]byte) map[string][]byte {
	if m == nil {
		return nil
	}
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = cloneBytes(v)
	}
	return out
}

func cloneFile(f *StoredFile) *StoredFile {
	if f == nil {
		return nil
	}
	cp := *f
	cp.Parents = slices.Clone(f.Parents)
	cp.Content = cloneBytes(f.Content)
	cp.Exports = cloneExports(f.Exports)
	return &cp
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, reason, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": message,
			"errors": []map[string]string{
				{
					"domain":  "global",
					"reason":  reason,
					"message": message,
				},
			},
		},
	})
}
