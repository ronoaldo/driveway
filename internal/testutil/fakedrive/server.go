package fakedrive

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	mimeFolder               = "application/vnd.google-apps.folder"
	mimeShortcut             = "application/vnd.google-apps.shortcut"
	googleAppsPrefix         = "application/vnd.google-apps."
	defaultEmail             = "esposa@example.com"
	defaultPageSize          = 100
	defaultStorageQuotaLimit = int64(16106127360) // 15 GiB
)

// Options configures a fake Drive handler or server.
type Options struct {
	DataDir          string // empty = in-memory only; non-empty = SQLite + blobs on disk
	PublicURL        string // optional base URL for resumable upload Location header (fallback: request scheme+Host or httpServer.URL)
	DefaultAccount   string // default "esposa@example.com" when empty
	AutoApproveOAuth bool   // if true, GET /oauth/authorize immediately redirects with code
}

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

type authCodeEntry struct {
	account string
}

type accountState struct {
	email       string
	files       map[string]*StoredFile
	fileOrder   []string
	changes     []changeRecord
	sessions    map[string]*uploadSession
	patchCounts map[string]int
	nextID      int64
	nextSession int64
}

func newAccountState(email string) (*accountState, *StoredFile) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	acc := &accountState{
		email:       normalizeEmail(email),
		files:       make(map[string]*StoredFile),
		sessions:    make(map[string]*uploadSession),
		patchCounts: make(map[string]int),
	}
	root := &StoredFile{
		ID:           "root",
		Name:         "Meu Drive",
		MimeType:     mimeFolder,
		ModifiedTime: now,
		Version:      1,
		WebViewLink:  "https://drive.google.com/drive/my-drive",
	}
	acc.files[root.ID] = root
	acc.fileOrder = append(acc.fileOrder, root.ID)
	return acc, root
}

// Server is a thread-safe Google Drive API v3 and OAuth2 mock server.
type Server struct {
	mu               sync.RWMutex
	httpServer       *httptest.Server
	publicURL        string
	defaultAccount   string
	autoApproveOAuth bool
	requiredBearer   string
	accounts         map[string]*accountState
	accessTokens     map[string]string
	refreshTokens    map[string]string
	authCodes        map[string]authCodeEntry
	faults           []*faultRule
	storage          *diskStorage
	nextTokenSeq     int64
}

// NewHandler creates a fake Google Drive API v3 handler without starting an httptest.Server.
func NewHandler(opts Options) (*Server, error) {
	defEmail := normalizeEmail(opts.DefaultAccount)
	if defEmail == "" {
		defEmail = defaultEmail
	}

	s := &Server{
		publicURL:        strings.TrimRight(strings.TrimSpace(opts.PublicURL), "/"),
		defaultAccount:   defEmail,
		autoApproveOAuth: opts.AutoApproveOAuth,
		accounts:         make(map[string]*accountState),
		accessTokens:     make(map[string]string),
		refreshTokens:    make(map[string]string),
		authCodes:        make(map[string]authCodeEntry),
	}

	if opts.DataDir != "" {
		st, err := newDiskStorage(opts.DataDir)
		if err != nil {
			return nil, err
		}
		loaded, err := st.loadAll()
		if err != nil {
			_ = st.close()
			return nil, err
		}
		s.storage = st
		s.accounts = loaded.accounts
		s.accessTokens = loaded.accessTokens
		s.refreshTokens = loaded.refreshTokens

		// Ensure every loaded account has a root folder.
		for _, acc := range s.accounts {
			if _, ok := acc.files["root"]; !ok {
				_, root := newAccountState(acc.email)
				acc.files["root"] = root
				acc.fileOrder = append([]string{"root"}, acc.fileOrder...)
				if err := s.storage.saveFileAndChange(acc, root, 0, nil); err != nil {
					_ = st.close()
					return nil, err
				}
			}
		}
	}

	if _, ok := s.accounts[s.defaultAccount]; !ok {
		acc, root := newAccountState(s.defaultAccount)
		s.accounts[s.defaultAccount] = acc
		if s.storage != nil {
			if err := s.storage.saveFileAndChange(acc, root, 0, nil); err != nil {
				_ = s.storage.close()
				return nil, err
			}
		}
	}

	return s, nil
}

