package fakedrive

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecoupledHandlerAndResumableLocation(t *testing.T) {
	// 1. Explicit PublicURL takes precedence.
	srvPublic, err := NewHandler(Options{
		PublicURL: "https://drive.qa.local:8443",
	})
	if err != nil {
		t.Fatalf("NewHandler(PublicURL): %v", err)
	}
	defer srvPublic.Close()

	req := httptest.NewRequest(http.MethodPost, "/upload/drive/v3/files?uploadType=resumable", strings.NewReader(`{"name":"a.bin"}`))
	req.Host = "ignored.example.com"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srvPublic.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resumable init status = %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "https://drive.qa.local:8443/upload/session/") {
		t.Fatalf("Location = %q, want https://drive.qa.local:8443/upload/session/...", loc)
	}

	// 2. Fallback to request Host when PublicURL is empty.
	srvHost, err := NewHandler(Options{})
	if err != nil {
		t.Fatalf("NewHandler(empty): %v", err)
	}
	defer srvHost.Close()

	req2 := httptest.NewRequest(http.MethodPost, "http://emulator.internal:9090/upload/drive/v3/files?uploadType=resumable", strings.NewReader(`{"name":"b.bin"}`))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	srvHost.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("resumable init status = %d", rec2.Code)
	}
	loc2 := rec2.Header().Get("Location")
	if !strings.HasPrefix(loc2, "http://emulator.internal:9090/upload/session/") {
		t.Fatalf("Location = %q, want http://emulator.internal:9090/upload/session/...", loc2)
	}
}

