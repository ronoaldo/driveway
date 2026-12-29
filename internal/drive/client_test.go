package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

type staticTokenProvider struct {
	token string
	err   error
}

func (s staticTokenProvider) AccessToken(context.Context) (string, error) {
	return s.token, s.err
}

type fakeTokenProvider struct {
	fn func(context.Context) (string, error)
}

func (f *fakeTokenProvider) AccessToken(ctx context.Context) (string, error) {
	return f.fn(ctx)
}

func newTestClient(srv *httptest.Server, opts ...Option) *HTTPClient {
	baseOpts := []Option{
		WithBaseURL(srv.URL + "/drive/v3"),
		WithUploadURL(srv.URL + "/upload/drive/v3"),
		WithHTTPClient(srv.Client()),
		WithRetryBaseDelay(2 * time.Millisecond),
	}
	baseOpts = append(baseOpts, opts...)
	return NewHTTPClient(staticTokenProvider{token: "test-access-token"}, baseOpts...)
}

func TestWorkspaceHelpers(t *testing.T) {
	t.Run("IsWorkspaceMime", func(t *testing.T) {
		cases := []struct {
			mime string
			want bool
		}{
			{DocMime, true},
			{SheetMime, true},
			{SlideMime, true},
			{DrawingMime, true},
			{"application/vnd.google-apps.form", true},
			{"application/vnd.google-apps.site", true},
			{FolderMimeType, false},
			{ShortcutMimeType, false},
			{"application/pdf", false},
			{"text/plain", false},
			{"", false},
		}
		for _, tc := range cases {
			if got := IsWorkspaceMime(tc.mime); got != tc.want {
				t.Errorf("IsWorkspaceMime(%q) = %v, want %v", tc.mime, got, tc.want)
			}
		}
	})

	t.Run("ResolveExportSpec", func(t *testing.T) {
		cases := []struct {
			mime   string
			format model.ExportFormat
			want   ExportSpec
			ok     bool
		}{
			{DocMime, model.FormatODF, ExportSpec{"application/vnd.oasis.opendocument.text", ".odt", true}, true},
			{DocMime, model.FormatOOXML, ExportSpec{"application/vnd.openxmlformats-officedocument.wordprocessingml.document", ".docx", true}, true},
			{DocMime, model.FormatPDF, ExportSpec{"application/pdf", ".pdf", false}, true},
			{SheetMime, model.FormatODF, ExportSpec{"application/vnd.oasis.opendocument.spreadsheet", ".ods", true}, true},
			{SheetMime, model.FormatOOXML, ExportSpec{"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", ".xlsx", true}, true},
			{SheetMime, model.FormatPDF, ExportSpec{"application/pdf", ".pdf", false}, true},
			{SlideMime, model.FormatODF, ExportSpec{"application/vnd.oasis.opendocument.presentation", ".odp", true}, true},
			{SlideMime, model.FormatOOXML, ExportSpec{"application/vnd.openxmlformats-officedocument.presentationml.presentation", ".pptx", true}, true},
			{SlideMime, model.FormatPDF, ExportSpec{"application/pdf", ".pdf", false}, true},
			{DrawingMime, model.FormatODF, ExportSpec{"image/svg+xml", ".svg", false}, true},
			{DrawingMime, model.FormatOOXML, ExportSpec{"image/png", ".png", false}, true},
			{DrawingMime, model.FormatPDF, ExportSpec{"application/pdf", ".pdf", false}, true},
			{"application/vnd.google-apps.form", model.FormatODF, ExportSpec{}, false},
			{"application/vnd.google-apps.site", model.FormatPDF, ExportSpec{}, false},
			{"text/plain", model.FormatODF, ExportSpec{}, false},
		}
		for _, tc := range cases {
			got, ok := ResolveExportSpec(tc.mime, tc.format)
			if ok != tc.ok || got != tc.want {
				t.Errorf("ResolveExportSpec(%q, %q) = (%+v, %v), want (%+v, %v)",
					tc.mime, tc.format, got, ok, tc.want, tc.ok)
			}
		}
	})

	t.Run("LocalFilename", func(t *testing.T) {
		cases := []struct {
			name     string
			mime     string
			mode     model.WorkspaceMode
			format   model.ExportFormat
			wantName string
			wantFmt  string
			wantSkip bool
		}{
			{"notes.txt", "text/plain", model.WorkspaceBidirectional, model.FormatODF, "notes.txt", "", false},
			{"folder", FolderMimeType, model.WorkspaceIgnore, model.FormatODF, "folder", "", false},
			{"Report", DocMime, model.WorkspaceIgnore, model.FormatODF, "", "", true},
			{"Report", DocMime, model.WorkspaceShortcut, model.FormatODF, "Report.desktop", "desktop", false},
			{"Report.desktop", DocMime, model.WorkspaceShortcut, model.FormatODF, "Report.desktop", "desktop", false},
			{"Report", DocMime, model.WorkspaceBidirectional, model.FormatODF, "Report.odt", "odt", false},
			{"Report.ODT", DocMime, model.WorkspaceBidirectional, model.FormatODF, "Report.ODT", "odt", false},
			{"Budget", SheetMime, model.WorkspaceDownloadOnly, model.FormatOOXML, "Budget.xlsx", "xlsx", false},
			{"Deck", SlideMime, model.WorkspaceDownloadOnly, model.FormatPDF, "Deck.pdf", "pdf", false},
			{"Diagram", DrawingMime, model.WorkspaceBidirectional, model.FormatODF, "Diagram.svg", "svg", false},
			{"Survey", "application/vnd.google-apps.form", model.WorkspaceBidirectional, model.FormatODF, "Survey.desktop", "desktop", false},
			{"Survey", "application/vnd.google-apps.form", model.WorkspaceDownloadOnly, model.FormatPDF, "Survey.desktop", "desktop", false},
		}
		for _, tc := range cases {
			gotName, gotFmt, gotSkip := LocalFilename(tc.name, tc.mime, tc.mode, tc.format)
			if gotName != tc.wantName || gotFmt != tc.wantFmt || gotSkip != tc.wantSkip {
				t.Errorf("LocalFilename(%q, %q, %q, %q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.name, tc.mime, tc.mode, tc.format, gotName, gotFmt, gotSkip, tc.wantName, tc.wantFmt, tc.wantSkip)
			}
		}
	})

	t.Run("DesktopShortcutFormatAndParse", func(t *testing.T) {
		raw := FormatDesktopShortcut("My Doc\nInjected=1", "https://docs.google.com/document/d/abc123/edit")
		text := string(raw)
		if !strings.Contains(text, "[Desktop Entry]") || !strings.Contains(text, "Type=Link") {
			t.Errorf("invalid desktop entry: %q", text)
		}
		if strings.Contains(text, "\nInjected=1") {
			t.Errorf("newline was not sanitized in desktop entry: %q", text)
		}
		gotURL := ParseDesktopShortcutURL(raw)
		if gotURL != "https://docs.google.com/document/d/abc123/edit" {
			t.Errorf("ParseDesktopShortcutURL = %q", gotURL)
		}

		// URL inside a different section should be ignored.
		otherSection := []byte("[Other]\nURL=https://wrong.example\n[Desktop Entry]\n# comment\nURL=https://right.example\n[Another]\nURL=https://also-wrong.example\n")
		if got := ParseDesktopShortcutURL(otherSection); got != "https://right.example" {
			t.Errorf("expected https://right.example, got %q", got)
		}
		if got := ParseDesktopShortcutURL([]byte("[Desktop Entry]\nType=Link\n")); got != "" {
			t.Errorf("expected empty URL, got %q", got)
		}
	})
}

func TestClient_CoreEndpointsAndPagination(t *testing.T) {
	mux := http.NewServeMux()

	mux.HandleFunc("/drive/v3/about", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-access-token" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user": map[string]any{"emailAddress": "alice@example.com"},
		})
	})

	mux.HandleFunc("/drive/v3/files/root", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "0ARootFolderID"})
	})

	mux.HandleFunc("/drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			q := r.URL.Query().Get("q")
			pt := r.URL.Query().Get("pageToken")
			if strings.Contains(q, "sharedWithMe = true") {
				if pt == "" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"nextPageToken": "sh-page-2",
						"files": []map[string]any{
							{"id": "sh1", "name": "Shared A", "mimeType": FolderMimeType, "shared": true},
						},
					})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"files": []map[string]any{
							{"id": "sh2", "name": "Shared B", "mimeType": FolderMimeType, "shared": true},
						},
					})
				}
				return
			}
			// ListFolderChildren pagination.
			if pt == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"nextPageToken": "page-2",
					"files": []map[string]any{
						{
							"id":           "f1",
							"name":         "alpha.txt",
							"mimeType":     "text/plain",
							"parents":      []string{"parent'1"},
							"md5Checksum":  "deadbeef",
							"size":         "42",
							"version":      "3",
							"modifiedTime": "2026-11-01T10:00:00.123Z",
						},
					},
				})
			} else if pt == "page-2" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{
							"id":       "f2",
							"name":     "shortcut",
							"mimeType": ShortcutMimeType,
							"shortcutDetails": map[string]any{
								"targetId":       "target-folder",
								"targetMimeType": FolderMimeType,
							},
						},
					},
				})
			}
		case http.MethodPost:
			var reqBody map[string]any
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if reqBody["mimeType"] != FolderMimeType {
				http.Error(w, "expected folder mime", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       "new-folder-id",
				"name":     reqBody["name"],
				"mimeType": FolderMimeType,
				"parents":  reqBody["parents"],
			})
		}
	})

	mux.HandleFunc("/drive/v3/files/file-123/export", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("mimeType") != "application/vnd.oasis.opendocument.text" {
			http.Error(w, "wrong export mime", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte("exported-odt-bytes"))
	})

	mux.HandleFunc("/drive/v3/files/file-123", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Get("alt") == "media" {
				_, _ = w.Write([]byte("binary-payload-hello"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "file-123",
				"name":         "report.pdf",
				"mimeType":     "application/pdf",
				"size":         "1024",
				"version":      "7",
				"modifiedTime": "2026-11-02T12:30:00Z",
				"webViewLink":  "https://drive.google.com/file/d/file-123/view",
			})
		case http.MethodPatch:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if trashed, ok := body["trashed"].(bool); ok && trashed {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "file-123", "trashed": true})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "file-123",
				"name":    body["name"],
				"parents": []string{r.URL.Query().Get("addParents")},
			})
		}
	})

	mux.HandleFunc("/drive/v3/files/missing-id", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"message": "File not found: missing-id"},
		})
	})

	mux.HandleFunc("/drive/v3/changes/startPageToken", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"startPageToken": "100"})
	})

	mux.HandleFunc("/drive/v3/changes", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("restrictToMyDrive") != "false" {
			http.Error(w, "missing restrictToMyDrive=false", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("includeItemsFromAllDrives") != "true" {
			http.Error(w, "missing includeItemsFromAllDrives=true", http.StatusBadRequest)
			return
		}
		switch r.URL.Query().Get("pageToken") {
		case "100":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"nextPageToken": "101",
				"changes": []map[string]any{
					{"fileId": "f-removed", "removed": true},
				},
			})
		case "101":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"newStartPageToken": "102",
				"changes": []map[string]any{
					{
						"fileId":  "f-updated",
						"removed": false,
						"file": map[string]any{
							"id":       "f-updated",
							"name":     "updated.txt",
							"mimeType": "text/plain",
							"size":     99, // numeric JSON int also supported
						},
					},
				},
			})
		default:
			http.Error(w, "unexpected token", http.StatusBadRequest)
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := newTestClient(srv)
	ctx := context.Background()

	email, err := c.AboutEmail(ctx)
	if err != nil || email != "alice@example.com" {
		t.Fatalf("AboutEmail = (%q, %v)", email, err)
	}

	rootID, err := c.GetRootID(ctx)
	if err != nil || rootID != "0ARootFolderID" {
		t.Fatalf("GetRootID = (%q, %v)", rootID, err)
	}

	children, err := c.ListFolderChildren(ctx, "parent'1")
	if err != nil {
		t.Fatalf("ListFolderChildren failed: %v", err)
	}
	if len(children) != 2 {
		t.Fatalf("expected 2 paginated children, got %d", len(children))
	}
	if children[0].Size != 42 || children[0].Version != 3 || children[0].MD5Checksum != "deadbeef" {
		t.Errorf("unexpected child[0]: %+v", children[0])
	}
	if children[1].ShortcutTarget == nil || children[1].ShortcutTarget.TargetID != "target-folder" {
		t.Errorf("unexpected shortcut details: %+v", children[1].ShortcutTarget)
	}

	shared, err := c.ListSharedWithMeFolders(ctx)
	if err != nil || len(shared) != 2 {
		t.Fatalf("ListSharedWithMeFolders = (%d, %v)", len(shared), err)
	}

	gotFile, err := c.GetFile(ctx, "file-123")
	if err != nil || gotFile.Size != 1024 || gotFile.Version != 7 || gotFile.WebViewLink == "" {
		t.Fatalf("GetFile = (%+v, %v)", gotFile, err)
	}

	if _, err := c.GetFile(ctx, "missing-id"); !IsNotFound(err) {
		t.Errorf("expected IsNotFound(err)==true, got %v", err)
	}

	var dlBuf bytes.Buffer
	if err := c.DownloadFile(ctx, "file-123", &dlBuf); err != nil || dlBuf.String() != "binary-payload-hello" {
		t.Fatalf("DownloadFile = (%q, %v)", dlBuf.String(), err)
	}

	var expBuf bytes.Buffer
	if err := c.ExportFile(ctx, "file-123", "application/vnd.oasis.opendocument.text", &expBuf); err != nil || expBuf.String() != "exported-odt-bytes" {
		t.Fatalf("ExportFile = (%q, %v)", expBuf.String(), err)
	}

	created, err := c.CreateFolder(ctx, "Work", "0ARootFolderID")
	if err != nil || created.ID != "new-folder-id" || created.Name != "Work" {
		t.Fatalf("CreateFolder = (%+v, %v)", created, err)
	}

	moved, err := c.MoveOrRenameFile(ctx, "file-123", "renamed.pdf", "new-parent", "old-parent")
	if err != nil || moved.Name != "renamed.pdf" || len(moved.Parents) != 1 || moved.Parents[0] != "new-parent" {
		t.Fatalf("MoveOrRenameFile = (%+v, %v)", moved, err)
	}

	if err := c.TrashFile(ctx, "file-123"); err != nil {
		t.Fatalf("TrashFile failed: %v", err)
	}

	startTok, err := c.GetStartPageToken(ctx)
	if err != nil || startTok != "100" {
		t.Fatalf("GetStartPageToken = (%q, %v)", startTok, err)
	}

	changes, nextTok, newStart, err := c.ListChanges(ctx, startTok)
	if err != nil {
		t.Fatalf("ListChanges failed: %v", err)
	}
	if nextTok != "" || newStart != "102" || len(changes) != 2 {
		t.Fatalf("unexpected ListChanges result: len=%d next=%q newStart=%q", len(changes), nextTok, newStart)
	}
	if !changes[0].Removed || changes[0].FileID != "f-removed" {
		t.Errorf("unexpected change[0]: %+v", changes[0])
	}
	if changes[1].File == nil || changes[1].File.Name != "updated.txt" || changes[1].File.Size != 99 {
		t.Errorf("unexpected change[1]: %+v", changes[1])
	}
}