// NewServer creates and starts a new in-memory fake Google Drive API v3 server.
func NewServer() *Server {
	s, err := NewHandler(Options{})
	if err != nil {
		panic(fmt.Sprintf("fakedrive: NewHandler: %v", err))
	}
	s.httpServer = httptest.NewServer(s.Handler())
	return s
}

// Close shuts down the underlying httptest.Server (if started) and closes SQLite storage (if enabled).
func (s *Server) Close() {
	if s.httpServer != nil {
		s.httpServer.Close()
	}
	s.mu.Lock()
	st := s.storage
	s.storage = nil
	s.mu.Unlock()
	if st != nil {
		_ = st.close()
	}
}

// URL returns the base URL of the mock server (e.g. "http://127.0.0.1:12345"), or PublicURL if headless.
func (s *Server) URL() string {
	if s.httpServer != nil {
		return s.httpServer.URL
	}
	return s.publicURL
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serveHTTP(w, r)
}

// Handler returns the Server as an http.Handler.
func (s *Server) Handler() http.Handler {
	return s
}

func (s *Server) baseURLForRequest(r *http.Request) string {
	if s.publicURL != "" {
		return s.publicURL
	}
	if r != nil && r.Host != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		return scheme + "://" + r.Host
	}
	if s.httpServer != nil {
		return s.httpServer.URL
	}
	return ""
}

// SetAccountEmail sets the email of the default account returned by GET /drive/v3/about.
func (s *Server) SetAccountEmail(email string) {
	norm := normalizeEmail(email)
	if norm == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	oldEmail := s.defaultAccount
	if norm == oldEmail {
		return
	}

	if existing, ok := s.accounts[norm]; ok {
		existing.email = norm
		s.defaultAccount = norm
		return
	}

	acc, ok := s.accounts[oldEmail]
	if !ok {
		acc, _ = newAccountState(norm)
		s.accounts[norm] = acc
		s.defaultAccount = norm
		if s.storage != nil {
			_ = s.storage.saveFileAndChange(acc, acc.files["root"], 0, nil)
		}
		return
	}

	delete(s.accounts, oldEmail)
	acc.email = norm
	s.accounts[norm] = acc
	s.defaultAccount = norm

	for tok, em := range s.accessTokens {
		if em == oldEmail {
			s.accessTokens[tok] = norm
		}
	}
	for tok, em := range s.refreshTokens {
		if em == oldEmail {
			s.refreshTokens[tok] = norm
		}
	}
	for code, entry := range s.authCodes {
		if entry.account == oldEmail {
			entry.account = norm
			s.authCodes[code] = entry
		}
	}
	if s.storage != nil {
		_ = s.storage.renameAccount(oldEmail, norm)
	}
}

// EnsureAccount ensures an account exists (with a root folder) and optionally registers access/refresh tokens.
func (s *Server) EnsureAccount(email, accessToken, refreshToken string) {
	norm := normalizeEmail(email)
	if norm == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ensureAccountLocked(norm)
	if accessToken != "" {
		s.accessTokens[accessToken] = norm
		if s.storage != nil {
			_ = s.storage.saveToken(accessToken, "access", norm)
		}
	}
	if refreshToken != "" {
		s.refreshTokens[refreshToken] = norm
		if s.storage != nil {
			_ = s.storage.saveToken(refreshToken, "refresh", norm)
		}
	}
}

// SetRequiredBearer configures optional Bearer token enforcement for all Drive/upload endpoints.
// Passing an empty string disables auth enforcement.
func (s *Server) SetRequiredBearer(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requiredBearer = token
}

// AddFolder seeds a folder under parentID (or without parents if parentID is empty) in the default account.
func (s *Server) AddFolder(name, parentID string) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.defaultAccountStateLocked()
	var parents []string
	if parentID != "" {
		parents = []string{parentID}
	}
	f := s.createFileLocked(acc, &StoredFile{
		Name:     name,
		MimeType: mimeFolder,
		Parents:  parents,
	})
	return cloneFile(f)
}

