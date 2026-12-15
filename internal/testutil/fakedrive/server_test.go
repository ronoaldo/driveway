package fakedrive

import (
	"bytes"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"testing"
)

const (
	testMimeDoc  = "application/vnd.google-apps.document"
	testMimeODT  = "application/vnd.oasis.opendocument.text"
	testMimeDOCX = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	testMimePDF  = "application/pdf"
)

func doReq(t *testing.T, method, rawURL string, body io.Reader, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, rawURL, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do(%s %s): %v", method, rawURL, err)
	}
	return resp
}

func readAllBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return b
}

func buildMultipartRelated(t *testing.T, metaJSON string, mediaMime string, media []byte) (string, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	h1 := make(textproto.MIMEHeader)
	h1.Set("Content-Type", "application/json; charset=UTF-8")
	p1, err := w.CreatePart(h1)
	if err != nil {
		t.Fatalf("CreatePart meta: %v", err)
	}
	if _, err := p1.Write([]byte(metaJSON)); err != nil {
		t.Fatalf("Write meta: %v", err)
	}

	h2 := make(textproto.MIMEHeader)
	if mediaMime != "" {
		h2.Set("Content-Type", mediaMime)
	}
	p2, err := w.CreatePart(h2)
	if err != nil {
		t.Fatalf("CreatePart media: %v", err)
	}
	if _, err := p2.Write(media); err != nil {
		t.Fatalf("Write media: %v", err)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close multipart: %v", err)
	}
	return "multipart/related; boundary=" + w.Boundary(), &buf
}