func TestAdminAccountsFilesStatePatchDeleteReset(t *testing.T) {
	srv, err := NewHandler(Options{DefaultAccount: "alice@example.com"})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer srv.Close()
	h := srv.Handler()

	// Health check.
	rec := doHandlerReq(t, h, http.MethodGet, "/_admin/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d", rec.Code)
	}
	var health struct {
		OK       bool     `json:"ok"`
		Accounts []string `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if !health.OK || len(health.Accounts) != 1 || health.Accounts[0] != "alice@example.com" {
		t.Fatalf("unexpected health: %+v", health)
	}

	// Register second account with auto-generated tokens.
	rec = doHandlerReq(t, h, http.MethodPost, "/_admin/accounts", `{"email":"bob@example.com"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("accounts status = %d: %s", rec.Code, rec.Body.String())
	}
	var bobAcc adminAccountRequest
	if err := json.Unmarshal(rec.Body.Bytes(), &bobAcc); err != nil {
		t.Fatalf("unmarshal account: %v", err)
	}
	if bobAcc.Email != "bob@example.com" || bobAcc.AccessToken == "" || bobAcc.RefreshToken == "" {
		t.Fatalf("unexpected created account: %+v", bobAcc)
	}

	// Create two files with identical name in same parent under Bob's account.
	payload1 := `{"account":"bob@example.com","name":"dup.txt","parentId":"root","mimeType":"text/plain","content":"one"}`
	rec1 := doHandlerReq(t, h, http.MethodPost, "/_admin/files", payload1, nil)
	if rec1.Code != http.StatusOK {
		t.Fatalf("admin create 1 status = %d: %s", rec1.Code, rec1.Body.String())
	}
	var f1 driveFileJSON
	_ = json.Unmarshal(rec1.Body.Bytes(), &f1)

	payload2 := `{"account":"bob@example.com","name":"dup.txt","parentId":"root","mimeType":"text/plain","contentBase64":"` + base64.StdEncoding.EncodeToString([]byte("two")) + `"}`
	rec2 := doHandlerReq(t, h, http.MethodPost, "/_admin/files", payload2, nil)
	if rec2.Code != http.StatusOK {
		t.Fatalf("admin create 2 status = %d: %s", rec2.Code, rec2.Body.String())
	}
	var f2 driveFileJSON
	_ = json.Unmarshal(rec2.Body.Bytes(), &f2)

	if f1.ID == f2.ID || f1.Name != "dup.txt" || f2.Name != "dup.txt" {
		t.Fatalf("duplicate files unexpected: f1=%+v f2=%+v", f1, f2)
	}

	// Create Workspace file with exports.
	wsPayload := `{"account":"bob@example.com","name":"Spec","parentId":"root","mimeType":"` + testMimeDoc + `","exports":{"` + testMimePDF + `":"` + base64.StdEncoding.EncodeToString([]byte("pdf-v1")) + `"}}`
	recWS := doHandlerReq(t, h, http.MethodPost, "/_admin/files", wsPayload, nil)
	if recWS.Code != http.StatusOK {
		t.Fatalf("admin create workspace status = %d: %s", recWS.Code, recWS.Body.String())
	}
	var wsFile driveFileJSON
	_ = json.Unmarshal(recWS.Body.Bytes(), &wsFile)

	// Patch file remotely (rename + content + trash).
	recPatch := doHandlerReq(t, h, http.MethodPatch, "/_admin/files/"+f1.ID+"?account=bob@example.com",
		`{"name":"dup-renamed.txt","content":"one-updated","trashed":true}`, nil)
	if recPatch.Code != http.StatusOK {
		t.Fatalf("admin patch status = %d: %s", recPatch.Code, recPatch.Body.String())
	}
	var patched driveFileJSON
	_ = json.Unmarshal(recPatch.Body.Bytes(), &patched)
	if patched.Name != "dup-renamed.txt" || !patched.Trashed || patched.Version != "2" || patched.Size != "11" {
		t.Fatalf("unexpected patched file: %+v", patched)
	}

	// Patch Workspace export remotely.
	recPatchWS := doHandlerReq(t, h, http.MethodPatch, "/_admin/files/"+wsFile.ID+"?account=bob@example.com",
		`{"exportMime":"`+testMimePDF+`","content":"pdf-v2"}`, nil)
	if recPatchWS.Code != http.StatusOK {
		t.Fatalf("admin patch ws status = %d: %s", recPatchWS.Code, recPatchWS.Body.String())
	}
	recExp := doHandlerReq(t, h, http.MethodGet, "/drive/v3/files/"+wsFile.ID+"/export?mimeType="+url.QueryEscape(testMimePDF), "", map[string]string{
		"Authorization": "Bearer " + bobAcc.AccessToken,
	})
	if recExp.Code != http.StatusOK || recExp.Body.String() != "pdf-v2" {
		t.Fatalf("exported updated ws = (%d, %q)", recExp.Code, recExp.Body.String())
	}

	// Delete f2 via admin -> 204 and recorded as removed in changes.
	recDel := doHandlerReq(t, h, http.MethodDelete, "/_admin/files/"+f2.ID+"?account=bob@example.com", "", nil)
	if recDel.Code != http.StatusNoContent {
		t.Fatalf("admin delete status = %d", recDel.Code)
	}
	recGet := doHandlerReq(t, h, http.MethodGet, "/drive/v3/files/"+f2.ID, "", map[string]string{
		"Authorization": "Bearer " + bobAcc.AccessToken,
	})
	if recGet.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", recGet.Code)
	}

	// Inspect /_admin/state for Bob.
	recState := doHandlerReq(t, h, http.MethodGet, "/_admin/state?account=bob@example.com", "", nil)
	if recState.Code != http.StatusOK {
		t.Fatalf("admin state status = %d", recState.Code)
	}
	var state struct {
		Account        string           `json:"account"`
		Files          []adminFileState `json:"files"`
		ChangeCount    int              `json:"changeCount"`
		StartPageToken string           `json:"startPageToken"`
		ActiveFaults   []faultRule      `json:"activeFaults"`
	}
	if err := json.Unmarshal(recState.Body.Bytes(), &state); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if state.Account != "bob@example.com" || state.ChangeCount != 6 || state.StartPageToken != "7" {
		t.Fatalf("unexpected bob state: %+v", state)
	}
	// root + f1 + wsFile = 3 files.
	if len(state.Files) != 3 {
		t.Fatalf("expected 3 files in state, got %d: %+v", len(state.Files), state.Files)
	}

	// Reset Bob's account only -> root recreated, Bob's tokens still work.
	recReset := doHandlerReq(t, h, http.MethodPost, "/_admin/reset", `{"account":"bob@example.com"}`, nil)
	if recReset.Code != http.StatusOK {
		t.Fatalf("reset bob status = %d", recReset.Code)
	}
	recBobFiles := doHandlerReq(t, h, http.MethodGet, "/drive/v3/files", "", map[string]string{
		"Authorization": "Bearer " + bobAcc.AccessToken,
	})
	if recBobFiles.Code != http.StatusOK {
		t.Fatalf("bob files after single reset status = %d", recBobFiles.Code)
	}
	var bobList struct {
		Files []driveFileJSON `json:"files"`
	}
	_ = json.Unmarshal(recBobFiles.Body.Bytes(), &bobList)
	if len(bobList.Files) != 0 {
		t.Fatalf("expected 0 non-root files after reset, got %+v", bobList.Files)
	}

	// Reset all accounts.
	recResetAll := doHandlerReq(t, h, http.MethodPost, "/_admin/reset", `{"all":true}`, nil)
	if recResetAll.Code != http.StatusOK {
		t.Fatalf("reset all status = %d", recResetAll.Code)
	}
	recHealth2 := doHandlerReq(t, h, http.MethodGet, "/_admin/health", "", nil)
	_ = json.Unmarshal(recHealth2.Body.Bytes(), &health)
	if len(health.Accounts) != 1 || health.Accounts[0] != "alice@example.com" {
		t.Fatalf("expected only default account after all reset, got %+v", health.Accounts)
	}
}