func TestClient_RetriesOn429And503(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		switch n {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit"}}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"backend unavailable"}}`))
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "recovered-root"})
		}
	}))
	defer srv.Close()

	c := newTestClient(srv)
	id, err := c.GetRootID(context.Background())
	if err != nil {
		t.Fatalf("GetRootID after transient errors failed: %v", err)
	}
	if id != "recovered-root" {
		t.Errorf("unexpected id: %q", id)
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("expected 3 attempts (429 -> 503 -> 200), got %d", got)
	}

	// Non-retryable 400 must fail immediately on first attempt.
	var badAttempts atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badAttempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
	}))
	defer badSrv.Close()

	c2 := newTestClient(badSrv)
	if _, err := c2.GetRootID(context.Background()); err == nil {
		t.Fatal("expected error on 400")
	}
	if badAttempts.Load() != 1 {
		t.Errorf("expected 1 attempt on 400, got %d", badAttempts.Load())
	}

	// Context cancellation during retry backoff returns immediately.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer slowSrv.Close()

	c3 := newTestClient(slowSrv, WithRetryBaseDelay(5*time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := c3.GetRootID(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expected DeadlineExceeded during retry sleep, got %v", err)
	}
}

func TestUpload_MultipartCreateAndUpdate(t *testing.T) {
	var (
		mu              sync.Mutex
		lastMethod      string
		lastPath        string
		lastUploadType  string
		lastMeta        map[string]any
		lastContentMime string
		lastContentBody []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/related" {
			http.Error(w, "expected multipart/related", http.StatusBadRequest)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])

		p1, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var meta map[string]any
		if err := json.NewDecoder(p1).Decode(&meta); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		p2, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		content, err := io.ReadAll(p2)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		mu.Lock()
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastUploadType = r.URL.Query().Get("uploadType")
		lastMeta = meta
		lastContentMime = p2.Header.Get("Content-Type")
		lastContentBody = content
		mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       "uploaded-id",
			"name":     "doc",
			"mimeType": DocMime,
			"size":     strconv.Itoa(len(content)),
		})
	}))
	defer srv.Close()

	c := newTestClient(srv, WithResumableThreshold(1024))
	ctx := context.Background()

	// 1. POST UploadNewFile converting ODT into Google Doc.
	odtBytes := []byte("fake-odt-zip-payload")
	rf, err := c.UploadNewFile(ctx, "Proposal", "parent-1", "application/vnd.oasis.opendocument.text", DocMime, bytes.NewReader(odtBytes), int64(len(odtBytes)))
	if err != nil {
		t.Fatalf("UploadNewFile(multipart) failed: %v", err)
	}
	if rf.ID != "uploaded-id" {
		t.Errorf("unexpected file ID: %q", rf.ID)
	}

	mu.Lock()
	if lastMethod != http.MethodPost || lastPath != "/upload/drive/v3/files" || lastUploadType != "multipart" {
		t.Errorf("unexpected POST request: method=%s path=%s uploadType=%s", lastMethod, lastPath, lastUploadType)
	}
	if lastMeta["name"] != "Proposal" || lastMeta["mimeType"] != DocMime {
		t.Errorf("unexpected metadata: %+v", lastMeta)
	}
	if lastContentMime != "application/vnd.oasis.opendocument.text" || !bytes.Equal(lastContentBody, odtBytes) {
		t.Errorf("unexpected content part: mime=%q body=%q", lastContentMime, lastContentBody)
	}
	mu.Unlock()

	// 2. PATCH UpdateFileContent (re-uploading edited ODT back into Google Doc).
	updatedBytes := []byte("updated-odt-zip-payload-v2")
	rf2, err := c.UpdateFileContent(ctx, "doc-99", "application/vnd.oasis.opendocument.text", bytes.NewReader(updatedBytes), int64(len(updatedBytes)))
	if err != nil {
		t.Fatalf("UpdateFileContent(multipart) failed: %v", err)
	}
	if rf2.Size != int64(len(updatedBytes)) {
		t.Errorf("unexpected updated size: %d", rf2.Size)
	}

	mu.Lock()
	if lastMethod != http.MethodPatch || lastPath != "/upload/drive/v3/files/doc-99" || lastUploadType != "multipart" {
		t.Errorf("unexpected PATCH request: method=%s path=%s uploadType=%s", lastMethod, lastPath, lastUploadType)
	}
	if !bytes.Equal(lastContentBody, updatedBytes) {
		t.Errorf("unexpected patched bytes: %q", lastContentBody)
	}
	mu.Unlock()
}

