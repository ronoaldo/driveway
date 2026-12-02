package fakedrive

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type faultRule struct {
	Method     string `json:"method"`
	PathPrefix string `json:"pathPrefix"`
	Status     int    `json:"status"`
	RetryAfter string `json:"retryAfter,omitempty"`
	Count      int    `json:"count"`
	Message    string `json:"message,omitempty"`
	persistent bool
}

type adminAccountRequest struct {
	Email        string `json:"email"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

type adminResetRequest struct {
	Account string `json:"account"`
	All     bool   `json:"all"`
}

type adminCreateFileRequest struct {
	Account            string            `json:"account"`
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	ParentID           string            `json:"parentId"`
	Parents            []string          `json:"parents"`
	MimeType           string            `json:"mimeType"`
	Content            string            `json:"content"`
	ContentBase64      string            `json:"contentBase64"`
	Shared             bool              `json:"shared"`
	Trashed            bool              `json:"trashed"`
	ShortcutTargetID   string            `json:"shortcutTargetId"`
	ShortcutTargetMime string            `json:"shortcutTargetMime"`
	Exports            map[string]string `json:"exports"`
}

type adminPatchFileRequest struct {
	Name          string  `json:"name"`
	Content       *string `json:"content"`
	ContentBase64 *string `json:"contentBase64"`
	ExportMime    string  `json:"exportMime"`
	Trashed       *bool   `json:"trashed"`
	AddParents    string  `json:"addParents"`
	RemoveParents string  `json:"removeParents"`
}

type adminSeedRequest struct {
	Reset    bool                     `json:"reset"`
	Accounts []adminAccountRequest    `json:"accounts"`
	Files    []adminCreateFileRequest `json:"files"`
	Dir      string                   `json:"dir"`
	Account  string                   `json:"account"`
	ParentID string                   `json:"parentId"`
}

type adminFileState struct {
	ID              string               `json:"id"`
	Name            string               `json:"name"`
	MimeType        string               `json:"mimeType"`
	Parents         []string             `json:"parents,omitempty"`
	Size            int64                `json:"size"`
	MD5Checksum     string               `json:"md5Checksum,omitempty"`
	Version         int64                `json:"version"`
	ModifiedTime    string               `json:"modifiedTime,omitempty"`
	Trashed         bool                 `json:"trashed"`
	Shared          bool                 `json:"shared"`
	ShortcutDetails *shortcutDetailsJSON `json:"shortcutDetails,omitempty"`
	ExportMimes     []string             `json:"exportMimes,omitempty"`
}

func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	switch {
	case path == "/_admin/health":
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
			return
		}
		s.handleAdminHealth(w)

	case path == "/_admin/state":
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET required")
			return
		}
		s.handleAdminState(w, r)

	case path == "/_admin/accounts":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "POST required")
			return
		}
		s.handleAdminAccounts(w, r)

	case path == "/_admin/reset":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "POST required")
			return
		}
		s.handleAdminReset(w, r)

	case path == "/_admin/files":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "POST required")
			return
		}
		s.handleAdminCreateFile(w, r)

	case strings.HasPrefix(path, "/_admin/files/"):
		id := strings.TrimPrefix(path, "/_admin/files/")
		if id == "" || strings.Contains(id, "/") {
			writeAPIError(w, http.StatusNotFound, "notFound", "Not found")
			return
		}
		switch r.Method {
		case http.MethodPatch:
			s.handleAdminPatchFile(w, r, id)
		case http.MethodDelete:
			s.handleAdminDeleteFile(w, r, id)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "PATCH or DELETE required")
		}

	case path == "/_admin/seed":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "POST required")
			return
		}
		s.handleAdminSeed(w, r)

	case path == "/_admin/faults":
		switch r.Method {
		case http.MethodGet:
			s.handleAdminListFaults(w)
		case http.MethodPost:
			s.handleAdminAddFault(w, r)
		case http.MethodDelete:
			s.handleAdminClearFaults(w)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "GET, POST, or DELETE required")
		}

	default:
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Admin endpoint not found: %s", path))
	}
}

func (s *Server) handleAdminHealth(w http.ResponseWriter) {
	s.mu.RLock()
	accounts := make([]string, 0, len(s.accounts))
	for email := range s.accounts {
		accounts = append(accounts, email)
	}
	s.mu.RUnlock()
	sort.Strings(accounts)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": accounts,
	})
}

func (s *Server) handleAdminState(w http.ResponseWriter, r *http.Request) {
	email := normalizeEmail(r.URL.Query().Get("account"))

	s.mu.RLock()
	if email == "" {
		email = s.defaultAccount
	}
	acc, ok := s.accounts[email]
	if !ok {
		s.mu.RUnlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Account not found: %s", email))
		return
	}

	files := make([]adminFileState, 0, len(acc.fileOrder))
	for _, id := range acc.fileOrder {
		f, exists := acc.files[id]
		if !exists {
			continue
		}
		files = append(files, toAdminFileState(f))
	}
	changeCount := len(acc.changes)
	startPageToken := strconv.Itoa(changeCount + 1)

	faults := make([]faultRule, 0, len(s.faults))
	for _, rule := range s.faults {
		faults = append(faults, *rule)
	}
	s.mu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"account":        acc.email,
		"files":          files,
		"changeCount":    changeCount,
		"startPageToken": startPageToken,
		"activeFaults":   faults,
	})
}

func toAdminFileState(f *StoredFile) adminFileState {
	st := adminFileState{
		ID:       f.ID,
		Name:     f.Name,
		MimeType: f.MimeType,
		Parents:  slices.Clone(f.Parents),
		Size:     f.Size,
		Version:  f.Version,
		Trashed:  f.Trashed,
		Shared:   f.Shared,
	}
	if f.MD5Checksum != "" {
		st.MD5Checksum = f.MD5Checksum
	}
	if !f.ModifiedTime.IsZero() {
		st.ModifiedTime = f.ModifiedTime.UTC().Format(time.RFC3339Nano)
	}
	if f.ShortcutTargetID != "" || f.MimeType == mimeShortcut {
		st.ShortcutDetails = &shortcutDetailsJSON{
			TargetID:       f.ShortcutTargetID,
			TargetMimeType: f.ShortcutTargetMime,
		}
	}
	if len(f.Exports) > 0 {
		mimes := make([]string, 0, len(f.Exports))
		for m := range f.Exports {
			mimes = append(mimes, m)
		}
		sort.Strings(mimes)
		st.ExportMimes = mimes
	}
	return st
}

func (s *Server) handleAdminAccounts(w http.ResponseWriter, r *http.Request) {
	var req adminAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid JSON: %v", err))
		return
	}
	resp, err := s.registerAccountFromAdmin(req)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) registerAccountFromAdmin(req adminAccountRequest) (adminAccountRequest, error) {
	email := normalizeEmail(req.Email)
	if email == "" {
		return adminAccountRequest{}, fmt.Errorf("email is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	acc := s.ensureAccountLocked(email)
	accessTok := strings.TrimSpace(req.AccessToken)
	if accessTok == "" {
		accessTok = s.nextTokenLocked("fake-access-token")
	}
	refreshTok := strings.TrimSpace(req.RefreshToken)
	if refreshTok == "" {
		refreshTok = s.nextTokenLocked("fake-refresh-token")
	}

	s.accessTokens[accessTok] = acc.email
	s.refreshTokens[refreshTok] = acc.email
	if s.storage != nil {
		if err := s.storage.saveToken(accessTok, "access", acc.email); err != nil {
			return adminAccountRequest{}, err
		}
		if err := s.storage.saveToken(refreshTok, "refresh", acc.email); err != nil {
			return adminAccountRequest{}, err
		}
	}

	return adminAccountRequest{
		Email:        acc.email,
		AccessToken:  accessTok,
		RefreshToken: refreshTok,
	}, nil
}

func (s *Server) handleAdminReset(w http.ResponseWriter, r *http.Request) {
	var req adminResetRequest
	if err := decodeOptionalJSON(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid JSON: %v", err))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if req.All {
		if err := s.resetAllLocked(); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internalError", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	email := normalizeEmail(req.Account)
	if email == "" {
		email = s.defaultAccount
	}
	if _, ok := s.accounts[email]; !ok {
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Account not found: %s", email))
		return
	}

	acc, root := newAccountState(email)
	s.accounts[email] = acc
	if s.storage != nil {
		if err := s.storage.resetAccount(acc, root); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internalError", err.Error())
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) resetAllLocked() error {
	acc, root := newAccountState(s.defaultAccount)
	s.accounts = map[string]*accountState{
		s.defaultAccount: acc,
	}
	s.accessTokens = make(map[string]string)
	s.refreshTokens = make(map[string]string)
	s.authCodes = make(map[string]authCodeEntry)
	if s.storage != nil {
		return s.storage.resetAll(acc, root)
	}
	return nil
}

func (s *Server) handleAdminCreateFile(w http.ResponseWriter, r *http.Request) {
	var req adminCreateFileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid JSON: %v", err))
		return
	}

	s.mu.Lock()
	created, err := s.adminCreateFileLocked(&req)
	var snapshot *StoredFile
	if err == nil {
		snapshot = cloneFile(created)
	}
	s.mu.Unlock()

	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toDriveFileJSON(snapshot))
}

func (s *Server) adminCreateFileLocked(req *adminCreateFileRequest) (*StoredFile, error) {
	email := normalizeEmail(req.Account)
	if email == "" {
		email = s.defaultAccount
	}
	acc := s.ensureAccountLocked(email)

	var content []byte
	if req.ContentBase64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(req.ContentBase64)
		if err != nil {
			return nil, fmt.Errorf("invalid contentBase64: %w", err)
		}
		content = decoded
	} else if req.Content != "" {
		content = []byte(req.Content)
	}

	var exports map[string][]byte
	if len(req.Exports) > 0 {
		exports = make(map[string][]byte, len(req.Exports))
		for m, b64 := range req.Exports {
			decoded, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return nil, fmt.Errorf("invalid exports[%q] base64: %w", m, err)
			}
			exports[m] = decoded
		}
	}

	mimeType := strings.TrimSpace(req.MimeType)
	if mimeType == "" {
		if req.ShortcutTargetID != "" {
			mimeType = mimeShortcut
		} else {
			mimeType = "application/octet-stream"
		}
	}

	var parents []string
	if len(req.Parents) > 0 {
		parents = slices.Clone(req.Parents)
	} else if req.ParentID != "" {
		parents = []string{req.ParentID}
	} else if !req.Shared {
		parents = []string{"root"}
	}

	f := &StoredFile{
		ID:                 strings.TrimSpace(req.ID),
		Name:               req.Name,
		MimeType:           mimeType,
		Parents:            parents,
		Content:            content,
		Exports:            exports,
		Trashed:            req.Trashed,
		Shared:             req.Shared,
		ShortcutTargetID:   req.ShortcutTargetID,
		ShortcutTargetMime: req.ShortcutTargetMime,
	}
	return s.createFileLocked(acc, f), nil
}

func (s *Server) handleAdminPatchFile(w http.ResponseWriter, r *http.Request, id string) {
	var req adminPatchFileRequest
	if err := decodeOptionalJSON(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid JSON: %v", err))
		return
	}

	var newData []byte
	var hasContent bool
	if req.ContentBase64 != nil {
		decoded, err := base64.StdEncoding.DecodeString(*req.ContentBase64)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("invalid contentBase64: %v", err))
			return
		}
		newData = decoded
		hasContent = true
	} else if req.Content != nil {
		newData = []byte(*req.Content)
		hasContent = true
	}

	email := normalizeEmail(r.URL.Query().Get("account"))

	s.mu.Lock()
	if email == "" {
		email = s.defaultAccount
	}
	acc, ok := s.accounts[email]
	if !ok {
		s.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Account not found: %s", email))
		return
	}
	f, ok := acc.files[id]
	if !ok {
		s.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("File not found: %s", id))
		return
	}

	if hasContent {
		if req.ExportMime != "" {
			if f.Exports == nil {
				f.Exports = make(map[string][]byte)
			}
			f.Exports[req.ExportMime] = cloneBytes(newData)
			f.Content = cloneBytes(newData)
		} else {
			s.applyContentUpdateLocked(f, newData, "")
		}
	}

	metaReq := &fileMetadataRequest{
		Name:    req.Name,
		Trashed: req.Trashed,
	}
	if err := s.applyMetadataUpdateLocked(f, metaReq, req.AddParents, req.RemoveParents); err != nil {
		s.mu.Unlock()
		writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}

	chg := s.recordChangeLocked(acc, f.ID, f.ModifiedTime, false)
	if s.storage != nil {
		_ = s.storage.saveFileAndChange(acc, f, acc.nextID, &chg)
	}
	snapshot := cloneFile(f)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, toDriveFileJSON(snapshot))
}

func (s *Server) handleAdminDeleteFile(w http.ResponseWriter, r *http.Request, id string) {
	email := normalizeEmail(r.URL.Query().Get("account"))
	s.mu.Lock()
	if email == "" {
		email = s.defaultAccount
	}
	acc, ok := s.accounts[email]
	if !ok {
		s.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Account not found: %s", email))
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

type dirSeedEntry struct {
	relParent string
	relPath   string
	name      string
	isDir     bool
	mimeType  string
	content   []byte
}

func collectDirEntries(rootDir string) ([]dirSeedEntry, error) {
	info, err := os.Stat(rootDir)
	if err != nil {
		return nil, fmt.Errorf("stat seed dir %q: %w", rootDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("seed path %q is not a directory", rootDir)
	}

	var items []dirSeedEntry
	var walk func(absDir, relDir string) error
	walk = func(absDir, relDir string) error {
		entries, err := os.ReadDir(absDir)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			name := ent.Name()
			absPath := filepath.Join(absDir, name)
			relPath := name
			if relDir != "" {
				relPath = relDir + "/" + name
			}
			if ent.IsDir() {
				items = append(items, dirSeedEntry{
					relParent: relDir,
					relPath:   relPath,
					name:      name,
					isDir:     true,
					mimeType:  mimeFolder,
				})
				if err := walk(absPath, relPath); err != nil {
					return err
				}
				continue
			}
			if !ent.Type().IsRegular() {
				continue
			}
			data, err := os.ReadFile(absPath)
			if err != nil {
				return err
			}
			mt := normalizeMime(mime.TypeByExtension(filepath.Ext(name)))
			if mt == "" {
				mt = "application/octet-stream"
			}
			items = append(items, dirSeedEntry{
				relParent: relDir,
				name:      name,
				isDir:     false,
				mimeType:  mt,
				content:   data,
			})
		}
		return nil
	}
	if err := walk(rootDir, ""); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Server) handleAdminSeed(w http.ResponseWriter, r *http.Request) {
	var req adminSeedRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid JSON: %v", err))
		return
	}

	var dirItems []dirSeedEntry
	if req.Dir != "" {
		var err error
		dirItems, err = collectDirEntries(req.Dir)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
	}

	if req.Reset {
		s.mu.Lock()
		err := s.resetAllLocked()
		s.mu.Unlock()
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internalError", err.Error())
			return
		}
	}

	createdAccounts := make([]adminAccountRequest, 0, len(req.Accounts))
	for _, accReq := range req.Accounts {
		created, err := s.registerAccountFromAdmin(accReq)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		createdAccounts = append(createdAccounts, created)
	}

	createdFiles := make([]driveFileJSON, 0, len(req.Files)+len(dirItems))
	defaultTargetAccount := normalizeEmail(req.Account)

	s.mu.Lock()
	for _, fReq := range req.Files {
		if fReq.Account == "" && defaultTargetAccount != "" {
			fReq.Account = defaultTargetAccount
		}
		created, err := s.adminCreateFileLocked(&fReq)
		if err != nil {
			s.mu.Unlock()
			writeAPIError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		createdFiles = append(createdFiles, toDriveFileJSON(created))
	}

	if len(dirItems) > 0 {
		targetAcc := defaultTargetAccount
		if targetAcc == "" {
			targetAcc = s.defaultAccount
		}
		acc := s.ensureAccountLocked(targetAcc)
		rootParentID := strings.TrimSpace(req.ParentID)
		if rootParentID == "" {
			rootParentID = "root"
		}
		dirIDs := map[string]string{
			"": rootParentID,
		}
		for _, item := range dirItems {
			parentID := dirIDs[item.relParent]
			if parentID == "" {
				parentID = rootParentID
			}
			created := s.createFileLocked(acc, &StoredFile{
				Name:     item.name,
				MimeType: item.mimeType,
				Parents:  []string{parentID},
				Content:  cloneBytes(item.content),
			})
			if item.isDir {
				dirIDs[item.relPath] = created.ID
			}
			createdFiles = append(createdFiles, toDriveFileJSON(created))
		}
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": createdAccounts,
		"files":    createdFiles,
	})
}

func (s *Server) handleAdminListFaults(w http.ResponseWriter) {
	s.mu.RLock()
	faults := make([]faultRule, 0, len(s.faults))
	for _, rule := range s.faults {
		faults = append(faults, *rule)
	}
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{"faults": faults})
}

func (s *Server) handleAdminAddFault(w http.ResponseWriter, r *http.Request) {
	var rule faultRule
	if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid JSON: %v", err))
		return
	}
	if rule.Status < 100 || rule.Status > 599 {
		writeAPIError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid HTTP status: %d", rule.Status))
		return
	}
	rule.Method = strings.ToUpper(strings.TrimSpace(rule.Method))
	rule.persistent = rule.Count <= 0
	if rule.Message == "" {
		rule.Message = http.StatusText(rule.Status)
		if rule.Message == "" {
			rule.Message = "injected fault"
		}
	}

	s.mu.Lock()
	s.faults = append(s.faults, &rule)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, rule)
}

func (s *Server) handleAdminClearFaults(w http.ResponseWriter) {
	s.mu.Lock()
	s.faults = nil
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) checkAndApplyFault(w http.ResponseWriter, r *http.Request) bool {
	s.mu.Lock()
	var matched *faultRule
	matchedIdx := -1
	for i, rule := range s.faults {
		if rule.Method != "" && !strings.EqualFold(rule.Method, r.Method) {
			continue
		}
		if rule.PathPrefix != "" && !strings.HasPrefix(r.URL.Path, rule.PathPrefix) {
			continue
		}
		matched = &faultRule{
			Method:     rule.Method,
			PathPrefix: rule.PathPrefix,
			Status:     rule.Status,
			RetryAfter: rule.RetryAfter,
			Count:      rule.Count,
			Message:    rule.Message,
			persistent: rule.persistent,
		}
		matchedIdx = i
		break
	}
	if matched != nil && !matched.persistent {
		s.faults[matchedIdx].Count--
		if s.faults[matchedIdx].Count <= 0 {
			s.faults = slices.Delete(s.faults, matchedIdx, matchedIdx+1)
		}
	}
	s.mu.Unlock()

	if matched == nil {
		return false
	}
	if matched.RetryAfter != "" {
		w.Header().Set("Retry-After", matched.RetryAfter)
	}
	reason := "faultInjected"
	switch {
	case matched.Status == http.StatusTooManyRequests:
		reason = "rateLimitExceeded"
	case matched.Status >= 500:
		reason = "backendError"
	}
	writeAPIError(w, matched.Status, reason, matched.Message)
	return true
}
