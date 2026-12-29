//go:build qa

package e2e_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/auth"
	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/daemon"
	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/ipc"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

const (
	qaDefaultAccount = "qa1@example.com"
	qaWebUIToken     = "qa-test-token"
)

type qaAccountCreds struct {
	Email        string `json:"email"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

type qaFaultRule struct {
	Method     string `json:"method"`
	PathPrefix string `json:"pathPrefix"`
	Status     int    `json:"status"`
	RetryAfter string `json:"retryAfter,omitempty"`
	Count      int    `json:"count"`
	Message    string `json:"message,omitempty"`
}

type qaAdminFile struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MimeType     string   `json:"mimeType"`
	Parents      []string `json:"parents"`
	Size         int64    `json:"size"`
	MD5Checksum  string   `json:"md5Checksum"`
	Version      int64    `json:"version"`
	ModifiedTime string   `json:"modifiedTime"`
	Trashed      bool     `json:"trashed"`
	Shared       bool     `json:"shared"`
	ExportMimes  []string `json:"exportMimes"`
}

type qaAdminState struct {
	Account        string        `json:"account"`
	Files          []qaAdminFile `json:"files"`
	ChangeCount    int           `json:"changeCount"`
	StartPageToken string        `json:"startPageToken"`
	ActiveFaults   []qaFaultRule `json:"activeFaults"`
}

type qaCreateFileReq struct {
	Account       string            `json:"account,omitempty"`
	Name          string            `json:"name"`
	ParentID      string            `json:"parentId,omitempty"`
	MimeType      string            `json:"mimeType,omitempty"`
	Content       string            `json:"content,omitempty"`
	ContentBase64 string            `json:"contentBase64,omitempty"`
	Shared        bool              `json:"shared,omitempty"`
	Exports       map[string]string `json:"exports,omitempty"`
}

type qaPatchFileReq struct {
	Name          string  `json:"name,omitempty"`
	Content       *string `json:"content,omitempty"`
	ContentBase64 *string `json:"contentBase64,omitempty"`
	ExportMime    string  `json:"exportMime,omitempty"`
	Trashed       *bool   `json:"trashed,omitempty"`
}

type qaDriveFileResp struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	MimeType string   `json:"mimeType"`
	Parents  []string `json:"parents"`
}

type qaHarnessOptions struct {
	DefaultAccount    string
	ExtraAccounts     []string
	SkipPreauth       bool
	MultiAccountInCfg bool
	ModifyConfig      func(*model.Config)
}

type qaHarness struct {
	t          *testing.T
	external   bool
	emuURL     string
	emuDataDir string
	emuSrv     *fakedrive.Server
	emuHTTP    *http.Server

	syncDir    string
	trashHome  string
	paths      config.Paths
	daemon     *daemon.Daemon
	ipcClient  *ipc.Client
	daemonStop context.CancelFunc
	daemonErr  <-chan error

	webUIURL   string
	webUIToken string
	webClient  *http.Client

	account string
	tokens  map[string]qaAccountCreds
	httpCli *http.Client
}

func isQAExternalMode() bool {
	return strings.TrimSpace(os.Getenv("QA_EMULATOR_URL")) != ""
}

func newQAHarness(t *testing.T, opts qaHarnessOptions) *qaHarness {
	t.Helper()

	if opts.DefaultAccount == "" {
		opts.DefaultAccount = qaDefaultAccount
	}

	h := &qaHarness{
		t:       t,
		tokens:  make(map[string]qaAccountCreds),
		httpCli: &http.Client{Timeout: 10 * time.Second},
	}

	if extURL := strings.TrimSpace(os.Getenv("QA_EMULATOR_URL")); extURL != "" {
		extSyncDir := strings.TrimSpace(os.Getenv("QA_SYNC_DIR"))
		if extSyncDir == "" {
			t.Fatalf("QA_EMULATOR_URL is set (%q) but QA_SYNC_DIR is empty", extURL)
		}
		h.external = true
		h.emuURL = strings.TrimRight(extURL, "/")
		h.syncDir = extSyncDir
		h.webUIURL = strings.TrimRight(strings.TrimSpace(os.Getenv("QA_WEBUI_URL")), "/")
		h.webUIToken = strings.TrimSpace(os.Getenv("QA_WEBUI_TOKEN"))

		h.waitEmulatorHealthy()
		h.adminClearFaults()
		h.adminReset(true, "")
		st := h.adminState("")
		h.account = st.Account
		if h.account == "" {
			h.account = qaDefaultAccount
		}
		h.cleanupExternalSyncDir()
		if h.webUIURL != "" && h.webUIToken != "" {
			h.webClient = h.newAuthenticatedWebClient(h.webUIURL, h.webUIToken)
		}
		h.triggerSync()
		return h
	}

	base := t.TempDir()
	h.emuDataDir = filepath.Join(base, "emulator-data")
	h.syncDir = filepath.Join(base, "sync")
	h.trashHome = filepath.Join(base, "trash")
	cfgDir := filepath.Join(base, "config", "driveway")
	dataDir := filepath.Join(base, "data", "driveway")
	runDir := filepath.Join(base, "run", "driveway")

	h.paths = config.Paths{
		ConfigDir:       cfgDir,
		DataDir:         dataDir,
		RuntimeDir:      runDir,
		ConfigFile:      filepath.Join(cfgDir, "config.json"),
		TokenFile:       filepath.Join(cfgDir, "token.json"),
		CredentialsFile: filepath.Join(cfgDir, "credentials.json"),
		DBFile:          filepath.Join(dataDir, "state.db"),
		SocketFile:      filepath.Join(runDir, "driveway.sock"),
	}

	if err := os.MkdirAll(h.syncDir, 0o755); err != nil {
		t.Fatalf("mkdir syncDir: %v", err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir cfgDir: %v", err)
	}

	h.account = opts.DefaultAccount
	h.startEmulator()
	t.Cleanup(h.stopEmulator)

	allAccounts := append([]string{opts.DefaultAccount}, opts.ExtraAccounts...)
	for i, email := range allAccounts {
		slug := config.AccountIDForEmail(email)
		creds := h.adminRegisterAccount(email, fmt.Sprintf("qa-access-%d-%s", i+1, slug), fmt.Sprintf("qa-refresh-%d-%s", i+1, slug))
		h.tokens[email] = creds
	}

	rawCreds := fmt.Sprintf(`{
  "installed": {
    "client_id": "qa-client-id",
    "client_secret": "qa-client-secret",
    "auth_uri": "%s/oauth/authorize",
    "token_uri": "%s/oauth/token",
    "redirect_uris": ["http://127.0.0.1"]
  }
}`, h.emuURL, h.emuURL)
	if _, err := auth.SaveCredentials(h.paths.CredentialsFile, []byte(rawCreds)); err != nil {
		t.Fatalf("save credentials.json: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.LocalRoot = h.syncDir
	cfg.CredentialsPath = h.paths.CredentialsFile
	cfg.SyncAllMyDrive = true
	cfg.PollIntervalSec = 5
	cfg.FullScanIntervalMin = 1
	cfg.WorkspaceMode = model.WorkspaceDownloadOnly
	cfg.ExportFormat = model.FormatODF
	cfg.DesktopNotify = false

	if !opts.SkipPreauth {
		if opts.MultiAccountInCfg || len(opts.ExtraAccounts) > 0 {
			for _, email := range allAccounts {
				acctID := config.AccountIDForEmail(email)
				tok := h.tokens[email]
				if err := auth.SaveToken(h.paths.AccountTokenFile(acctID), &auth.Token{
					AccessToken:  tok.AccessToken,
					RefreshToken: tok.RefreshToken,
					TokenType:    "Bearer",
					Expiry:       time.Now().Add(time.Hour),
				}); err != nil {
					t.Fatalf("save account token for %s: %v", email, err)
				}
				cfg.Accounts = append(cfg.Accounts, model.AccountConfig{
					ID:             acctID,
					Email:          email,
					SyncAllMyDrive: true,
				})
			}
		} else {
			tok := h.tokens[opts.DefaultAccount]
			if err := auth.SaveToken(h.paths.TokenFile, &auth.Token{
				AccessToken:  tok.AccessToken,
				RefreshToken: tok.RefreshToken,
				TokenType:    "Bearer",
				Expiry:       time.Now().Add(time.Hour),
			}); err != nil {
				t.Fatalf("save token.json: %v", err)
			}
		}
	}

	if opts.ModifyConfig != nil {
		opts.ModifyConfig(&cfg)
	}
	if err := config.Save(h.paths.ConfigFile, cfg); err != nil {
		t.Fatalf("save config.json: %v", err)
	}

	h.startDaemon()
	return h
}

func (h *qaHarness) startEmulator() {
	h.t.Helper()
	if h.emuHTTP != nil {
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		h.t.Fatalf("listen emulator: %v", err)
	}
	pubURL := "http://" + ln.Addr().String()
	srv, err := fakedrive.NewHandler(fakedrive.Options{
		DataDir:          h.emuDataDir,
		PublicURL:        pubURL,
		DefaultAccount:   h.account,
		AutoApproveOAuth: true,
	})
	if err != nil {
		_ = ln.Close()
		h.t.Fatalf("fakedrive.NewHandler: %v", err)
	}
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = httpSrv.Serve(ln)
	}()

	h.emuSrv = srv
	h.emuHTTP = httpSrv
	h.emuURL = pubURL
}

func (h *qaHarness) stopEmulator() {
	if h.emuHTTP != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = h.emuHTTP.Shutdown(ctx)
		cancel()
		h.emuHTTP = nil
	}
	if h.emuSrv != nil {
		h.emuSrv.Close()
		h.emuSrv = nil
	}
}

func (h *qaHarness) startDaemon() {
	h.t.Helper()

	d, err := daemon.New(daemon.Options{
		Paths:                     h.paths,
		ExecPath:                  "/usr/local/bin/driveway",
		DriveBaseURL:              h.emuURL + "/drive/v3",
		DriveUploadURL:            h.emuURL + "/upload/drive/v3",
		WebUIAddr:                 "127.0.0.1:0",
		WebUIToken:                qaWebUIToken,
		TrashDataHome:             h.trashHome,
		Debounce:                  100 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	if err != nil {
		h.t.Fatalf("daemon.New: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Start(runCtx)
	}()

	select {
	case <-d.Ready():
	case err := <-errCh:
		cancel()
		h.t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		h.t.Fatalf("timed out waiting for daemon Ready()")
	}

	h.daemon = d
	h.ipcClient = ipc.NewClient(d.SocketPath())
	h.daemonStop = cancel
	h.daemonErr = errCh
	h.webUIToken = d.WebUIToken()
	parsed, err := url.Parse(d.WebUIURL())
	if err != nil {
		h.t.Fatalf("parse WebUIURL %q: %v", d.WebUIURL(), err)
	}
	h.webUIURL = parsed.Scheme + "://" + parsed.Host

	h.t.Cleanup(func() {
		_ = h.ipcClient.Close()
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				h.t.Errorf("daemon exited with unexpected error: %v", err)
			}
		case <-time.After(10 * time.Second):
			h.t.Errorf("timed out waiting for daemon shutdown")
		}
	})
}

func (h *qaHarness) cleanupExternalSyncDir() {
	driveDir := filepath.Join(h.syncDir, h.account, "Drive")
	entries, err := os.ReadDir(driveDir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		_ = os.RemoveAll(filepath.Join(driveDir, ent.Name()))
	}
}

func (h *qaHarness) waitEmulatorHealthy() {
	h.t.Helper()
	h.waitFor(15*time.Second, "emulator /_admin/health", func() bool {
		resp, err := h.httpCli.Get(h.emuURL + "/_admin/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
}

func (h *qaHarness) doAdminJSON(method, path string, body any, dst any) int {
	h.t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal admin request %s %s: %v", method, path, err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.emuURL+path, r)
	if err != nil {
		h.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.httpCli.Do(req)
	if err != nil {
		h.t.Fatalf("admin request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read admin response %s %s: %v", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		h.t.Fatalf("admin %s %s returned %d: %s", method, path, resp.StatusCode, string(rawResp))
	}
	if dst != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, dst); err != nil {
			h.t.Fatalf("decode admin response %s %s: %v (body=%s)", method, path, err, string(rawResp))
		}
	}
	return resp.StatusCode
}

func (h *qaHarness) adminRegisterAccount(email, accessTok, refreshTok string) qaAccountCreds {
	h.t.Helper()
	var out qaAccountCreds
	h.doAdminJSON(http.MethodPost, "/_admin/accounts", qaAccountCreds{
		Email:        email,
		AccessToken:  accessTok,
		RefreshToken: refreshTok,
	}, &out)
	return out
}

func (h *qaHarness) adminState(account string) qaAdminState {
	h.t.Helper()
	path := "/_admin/state"
	if account != "" {
		path += "?account=" + url.QueryEscape(account)
	}
	var st qaAdminState
	h.doAdminJSON(http.MethodGet, path, nil, &st)
	return st
}

func (h *qaHarness) adminReset(all bool, account string) {
	h.t.Helper()
	h.doAdminJSON(http.MethodPost, "/_admin/reset", map[string]any{
		"all":     all,
		"account": account,
	}, nil)
}

func (h *qaHarness) adminCreateFile(req qaCreateFileReq) qaDriveFileResp {
	h.t.Helper()
	if req.Account == "" {
		req.Account = h.account
	}
	var out qaDriveFileResp
	h.doAdminJSON(http.MethodPost, "/_admin/files", req, &out)
	return out
}

func (h *qaHarness) adminPatchFile(id, account string, req qaPatchFileReq) qaDriveFileResp {
	h.t.Helper()
	if account == "" {
		account = h.account
	}
	path := fmt.Sprintf("/_admin/files/%s?account=%s", url.PathEscape(id), url.QueryEscape(account))
	var out qaDriveFileResp
	h.doAdminJSON(http.MethodPatch, path, req, &out)
	return out
}

func (h *qaHarness) adminAddFault(rule qaFaultRule) {
	h.t.Helper()
	h.doAdminJSON(http.MethodPost, "/_admin/faults", rule, nil)
}

func (h *qaHarness) adminListFaults() []qaFaultRule {
	h.t.Helper()
	var resp struct {
		Faults []qaFaultRule `json:"faults"`
	}
	h.doAdminJSON(http.MethodGet, "/_admin/faults", nil, &resp)
	return resp.Faults
}

func (h *qaHarness) adminClearFaults() {
	h.t.Helper()
	h.doAdminJSON(http.MethodDelete, "/_admin/faults", nil, nil)
}

func (h *qaHarness) downloadDriveMedia(fileID, account string) []byte {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/drive/v3/files/%s?alt=media", h.emuURL, url.PathEscape(fileID)), nil)
	if err != nil {
		h.t.Fatalf("new download request: %v", err)
	}
	if account == "" {
		account = h.account
	}
	if tok, ok := h.tokens[account]; ok && tok.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	}
	resp, err := h.httpCli.Do(req)
	if err != nil {
		h.t.Fatalf("download file %s: %v", fileID, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read downloaded bytes %s: %v", fileID, err)
	}
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("download file %s returned %d: %s", fileID, resp.StatusCode, string(data))
	}
	return data
}

func (h *qaHarness) newAuthenticatedWebClient(baseURL, token string) *http.Client {
	h.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		h.t.Fatalf("cookiejar.New: %v", err)
	}
	cli := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	resp, err := cli.Get(baseURL + "/auth?token=" + url.QueryEscape(token))
	if err != nil {
		h.t.Fatalf("GET /auth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("GET /auth status = %d, want 200", resp.StatusCode)
	}
	return cli
}

func (h *qaHarness) triggerSync() {
	h.t.Helper()
	if h.ipcClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.ipcClient.SyncNow(ctx)
		return
	}
	if h.webClient != nil && h.webUIURL != "" {
		resp, err := h.webClient.Post(h.webUIURL+"/api/v1/sync/now", "application/json", nil)
		if err == nil {
			_ = resp.Body.Close()
		}
	}
}

func (h *qaHarness) pauseSync() bool {
	h.t.Helper()
	if h.ipcClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := h.ipcClient.Pause(ctx); err != nil {
			h.t.Fatalf("IPC Pause: %v", err)
		}
		h.waitState(model.StatePaused)
		return true
	}
	if h.webClient != nil && h.webUIURL != "" {
		resp, err := h.webClient.Post(h.webUIURL+"/api/v1/sync/pause", "application/json", nil)
		if err != nil {
			h.t.Fatalf("WebUI Pause: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			h.t.Fatalf("WebUI Pause status = %d", resp.StatusCode)
		}
		h.waitState(model.StatePaused)
		return true
	}
	return false
}

func (h *qaHarness) resumeSync() {
	h.t.Helper()
	if h.ipcClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := h.ipcClient.Resume(ctx); err != nil {
			h.t.Fatalf("IPC Resume: %v", err)
		}
		return
	}
	if h.webClient != nil && h.webUIURL != "" {
		resp, err := h.webClient.Post(h.webUIURL+"/api/v1/sync/resume", "application/json", nil)
		if err != nil {
			h.t.Fatalf("WebUI Resume: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			h.t.Fatalf("WebUI Resume status = %d", resp.StatusCode)
		}
	}
}

func (h *qaHarness) currentStatus() (model.StatusSnapshot, error) {
	if h.ipcClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return h.ipcClient.Status(ctx)
	}
	if h.webClient != nil && h.webUIURL != "" {
		resp, err := h.webClient.Get(h.webUIURL + "/api/v1/status")
		if err != nil {
			return model.StatusSnapshot{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return model.StatusSnapshot{}, fmt.Errorf("status %d", resp.StatusCode)
		}
		var snap model.StatusSnapshot
		if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
			return model.StatusSnapshot{}, err
		}
		return snap, nil
	}
	return model.StatusSnapshot{}, errors.New("no status client available")
}

func (h *qaHarness) syncWaitTimeout() time.Duration {
	if h.external {
		return 20 * time.Second
	}
	return 10 * time.Second
}

func (h *qaHarness) waitFor(timeout time.Duration, desc string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	if cond() {
		return
	}
	snap, err := h.currentStatus()
	h.t.Fatalf("timed out waiting for %s (status err=%v state=%q lastErr=%q)", desc, err, snap.State, snap.LastError)
}

func (h *qaHarness) waitState(want model.SyncState) {
	h.t.Helper()
	if h.ipcClient == nil && h.webClient == nil {
		return
	}
	h.waitFor(h.syncWaitTimeout(), "state "+string(want), func() bool {
		snap, err := h.currentStatus()
		return err == nil && snap.State == want
	})
}

func (h *qaHarness) accountDrivePath(account, rel string) string {
	if account == "" {
		account = h.account
	}
	p := filepath.Join(h.syncDir, account, "Drive")
	if rel != "" {
		p = filepath.Join(p, filepath.FromSlash(rel))
	}
	return p
}

func (h *qaHarness) writeLocal(account, rel string, data []byte) {
	h.t.Helper()
	abs := h.accountDrivePath(account, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		h.t.Fatalf("mkdir %s: %v", filepath.Dir(abs), err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		h.t.Fatalf("write %s: %v", abs, err)
	}
}

func (h *qaHarness) findRemoteFileByName(account, name string, includeTrashed bool) *qaAdminFile {
	st := h.adminState(account)
	for i := range st.Files {
		f := &st.Files[i]
		if f.Name == name && (includeTrashed || !f.Trashed) {
			return f
		}
	}
	return nil
}

func md5Hex(data []byte) string {
	return fmt.Sprintf("%x", md5.Sum(data))
}

// 1. TestQA_BidirectionalBinarySync verifies local create/edit -> emulator and
// remote create/edit -> local sync dir.
func TestQA_BidirectionalBinarySync(t *testing.T) {
	h := newQAHarness(t, qaHarnessOptions{})
	h.waitState(model.StateIdle)

	// Local create -> uploaded to emulator.
	localV1 := []byte("qa local file v1")
	h.writeLocal(h.account, "qa_local_created.txt", localV1)
	h.triggerSync()

	var localFileID string
	h.waitFor(h.syncWaitTimeout(), "qa_local_created.txt uploaded to emulator", func() bool {
		rf := h.findRemoteFileByName(h.account, "qa_local_created.txt", false)
		if rf == nil || rf.MD5Checksum != md5Hex(localV1) {
			return false
		}
		localFileID = rf.ID
		return true
	})
	if got := h.downloadDriveMedia(localFileID, h.account); !bytes.Equal(got, localV1) {
		t.Fatalf("uploaded bytes mismatch: got %q, want %q", got, localV1)
	}

	// Remote create -> downloaded locally.
	remoteV1 := []byte("qa remote file v1")
	created := h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "qa_remote_created.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  string(remoteV1),
	})
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "qa_remote_created.txt downloaded locally", func() bool {
		got, err := os.ReadFile(h.accountDrivePath(h.account, "qa_remote_created.txt"))
		return err == nil && bytes.Equal(got, remoteV1)
	})

	// Local edit -> uploaded to emulator.
	localV2 := []byte("qa local file v2 edited")
	h.writeLocal(h.account, "qa_local_created.txt", localV2)
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "qa_local_created.txt v2 uploaded", func() bool {
		rf := h.findRemoteFileByName(h.account, "qa_local_created.txt", false)
		return rf != nil && rf.MD5Checksum == md5Hex(localV2) && rf.Version >= 2
	})
	if got := h.downloadDriveMedia(localFileID, h.account); !bytes.Equal(got, localV2) {
		t.Fatalf("edited upload bytes mismatch: got %q, want %q", got, localV2)
	}

	// Remote edit -> downloaded locally.
	remoteV2 := "qa remote file v2 edited"
	h.adminPatchFile(created.ID, h.account, qaPatchFileReq{Content: &remoteV2})
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "qa_remote_created.txt v2 downloaded locally", func() bool {
		got, err := os.ReadFile(h.accountDrivePath(h.account, "qa_remote_created.txt"))
		return err == nil && string(got) == remoteV2
	})
}

// 2. TestQA_DuplicateFilenamesInSameFolder verifies two Drive files sharing the exact
// same name in the same folder are both disambiguated locally without data loss.
func TestQA_DuplicateFilenamesInSameFolder(t *testing.T) {
	h := newQAHarness(t, qaHarnessOptions{})
	h.waitState(model.StateIdle)

	folder := h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "DuplicadosQA",
		ParentID: "root",
		MimeType: drive.FolderMimeType,
	})

	bodyA := "conteudo relatorio alpha"
	bodyB := "conteudo relatorio beta"
	fileA := h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "relatorio.txt",
		ParentID: folder.ID,
		MimeType: "text/plain",
		Content:  bodyA,
	})
	fileB := h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "relatorio.txt",
		ParentID: folder.ID,
		MimeType: "text/plain",
		Content:  bodyB,
	})
	if fileA.ID == fileB.ID {
		t.Fatalf("expected distinct IDs for duplicate names, got %q", fileA.ID)
	}

	h.triggerSync()

	localDir := h.accountDrivePath(h.account, "DuplicadosQA")
	h.waitFor(h.syncWaitTimeout(), "both duplicate relatorio.txt files synced locally", func() bool {
		entries, err := os.ReadDir(localDir)
		if err != nil {
			return false
		}
		foundA, foundB := false, false
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasPrefix(ent.Name(), "relatorio") || !strings.HasSuffix(ent.Name(), ".txt") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(localDir, ent.Name()))
			if err != nil {
				continue
			}
			switch string(raw) {
			case bodyA:
				foundA = true
			case bodyB:
				foundB = true
			}
		}
		return foundA && foundB
	})

	// Verify both remote files remain intact with identical Name in the same parent.
	st := h.adminState(h.account)
	var intact int
	for _, f := range st.Files {
		if !f.Trashed && f.Name == "relatorio.txt" && len(f.Parents) == 1 && f.Parents[0] == folder.ID {
			intact++
		}
	}
	if intact != 2 {
		t.Fatalf("expected 2 intact remote relatorio.txt files in %s, got %d", folder.ID, intact)
	}
}

// 3. TestQA_RemoteEditAndConflictResolution verifies simultaneous local and remote edits
// preserve both versions (remote at canonical path, local in conflict copy).
func TestQA_RemoteEditAndConflictResolution(t *testing.T) {
	h := newQAHarness(t, qaHarnessOptions{})
	if h.external && (h.webUIURL == "" || h.webUIToken == "") {
		t.Skip("TestQA_RemoteEditAndConflictResolution requires IPC or QA_WEBUI_URL+QA_WEBUI_TOKEN to pause sync")
	}
	h.waitState(model.StateIdle)

	base := h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "contrato_qa.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  "contrato base v1",
	})
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "contrato_qa.txt initial sync", func() bool {
		b, err := os.ReadFile(h.accountDrivePath(h.account, "contrato_qa.txt"))
		return err == nil && string(b) == "contrato base v1"
	})
	h.waitState(model.StateIdle)

	if !h.pauseSync() {
		t.Skip("pauseSync unavailable")
	}

	localEdit := "contrato editado localmente em conflito"
	remoteEdit := "contrato editado remotamente em conflito"
	h.writeLocal(h.account, "contrato_qa.txt", []byte(localEdit))
	h.adminPatchFile(base.ID, h.account, qaPatchFileReq{Content: &remoteEdit})

	h.resumeSync()

	h.waitFor(h.syncWaitTimeout(), "conflict preserved both versions locally and remotely", func() bool {
		cur, err := os.ReadFile(h.accountDrivePath(h.account, "contrato_qa.txt"))
		if err != nil || string(cur) != remoteEdit {
			return false
		}
		matches, _ := filepath.Glob(filepath.Join(h.accountDrivePath(h.account, ""), "contrato_qa (conflito *).txt"))
		if len(matches) != 1 {
			return false
		}
		copyBytes, err := os.ReadFile(matches[0])
		if err != nil || string(copyBytes) != localEdit {
			return false
		}
		conflictRemote := h.findRemoteFileByName(h.account, filepath.Base(matches[0]), false)
		return conflictRemote != nil && conflictRemote.MD5Checksum == md5Hex([]byte(localEdit))
	})
}

// 4. TestQA_GoogleWorkspaceExportAndUpdate verifies Workspace document ODT export
// and subsequent remote update propagation.
func TestQA_GoogleWorkspaceExportAndUpdate(t *testing.T) {
	h := newQAHarness(t, qaHarnessOptions{})
	h.waitState(model.StateIdle)

	odtV1 := readFixture(t, "workspace/carta_sample.odt")
	odtV2 := append(append([]byte(nil), odtV1...), []byte("\nREMOTE-UPDATED-ODT-V2")...)

	doc := h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "AtaQA",
		ParentID: "root",
		MimeType: drive.DocMime,
		Exports: map[string]string{
			odtMimeType: base64.StdEncoding.EncodeToString(odtV1),
		},
	})
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "AtaQA.odt downloaded locally", func() bool {
		b, err := os.ReadFile(h.accountDrivePath(h.account, "AtaQA.odt"))
		return err == nil && bytes.Equal(b, odtV1)
	})

	b64V2 := base64.StdEncoding.EncodeToString(odtV2)
	h.adminPatchFile(doc.ID, h.account, qaPatchFileReq{
		ContentBase64: &b64V2,
		ExportMime:    odtMimeType,
	})
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "AtaQA.odt updated locally after remote patch", func() bool {
		b, err := os.ReadFile(h.accountDrivePath(h.account, "AtaQA.odt"))
		return err == nil && bytes.Equal(b, odtV2)
	})
}

// 5. TestQA_TrashRemoteAndLocal verifies remote trash removes the local file and
// local removal moves the remote file to Drive Trash (trashed: true).
func TestQA_TrashRemoteAndLocal(t *testing.T) {
	h := newQAHarness(t, qaHarnessOptions{})
	h.waitState(model.StateIdle)

	remTrash := h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "lixeira_remota_qa.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  "apagar remotamente",
	})
	locTrash := h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "lixeira_local_qa.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  "apagar localmente",
	})
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "both trash test files synced locally", func() bool {
		_, err1 := os.Stat(h.accountDrivePath(h.account, "lixeira_remota_qa.txt"))
		_, err2 := os.Stat(h.accountDrivePath(h.account, "lixeira_local_qa.txt"))
		return err1 == nil && err2 == nil
	})
	h.waitState(model.StateIdle)

	trashedTrue := true
	h.adminPatchFile(remTrash.ID, h.account, qaPatchFileReq{Trashed: &trashedTrue})
	if err := os.Remove(h.accountDrivePath(h.account, "lixeira_local_qa.txt")); err != nil {
		t.Fatalf("remove local file: %v", err)
	}
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "remote trash removed locally and local removal trashed remotely", func() bool {
		if _, err := os.Lstat(h.accountDrivePath(h.account, "lixeira_remota_qa.txt")); !os.IsNotExist(err) {
			return false
		}
		rf := h.findRemoteFileByName(h.account, "lixeira_local_qa.txt", true)
		return rf != nil && rf.ID == locTrash.ID && rf.Trashed
	})
}

// 6. TestQA_MultiAccountIsolation verifies two accounts on the same emulator and daemon
// remain completely isolated locally and remotely.
func TestQA_MultiAccountIsolation(t *testing.T) {
	if isQAExternalMode() {
		t.Skip("TestQA_MultiAccountIsolation runs in self-hosted mode")
	}

	acct1 := "qa1@example.com"
	acct2 := "qa2@example.com"

	h := newQAHarness(t, qaHarnessOptions{
		DefaultAccount:    acct1,
		ExtraAccounts:     []string{acct2},
		MultiAccountInCfg: true,
	})

	h.adminCreateFile(qaCreateFileReq{
		Account:  acct1,
		Name:     "segredo_qa1.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  "dados exclusivos conta 1",
	})
	h.adminCreateFile(qaCreateFileReq{
		Account:  acct1,
		Name:     "mesmo_nome.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  "versao da conta 1",
	})

	h.adminCreateFile(qaCreateFileReq{
		Account:  acct2,
		Name:     "segredo_qa2.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  "dados exclusivos conta 2",
	})
	h.adminCreateFile(qaCreateFileReq{
		Account:  acct2,
		Name:     "mesmo_nome.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  "versao da conta 2",
	})
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "both accounts synced independently", func() bool {
		checks := []struct {
			acct string
			rel  string
			want string
		}{
			{acct1, "segredo_qa1.txt", "dados exclusivos conta 1"},
			{acct1, "mesmo_nome.txt", "versao da conta 1"},
			{acct2, "segredo_qa2.txt", "dados exclusivos conta 2"},
			{acct2, "mesmo_nome.txt", "versao da conta 2"},
		}
		for _, c := range checks {
			b, err := os.ReadFile(h.accountDrivePath(c.acct, c.rel))
			if err != nil || string(b) != c.want {
				return false
			}
		}
		return true
	})

	if _, err := os.Lstat(h.accountDrivePath(acct1, "segredo_qa2.txt")); !os.IsNotExist(err) {
		t.Fatalf("account 2 file leaked into account 1")
	}
	if _, err := os.Lstat(h.accountDrivePath(acct2, "segredo_qa1.txt")); !os.IsNotExist(err) {
		t.Fatalf("account 1 file leaked into account 2")
	}

	// Local upload in account 1 must never appear in account 2's remote state.
	h.writeLocal(acct1, "upload_isolado_qa1.txt", []byte("apenas qa1"))
	h.triggerSync()

	h.waitFor(h.syncWaitTimeout(), "upload_isolado_qa1.txt uploaded only to qa1", func() bool {
		return h.findRemoteFileByName(acct1, "upload_isolado_qa1.txt", false) != nil
	})
	if rf := h.findRemoteFileByName(acct2, "upload_isolado_qa1.txt", true); rf != nil {
		t.Fatalf("account 1 upload leaked into account 2 remote state: %+v", rf)
	}
}

// 7. TestQA_FaultInjectionRecovery verifies automatic retry and recovery across
// injected HTTP 429 (with Retry-After) and HTTP 503 responses.
func TestQA_FaultInjectionRecovery(t *testing.T) {
	h := newQAHarness(t, qaHarnessOptions{})
	h.waitState(model.StateIdle)

	h.adminAddFault(qaFaultRule{
		Method:     "GET",
		PathPrefix: "/drive/v3/",
		Status:     http.StatusTooManyRequests,
		RetryAfter: "1",
		Count:      1,
		Message:    "qa rate limited",
	})
	h.adminAddFault(qaFaultRule{
		Method:     "GET",
		PathPrefix: "/drive/v3/",
		Status:     http.StatusServiceUnavailable,
		Count:      1,
		Message:    "qa temporary backend error",
	})

	remoteBody := []byte("recuperado apos 429 e 503")
	h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "pos_falha_remoto.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  string(remoteBody),
	})
	localBody := []byte("upload apos recuperacao de falhas")
	h.writeLocal(h.account, "pos_falha_local.txt", localBody)
	h.triggerSync()

	timeout := h.syncWaitTimeout() + 5*time.Second
	h.waitFor(timeout, "sync recovered from injected 429 and 503 faults", func() bool {
		if len(h.adminListFaults()) != 0 {
			return false
		}
		gotLocal, err := os.ReadFile(h.accountDrivePath(h.account, "pos_falha_remoto.txt"))
		if err != nil || !bytes.Equal(gotLocal, remoteBody) {
			return false
		}
		rf := h.findRemoteFileByName(h.account, "pos_falha_local.txt", false)
		return rf != nil && rf.MD5Checksum == md5Hex(localBody)
	})
}

// 8. TestQA_EmulatorPersistenceAcrossRestart verifies SQLite + blob persistence
// survives full HTTP server and database shutdown/restart.
func TestQA_EmulatorPersistenceAcrossRestart(t *testing.T) {
	dataDir := t.TempDir()
	const acct = "persist-qa@example.com"
	httpCli := &http.Client{Timeout: 10 * time.Second}

	startInstance := func() (*fakedrive.Server, string, func()) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		pubURL := "http://" + ln.Addr().String()
		srv, err := fakedrive.NewHandler(fakedrive.Options{
			DataDir:          dataDir,
			PublicURL:        pubURL,
			DefaultAccount:   acct,
			AutoApproveOAuth: true,
		})
		if err != nil {
			_ = ln.Close()
			t.Fatalf("NewHandler: %v", err)
		}
		httpSrv := &http.Server{
			Handler:           srv.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			_ = httpSrv.Serve(ln)
		}()
		stop := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = httpSrv.Shutdown(ctx)
			cancel()
			srv.Close()
		}
		return srv, pubURL, stop
	}

	_, baseURL1, stop1 := startInstance()
	defer stop1()

	// Seed account, folder, duplicate-named files, and a Workspace doc.
	var accResp qaAccountCreds
	{
		raw, _ := json.Marshal(qaAccountCreds{Email: acct, AccessToken: "persist-tok", RefreshToken: "persist-ref"})
		resp, err := httpCli.Post(baseURL1+"/_admin/accounts", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("POST /_admin/accounts: %v", err)
		}
		_ = json.NewDecoder(resp.Body).Decode(&accResp)
		_ = resp.Body.Close()
	}

	createAdmin := func(base string, req qaCreateFileReq) qaDriveFileResp {
		raw, _ := json.Marshal(req)
		resp, err := httpCli.Post(base+"/_admin/files", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("POST /_admin/files: %v", err)
		}
		defer resp.Body.Close()
		var out qaDriveFileResp
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode create resp: %v", err)
		}
		return out
	}

	folder := createAdmin(baseURL1, qaCreateFileReq{
		Account:  acct,
		Name:     "PersistFolder",
		ParentID: "root",
		MimeType: drive.FolderMimeType,
	})
	dup1 := createAdmin(baseURL1, qaCreateFileReq{
		Account:  acct,
		Name:     "duplicado.txt",
		ParentID: folder.ID,
		MimeType: "text/plain",
		Content:  "conteudo persistido A",
	})
	dup2 := createAdmin(baseURL1, qaCreateFileReq{
		Account:  acct,
		Name:     "duplicado.txt",
		ParentID: folder.ID,
		MimeType: "text/plain",
		Content:  "conteudo persistido B",
	})
	doc := createAdmin(baseURL1, qaCreateFileReq{
		Account:  acct,
		Name:     "DocPersistido",
		ParentID: "root",
		MimeType: drive.DocMime,
		Exports: map[string]string{
			odtMimeType: base64.StdEncoding.EncodeToString([]byte("odt persistido v1")),
		},
	})

	getState := func(base string) qaAdminState {
		resp, err := httpCli.Get(base + "/_admin/state?account=" + url.QueryEscape(acct))
		if err != nil {
			t.Fatalf("GET /_admin/state: %v", err)
		}
		defer resp.Body.Close()
		var st qaAdminState
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			t.Fatalf("decode state: %v", err)
		}
		return st
	}
	getStartPageToken := func(base string) string {
		req, _ := http.NewRequest(http.MethodGet, base+"/drive/v3/changes/startPageToken", nil)
		req.Header.Set("Authorization", "Bearer "+accResp.AccessToken)
		resp, err := httpCli.Do(req)
		if err != nil {
			t.Fatalf("GET startPageToken: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("startPageToken status = %d", resp.StatusCode)
		}
		var out struct {
			StartPageToken string `json:"startPageToken"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode startPageToken: %v", err)
		}
		return out.StartPageToken
	}

	stateBefore := getState(baseURL1)
	tokenBefore := getStartPageToken(baseURL1)

	// Shut down emulator completely (HTTP server + SQLite DB), then reopen on same DataDir.
	stop1()

	_, baseURL2, stop2 := startInstance()
	defer stop2()

	stateAfter := getState(baseURL2)
	tokenAfter := getStartPageToken(baseURL2)

	if tokenBefore == "" || tokenAfter != tokenBefore {
		t.Fatalf("startPageToken mismatch across restart: before=%q after=%q", tokenBefore, tokenAfter)
	}
	if len(stateAfter.Files) != len(stateBefore.Files) {
		t.Fatalf("file count mismatch across restart: before=%d after=%d", len(stateBefore.Files), len(stateAfter.Files))
	}

	dupFound := 0
	for _, f := range stateAfter.Files {
		if f.Name == "duplicado.txt" && len(f.Parents) == 1 && f.Parents[0] == folder.ID {
			dupFound++
		}
	}
	if dupFound != 2 {
		t.Fatalf("expected 2 persisted duplicate files across restart, got %d", dupFound)
	}

	downloadAuth := func(path string) []byte {
		req, _ := http.NewRequest(http.MethodGet, baseURL2+path, nil)
		req.Header.Set("Authorization", "Bearer "+accResp.AccessToken)
		resp, err := httpCli.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, resp.StatusCode, string(b))
		}
		return b
	}

	if got := string(downloadAuth("/drive/v3/files/" + dup1.ID + "?alt=media")); got != "conteudo persistido A" {
		t.Fatalf("dup1 content after restart = %q", got)
	}
	if got := string(downloadAuth("/drive/v3/files/" + dup2.ID + "?alt=media")); got != "conteudo persistido B" {
		t.Fatalf("dup2 content after restart = %q", got)
	}
	if got := string(downloadAuth("/drive/v3/files/" + doc.ID + "/export?mimeType=" + url.QueryEscape(odtMimeType))); got != "odt persistido v1" {
		t.Fatalf("doc export after restart = %q", got)
	}
}