// AddSharedFolder seeds a shared folder (Shared=true, no My Drive parent) in the default account.
func (s *Server) AddSharedFolder(name string) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.defaultAccountStateLocked()
	f := s.createFileLocked(acc, &StoredFile{
		Name:     name,
		MimeType: mimeFolder,
		Shared:   true,
	})
	return cloneFile(f)
}

// AddShortcut seeds a Google Drive shortcut pointing to targetID in the default account.
func (s *Server) AddShortcut(name, parentID, targetID, targetMime string) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.defaultAccountStateLocked()
	var parents []string
	if parentID != "" {
		parents = []string{parentID}
	}
	f := s.createFileLocked(acc, &StoredFile{
		Name:               name,
		MimeType:           mimeShortcut,
		Parents:            parents,
		ShortcutTargetID:   targetID,
		ShortcutTargetMime: targetMime,
	})
	return cloneFile(f)
}

// AddFile seeds a binary/regular file under parentID in the default account.
func (s *Server) AddFile(name, parentID, mimeType string, content []byte) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.defaultAccountStateLocked()
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	var parents []string
	if parentID != "" {
		parents = []string{parentID}
	}
	data := cloneBytes(content)
	f := s.createFileLocked(acc, &StoredFile{
		Name:     name,
		MimeType: mimeType,
		Parents:  parents,
		Content:  data,
	})
	return cloneFile(f)
}

// AddWorkspaceFile seeds a native Google Workspace file with pre-populated export formats in the default account.
func (s *Server) AddWorkspaceFile(name, parentID, workspaceMime string, exports map[string][]byte) *StoredFile {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.defaultAccountStateLocked()
	var parents []string
	if parentID != "" {
		parents = []string{parentID}
	}
	f := s.createFileLocked(acc, &StoredFile{
		Name:     name,
		MimeType: workspaceMime,
		Parents:  parents,
		Exports:  cloneExports(exports),
	})
	return cloneFile(f)
}

// UpdateFileRemote simulates a remote binary content edit on an existing file in the default account.
func (s *Server) UpdateFileRemote(id string, content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.defaultAccountStateLocked()
	f, ok := acc.files[id]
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
	chg := s.recordChangeLocked(acc, f.ID, f.ModifiedTime, false)
	if s.storage != nil {
		_ = s.storage.saveFileAndChange(acc, f, acc.nextID, &chg)
	}
}

// UpdateWorkspaceRemote simulates a remote edit on a Google Workspace document for exportMime in the default account.
func (s *Server) UpdateWorkspaceRemote(id string, exportMime string, content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.defaultAccountStateLocked()
	f, ok := acc.files[id]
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
	chg := s.recordChangeLocked(acc, f.ID, f.ModifiedTime, false)
	if s.storage != nil {
		_ = s.storage.saveFileAndChange(acc, f, acc.nextID, &chg)
	}
}

// TrashFileRemote marks a file as trashed and records a remote change in the default account.
func (s *Server) TrashFileRemote(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.defaultAccountStateLocked()
	f, ok := acc.files[id]
	if !ok {
		return
	}
	f.Trashed = true
	f.Version++
	f.ModifiedTime = nextModTime(f.ModifiedTime)
	chg := s.recordChangeLocked(acc, f.ID, f.ModifiedTime, false)
	if s.storage != nil {
		_ = s.storage.saveFileAndChange(acc, f, acc.nextID, &chg)
	}
}

// GetStoredFile returns a deep copy of the stored file with the given ID in the default account.
func (s *Server) GetStoredFile(id string) (*StoredFile, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	acc := s.accounts[s.defaultAccount]
	if acc == nil {
		return nil, false
	}
	f, ok := acc.files[id]
	if !ok {
		return nil, false
	}
	return cloneFile(f), true
}

// ListAllStoredFiles returns deep copies of all stored files in deterministic creation order in the default account.
func (s *Server) ListAllStoredFiles() []*StoredFile {
	s.mu.RLock()
	defer s.mu.RUnlock()

	acc := s.accounts[s.defaultAccount]
	if acc == nil {
		return nil
	}
	out := make([]*StoredFile, 0, len(acc.fileOrder))
	for _, id := range acc.fileOrder {
		if f, ok := acc.files[id]; ok {
			out = append(out, cloneFile(f))
		}
	}
	return out
}