func TestAdminSeedManifestAndDir(t *testing.T) {
	srv, err := NewHandler(Options{})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer srv.Close()
	h := srv.Handler()

	// 1. Seed JSON manifest with reset=true.
	manifest := `{
		"reset": true,
		"accounts": [
			{"email": "user1@example.com", "access_token": "tok1", "refresh_token": "ref1"}
		],
		"files": [
			{"account": "user1@example.com", "id": "fld-docs", "name": "Docs", "mimeType": "application/vnd.google-apps.folder"},
			{"account": "user1@example.com", "name": "readme.txt", "parentId": "fld-docs", "mimeType": "text/plain", "content": "hello manifest"}
		]
	}`
	rec := doHandlerReq(t, h, http.MethodPost, "/_admin/seed", manifest, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("seed manifest status = %d: %s", rec.Code, rec.Body.String())
	}

	recList := doHandlerReq(t, h, http.MethodGet, "/drive/v3/files?q="+url.QueryEscape("'fld-docs' in parents"), "", map[string]string{
		"Authorization": "Bearer tok1",
	})
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), "readme.txt") {
		t.Fatalf("manifest seeded file not found: (%d, %s)", recList.Code, recList.Body.String())
	}

	// 2. Seed from directory tree.
	seedDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(seedDir, "sub", "nested"), 0o755); err != nil {
		t.Fatalf("mkdir seedDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "top.txt"), []byte("top-content"), 0o644); err != nil {
		t.Fatalf("write top.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "sub", "nested", "deep.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatalf("write deep.json: %v", err)
	}

	dirReq, _ := json.Marshal(map[string]any{
		"dir":      seedDir,
		"account":  "user1@example.com",
		"parentId": "root",
	})
	recDir := doHandlerReq(t, h, http.MethodPost, "/_admin/seed", string(dirReq), nil)
	if recDir.Code != http.StatusOK {
		t.Fatalf("seed dir status = %d: %s", recDir.Code, recDir.Body.String())
	}

	recAll := doHandlerReq(t, h, http.MethodGet, "/drive/v3/files", "", map[string]string{
		"Authorization": "Bearer tok1",
	})
	var list struct {
		Files []driveFileJSON `json:"files"`
	}
	_ = json.Unmarshal(recAll.Body.Bytes(), &list)
	// Previous 2 (fld-docs, readme.txt) + 4 from dir (sub, nested, deep.json, top.txt) = 6
	if len(list.Files) != 6 {
		t.Fatalf("expected 6 total files after dir seed, got %d: %+v", len(list.Files), list.Files)
	}
}

func TestAdminFaultInjection(t *testing.T) {
	srv, err := NewHandler(Options{})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer srv.Close()
	h := srv.Handler()

	// Inject 429 with Retry-After=1, count=2 on GET /drive/v3/files.
	rec := doHandlerReq(t, h, http.MethodPost, "/_admin/faults",
		`{"method":"GET","pathPrefix":"/drive/v3/files","status":429,"retryAfter":"1","count":2,"message":"rate limited"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("add 429 fault status = %d: %s", rec.Code, rec.Body.String())
	}

	// Inject 503 with count=1 on GET /drive/v3/files (will trigger after 429 expires).
	rec = doHandlerReq(t, h, http.MethodPost, "/_admin/faults",
		`{"method":"GET","pathPrefix":"/drive/v3/files","status":503,"count":1,"message":"backend unavailable"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("add 503 fault status = %d: %s", rec.Code, rec.Body.String())
	}

	// Admin health is never blocked by faults.
	if healthRec := doHandlerReq(t, h, http.MethodGet, "/_admin/health", "", nil); healthRec.Code != http.StatusOK {
		t.Fatalf("admin health should not be faulted, got %d", healthRec.Code)
	}

	// Hit 1 & 2 -> 429 with Retry-After: 1.
	for i := range 2 {
		r := doHandlerReq(t, h, http.MethodGet, "/drive/v3/files", "", nil)
		if r.Code != http.StatusTooManyRequests || r.Header().Get("Retry-After") != "1" {
			t.Fatalf("hit %d: code=%d retryAfter=%q", i+1, r.Code, r.Header().Get("Retry-After"))
		}
	}

	// Hit 3 -> 503.
	r3 := doHandlerReq(t, h, http.MethodGet, "/drive/v3/files", "", nil)
	if r3.Code != http.StatusServiceUnavailable {
		t.Fatalf("hit 3: code=%d, want 503", r3.Code)
	}

	// Hit 4 -> 200 OK (all countdown faults exhausted).
	r4 := doHandlerReq(t, h, http.MethodGet, "/drive/v3/files", "", nil)
	if r4.Code != http.StatusOK {
		t.Fatalf("hit 4: code=%d, want 200", r4.Code)
	}

	// Persistent fault (count <= 0) stays active until DELETE /_admin/faults.
	rec = doHandlerReq(t, h, http.MethodPost, "/_admin/faults",
		`{"method":"GET","pathPrefix":"/drive/v3/about","status":500,"count":0,"message":"sticky fault"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("add persistent fault status = %d", rec.Code)
	}
	for range 3 {
		r := doHandlerReq(t, h, http.MethodGet, "/drive/v3/about", "", nil)
		if r.Code != http.StatusInternalServerError {
			t.Fatalf("expected persistent 500, got %d", r.Code)
		}
	}

	recClear := doHandlerReq(t, h, http.MethodDelete, "/_admin/faults", "", nil)
	if recClear.Code != http.StatusOK {
		t.Fatalf("clear faults status = %d", recClear.Code)
	}
	rAfterClear := doHandlerReq(t, h, http.MethodGet, "/drive/v3/about", "", nil)
	if rAfterClear.Code != http.StatusOK {
		t.Fatalf("expected 200 after clearing faults, got %d", rAfterClear.Code)
	}
}

func TestOAuthAuthorizeAutoAndChooserMultiAccount(t *testing.T) {
	// 1. AutoApproveOAuth = true immediately redirects to redirect_uri with code & state.
	srvAuto, err := NewHandler(Options{
		DefaultAccount:   "alice@example.com",
		AutoApproveOAuth: true,
	})
	if err != nil {
		t.Fatalf("NewHandler(auto): %v", err)
	}
	defer srvAuto.Close()

	authURL := "/oauth/authorize?redirect_uri=" + url.QueryEscape("http://127.0.0.1:43210/callback") + "&state=xyz123"
	rec := doHandlerReq(t, srvAuto.Handler(), http.MethodGet, authURL, "", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("auto-approve authorize status = %d, want 302", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if loc.Query().Get("state") != "xyz123" || loc.Query().Get("code") == "" {
		t.Fatalf("unexpected redirect query: %v", loc.Query())
	}

	// 2. AutoApproveOAuth = false renders HTML account chooser, then selecting bob binds token to bob.
	srvChooser, err := NewHandler(Options{
		DefaultAccount:   "alice@example.com",
		AutoApproveOAuth: false,
	})
	if err != nil {
		t.Fatalf("NewHandler(chooser): %v", err)
	}
	defer srvChooser.Close()
	srvChooser.EnsureAccount("bob@example.com", "", "")

	recChooser := doHandlerReq(t, srvChooser.Handler(), http.MethodGet, authURL, "", nil)
	if recChooser.Code != http.StatusOK {
		t.Fatalf("chooser status = %d, want 200", recChooser.Code)
	}
	htmlBody := recChooser.Body.String()
	if !strings.Contains(htmlBody, "<style>") || strings.Contains(htmlBody, `style="`) {
		t.Fatalf("expected <style> block without inline style= attributes in chooser HTML:\n%s", htmlBody)
	}
	if !strings.Contains(htmlBody, "alice@example.com") || !strings.Contains(htmlBody, "bob@example.com") {
		t.Fatalf("expected both accounts in chooser HTML:\n%s", htmlBody)
	}
	if !strings.Contains(htmlBody, "account=bob%40example.com") || !strings.Contains(htmlBody, "approve=1") {
		t.Fatalf("expected account=bob%%40example.com and approve=1 links in chooser HTML:\n%s", htmlBody)
	}

	// Approve Bob via query param (like clicking Bob's link).
	bobAuthURL := authURL + "&account=" + url.QueryEscape("bob@example.com") + "&approve=1"
	recBobAuth := doHandlerReq(t, srvChooser.Handler(), http.MethodGet, bobAuthURL, "", nil)
	if recBobAuth.Code != http.StatusFound {
		t.Fatalf("bob approve status = %d, want 302", recBobAuth.Code)
	}
	bobLoc, err := url.Parse(recBobAuth.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse bob Location: %v", err)
	}
	bobCode := bobLoc.Query().Get("code")
	if bobCode == "" {
		t.Fatalf("missing bob code in redirect %q", bobLoc.String())
	}

	// Exchange code at /oauth/token -> bound to bob@example.com.
	form := url.Values{
		"grant_type": {"authorization_code"},
		"code":       {bobCode},
	}
	recTok := doHandlerReq(t, srvChooser.Handler(), http.MethodPost, "/oauth/token", form.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	if recTok.Code != http.StatusOK {
		t.Fatalf("token exchange status = %d: %s", recTok.Code, recTok.Body.String())
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(recTok.Body.Bytes(), &tok); err != nil {
		t.Fatalf("unmarshal token: %v", err)
	}

	recAbout := doHandlerReq(t, srvChooser.Handler(), http.MethodGet, "/drive/v3/about", "", map[string]string{
		"Authorization": "Bearer " + tok.AccessToken,
	})
	if recAbout.Code != http.StatusOK || !strings.Contains(recAbout.Body.String(), "bob@example.com") {
		t.Fatalf("expected bob@example.com on /about, got (%d, %s)", recAbout.Code, recAbout.Body.String())
	}

	// Refresh token also remains bound to bob@example.com.
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tok.RefreshToken},
	}
	recRef := doHandlerReq(t, srvChooser.Handler(), http.MethodPost, "/oauth/token", refForm.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	if recRef.Code != http.StatusOK {
		t.Fatalf("refresh token status = %d", recRef.Code)
	}
	var refTok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(recRef.Body.Bytes(), &refTok)

	recAbout2 := doHandlerReq(t, srvChooser.Handler(), http.MethodGet, "/drive/v3/about", "", map[string]string{
		"Authorization": "Bearer " + refTok.AccessToken,
	})
	if recAbout2.Code != http.StatusOK || !strings.Contains(recAbout2.Body.String(), "bob@example.com") {
		t.Fatalf("expected bob@example.com after refresh, got (%d, %s)", recAbout2.Code, recAbout2.Body.String())
	}
}