func TestUpload_ResumableKnownAndUnknownSizeWith308AndRetry(t *testing.T) {
	type sessionState struct {
		method      string
		path        string
		contentType string
		contentLen  string
		buf         bytes.Buffer
		ranges      []string
		injected503 bool
		partialOnce bool
	}

	var (
		mu       sync.Mutex
		sessions = map[string]*sessionState{}
		seq      int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/upload/drive/v3/files") && r.URL.Query().Get("uploadType") == "resumable" {
			mu.Lock()
			seq++
			id := fmt.Sprintf("sess-%d", seq)
			sessions[id] = &sessionState{
				method:      r.Method,
				path:        r.URL.Path,
				contentType: r.Header.Get("X-Upload-Content-Type"),
				contentLen:  r.Header.Get("X-Upload-Content-Length"),
			}
			mu.Unlock()
			w.Header().Set("Location", "/resumable/"+id)
			w.WriteHeader(http.StatusOK)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/resumable/") {
			id := strings.TrimPrefix(r.URL.Path, "/resumable/")
			mu.Lock()
			st := sessions[id]
			mu.Unlock()
			if st == nil {
				http.Error(w, "unknown session", http.StatusNotFound)
				return
			}

			chunkData, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			cr := r.Header.Get("Content-Range")

			mu.Lock()
			// Inject a transient 503 once on the first session to test chunk retry.
			if id == "sess-1" && !st.injected503 && st.buf.Len() > 0 {
				st.injected503 = true
				mu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}

			st.ranges = append(st.ranges, cr)

			// Parse "bytes start-end/total" or "bytes start-end/*"
			spec := strings.TrimPrefix(cr, "bytes ")
			rangePart, totalPart, ok := strings.Cut(spec, "/")
			if !ok {
				mu.Unlock()
				http.Error(w, "bad Content-Range", http.StatusBadRequest)
				return
			}
			startStr, endStr, _ := strings.Cut(rangePart, "-")
			start, _ := strconv.ParseInt(startStr, 10, 64)
			end, _ := strconv.ParseInt(endStr, 10, 64)

			if start != int64(st.buf.Len()) {
				mu.Unlock()
				http.Error(w, fmt.Sprintf("offset mismatch: got %d want %d", start, st.buf.Len()), http.StatusBadRequest)
				return
			}

			// Simulate a partial chunk acceptance on the very first chunk of sess-1!
			if id == "sess-1" && !st.partialOnce && len(chunkData) > 100 {
				st.partialOnce = true
				accept := len(chunkData) / 2
				st.buf.Write(chunkData[:accept])
				ackedEnd := int64(st.buf.Len() - 1)
				mu.Unlock()
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", ackedEnd))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}

			st.buf.Write(chunkData)
			totalLen := int64(st.buf.Len())

			if totalPart != "*" {
				expectedTotal, _ := strconv.ParseInt(totalPart, 10, 64)
				if end+1 == expectedTotal && totalLen == expectedTotal {
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":   "resumable-" + id,
						"name": "big.bin",
						"size": strconv.FormatInt(totalLen, 10),
					})
					return
				}
			}

			ackedEnd := totalLen - 1
			mu.Unlock()
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", ackedEnd))
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := newTestClient(srv, WithResumableThreshold(512))
	c.chunkSize = 400 // Small chunk size for fast multi-chunk testing.
	ctx := context.Background()

	// 1. Known size > threshold (1050 bytes -> 3 chunks + partial ack + 503 retry).
	payload1 := bytes.Repeat([]byte("ABCDEFGH01"), 105) // 1050 bytes
	rf1, err := c.UploadNewFile(ctx, "big.bin", "root", "application/octet-stream", "", bytes.NewReader(payload1), int64(len(payload1)))
	if err != nil {
		t.Fatalf("UploadNewFile(resumable known size) failed: %v", err)
	}
	if rf1.ID != "resumable-sess-1" || rf1.Size != 1050 {
		t.Fatalf("unexpected rf1: %+v", rf1)
	}
	mu.Lock()
	s1 := sessions["sess-1"]
	if s1.method != http.MethodPost || s1.contentLen != "1050" || !bytes.Equal(s1.buf.Bytes(), payload1) {
		t.Errorf("sess-1 mismatch: method=%s len=%s bytesEqual=%v", s1.method, s1.contentLen, bytes.Equal(s1.buf.Bytes(), payload1))
	}
	mu.Unlock()

	// 2. Unknown size (size = -1) with exact multiple of chunkSize (800 bytes = 2 * 400) via PATCH.
	payload2 := bytes.Repeat([]byte("XYZ12345"), 100) // 800 bytes
	rf2, err := c.UpdateFileContent(ctx, "existing-file", "application/octet-stream", bytes.NewReader(payload2), -1)
	if err != nil {
		t.Fatalf("UpdateFileContent(resumable unknown exact multiple) failed: %v", err)
	}
	if rf2.Size != 800 {
		t.Fatalf("unexpected rf2: %+v", rf2)
	}
	mu.Lock()
	s2 := sessions["sess-2"]
	if s2.method != http.MethodPatch || s2.path != "/upload/drive/v3/files/existing-file" || s2.contentLen != "" {
		t.Errorf("sess-2 initiation mismatch: method=%s path=%s contentLen=%q", s2.method, s2.path, s2.contentLen)
	}
	if !bytes.Equal(s2.buf.Bytes(), payload2) {
		t.Errorf("sess-2 reassembled bytes mismatch: got %d bytes", s2.buf.Len())
	}
	if len(s2.ranges) != 2 || s2.ranges[0] != "bytes 0-399/*" || s2.ranges[1] != "bytes 400-799/800" {
		t.Errorf("unexpected sess-2 Content-Range sequence: %v", s2.ranges)
	}
	mu.Unlock()

	// 3. Unknown size (size = -1) with non-multiple of chunkSize (925 bytes).
	payload3 := bytes.Repeat([]byte("Q"), 925)
	rf3, err := c.UploadNewFile(ctx, "stream.bin", "", "application/octet-stream", "", bytes.NewReader(payload3), -1)
	if err != nil {
		t.Fatalf("UploadNewFile(resumable unknown non-multiple) failed: %v", err)
	}
	if rf3.Size != 925 {
		t.Fatalf("unexpected rf3: %+v", rf3)
	}
	mu.Lock()
	s3 := sessions["sess-3"]
	if !bytes.Equal(s3.buf.Bytes(), payload3) {
		t.Errorf("sess-3 reassembled bytes mismatch")
	}
	if len(s3.ranges) != 3 || s3.ranges[0] != "bytes 0-399/*" || s3.ranges[1] != "bytes 400-799/*" || s3.ranges[2] != "bytes 800-924/925" {
		t.Errorf("unexpected sess-3 Content-Range sequence: %v", s3.ranges)
	}
	mu.Unlock()
}