// PatchCount returns the number of HTTP PATCH/update operations committed against file id in the default account.
func (s *Server) PatchCount(id string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	acc := s.accounts[s.defaultAccount]
	if acc == nil {
		return 0
	}
	return acc.patchCounts[id]
}

// --- Internal state helpers (caller must hold s.mu.Lock) ---

func (s *Server) defaultAccountStateLocked() *accountState {
	return s.ensureAccountLocked(s.defaultAccount)
}

func (s *Server) ensureAccountLocked(email string) *accountState {
	norm := normalizeEmail(email)
	if norm == "" {
		norm = s.defaultAccount
	}
	if acc, ok := s.accounts[norm]; ok {
		if _, hasRoot := acc.files["root"]; !hasRoot {
			_, root := newAccountState(norm)
			acc.files["root"] = root
			acc.fileOrder = append([]string{"root"}, acc.fileOrder...)
			if s.storage != nil {
				_ = s.storage.saveFileAndChange(acc, root, 0, nil)
			}
		}
		return acc
	}
	acc, root := newAccountState(norm)
	s.accounts[norm] = acc
	if s.storage != nil {
		_ = s.storage.saveFileAndChange(acc, root, 0, nil)
	}
	return acc
}

func (s *Server) createFileLocked(acc *accountState, f *StoredFile) *StoredFile {
	acc.nextID++
	if f.ID == "" {
		f.ID = fmt.Sprintf("file-%d", acc.nextID)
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

	acc.files[f.ID] = f
	acc.fileOrder = append(acc.fileOrder, f.ID)
	chg := s.recordChangeLocked(acc, f.ID, f.ModifiedTime, false)
	if s.storage != nil {
		_ = s.storage.saveFileAndChange(acc, f, acc.nextID, &chg)
	}
	return f
}

func (s *Server) recordChangeLocked(acc *accountState, fileID string, at time.Time, removed bool) changeRecord {
	rec := changeRecord{
		fileID:  fileID,
		time:    at,
		removed: removed,
	}
	acc.changes = append(acc.changes, rec)
	return rec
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

func (s *Server) nextTokenLocked(prefix string) string {
	s.nextTokenSeq++
	return fmt.Sprintf("%s-%d-%s", prefix, s.nextTokenSeq, randomHex(4))
}

func (s *Server) issueAccessTokenLocked(accountEmail string) string {
	if s.requiredBearer != "" && accountEmail == s.defaultAccount {
		return s.requiredBearer
	}
	tok := s.nextTokenLocked("fake-access-token")
	s.accessTokens[tok] = accountEmail
	if s.storage != nil {
		_ = s.storage.saveToken(tok, "access", accountEmail)
	}
	return tok
}

// --- HTTP Routing & Handlers ---

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	if strings.HasPrefix(path, "/_admin/") || path == "/_admin" {
		s.serveAdmin(w, r)
		return
	}

	if path == "/oauth/authorize" {
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
			return
		}
		s.handleOAuthAuthorize(w, r)
		return
	}

	if path == "/oauth/token" {
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "POST required")
			return
		}
		s.handleOAuthToken(w, r)
		return
	}

	accountEmail, ok := s.authenticateRequest(r)
	if !ok {
		writeAPIError(w, http.StatusUnauthorized, "authError", "Invalid Credentials")
		return
	}

	if s.checkAndApplyFault(w, r) {
		return
	}

	switch {
	case path == "/drive/v3/about":
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
			return
		}
		s.handleAbout(w, r, accountEmail)

	case path == "/drive/v3/changes/startPageToken":
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
			return
		}
		s.handleChangesStartPageToken(w, r, accountEmail)

	case path == "/drive/v3/changes":
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
			return
		}
		s.handleChangesList(w, r, accountEmail)

	case path == "/drive/v3/files":
		switch r.Method {
		case http.MethodGet:
			s.handleFilesList(w, r, accountEmail)
		case http.MethodPost:
			s.handleFilesCreateMetadata(w, r, accountEmail)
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
			s.handleFileExport(w, r, accountEmail, id)
			return
		}
		if rest == "" || strings.Contains(rest, "/") {
			writeAPIError(w, http.StatusNotFound, "notFound", "Not found")
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.handleFileGet(w, r, accountEmail, rest)
		case http.MethodPatch:
			s.handleFilePatchMetadata(w, r, accountEmail, rest)
		case http.MethodDelete:
			s.handleFileDelete(w, r, accountEmail, rest)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "unsupported method")
		}

	case path == "/upload/drive/v3/files":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "POST required")
			return
		}
		s.handleUploadCreate(w, r, accountEmail)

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
		s.handleUploadUpdate(w, r, accountEmail, id)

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
		s.handleUploadSessionPut(w, r, accountEmail, sid)

	default:
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Endpoint not found: %s", path))
	}
}