func TestServerDefaultsAndAbout(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	// Root folder exists.
	root, ok := srv.GetStoredFile("root")
	if !ok {
		t.Fatal("expected root folder to exist")
	}
	if root.Name != "Meu Drive" || root.MimeType != mimeFolder {
		t.Fatalf("unexpected root folder: %+v", root)
	}

	// GET /drive/v3/about returns default email.
	resp := doReq(t, http.MethodGet, srv.URL()+"/drive/v3/about", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("about status = %d, want 200", resp.StatusCode)
	}
	var about struct {
		User struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"user"`
	}
	if err := json.Unmarshal(readAllBody(t, resp), &about); err != nil {
		t.Fatalf("unmarshal about: %v", err)
	}
	if about.User.EmailAddress != "esposa@example.com" {
		t.Fatalf("email = %q, want esposa@example.com", about.User.EmailAddress)
	}

	// Update email.
	srv.SetAccountEmail("user@example.org")
	resp = doReq(t, http.MethodGet, srv.URL()+"/drive/v3/about", nil, nil)
	if err := json.Unmarshal(readAllBody(t, resp), &about); err != nil {
		t.Fatalf("unmarshal about: %v", err)
	}
	if about.User.EmailAddress != "user@example.org" {
		t.Fatalf("email = %q, want user@example.org", about.User.EmailAddress)
	}
}

func TestOAuthAndBearerAuth(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	srv.SetRequiredBearer("secret-tok")

	// Request without bearer -> 401.
	resp := doReq(t, http.MethodGet, srv.URL()+"/drive/v3/about", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no bearer status = %d, want 401", resp.StatusCode)
	}

	// Wrong bearer -> 401.
	resp = doReq(t, http.MethodGet, srv.URL()+"/drive/v3/about", nil, map[string]string{
		"Authorization": "Bearer wrong",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong bearer status = %d, want 401", resp.StatusCode)
	}

	// OAuth token endpoint works without bearer.
	form := url.Values{
		"grant_type": {"authorization_code"},
		"code":       {"auth-code-123"},
	}
	resp = doReq(t, http.MethodPost, srv.URL()+"/oauth/token", strings.NewReader(form.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oauth code exchange status = %d, want 200", resp.StatusCode)
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(readAllBody(t, resp), &tok); err != nil {
		t.Fatalf("unmarshal token: %v", err)
	}
	if tok.AccessToken != "secret-tok" || tok.RefreshToken == "" || tok.ExpiresIn <= 0 {
		t.Fatalf("unexpected oauth response: %+v", tok)
	}

	// Use returned access token against Drive API.
	resp = doReq(t, http.MethodGet, srv.URL()+"/drive/v3/about", nil, map[string]string{
		"Authorization": "Bearer " + tok.AccessToken,
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid bearer status = %d, want 200", resp.StatusCode)
	}

	// Refresh token grant.
	refreshForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tok.RefreshToken},
	}
	resp = doReq(t, http.MethodPost, srv.URL()+"/oauth/token", strings.NewReader(refreshForm.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oauth refresh status = %d, want 200", resp.StatusCode)
	}
	var refreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(readAllBody(t, resp), &refreshed); err != nil {
		t.Fatalf("unmarshal refresh: %v", err)
	}
	if refreshed.AccessToken == "" || refreshed.RefreshToken != tok.RefreshToken || refreshed.ExpiresIn <= 0 {
		t.Fatalf("unexpected refresh response: %+v", refreshed)
	}

	// Unsupported grant type -> 400.
	badForm := url.Values{"grant_type": {"client_credentials"}}
	resp = doReq(t, http.MethodPost, srv.URL()+"/oauth/token", strings.NewReader(badForm.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad grant status = %d, want 400", resp.StatusCode)
	}
}

func TestHelpersDeepCopyAndQueries(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	work := srv.AddFolder("Work", "root")
	shared := srv.AddSharedFolder("Shared Team")
	sc := srv.AddShortcut("Team Link", "root", shared.ID, mimeFolder)
	bin := srv.AddFile("hello.txt", work.ID, "text/plain", []byte("hello world"))
	trashed := srv.AddFile("old.txt", work.ID, "text/plain", []byte("bye"))
	srv.TrashFileRemote(trashed.ID)

	// Deep copy isolation check.
	got, ok := srv.GetStoredFile(bin.ID)
	if !ok {
		t.Fatalf("GetStoredFile(%s) not found", bin.ID)
	}
	got.Content[0] = 'X'
	got.Parents[0] = "tampered"
	again, _ := srv.GetStoredFile(bin.ID)
	if string(again.Content) != "hello world" || again.Parents[0] != work.ID {
		t.Fatalf("server state mutated through returned copy: %+v", again)
	}

	// Verify MD5 and Size computed automatically.
	wantMD5 := fmt.Sprintf("%x", md5.Sum([]byte("hello world")))
	if again.MD5Checksum != wantMD5 || again.Size != 11 {
		t.Fatalf("md5=%q size=%d, want md5=%q size=11", again.MD5Checksum, again.Size, wantMD5)
	}

	// ListAllStoredFiles includes root + 5 added items.
	all := srv.ListAllStoredFiles()
	if len(all) != 6 {
		t.Fatalf("ListAllStoredFiles len = %d, want 6", len(all))
	}

	// Query: '<work>' in parents and trashed = false
	queryFiles := func(q string, pageSize int, pageToken string) ([]driveFileJSON, string) {
		params := url.Values{}
		if q != "" {
			params.Set("q", q)
		}
		if pageSize > 0 {
			params.Set("pageSize", fmt.Sprintf("%d", pageSize))
		}
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		resp := doReq(t, http.MethodGet, srv.URL()+"/drive/v3/files?"+params.Encode(), nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("files.list(%q) status = %d: %s", q, resp.StatusCode, string(readAllBody(t, resp)))
		}
		var out struct {
			Files         []driveFileJSON `json:"files"`
			NextPageToken string          `json:"nextPageToken"`
		}
		if err := json.Unmarshal(readAllBody(t, resp), &out); err != nil {
			t.Fatalf("unmarshal files.list: %v", err)
		}
		return out.Files, out.NextPageToken
	}

	files, _ := queryFiles(fmt.Sprintf("'%s' in parents and trashed = false", work.ID), 0, "")
	if len(files) != 1 || files[0].ID != bin.ID {
		t.Fatalf("work non-trashed = %+v, want [%s]", files, bin.ID)
	}

	// Verify size & version encoded as JSON strings.
	if files[0].Size != "11" || files[0].Version != "1" || files[0].MD5Checksum != wantMD5 {
		t.Fatalf("unexpected Drive JSON encoding: %+v", files[0])
	}

	// Query: trashed = true
	files, _ = queryFiles("trashed = true", 0, "")
	if len(files) != 1 || files[0].ID != trashed.ID || !files[0].Trashed {
		t.Fatalf("trashed query = %+v, want [%s]", files, trashed.ID)
	}

	// Query: sharedWithMe = true
	files, _ = queryFiles("sharedWithMe = true and trashed = false", 0, "")
	if len(files) != 1 || files[0].ID != shared.ID || !files[0].Shared {
		t.Fatalf("sharedWithMe query = %+v, want [%s]", files, shared.ID)
	}

	// Query: shortcuts under root using OR + parentheses
	files, _ = queryFiles(fmt.Sprintf("'root' in parents and (mimeType = '%s' or mimeType = '%s')", mimeFolder, mimeShortcut), 0, "")
	if len(files) != 2 {
		t.Fatalf("root folders+shortcuts len = %d, want 2: %+v", len(files), files)
	}
	// Verify shortcutDetails present on shortcut.
	resp := doReq(t, http.MethodGet, srv.URL()+"/drive/v3/files/"+sc.ID, nil, nil)
	var scJSON driveFileJSON
	if err := json.Unmarshal(readAllBody(t, resp), &scJSON); err != nil {
		t.Fatalf("unmarshal shortcut: %v", err)
	}
	if scJSON.ShortcutDetails == nil || scJSON.ShortcutDetails.TargetID != shared.ID || scJSON.ShortcutDetails.TargetMimeType != mimeFolder {
		t.Fatalf("unexpected shortcutDetails: %+v", scJSON.ShortcutDetails)
	}

	// Pagination across all non-root files (5 items, pageSize=2 -> 2, 2, 1).
	var collected []string
	token := ""
	pages := 0
	for {
		page, next := queryFiles("", 2, token)
		pages++
		for _, f := range page {
			collected = append(collected, f.ID)
		}
		if next == "" {
			break
		}
		token = next
	}
	if pages != 3 || len(collected) != 5 {
		t.Fatalf("pagination pages=%d collected=%d, want pages=3 collected=5", pages, len(collected))
	}
}

func TestGetMediaAndMetadataCreatePatch(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	// POST /drive/v3/files creates folder.
	resp := doReq(t, http.MethodPost, srv.URL()+"/drive/v3/files",
		strings.NewReader(`{"name":"Docs","mimeType":"application/vnd.google-apps.folder"}`),
		map[string]string{"Content-Type": "application/json"},
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create folder status = %d", resp.StatusCode)
	}
	var folder driveFileJSON
	if err := json.Unmarshal(readAllBody(t, resp), &folder); err != nil {
		t.Fatalf("unmarshal folder: %v", err)
	}
	if folder.Name != "Docs" || len(folder.Parents) != 1 || folder.Parents[0] != "root" {
		t.Fatalf("unexpected created folder: %+v", folder)
	}

	dest := srv.AddFolder("Archive", "root")
	f := srv.AddFile("note.txt", folder.ID, "text/plain", []byte("initial data"))

	// GET alt=media.
	resp = doReq(t, http.MethodGet, srv.URL()+"/drive/v3/files/"+f.ID+"?alt=media", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alt=media status = %d", resp.StatusCode)
	}
	if got := string(readAllBody(t, resp)); got != "initial data" {
		t.Fatalf("media content = %q, want %q", got, "initial data")
	}

	// PATCH metadata: rename, move parent, trash.
	patchURL := fmt.Sprintf("%s/drive/v3/files/%s?addParents=%s&removeParents=%s", srv.URL(), f.ID, dest.ID, folder.ID)
	resp = doReq(t, http.MethodPatch, patchURL,
		strings.NewReader(`{"name":"renamed.txt","trashed":true}`),
		map[string]string{"Content-Type": "application/json"},
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch metadata status = %d", resp.StatusCode)
	}
	var updated driveFileJSON
	if err := json.Unmarshal(readAllBody(t, resp), &updated); err != nil {
		t.Fatalf("unmarshal patched: %v", err)
	}
	if updated.Name != "renamed.txt" || !updated.Trashed || updated.Version != "2" {
		t.Fatalf("unexpected patched file: %+v", updated)
	}
	if len(updated.Parents) != 1 || updated.Parents[0] != dest.ID {
		t.Fatalf("unexpected parents after move: %+v", updated.Parents)
	}
	if srv.PatchCount(f.ID) != 1 {
		t.Fatalf("PatchCount = %d, want 1", srv.PatchCount(f.ID))
	}
}

func TestMultipartUploadCreateAndUpdate(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	folder := srv.AddFolder("Uploads", "root")

	// POST /upload/drive/v3/files?uploadType=multipart
	ct, body := buildMultipartRelated(t,
		fmt.Sprintf(`{"name":"photo.bin","parents":["%s"],"mimeType":"application/octet-stream"}`, folder.ID),
		"application/octet-stream",
		[]byte{0x01, 0x02, 0x03, 0x04},
	)
	resp := doReq(t, http.MethodPost, srv.URL()+"/upload/drive/v3/files?uploadType=multipart", body, map[string]string{
		"Content-Type": ct,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("multipart create status = %d: %s", resp.StatusCode, string(readAllBody(t, resp)))
	}
	var created driveFileJSON
	if err := json.Unmarshal(readAllBody(t, resp), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.Name != "photo.bin" || created.Size != "4" || created.Version != "1" {
		t.Fatalf("unexpected created: %+v", created)
	}

	// PATCH /upload/drive/v3/files/{id}?uploadType=multipart
	ct2, body2 := buildMultipartRelated(t,
		`{"name":"photo-v2.bin"}`,
		"application/octet-stream",
		[]byte("updated-binary-bytes"),
	)
	resp = doReq(t, http.MethodPatch, srv.URL()+"/upload/drive/v3/files/"+created.ID+"?uploadType=multipart", body2, map[string]string{
		"Content-Type": ct2,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("multipart update status = %d", resp.StatusCode)
	}
	var updated driveFileJSON
	if err := json.Unmarshal(readAllBody(t, resp), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Name != "photo-v2.bin" || updated.Size != "20" || updated.Version != "2" {
		t.Fatalf("unexpected updated: %+v", updated)
	}
	if srv.PatchCount(created.ID) != 1 {
		t.Fatalf("PatchCount = %d, want 1", srv.PatchCount(created.ID))
	}

	// PATCH /upload/drive/v3/files/{id}?uploadType=media
	resp = doReq(t, http.MethodPatch, srv.URL()+"/upload/drive/v3/files/"+created.ID+"?uploadType=media",
		strings.NewReader("media-v3"),
		map[string]string{"Content-Type": "application/octet-stream"},
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media update status = %d", resp.StatusCode)
	}
	var v3 driveFileJSON
	if err := json.Unmarshal(readAllBody(t, resp), &v3); err != nil {
		t.Fatalf("unmarshal v3: %v", err)
	}
	if v3.Version != "3" || v3.Size != "8" {
		t.Fatalf("unexpected v3: %+v", v3)
	}
	if srv.PatchCount(created.ID) != 2 {
		t.Fatalf("PatchCount = %d, want 2", srv.PatchCount(created.ID))
	}
}

func TestResumableChunkedUploadCreateAndUpdate(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	payload := []byte("0123456789abcdefghij") // 20 bytes

	// 1. Initiate resumable create session.
	resp := doReq(t, http.MethodPost, srv.URL()+"/upload/drive/v3/files?uploadType=resumable",
		strings.NewReader(`{"name":"chunked.dat","parents":["root"]}`),
		map[string]string{
			"Content-Type":            "application/json",
			"X-Upload-Content-Type":   "application/octet-stream",
			"X-Upload-Content-Length": "20",
		},
	)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resumable init status = %d, want 200", resp.StatusCode)
	}
	sessionURL := resp.Header.Get("Location")
	if !strings.HasPrefix(sessionURL, srv.URL()+"/upload/session/") {
		t.Fatalf("unexpected Location header: %q", sessionURL)
	}

	// Chunk 1: bytes 0-7/20 -> 308 Resume Incomplete
	resp = doReq(t, http.MethodPut, sessionURL, bytes.NewReader(payload[0:8]), map[string]string{
		"Content-Range": "bytes 0-7/20",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect {
		t.Fatalf("chunk 1 status = %d, want 308", resp.StatusCode)
	}
	if gotRange := resp.Header.Get("Range"); gotRange != "bytes=0-7" {
		t.Fatalf("chunk 1 Range = %q, want bytes=0-7", gotRange)
	}

	// Status query mid-upload -> 308 with Range: bytes=0-7
	resp = doReq(t, http.MethodPut, sessionURL, nil, map[string]string{
		"Content-Range": "bytes */20",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect || resp.Header.Get("Range") != "bytes=0-7" {
		t.Fatalf("status query: code=%d range=%q", resp.StatusCode, resp.Header.Get("Range"))
	}

	// Out-of-order range -> 416
	resp = doReq(t, http.MethodPut, sessionURL, bytes.NewReader(payload[10:15]), map[string]string{
		"Content-Range": "bytes 10-14/20",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("out-of-order status = %d, want 416", resp.StatusCode)
	}

	// Chunk 2: bytes 8-15/20 -> 308
	resp = doReq(t, http.MethodPut, sessionURL, bytes.NewReader(payload[8:16]), map[string]string{
		"Content-Range": "bytes 8-15/20",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect || resp.Header.Get("Range") != "bytes=0-15" {
		t.Fatalf("chunk 2: code=%d range=%q", resp.StatusCode, resp.Header.Get("Range"))
	}

	// Chunk 3 (final): bytes 16-19/20 -> 200 with created file JSON
	resp = doReq(t, http.MethodPut, sessionURL, bytes.NewReader(payload[16:20]), map[string]string{
		"Content-Range": "bytes 16-19/20",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("final chunk status = %d: %s", resp.StatusCode, string(readAllBody(t, resp)))
	}
	var created driveFileJSON
	if err := json.Unmarshal(readAllBody(t, resp), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	stored, ok := srv.GetStoredFile(created.ID)
	if !ok || !bytes.Equal(stored.Content, payload) {
		t.Fatalf("stored content mismatch: ok=%v content=%q", ok, string(stored.Content))
	}

	// 2. Resumable PATCH update (single-shot PUT without Content-Range).
	resp = doReq(t, http.MethodPatch, srv.URL()+"/upload/drive/v3/files/"+created.ID+"?uploadType=resumable",
		strings.NewReader(`{"name":"chunked-v2.dat"}`),
		map[string]string{
			"Content-Type":          "application/json",
			"X-Upload-Content-Type": "application/octet-stream",
		},
	)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resumable patch init status = %d", resp.StatusCode)
	}
	patchSessURL := resp.Header.Get("Location")

	newPayload := []byte("brand-new-resumable-data")
	resp = doReq(t, http.MethodPut, patchSessURL, bytes.NewReader(newPayload), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resumable patch put status = %d", resp.StatusCode)
	}
	var patched driveFileJSON
	if err := json.Unmarshal(readAllBody(t, resp), &patched); err != nil {
		t.Fatalf("unmarshal patched: %v", err)
	}
	if patched.Name != "chunked-v2.dat" || patched.Version != "2" || patched.Size != fmt.Sprintf("%d", len(newPayload)) {
		t.Fatalf("unexpected resumable patched file: %+v", patched)
	}
	if srv.PatchCount(created.ID) != 1 {
		t.Fatalf("PatchCount = %d, want 1", srv.PatchCount(created.ID))
	}
}

func TestWorkspaceExportAndReupload(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	doc := srv.AddWorkspaceFile("Report", "root", testMimeDoc, map[string][]byte{
		testMimeODT:  []byte("odt-v1"),
		testMimeDOCX: []byte("docx-v1"),
	})

	if doc.MD5Checksum != "" {
		t.Fatalf("workspace file should not have MD5Checksum, got %q", doc.MD5Checksum)
	}

	// Export ODT -> odt-v1.
	exportURL := func(m string) string {
		return fmt.Sprintf("%s/drive/v3/files/%s/export?mimeType=%s", srv.URL(), doc.ID, url.QueryEscape(m))
	}
	resp := doReq(t, http.MethodGet, exportURL(testMimeODT), nil, nil)
	if resp.StatusCode != http.StatusOK || string(readAllBody(t, resp)) != "odt-v1" {
		t.Fatalf("initial ODT export failed: status=%d", resp.StatusCode)
	}

	// Missing export format before any Content update -> 404.
	resp = doReq(t, http.MethodGet, exportURL(testMimePDF), nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing export format status = %d, want 404", resp.StatusCode)
	}

	// Re-upload edited ODT via PATCH multipart.
	ct, body := buildMultipartRelated(t, `{}`, testMimeODT, []byte("odt-v2-edited-locally"))
	resp = doReq(t, http.MethodPatch, srv.URL()+"/upload/drive/v3/files/"+doc.ID+"?uploadType=multipart", body, map[string]string{
		"Content-Type": ct,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("workspace patch status = %d: %s", resp.StatusCode, string(readAllBody(t, resp)))
	}
	var updated driveFileJSON
	if err := json.Unmarshal(readAllBody(t, resp), &updated); err != nil {
		t.Fatalf("unmarshal workspace patch: %v", err)
	}
	if updated.MimeType != testMimeDoc || updated.Version != "2" || updated.MD5Checksum != "" {
		t.Fatalf("unexpected workspace metadata after patch: %+v", updated)
	}
	if srv.PatchCount(doc.ID) != 1 {
		t.Fatalf("PatchCount = %d, want 1", srv.PatchCount(doc.ID))
	}

	// Re-export ODT returns updated bytes.
	resp = doReq(t, http.MethodGet, exportURL(testMimeODT), nil, nil)
	if got := string(readAllBody(t, resp)); got != "odt-v2-edited-locally" {
		t.Fatalf("re-exported ODT = %q, want odt-v2-edited-locally", got)
	}

	// Unmapped format (PDF) falls back to updated Content.
	resp = doReq(t, http.MethodGet, exportURL(testMimePDF), nil, nil)
	if resp.StatusCode != http.StatusOK || string(readAllBody(t, resp)) != "odt-v2-edited-locally" {
		t.Fatalf("fallback export failed: status=%d", resp.StatusCode)
	}

	// Remote workspace edit via helper bumps version and updates export.
	srv.UpdateWorkspaceRemote(doc.ID, testMimeODT, []byte("odt-v3-remote"))
	resp = doReq(t, http.MethodGet, exportURL(testMimeODT), nil, nil)
	if got := string(readAllBody(t, resp)); got != "odt-v3-remote" {
		t.Fatalf("remote updated ODT = %q, want odt-v3-remote", got)
	}
	stored, _ := srv.GetStoredFile(doc.ID)
	if stored.Version != 3 {
		t.Fatalf("workspace version = %d, want 3", stored.Version)
	}
}

func TestChangesPaginationAndLifecycle(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	// Seed one initial file before capturing startPageToken.
	f0 := srv.AddFile("seed.txt", "root", "text/plain", []byte("seed"))

	// Fetch startPageToken.
	resp := doReq(t, http.MethodGet, srv.URL()+"/drive/v3/changes/startPageToken", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("startPageToken status = %d", resp.StatusCode)
	}
	var startTok struct {
		StartPageToken string `json:"startPageToken"`
	}
	if err := json.Unmarshal(readAllBody(t, resp), &startTok); err != nil {
		t.Fatalf("unmarshal startPageToken: %v", err)
	}
	if startTok.StartPageToken != "2" {
		t.Fatalf("startPageToken = %q, want 2", startTok.StartPageToken)
	}

	// Perform 3 remote changes: update f0, add f1, trash f1.
	srv.UpdateFileRemote(f0.ID, []byte("seed-v2"))
	f1 := srv.AddFile("added.txt", "root", "text/plain", []byte("new"))
	srv.TrashFileRemote(f1.ID)

	// Paginate with pageSize=2.
	fetchChanges := func(token string, pageSize int) ([]driveChangeJSON, string, string) {
		u := fmt.Sprintf("%s/drive/v3/changes?pageToken=%s&pageSize=%d", srv.URL(), token, pageSize)
		r := doReq(t, http.MethodGet, u, nil, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("changes status = %d: %s", r.StatusCode, string(readAllBody(t, r)))
		}
		var out struct {
			Changes           []driveChangeJSON `json:"changes"`
			NextPageToken     string            `json:"nextPageToken"`
			NewStartPageToken string            `json:"newStartPageToken"`
		}
		if err := json.Unmarshal(readAllBody(t, r), &out); err != nil {
			t.Fatalf("unmarshal changes: %v", err)
		}
		return out.Changes, out.NextPageToken, out.NewStartPageToken
	}

	// Page 1: 2 items, nextPageToken="4", empty newStartPageToken.
	c1, next1, newStart1 := fetchChanges(startTok.StartPageToken, 2)
	if len(c1) != 2 || next1 != "4" || newStart1 != "" {
		t.Fatalf("page 1: len=%d next=%q newStart=%q", len(c1), next1, newStart1)
	}

	// Page 2: 1 item, empty nextPageToken, newStartPageToken="5".
	c2, next2, newStart2 := fetchChanges(next1, 2)
	if len(c2) != 1 || next2 != "" || newStart2 != "5" {
		t.Fatalf("page 2: len=%d next=%q newStart=%q", len(c2), next2, newStart2)
	}
	if c2[0].FileID != f1.ID || c2[0].File == nil || !c2[0].File.Trashed {
		t.Fatalf("expected trashed f1 in last change: %+v", c2[0])
	}

	// Page 3 using newStartPageToken: 0 items, same newStartPageToken="5".
	c3, next3, newStart3 := fetchChanges(newStart2, 2)
	if len(c3) != 0 || next3 != "" || newStart3 != "5" {
		t.Fatalf("page 3: len=%d next=%q newStart=%q", len(c3), next3, newStart3)
	}
}

func TestConcurrentAccess(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	base := srv.AddFile("concurrent.txt", "root", "text/plain", []byte("v0"))

	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			f := srv.AddFile(fmt.Sprintf("f-%d.txt", n), "root", "text/plain", []byte("data"))
			srv.UpdateFileRemote(f.ID, []byte("data2"))

			resp := doReq(t, http.MethodPatch, srv.URL()+"/upload/drive/v3/files/"+base.ID+"?uploadType=media",
				strings.NewReader(fmt.Sprintf("patch-%d", n)),
				map[string]string{"Content-Type": "text/plain"},
			)
			resp.Body.Close()

			resp = doReq(t, http.MethodGet, srv.URL()+"/drive/v3/files?q='root'%20in%20parents%20and%20trashed%20=%20false", nil, nil)
			resp.Body.Close()

			resp = doReq(t, http.MethodGet, srv.URL()+"/drive/v3/changes/startPageToken", nil, nil)
			resp.Body.Close()

			_, _ = srv.GetStoredFile(f.ID)
			_ = srv.ListAllStoredFiles()
		}(i)
	}
	wg.Wait()

	if got := srv.PatchCount(base.ID); got != 10 {
		t.Fatalf("PatchCount(base) = %d, want 10", got)
	}
}

func TestAboutStorageQuota(t *testing.T) {
	srv := NewServer()
	defer srv.Close()

	srv.AddFolder("Docs", "root")
	srv.AddFile("active.txt", "root", "text/plain", []byte("1234567890"))    // 10 bytes
	trashed := srv.AddFile("old.txt", "root", "text/plain", []byte("12345")) // 5 bytes
	srv.TrashFileRemote(trashed.ID)

	resp := doReq(t, http.MethodGet, srv.URL()+"/drive/v3/about?fields=storageQuota(limit,usage,usageInDrive,usageInDriveTrash)", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("about status = %d: %s", resp.StatusCode, string(readAllBody(t, resp)))
	}
	var out struct {
		StorageQuota struct {
			Limit             string `json:"limit"`
			Usage             string `json:"usage"`
			UsageInDrive      string `json:"usageInDrive"`
			UsageInDriveTrash string `json:"usageInDriveTrash"`
		} `json:"storageQuota"`
	}
	if err := json.Unmarshal(readAllBody(t, resp), &out); err != nil {
		t.Fatalf("unmarshal about: %v", err)
	}
	if out.StorageQuota.Limit != "16106127360" {
		t.Errorf("limit = %q, want 16106127360", out.StorageQuota.Limit)
	}
	if out.StorageQuota.UsageInDrive != "10" {
		t.Errorf("usageInDrive = %q, want 10", out.StorageQuota.UsageInDrive)
	}
	if out.StorageQuota.UsageInDriveTrash != "5" {
		t.Errorf("usageInDriveTrash = %q, want 5", out.StorageQuota.UsageInDriveTrash)
	}
	if out.StorageQuota.Usage != "15" {
		t.Errorf("usage = %q, want 15", out.StorageQuota.Usage)
	}
}