func TestClient_ExportFileViaLinkAndSizeLimitError(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/files/slide-1":
			if r.URL.Query().Get("fields") != "exportLinks" {
				t.Errorf("unexpected fields query: %q", r.URL.Query().Get("fields"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"exportLinks": map[string]string{
					"application/vnd.oasis.opendocument.presentation": srvURL + "/direct-export/slide-1.odp",
				},
			})
		case "/direct-export/slide-1.odp":
			if got := r.Header.Get("Authorization"); got != "Bearer test-access-token" {
				t.Errorf("missing Bearer auth header on exportLinks fetch: %q", got)
			}
			_, _ = w.Write([]byte("large-odp-payload"))
		case "/drive/v3/files/slide-1/export":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"This file is too large to be exported."}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	c := newTestClient(srv)
	ctx := context.Background()

	var expBuf bytes.Buffer
	err := c.ExportFile(ctx, "slide-1", "application/vnd.oasis.opendocument.presentation", &expBuf)
	if !IsExportSizeLimitError(err) {
		t.Fatalf("expected IsExportSizeLimitError(err)==true, got %v", err)
	}

	var linkBuf bytes.Buffer
	if err := c.ExportFileViaLink(ctx, "slide-1", "application/vnd.oasis.opendocument.presentation", &linkBuf); err != nil {
		t.Fatalf("ExportFileViaLink failed: %v", err)
	}
	if linkBuf.String() != "large-odp-payload" {
		t.Fatalf("unexpected ExportFileViaLink payload: %q", linkBuf.String())
	}
}

func TestClient_APIErrorReasonAndExportHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Bad Request","errors":[{"reason":"badRequest","message":"Bad Request"}]}}`))
	}))
	defer srv.Close()

	c := newTestClient(srv)
	var buf bytes.Buffer
	err := c.ExportFile(context.Background(), "slide-bad", "application/vnd.oasis.opendocument.presentation", &buf)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "400 (badRequest): Bad Request") {
		t.Fatalf("unexpected error string: %v", err)
	}
	if !IsExportLinkRetryableError(err) {
		t.Fatalf("expected IsExportLinkRetryableError(400) == true")
	}
	if !IsPermanentExportError(err) {
		t.Fatalf("expected IsPermanentExportError(400) == true")
	}

	raw := string(FormatDesktopShortcutWithIcon("Deck", "https://docs.google.com/presentation/d/123/edit", "/tmp/driveway-error.svg"))
	if !strings.Contains(raw, "Icon=/tmp/driveway-error.svg\n") {
		t.Fatalf("expected custom Icon in .desktop shortcut, got:\n%s", raw)
	}
}

func TestClient_HTMLAPIErrorSanitized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>Google Docs encountered an error</body></html>`))
	}))
	defer srv.Close()

	c := newTestClient(srv)
	var buf bytes.Buffer
	err := c.DownloadFile(context.Background(), "bad-html", &buf)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if strings.Contains(err.Error(), "<html") || strings.Contains(err.Error(), "<!DOCTYPE") {
		t.Fatalf("expected HTML stripped from error string, got: %v", err)
	}
	if err.Error() != "drive API HTTP 500: Internal Server Error" {
		t.Fatalf("unexpected error string: %v", err)
	}
}

func TestDesktopShortcutSecuritySanitization(t *testing.T) {
	// Reject non-HTTPS schemes, userinfo, and malformed URLs.
	for _, badURL := range []string{
		"",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"smb://attacker/share",
		"http://docs.google.com/document/d/123",
		"https://docs.google.com@evil.com/phish",
		"https://docs.google.com/d\x00/123",
	} {
		raw := FormatDesktopShortcutWithIcon("Evil\u202eDoc\u2028\x07\\path", badURL, "icon\nEvil=1\\x")
		if got := ParseDesktopShortcutURL(raw); got != "" {
			t.Fatalf("expected empty URL for %q, got %q", badURL, got)
		}
		text := string(raw)
		for _, forbidden := range []string{"\u202e", "\u2028", "\x07", "\nEvil=1"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("shortcut contained forbidden sequence %q:\n%s", forbidden, text)
			}
		}
		if !strings.Contains(text, `Name=EvilDoc\\path`) {
			t.Fatalf("expected backslash escaped and control/BiDi chars stripped in Name, got:\n%s", text)
		}
		if !strings.Contains(text, `Icon=icon Evil=1\\x`) {
			t.Fatalf("expected sanitized Icon, got:\n%s", text)
		}
	}

	if got := SafeDesktopShortcutURL("file:///etc/passwd", "id/with space"); got != "https://drive.google.com/open?id=id%2Fwith+space" {
		t.Fatalf("SafeDesktopShortcutURL fallback = %q", got)
	}
	if got := SafeDesktopShortcutURL("https://docs.google.com/document/d/1/edit", "id1"); got != "https://docs.google.com/document/d/1/edit" {
		t.Fatalf("SafeDesktopShortcutURL valid = %q", got)
	}
}

func TestClient_SSRFProtection_ExportLinksAndResumableLocation(t *testing.T) {
	var evilCalled atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilCalled.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/drive/v3/files/bad-export":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"exportLinks": map[string]string{
					"application/pdf": evilSrv.URL + "/steal-token",
				},
			})
		case r.URL.Path == "/drive/v3/files/ext-https":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"exportLinks": map[string]string{
					"application/pdf": "https://evil.example.com/steal",
				},
			})
		case r.URL.Path == "/upload/drive/v3/files" && r.URL.Query().Get("uploadType") == "resumable":
			w.Header().Set("Location", evilSrv.URL+"/steal-upload")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestClient(srv, WithResumableThreshold(10))
	ctx := context.Background()

	var buf bytes.Buffer
	if err := c.ExportFileViaLink(ctx, "bad-export", "application/pdf", &buf); err == nil {
		t.Fatal("expected ExportFileViaLink to reject untrusted local HTTP host")
	}
	if err := c.ExportFileViaLink(ctx, "ext-https", "application/pdf", &buf); err == nil {
		t.Fatal("expected ExportFileViaLink to reject untrusted HTTPS host")
	}
	if _, err := c.UploadNewFile(ctx, "big.bin", "root", "application/octet-stream", "", strings.NewReader("0123456789abcdef"), 16); err == nil {
		t.Fatal("expected resumable upload to reject untrusted Location header")
	}
	if evilCalled.Load() != 0 {
		t.Fatalf("untrusted server was contacted %d times (Bearer token leak risk!)", evilCalled.Load())
	}

	// Production HTTPS client must reject plaintext http:// even for googleapis.com.
	prodClient := NewHTTPClient(staticTokenProvider{token: "prod-tok"})
	if _, err := prodClient.validateTrustedURL("http://www.googleapis.com/drive/v3/files/1", defaultBaseURL); err == nil {
		t.Fatal("expected production client to reject http://")
	}
	if _, err := prodClient.validateTrustedURL("https://doc-0.googleusercontent.com/export", defaultBaseURL); err != nil {
		t.Fatalf("expected googleusercontent.com allowed, got %v", err)
	}
	if _, err := prodClient.validateTrustedURL("https://docs.google.com@evil.com/x", defaultBaseURL); err == nil {
		t.Fatal("expected userinfo URL rejected")
	}
}

func TestClient_DefensiveLimits(t *testing.T) {
	// 1. validateFileID rejects traversal and control characters across endpoints.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/files":
			pt := r.URL.Query().Get("pageToken")
			next := "tok-a"
			if pt == "" || pt == "tok-b" {
				next = "tok-a"
			} else if pt == "tok-a" {
				next = "tok-b"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"nextPageToken": next, "files": []any{}})
		case "/drive/v3/changes":
			pt := r.URL.Query().Get("pageToken")
			next := "c1"
			if pt == "c1" {
				next = "c2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"nextPageToken": next, "changes": []any{}})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	c := newTestClient(srv, WithResumableThreshold(8))
	ctx := context.Background()

	for _, badID := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "a\nb"} {
		if _, err := c.GetFile(ctx, badID); err == nil {
			t.Errorf("GetFile(%q) should fail", badID)
		}
		if err := c.DownloadFile(ctx, badID, io.Discard); err == nil {
			t.Errorf("DownloadFile(%q) should fail", badID)
		}
		if err := c.ExportFile(ctx, badID, "application/pdf", io.Discard); err == nil {
			t.Errorf("ExportFile(%q) should fail", badID)
		}
		if err := c.ExportFileViaLink(ctx, badID, "application/pdf", io.Discard); err == nil {
			t.Errorf("ExportFileViaLink(%q) should fail", badID)
		}
		if _, err := c.ListFolderChildren(ctx, badID); err == nil {
			t.Errorf("ListFolderChildren(%q) should fail", badID)
		}
		if _, err := c.MoveOrRenameFile(ctx, badID, "x", "", ""); err == nil {
			t.Errorf("MoveOrRenameFile(%q) should fail", badID)
		}
		if err := c.TrashFile(ctx, badID); err == nil {
			t.Errorf("TrashFile(%q) should fail", badID)
		}
		if _, err := c.UpdateFileContent(ctx, badID, "text/plain", strings.NewReader("hi"), 2); err == nil {
			t.Errorf("UpdateFileContent(%q) should fail", badID)
		}
	}

	// 2. Pagination cycle detection in listFilesQuery and ListChanges.
	if _, err := c.ListFolderChildren(ctx, "root"); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected pagination cycle error in ListFolderChildren, got %v", err)
	}
	if _, _, _, err := c.ListChanges(ctx, "c1"); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected pagination cycle error in ListChanges, got %v", err)
	}

	// 3. uploadMultipart caps read at resumableThreshold+1 when stream grows beyond declared size.
	if _, err := c.UploadNewFile(ctx, "grew.txt", "root", "text/plain", "", strings.NewReader("0123456789ABCDEF"), 4); err == nil {
		t.Fatal("expected uploadMultipart to fail when reader exceeds resumableThreshold")
	}

	// 4. Retry-After overflow/negative/cap guards.
	if d := c.backoffDelay(0, "99999999999999999"); d != maxRetryAfterDelay {
		t.Fatalf("expected Retry-After capped at %v, got %v", maxRetryAfterDelay, d)
	}
	if d := c.backoffDelay(0, "-5"); d <= 0 || d > maxRetryAfterDelay {
		t.Fatalf("expected positive bounded fallback for negative Retry-After, got %v", d)
	}
}

func TestHTTPClient_ListAllFilesPaginationAndProgress(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/files" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		queries = append(queries, q.Get("q"))
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("pageToken") {
		case "":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"nextPageToken": "p2",
				"files": []map[string]any{
					{"id": "f1", "name": "Doc1", "mimeType": "text/plain", "parents": []string{"root"}},
					{"id": "d1", "name": "Dir1", "mimeType": FolderMimeType, "parents": []string{"root"}},
				},
			})
		case "p2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{"id": "f2", "name": "Doc2", "mimeType": "text/plain", "parents": []string{"d1"}},
				},
			})
		default:
			http.Error(w, "unexpected pageToken", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	c := newTestClient(srv)
	var pages []int
	files, err := c.ListAllFiles(context.Background(), func(loaded int) {
		pages = append(pages, loaded)
	})
	if err != nil {
		t.Fatalf("ListAllFiles: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("got %d files, want 3", len(files))
	}
	if len(pages) != 2 || pages[0] != 2 || pages[1] != 3 {
		t.Fatalf("onPage progress = %v, want [2 3]", pages)
	}
	for _, q := range queries {
		if q != "trashed = false" {
			t.Fatalf("query = %q, want %q", q, "trashed = false")
		}
	}
}

func TestHTTPClient_ListMultiFolderChildren(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/files" {
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"files": []map[string]any{
				{"id": "f1", "name": "A.txt", "mimeType": "text/plain", "parents": []string{"d1"}},
				{"id": "f2", "name": "B.txt", "mimeType": "text/plain", "parents": []string{"d2"}},
			},
		})
	}))
	defer srv.Close()

	c := newTestClient(srv)
	files, err := c.ListMultiFolderChildren(context.Background(), []string{"d1", "d2"})
	if err != nil {
		t.Fatalf("ListMultiFolderChildren: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("got %d files, want 2", len(files))
	}
	wantQ := "('d1' in parents or 'd2' in parents) and trashed = false"
	if gotQuery != wantQ {
		t.Fatalf("query = %q, want %q", gotQuery, wantQ)
	}
}

func TestAboutQuota(t *testing.T) {
	var gotFields string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/about" {
			http.NotFound(w, r)
			return
		}
		gotFields = r.URL.Query().Get("fields")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"storageQuota": {
				"limit": "16106127360",
				"usage": "5368709120",
				"usageInDrive": "4294967296",
				"usageInDriveTrash": 1073741824
			}
		}`))
	}))
	defer srv.Close()

	c := newTestClient(srv)
	q, err := c.AboutQuota(context.Background())
	if err != nil {
		t.Fatalf("AboutQuota: %v", err)
	}
	wantFields := "storageQuota(limit,usage,usageInDrive,usageInDriveTrash)"
	if gotFields != wantFields {
		t.Fatalf("fields = %q, want %q", gotFields, wantFields)
	}
	if q.Limit != 16106127360 {
		t.Errorf("Limit = %d, want 16106127360", q.Limit)
	}
	if q.Usage != 5368709120 {
		t.Errorf("Usage = %d, want 5368709120", q.Usage)
	}
	if q.UsageInDrive != 4294967296 {
		t.Errorf("UsageInDrive = %d, want 4294967296", q.UsageInDrive)
	}
	if q.UsageInDriveTrash != 1073741824 {
		t.Errorf("UsageInDriveTrash = %d, want 1073741824", q.UsageInDriveTrash)
	}
}