func (s *Server) authenticateRequest(r *http.Request) (string, bool) {
	tok := extractBearerToken(r)

	s.mu.RLock()
	defer s.mu.RUnlock()

	if tok != "" {
		if email, ok := s.accessTokens[tok]; ok {
			return email, true
		}
		if s.requiredBearer != "" {
			if tok == s.requiredBearer {
				return s.defaultAccount, true
			}
			return "", false
		}
		return s.defaultAccount, true
	}

	if s.requiredBearer != "" {
		return "", false
	}
	return s.defaultAccount, true
}

func extractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

type oauthAccountChoice struct {
	Email string
	Href  string
}

var oauthChooserTmpl = template.Must(template.New("oauthChooser").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Fake Drive - Choose Account</title>
<style>
  body { font-family: system-ui, -apple-system, sans-serif; background: #f5f6f8; color: #1f2937; margin: 0; padding: 2rem; }
  .card { max-width: 420px; margin: 2rem auto; background: #ffffff; border: 1px solid #e5e7eb; border-radius: 10px; padding: 1.5rem; box-shadow: 0 2px 8px rgba(0, 0, 0, 0.06); }
  h1 { font-size: 1.15rem; margin: 0 0 0.5rem 0; }
  p { font-size: 0.9rem; color: #4b5563; margin: 0 0 1rem 0; }
  .accounts { display: flex; flex-direction: column; gap: 0.5rem; }
  .account-link { display: block; padding: 0.75rem 1rem; border: 1px solid #d1d5db; border-radius: 8px; text-decoration: none; color: #111827; font-weight: 500; background: #f9fafb; }
  .account-link:hover { background: #eef2ff; border-color: #6366f1; }
</style>
</head>
<body>
  <div class="card">
    <h1>Sign in to Fake Drive</h1>
    <p>Choose an account to authorize access:</p>
    <div class="accounts">
      {{range .Accounts}}
      <a class="account-link" href="{{.Href}}">{{.Email}}</a>
      {{end}}
    </div>
  </div>
</body>
</html>
`))

func (s *Server) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	if redirectURI == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid", "Missing required parameter: redirect_uri")
		return
	}
	parsedRedirect, err := url.Parse(redirectURI)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid redirect_uri: %v", err))
		return
	}

	state := q.Get("state")
	account := normalizeEmail(q.Get("account"))
	approve := q.Get("approve") == "1"

	if s.autoApproveOAuth || account != "" || approve {
		targetAccount := account
		if targetAccount == "" {
			targetAccount = s.defaultAccount
		}

		s.mu.Lock()
		acc := s.ensureAccountLocked(targetAccount)
		code := s.nextTokenLocked("fake-auth-code")
		s.authCodes[code] = authCodeEntry{account: acc.email}
		s.mu.Unlock()

		rq := parsedRedirect.Query()
		rq.Set("code", code)
		if state != "" {
			rq.Set("state", state)
		}
		parsedRedirect.RawQuery = rq.Encode()
		http.Redirect(w, r, parsedRedirect.String(), http.StatusFound)
		return
	}

	s.mu.RLock()
	emails := make([]string, 0, len(s.accounts))
	for em := range s.accounts {
		emails = append(emails, em)
	}
	s.mu.RUnlock()
	sort.Strings(emails)

	choices := make([]oauthAccountChoice, 0, len(emails))
	for _, em := range emails {
		params := url.Values{}
		params.Set("redirect_uri", redirectURI)
		if state != "" {
			params.Set("state", state)
		}
		params.Set("account", em)
		params.Set("approve", "1")
		choices = append(choices, oauthAccountChoice{
			Email: em,
			Href:  "/oauth/authorize?" + params.Encode(),
		})
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = oauthChooserTmpl.Execute(w, struct {
		Accounts []oauthAccountChoice
	}{
		Accounts: choices,
	})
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

	switch grantType {
	case "authorization_code":
		if code == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_grant",
				"error_description": "missing authorization code",
			})
			return
		}
		s.mu.Lock()
		targetEmail := s.defaultAccount
		if entry, ok := s.authCodes[code]; ok {
			targetEmail = entry.account
			delete(s.authCodes, code)
		}
		acc := s.ensureAccountLocked(targetEmail)
		accessToken := s.issueAccessTokenLocked(acc.email)
		newRefreshToken := s.nextTokenLocked("fake-refresh-token")
		s.refreshTokens[newRefreshToken] = acc.email
		if s.storage != nil {
			_ = s.storage.saveToken(newRefreshToken, "refresh", acc.email)
		}
		s.mu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"access_token":  accessToken,
			"refresh_token": newRefreshToken,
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
		s.mu.Lock()
		targetEmail := s.defaultAccount
		if em, ok := s.refreshTokens[refreshToken]; ok {
			targetEmail = em
		}
		acc := s.ensureAccountLocked(targetEmail)
		accessToken := s.issueAccessTokenLocked(acc.email)
		s.mu.Unlock()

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

func (s *Server) handleAbout(w http.ResponseWriter, _ *http.Request, accountEmail string) {
	s.mu.RLock()
	acc := s.accounts[accountEmail]
	email := accountEmail
	var usageInDrive, usageInDriveTrash int64
	if acc != nil {
		email = acc.email
		for _, f := range acc.files {
			if f.MimeType == mimeFolder || f.MimeType == mimeShortcut {
				continue
			}
			sz := f.Size
			if sz == 0 && len(f.Content) > 0 {
				sz = int64(len(f.Content))
			}
			if f.Trashed {
				usageInDriveTrash += sz
			} else {
				usageInDrive += sz
			}
		}
	}
	s.mu.RUnlock()

	usage := usageInDrive + usageInDriveTrash

	writeJSON(w, http.StatusOK, map[string]any{
		"kind": "drive#about",
		"user": map[string]any{
			"kind":         "drive#user",
			"displayName":  "Fake Drive User",
			"emailAddress": email,
		},
		"storageQuota": map[string]any{
			"limit":             strconv.FormatInt(defaultStorageQuotaLimit, 10),
			"usage":             strconv.FormatInt(usage, 10),
			"usageInDrive":      strconv.FormatInt(usageInDrive, 10),
			"usageInDriveTrash": strconv.FormatInt(usageInDriveTrash, 10),
		},
	})
}

func (s *Server) handleFilesList(w http.ResponseWriter, r *http.Request, accountEmail string) {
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
	acc := s.accounts[accountEmail]
	matched := make([]driveFileJSON, 0)
	if acc != nil {
		for _, id := range acc.fileOrder {
			if id == "root" {
				continue
			}
			f, ok := acc.files[id]
			if !ok {
				continue
			}
			if matcher(f) {
				matched = append(matched, toDriveFileJSON(f))
			}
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

func (s *Server) handleFileGet(w http.ResponseWriter, r *http.Request, accountEmail, id string) {
	s.mu.RLock()
	acc := s.accounts[accountEmail]
	var f *StoredFile
	var ok bool
	if acc != nil {
		f, ok = acc.files[id]
	}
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

func (s *Server) handleFileExport(w http.ResponseWriter, r *http.Request, accountEmail, id string) {
	exportMime := r.URL.Query().Get("mimeType")
	if exportMime == "" {
		writeAPIError(w, http.StatusBadRequest, "required", "Missing required parameter: mimeType")
		return
	}

	s.mu.RLock()
	acc := s.accounts[accountEmail]
	var f *StoredFile
	var ok bool
	if acc != nil {
		f, ok = acc.files[id]
	}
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

func (s *Server) handleFilesCreateMetadata(w http.ResponseWriter, r *http.Request, accountEmail string) {
	var req fileMetadataRequest
	if err := decodeOptionalJSON(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid metadata JSON: %v", err))
		return
	}

	f, err := s.createFromMetadataAndContent(accountEmail, &req, nil, "")
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toDriveFileJSON(f))
}

func (s *Server) handleFilePatchMetadata(w http.ResponseWriter, r *http.Request, accountEmail, id string) {
	var req fileMetadataRequest
	if err := decodeOptionalJSON(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid metadata JSON: %v", err))
		return
	}

	q := r.URL.Query()
	addParents := q.Get("addParents")
	removeParents := q.Get("removeParents")

	s.mu.Lock()
	acc := s.ensureAccountLocked(accountEmail)
	f, ok := acc.files[id]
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
	acc.patchCounts[id]++
	chg := s.recordChangeLocked(acc, f.ID, f.ModifiedTime, false)
	if s.storage != nil {
		_ = s.storage.saveFileAndChange(acc, f, acc.nextID, &chg)
	}
	snapshot := cloneFile(f)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, toDriveFileJSON(snapshot))
}

func (s *Server) handleFileDelete(w http.ResponseWriter, _ *http.Request, accountEmail, id string) {
	s.mu.Lock()
	acc := s.accounts[accountEmail]
	if acc == nil {
		s.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("File not found: %s", id))
		return
	}
	if _, ok := acc.files[id]; !ok {
		s.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("File not found: %s", id))
		return
	}
	delete(acc.files, id)
	acc.fileOrder = slices.DeleteFunc(acc.fileOrder, func(sID string) bool { return sID == id })
	chg := s.recordChangeLocked(acc, id, time.Now().UTC().Truncate(time.Millisecond), true)
	if s.storage != nil {
		_ = s.storage.deleteFileAndChange(acc.email, id, &chg)
	}
	s.mu.Unlock()

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUploadCreate(w http.ResponseWriter, r *http.Request, accountEmail string) {
	uploadType := r.URL.Query().Get("uploadType")
	switch uploadType {
	case "multipart":
		req, data, partMime, err := parseMultipartUpload(r)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		f, err := s.createFromMetadataAndContent(accountEmail, req, data, partMime)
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
		f, err := s.createFromMetadataAndContent(accountEmail, req, data, contentMime)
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
		acc := s.ensureAccountLocked(accountEmail)
		acc.nextSession++
		sid := fmt.Sprintf("sess-%s-%d", accountSlug(acc.email), acc.nextSession)
		acc.sessions[sid] = &uploadSession{
			id:          sid,
			isUpdate:    false,
			metadata:    req,
			contentType: normalizeMime(r.Header.Get("X-Upload-Content-Type")),
			totalSize:   totalSize,
		}
		if s.storage != nil {
			_ = s.storage.saveAccount(acc)
		}
		s.mu.Unlock()

		w.Header().Set("Location", s.baseURLForRequest(r)+"/upload/session/"+sid)
		w.WriteHeader(http.StatusOK)

	default:
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Unsupported uploadType: %q", uploadType))
	}
}

func (s *Server) handleUploadUpdate(w http.ResponseWriter, r *http.Request, accountEmail, id string) {
	s.mu.RLock()
	acc := s.accounts[accountEmail]
	var exists bool
	if acc != nil {
		_, exists = acc.files[id]
	}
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
		snapshot, status, err := s.commitUpdate(accountEmail, id, req, data, contentMime, addParents, removeParents)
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
		snapshot, status, err := s.commitUpdate(accountEmail, id, nil, data, contentMime, addParents, removeParents)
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
		acc := s.ensureAccountLocked(accountEmail)
		acc.nextSession++
		sid := fmt.Sprintf("sess-%s-%d", accountSlug(acc.email), acc.nextSession)
		acc.sessions[sid] = &uploadSession{
			id:            sid,
			isUpdate:      true,
			targetFileID:  id,
			metadata:      req,
			contentType:   normalizeMime(r.Header.Get("X-Upload-Content-Type")),
			totalSize:     totalSize,
			addParents:    addParents,
			removeParents: removeParents,
		}
		if s.storage != nil {
			_ = s.storage.saveAccount(acc)
		}
		s.mu.Unlock()

		w.Header().Set("Location", s.baseURLForRequest(r)+"/upload/session/"+sid)
		w.WriteHeader(http.StatusOK)

	default:
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Unsupported uploadType: %q", uploadType))
	}
}

func (s *Server) handleUploadSessionPut(w http.ResponseWriter, r *http.Request, accountEmail, sid string) {
	chunk, err := io.ReadAll(r.Body)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Failed to read upload body: %v", err))
		return
	}

	reqContentType := normalizeMime(r.Header.Get("Content-Type"))
	contentRangeHeader := strings.TrimSpace(r.Header.Get("Content-Range"))

	s.mu.Lock()
	acc := s.accounts[accountEmail]
	var sess *uploadSession
	var ok bool
	if acc != nil {
		sess, ok = acc.sessions[sid]
	}
	// If PUT to session URI didn't carry a Bearer token, resolve session owner if unique.
	if !ok && extractBearerToken(r) == "" {
		for _, candidate := range s.accounts {
			if cs, found := candidate.sessions[sid]; found {
				acc = candidate
				sess = cs
				ok = true
				break
			}
		}
	}
	if !ok {
		s.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Upload session not found: %s", sid))
		return
	}
	resolvedEmail := acc.email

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
	delete(acc.sessions, sid)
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
		snapshot, status, err := s.commitUpdate(resolvedEmail, targetID, &meta, data, contentMime, addParents, removeParents)
		if err != nil {
			writeAPIError(w, status, "invalid", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, toDriveFileJSON(snapshot))
		return
	}

	f, err := s.createFromMetadataAndContent(resolvedEmail, &meta, data, contentMime)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toDriveFileJSON(f))
}

func (s *Server) createFromMetadataAndContent(accountEmail string, req *fileMetadataRequest, data []byte, contentMime string) (*StoredFile, error) {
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
	acc := s.ensureAccountLocked(accountEmail)
	created := s.createFileLocked(acc, f)
	snapshot := cloneFile(created)
	s.mu.Unlock()
	return snapshot, nil
}

func (s *Server) commitUpdate(accountEmail, id string, req *fileMetadataRequest, data []byte, contentMime, addParents, removeParents string) (*StoredFile, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.accounts[accountEmail]
	if acc == nil {
		return nil, http.StatusNotFound, fmt.Errorf("File not found: %s", id)
	}
	f, ok := acc.files[id]
	if !ok {
		return nil, http.StatusNotFound, fmt.Errorf("File not found: %s", id)
	}
	s.applyContentUpdateLocked(f, data, contentMime)
	if err := s.applyMetadataUpdateLocked(f, req, addParents, removeParents); err != nil {
		return nil, http.StatusBadRequest, err
	}
	acc.patchCounts[id]++
	chg := s.recordChangeLocked(acc, f.ID, f.ModifiedTime, false)
	if s.storage != nil {
		_ = s.storage.saveFileAndChange(acc, f, acc.nextID, &chg)
	}
	return cloneFile(f), http.StatusOK, nil
}

func (s *Server) handleChangesStartPageToken(w http.ResponseWriter, _ *http.Request, accountEmail string) {
	s.mu.RLock()
	acc := s.accounts[accountEmail]
	n := 0
	if acc != nil {
		n = len(acc.changes)
	}
	token := strconv.Itoa(n + 1)
	s.mu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]string{
		"kind":           "drive#startPageToken",
		"startPageToken": token,
	})
}

func (s *Server) handleChangesList(w http.ResponseWriter, r *http.Request, accountEmail string) {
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
	acc := s.accounts[accountEmail]
	var changes []changeRecord
	if acc != nil {
		changes = acc.changes
	}
	totalChanges := len(changes)
	startIdx := tokenNum - 1
	if startIdx > totalChanges {
		startIdx = totalChanges
	}
	endIdx := min(startIdx+pageSize, totalChanges)

	out := make([]driveChangeJSON, 0, endIdx-startIdx)
	for _, rec := range changes[startIdx:endIdx] {
		item := driveChangeJSON{
			Kind:       "drive#change",
			Type:       "file",
			ChangeType: "file",
			Time:       rec.time.UTC().Format(time.RFC3339Nano),
			Removed:    rec.removed,
			FileID:     rec.fileID,
		}
		if !rec.removed && acc != nil {
			if f, ok := acc.files[rec.fileID]; ok {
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

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func randomHex(numBytes int) string {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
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