// 9. TestQA_WebUIAndInteractiveOAuth verifies authenticated Web UI status and full
// interactive OAuth2 PKCE round-trip via daemon.StartAuth -> /oauth/authorize -> /oauth/token.
func TestQA_WebUIAndInteractiveOAuth(t *testing.T) {
	// Part A: Web UI session cookie + /api/v1/status.
	h := newQAHarness(t, qaHarnessOptions{})
	if h.webUIURL != "" && h.webUIToken != "" {
		unauthResp, err := h.httpCli.Get(h.webUIURL + "/api/v1/status")
		if err != nil {
			t.Fatalf("GET unauthenticated /api/v1/status: %v", err)
		}
		_ = unauthResp.Body.Close()
		if unauthResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated /api/v1/status status = %d, want 401", unauthResp.StatusCode)
		}

		webCli := h.newAuthenticatedWebClient(h.webUIURL, h.webUIToken)
		parsedBase, _ := url.Parse(h.webUIURL)
		var hasCookie bool
		for _, c := range webCli.Jar.Cookies(parsedBase) {
			if c.Name == "driveway_session" && c.Value != "" {
				hasCookie = true
				break
			}
		}
		if !hasCookie {
			t.Fatalf("expected driveway_session cookie after /auth?token=...")
		}

		statusResp, err := webCli.Get(h.webUIURL + "/api/v1/status")
		if err != nil {
			t.Fatalf("GET /api/v1/status: %v", err)
		}
		var snap model.StatusSnapshot
		decErr := json.NewDecoder(statusResp.Body).Decode(&snap)
		_ = statusResp.Body.Close()
		if statusResp.StatusCode != http.StatusOK {
			t.Fatalf("authenticated /api/v1/status status = %d, want 200", statusResp.StatusCode)
		}
		if decErr != nil {
			t.Fatalf("decode /api/v1/status: %v", decErr)
		}
		if len(snap.Accounts) == 0 || snap.Accounts[0].Email == "" {
			t.Fatalf("expected connected account in Web UI status, got %+v", snap)
		}
	}

	if isQAExternalMode() {
		return
	}

	// Part B: Full unauthenticated daemon -> StartAuth -> /oauth/authorize -> callback -> /oauth/token -> connected & syncing.
	const oauthAcct = "oauth-qa@example.com"
	hOAuth := newQAHarness(t, qaHarnessOptions{
		DefaultAccount: oauthAcct,
		SkipPreauth:    true,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	initSnap, err := hOAuth.ipcClient.Status(ctx)
	if err != nil {
		t.Fatalf("initial Status: %v", err)
	}
	if initSnap.State != model.StateUnauth {
		t.Fatalf("expected initial StateUnauth before OAuth, got %q", initSnap.State)
	}

	authURL, err := hOAuth.ipcClient.StartAuth(ctx)
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}

	// Following redirects hits /oauth/authorize (autoApproveOAuth=true) -> 302 to loopback /callback -> 200 OK.
	oauthCli := &http.Client{Timeout: 10 * time.Second}
	cbResp, err := oauthCli.Get(authURL)
	if err != nil {
		t.Fatalf("GET authURL %q: %v", authURL, err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("OAuth callback final status = %d, want 200", cbResp.StatusCode)
	}

	hOAuth.waitFor(10*time.Second, "OAuth account connected", func() bool {
		accts, err := hOAuth.ipcClient.ListAccounts(ctx)
		return err == nil && len(accts) == 1 && accts[0].Email == oauthAcct && accts[0].State != model.StateUnauth
	})

	// Seed a file and verify the newly OAuth-authenticated daemon syncs it cleanly.
	hOAuth.adminCreateFile(qaCreateFileReq{
		Account:  oauthAcct,
		Name:     "oauth_conectado.txt",
		ParentID: "root",
		MimeType: "text/plain",
		Content:  "sync ok apos oauth",
	})
	hOAuth.triggerSync()

	hOAuth.waitFor(10*time.Second, "oauth_conectado.txt synced after OAuth", func() bool {
		b, err := os.ReadFile(hOAuth.accountDrivePath(oauthAcct, "oauth_conectado.txt"))
		return err == nil && string(b) == "sync ok apos oauth"
	})
}

// 10. TestQA_ManySelectedFoldersSimultaneousSync verifies that selecting many
// folders simultaneously with nested hierarchies completes quickly via bulk
// listing and syncs all selected subtrees without getting stuck at 0/0.
func TestQA_ManySelectedFoldersSimultaneousSync(t *testing.T) {
	h := newQAHarness(t, qaHarnessOptions{})
	h.waitState(model.StateIdle)

	const folderCount = 30
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	accts, err := h.ipcClient.ListAccounts(ctx)
	if err != nil || len(accts) == 0 {
		t.Fatalf("ListAccounts: %v (len=%d)", err, len(accts))
	}
	acct := accts[0]
	if acct.SyncAllMyDrive || acct.SyncRootFiles {
		if _, err := h.ipcClient.UpdateAccountSyncSettings(ctx, acct.ID, false, false); err != nil {
			t.Fatalf("UpdateAccountSyncSettings(false, false): %v", err)
		}
		h.waitState(model.StateIdle)
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanCancel()
			_, _ = h.ipcClient.UpdateAccountSyncSettings(cleanCtx, acct.ID, acct.SyncAllMyDrive, acct.SyncRootFiles)
		})
	}

	// Create an unselected folder that must stay out of local sync.
	unselected := h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "NaoSelecionada",
		ParentID: "root",
		MimeType: drive.FolderMimeType,
	})
	h.adminCreateFile(qaCreateFileReq{
		Account:  h.account,
		Name:     "ignorado.txt",
		ParentID: unselected.ID,
		MimeType: "text/plain",
		Content:  "nao deve baixar",
	})

	// Seed 30 folders with 2 levels of subfolders and files each (90+ folders total).
	var selections []model.SelectedFolder
	for i := 0; i < folderCount; i++ {
		topName := fmt.Sprintf("Lote_%02d", i)
		top := h.adminCreateFile(qaCreateFileReq{
			Account:  h.account,
			Name:     topName,
			ParentID: "root",
			MimeType: drive.FolderMimeType,
		})
		mid := h.adminCreateFile(qaCreateFileReq{
			Account:  h.account,
			Name:     "Nivel1",
			ParentID: top.ID,
			MimeType: drive.FolderMimeType,
		})
		leaf := h.adminCreateFile(qaCreateFileReq{
			Account:  h.account,
			Name:     "Nivel2",
			ParentID: mid.ID,
			MimeType: drive.FolderMimeType,
		})
		h.adminCreateFile(qaCreateFileReq{
			Account:  h.account,
			Name:     "item.txt",
			ParentID: leaf.ID,
			MimeType: "text/plain",
			Content:  fmt.Sprintf("conteudo-%02d", i),
		})
		selections = append(selections, model.SelectedFolder{
			DriveID:   top.ID,
			Name:      top.Name,
			Recursive: true,
		})
	}

	if err := h.ipcClient.SetSelectedFolders(ctx, selections, false); err != nil {
		t.Fatalf("SetSelectedFolders(%d folders): %v", folderCount, err)
	}

	h.waitFor(20*time.Second, "all 30 selected folders synced to disk", func() bool {
		for i := 0; i < folderCount; i++ {
			p := h.accountDrivePath(h.account, fmt.Sprintf("Lote_%02d/Nivel1/Nivel2/item.txt", i))
			b, err := os.ReadFile(p)
			if err != nil || string(b) != fmt.Sprintf("conteudo-%02d", i) {
				return false
			}
		}
		return true
	})

	h.waitFor(10*time.Second, "daemon returns to idle after multi-folder sync", func() bool {
		snap, err := h.ipcClient.Status(ctx)
		return err == nil && snap.State == model.StateIdle
	})

	if _, err := os.Stat(h.accountDrivePath(h.account, "NaoSelecionada")); !os.IsNotExist(err) {
		t.Fatalf("expected NaoSelecionada not to be synced, stat err = %v", err)
	}
}