func TestProbeOnline(t *testing.T) {
	t.Run("401_without_token_refresh_proves_online", func(t *testing.T) {
		var tokenCalls atomic.Int32
		tp := &fakeTokenProvider{fn: func(context.Context) (string, error) {
			tokenCalls.Add(1)
			return "tok", nil
		}}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				t.Errorf("expected HEAD probe, got %s", r.Method)
			}
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		c := NewHTTPClient(tp, WithBaseURL(srv.URL+"/drive/v3"), WithRetryBaseDelay(time.Millisecond))
		if err := c.ProbeOnline(context.Background()); err != nil {
			t.Fatalf("ProbeOnline failed on 401: %v", err)
		}
		if tokenCalls.Load() != 0 {
			t.Fatalf("expected 0 AccessToken calls during ProbeOnline, got %d", tokenCalls.Load())
		}
	})

	t.Run("503_and_closed_server_report_offline", func(t *testing.T) {
		srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv503.Close()
		c503 := newTestClient(srv503)
		if err := c503.ProbeOnline(context.Background()); err == nil {
			t.Fatal("expected ProbeOnline error on 503")
		}

		dead := httptest.NewServer(http.NotFoundHandler())
		dead.Close()
		cDead := newTestClient(dead)
		if err := cDead.ProbeOnline(context.Background()); err == nil {
			t.Fatal("expected ProbeOnline error on closed server")
		}
	})

	t.Run("captive_portal_redirect_reports_offline", func(t *testing.T) {
		portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer portal.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, portal.URL+"/login", http.StatusFound)
		}))
		defer srv.Close()

		c := NewHTTPClient(nil, WithBaseURL(srv.URL+"/drive/v3"))
		if err := c.ProbeOnline(context.Background()); err == nil {
			t.Fatal("expected ProbeOnline error on untrusted cross-host redirect")
		}
	})
}

func TestClient_RetriesTransientAccessTokenError(t *testing.T) {
	var tokenCalls atomic.Int32
	tp := &fakeTokenProvider{fn: func(context.Context) (string, error) {
		if tokenCalls.Add(1) == 1 {
			return "", io.ErrUnexpectedEOF
		}
		return "recovered-token", nil
	}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer recovered-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "root-ok"})
	}))
	defer srv.Close()

	c := NewHTTPClient(tp, WithBaseURL(srv.URL+"/drive/v3"), WithRetryBaseDelay(time.Millisecond))
	id, err := c.GetRootID(context.Background())
	if err != nil {
		t.Fatalf("GetRootID failed after transient token error: %v", err)
	}
	if id != "root-ok" {
		t.Fatalf("id = %q, want root-ok", id)
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("tokenCalls = %d, want 2", tokenCalls.Load())
	}
}
