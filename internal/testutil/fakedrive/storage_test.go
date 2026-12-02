package fakedrive

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func doHandlerReq(t *testing.T, h http.Handler, method, target string, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, target, reader)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestStoragePersistenceAcrossReopen(t *testing.T) {
	dataDir := t.TempDir()

	// Phase 1: open handler with DataDir, seed multi-account data, binary + duplicate names + workspace + tokens + changes.
	srv1, err := NewHandler(Options{
		DataDir:        dataDir,
		DefaultAccount: "alice@example.com",
	})
	if err != nil {
		t.Fatalf("NewHandler(1): %v", err)
	}

	srv1.EnsureAccount("alice@example.com", "alice-tok-1", "alice-ref-1")
	srv1.EnsureAccount("bob@example.com", "bob-tok-1", "bob-ref-1")

	folder := srv1.AddFolder("Docs", "root")
	bin1 := srv1.AddFile("report.txt", folder.ID, "text/plain", []byte("first copy"))
	bin2 := srv1.AddFile("report.txt", folder.ID, "text/plain", []byte("second copy"))
	if bin1.ID == bin2.ID {
		t.Fatalf("expected distinct IDs for duplicate names, both got %q", bin1.ID)
	}

	ws := srv1.AddWorkspaceFile("Budget", "root", "application/vnd.google-apps.spreadsheet", map[string][]byte{
		testMimePDF: []byte("pdf-bytes-v1"),
		"text/csv":  []byte("a,b\n1,2\n"),
	})

	// Capture startPageToken before one extra remote edit and one delete.
	rec := doHandlerReq(t, srv1.Handler(), http.MethodGet, "/drive/v3/changes/startPageToken", "", map[string]string{
		"Authorization": "Bearer alice-tok-1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("startPageToken status = %d: %s", rec.Code, rec.Body.String())
	}
	var startTok struct {
		StartPageToken string `json:"startPageToken"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &startTok); err != nil {
		t.Fatalf("unmarshal startPageToken: %v", err)
	}

	// Create and delete a file in Alice's account via HTTP, and add a file in Bob's account via HTTP.
	rec = doHandlerReq(t, srv1.Handler(), http.MethodPost, "/drive/v3/files", `{"name":"ephemeral.txt","mimeType":"text/plain"}`, map[string]string{
		"Authorization": "Bearer alice-tok-1",
		"Content-Type":  "application/json",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create ephemeral status = %d", rec.Code)
	}
	var eph driveFileJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &eph); err != nil {
		t.Fatalf("unmarshal ephemeral: %v", err)
	}
	rec = doHandlerReq(t, srv1.Handler(), http.MethodDelete, "/drive/v3/files/"+eph.ID, "", map[string]string{
		"Authorization": "Bearer alice-tok-1",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete ephemeral status = %d", rec.Code)
	}

	rec = doHandlerReq(t, srv1.Handler(), http.MethodPost, "/drive/v3/files", `{"name":"bob-secret.txt","mimeType":"text/plain"}`, map[string]string{
		"Authorization": "Bearer bob-tok-1",
		"Content-Type":  "application/json",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create bob file status = %d", rec.Code)
	}

	srv1.UpdateWorkspaceRemote(ws.ID, testMimePDF, []byte("pdf-bytes-v2"))
	srv1.Close()

	// Verify SQLite DB and blobs exist on disk.
	if _, err := os.Stat(filepath.Join(dataDir, "emulator.db")); err != nil {
		t.Fatalf("expected emulator.db on disk: %v", err)
	}
	expBlobPath := filepath.Join(dataDir, "blobs", accountSlug("alice@example.com"), ws.ID+".export."+exportShaPrefix(testMimePDF)+".bin")
	if gotBlob, err := os.ReadFile(expBlobPath); err != nil || string(gotBlob) != "pdf-bytes-v2" {
		t.Fatalf("export blob check failed: err=%v got=%q", err, string(gotBlob))
	}
	binBlobPath := filepath.Join(dataDir, "blobs", accountSlug("alice@example.com"), bin1.ID+".bin")
	if gotBin, err := os.ReadFile(binBlobPath); err != nil || string(gotBin) != "first copy" {
		t.Fatalf("binary blob check failed: err=%v got=%q", err, string(gotBin))
	}

	// Phase 2: reopen from same DataDir.
	srv2, err := NewHandler(Options{
		DataDir:        dataDir,
		DefaultAccount: "alice@example.com",
	})
	if err != nil {
		t.Fatalf("NewHandler(2): %v", err)
	}
	defer srv2.Close()

	// Verify binary files with duplicate names preserved.
	rec = doHandlerReq(t, srv2.Handler(), http.MethodGet, "/drive/v3/files?q="+url.QueryEscape("'"+folder.ID+"' in parents and trashed = false"), "", map[string]string{
		"Authorization": "Bearer alice-tok-1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("list duplicate files status = %d", rec.Code)
	}
	var listResp struct {
		Files []driveFileJSON `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listResp.Files) != 2 {
		t.Fatalf("expected 2 files with duplicate names, got %d: %+v", len(listResp.Files), listResp.Files)
	}
	if listResp.Files[0].ID != bin1.ID || listResp.Files[1].ID != bin2.ID {
		t.Fatalf("unexpected file order/IDs after reopen: %+v", listResp.Files)
	}

	rec = doHandlerReq(t, srv2.Handler(), http.MethodGet, "/drive/v3/files/"+bin1.ID+"?alt=media", "", map[string]string{
		"Authorization": "Bearer alice-tok-1",
	})
	if rec.Code != http.StatusOK || rec.Body.String() != "first copy" {
		t.Fatalf("bin1 content after reopen = (%d, %q)", rec.Code, rec.Body.String())
	}
	rec = doHandlerReq(t, srv2.Handler(), http.MethodGet, "/drive/v3/files/"+bin2.ID+"?alt=media", "", map[string]string{
		"Authorization": "Bearer alice-tok-1",
	})
	if rec.Code != http.StatusOK || rec.Body.String() != "second copy" {
		t.Fatalf("bin2 content after reopen = (%d, %q)", rec.Code, rec.Body.String())
	}

	// Verify Workspace exports preserved.
	rec = doHandlerReq(t, srv2.Handler(), http.MethodGet, "/drive/v3/files/"+ws.ID+"/export?mimeType="+url.QueryEscape(testMimePDF), "", map[string]string{
		"Authorization": "Bearer alice-tok-1",
	})
	if rec.Code != http.StatusOK || rec.Body.String() != "pdf-bytes-v2" {
		t.Fatalf("workspace PDF export after reopen = (%d, %q)", rec.Code, rec.Body.String())
	}
	rec = doHandlerReq(t, srv2.Handler(), http.MethodGet, "/drive/v3/files/"+ws.ID+"/export?mimeType="+url.QueryEscape("text/csv"), "", map[string]string{
		"Authorization": "Bearer alice-tok-1",
	})
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), []byte("a,b\n1,2\n")) {
		t.Fatalf("workspace CSV export after reopen = (%d, %q)", rec.Code, rec.Body.String())
	}

	// Verify change log & startPageToken preserved.
	rec = doHandlerReq(t, srv2.Handler(), http.MethodGet, "/drive/v3/changes?pageToken="+startTok.StartPageToken, "", map[string]string{
		"Authorization": "Bearer alice-tok-1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("changes.list after reopen status = %d: %s", rec.Code, rec.Body.String())
	}
	var chgResp struct {
		Changes           []driveChangeJSON `json:"changes"`
		NewStartPageToken string            `json:"newStartPageToken"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &chgResp); err != nil {
		t.Fatalf("unmarshal changes: %v", err)
	}
	if len(chgResp.Changes) != 3 {
		t.Fatalf("expected 3 changes (create eph, delete eph, update ws), got %d: %+v", len(chgResp.Changes), chgResp.Changes)
	}
	if chgResp.Changes[1].FileID != eph.ID || !chgResp.Changes[1].Removed {
		t.Fatalf("expected removed change for %s, got %+v", eph.ID, chgResp.Changes[1])
	}

	// Verify Bob's account isolation and refresh token persistence.
	rec = doHandlerReq(t, srv2.Handler(), http.MethodGet, "/drive/v3/about", "", map[string]string{
		"Authorization": "Bearer bob-tok-1",
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "bob@example.com") {
		t.Fatalf("bob about after reopen = (%d, %s)", rec.Code, rec.Body.String())
	}
	rec = doHandlerReq(t, srv2.Handler(), http.MethodGet, "/drive/v3/files", "", map[string]string{
		"Authorization": "Bearer bob-tok-1",
	})
	var bobList struct {
		Files []driveFileJSON `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bobList); err != nil {
		t.Fatalf("unmarshal bob files: %v", err)
	}
	if len(bobList.Files) != 1 || bobList.Files[0].Name != "bob-secret.txt" {
		t.Fatalf("unexpected bob files after reopen: %+v", bobList.Files)
	}

	// Refresh Bob's token after reopen and verify new access token routes to Bob.
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"bob-ref-1"},
	}
	rec = doHandlerReq(t, srv2.Handler(), http.MethodPost, "/oauth/token", form.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh bob token status = %d: %s", rec.Code, rec.Body.String())
	}
	var refreshed struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("unmarshal refresh: %v", err)
	}
	rec = doHandlerReq(t, srv2.Handler(), http.MethodGet, "/drive/v3/about", "", map[string]string{
		"Authorization": "Bearer " + refreshed.AccessToken,
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "bob@example.com") {
		t.Fatalf("bob about with refreshed token = (%d, %s)", rec.Code, rec.Body.String())
	}
}