// 11. TestQA_SharedFolderIncrementalNoBatchLoss reproduces the real-world Drive API v3
// behavior where multi-parent OR queries (('a' in parents or 'b' in parents) and trashed = false)
// return empty results for recently created items inside shared folders, while single-parent
// queries and changes.list still see them.
func TestQA_SharedFolderIncrementalNoBatchLoss(t *testing.T) {
	if os.Getenv("QA_EMULATOR_URL") != "" {
		t.Skip("uses in-process reverse proxy to simulate flaky multi-parent OR queries")
	}

	acctEmail := qaDefaultAccount
	emuDir := t.TempDir()
	emuSrv, err := fakedrive.NewHandler(fakedrive.Options{
		DataDir:        emuDir,
		DefaultAccount: acctEmail,
	})
	if err != nil {
		t.Fatalf("fakedrive.NewHandler: %v", err)
	}
	t.Cleanup(func() { emuSrv.Close() })

	// Proxy that drops multi-parent OR queries (returning empty files list) while
	// forwarding all single-parent queries and other Drive endpoints normally.
	var droppedBatch atomic.Int32
	proxy := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/drive/v3/files") {
				q := r.URL.Query().Get("q")
				if strings.Contains(q, " in parents or ") {
					droppedBatch.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"files":[]}`))
					return
				}
			}
			emuSrv.Handler().ServeHTTP(w, r)
		}),
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	go func() { _ = proxy.Serve(ln) }()
	t.Cleanup(func() { _ = proxy.Close() })
	proxyURL := "http://" + ln.Addr().String()

	syncDir := t.TempDir()
	trashHome := t.TempDir()
	dataDir := t.TempDir()
	cfgDir := t.TempDir()
	runDir := t.TempDir()
	paths := config.Paths{
		ConfigDir:       cfgDir,
		DataDir:         dataDir,
		RuntimeDir:      runDir,
		ConfigFile:      filepath.Join(cfgDir, "config.json"),
		TokenFile:       filepath.Join(cfgDir, "token.json"),
		CredentialsFile: filepath.Join(cfgDir, "credentials.json"),
		DBFile:          filepath.Join(dataDir, "state.db"),
		AuditLogFile:    filepath.Join(dataDir, "audit.log"),
		SocketFile:      filepath.Join(runDir, "driveway.sock"),
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir cfgDir: %v", err)
	}
	rawCreds := fmt.Sprintf(`{
  "installed": {
    "client_id": "qa-client-id",
    "client_secret": "qa-client-secret",
    "auth_uri": "%s/oauth/authorize",
    "token_uri": "%s/oauth/token",
    "redirect_uris": ["http://127.0.0.1"]
  }
}`, proxyURL, proxyURL)
	if _, err := auth.SaveCredentials(paths.CredentialsFile, []byte(rawCreds)); err != nil {
		t.Fatalf("auth.SaveCredentials: %v", err)
	}
	acctID := config.AccountIDForEmail(acctEmail)
	if err := os.MkdirAll(paths.AccountConfigDir(acctID), 0o700); err != nil {
		t.Fatalf("mkdir acctCfgDir: %v", err)
	}
	if err := auth.SaveToken(paths.AccountTokenFile(acctID), &auth.Token{
		AccessToken:  "tok-qa-shared",
		RefreshToken: "ref-qa-shared",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("auth.SaveToken: %v", err)
	}
	emuSrv.EnsureAccount(acctEmail, "tok-qa-shared", "ref-qa-shared")

	if err := config.Save(paths.ConfigFile, model.Config{
		LocalRoot:           syncDir,
		CredentialsPath:     paths.CredentialsFile,
		PollIntervalSec:     5,
		FullScanIntervalMin: 360,
		WorkspaceMode:       model.WorkspaceDownloadOnly,
		ExportFormat:        model.FormatODF,
		SyncAllMyDrive:      false,
		SyncRootFiles:       false,
		Accounts: []model.AccountConfig{
			{ID: acctID, Email: acctEmail, SyncAllMyDrive: false, SyncRootFiles: false},
		},
	}); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	d, err := daemon.New(daemon.Options{
		Paths:                     paths,
		ExecPath:                  "/usr/local/bin/driveway",
		DriveBaseURL:              proxyURL + "/drive/v3",
		DriveUploadURL:            proxyURL + "/upload/drive/v3",
		WebUIAddr:                 "127.0.0.1:0",
		WebUIToken:                qaWebUIToken,
		TrashDataHome:             trashHome,
		Debounce:                  100 * time.Millisecond,
		DisableAutostartSystemctl: true,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	doneCh := make(chan error, 1)
	go func() { doneCh <- d.Start(ctx) }()
	select {
	case <-d.Ready():
	case err := <-doneCh:
		cancel()
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for daemon Ready()")
	}
	defer func() {
		cancel()
		select {
		case <-doneCh:
		case <-time.After(10 * time.Second):
		}
	}()

	ipcClient := ipc.NewClient(d.SocketPath())
	defer func() { _ = ipcClient.Close() }()

	// Create and select a shared root folder (like Workspace).
	workspace := emuSrv.AddSharedFolder("Workspace")
	if err := ipcClient.SetSelectedFolders(ctx, []model.SelectedFolder{
		{DriveID: workspace.ID, Name: workspace.Name, IsShared: true, LocalSubdir: "Workspace", Recursive: true},
	}, false); err != nil {
		t.Fatalf("SetSelectedFolders: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(syncDir, acctEmail, "Shared", "Workspace")); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Seed Skills + 14 subfolders + nested references/ + character_media_continuity files.
	skills := emuSrv.AddFolder("Skills", workspace.ID)
	for i := 0; i < 14; i++ {
		name := fmt.Sprintf("skill_%02d", i)
		if i == 1 {
			name = "character_media_continuity"
		}
		sub := emuSrv.AddFolder(name, skills.ID)
		emuSrv.AddFile(".write-lock", sub.ID, "application/octet-stream", nil)
		emuSrv.AddFile("SKILL.md", sub.ID, "text/markdown", []byte("skill-"+name))
		emuSrv.AddFile("skill.yaml", sub.ID, "application/yaml", []byte("name: "+name))
		if i == 10 {
			refs := emuSrv.AddFolder("references", sub.ID)
			emuSrv.AddFile("style-guide.md", refs.ID, "text/markdown", []byte("style-guide"))
		}
	}

	_ = ipcClient.SyncNow(ctx)

	deadline = time.Now().Add(20 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		lastErr = nil
		for i := 0; i < 14; i++ {
			name := fmt.Sprintf("skill_%02d", i)
			if i == 1 {
				name = "character_media_continuity"
			}
			base := filepath.Join(syncDir, acctEmail, "Shared", "Workspace", "Skills", name)
			for _, f := range []string{".write-lock", "SKILL.md", "skill.yaml"} {
				if _, err := os.Stat(filepath.Join(base, f)); err != nil {
					lastErr = err
					break
				}
			}
			if lastErr != nil {
				break
			}
			if i == 10 {
				if b, err := os.ReadFile(filepath.Join(base, "references", "style-guide.md")); err != nil || string(b) != "style-guide" {
					lastErr = fmt.Errorf("references/style-guide.md: err=%v data=%q", err, string(b))
					break
				}
			}
		}
		if lastErr == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if lastErr != nil {
		t.Fatalf("shared folder incremental sync lost files: %v (droppedBatch=%d)", lastErr, droppedBatch.Load())
	}
	if got := droppedBatch.Load(); got != 0 {
		t.Fatalf("expected 0 multi-parent OR queries during incremental sync, got %d", got)
	}
}
