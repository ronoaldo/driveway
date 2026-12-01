//go:build realdrive

package e2e_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ronoaldo/driveway/internal/auth"
	"github.com/ronoaldo/driveway/internal/drive"
)

// TestRealDriveSmoke runs a minimal live Google Drive API v3 compatibility check
// against an isolated test folder when credentials, token, and folder ID are provided.
func TestRealDriveSmoke(t *testing.T) {
	credsPath := strings.TrimSpace(os.Getenv("GDRIVE_TEST_CREDENTIALS"))
	tokenPath := strings.TrimSpace(os.Getenv("GDRIVE_TEST_TOKEN"))
	folderID := strings.TrimSpace(os.Getenv("GDRIVE_TEST_FOLDER_ID"))

	if credsPath == "" || tokenPath == "" || folderID == "" {
		t.Skip("skipping real Google Drive smoke test: set GDRIVE_TEST_CREDENTIALS, GDRIVE_TEST_TOKEN, and GDRIVE_TEST_FOLDER_ID to run")
	}

	creds, err := auth.LoadCredentials(credsPath)
	if err != nil {
		t.Fatalf("load credentials from %q: %v", credsPath, err)
	}

	authMgr := auth.NewManager(creds, tokenPath, nil)
	if !authMgr.HasToken() {
		t.Fatalf("no valid token found at %q", tokenPath)
	}

	client := drive.NewHTTPClient(authMgr)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. Verify About endpoint returns authenticated account email.
	email, err := client.AboutEmail(ctx)
	if err != nil {
		t.Fatalf("AboutEmail: %v", err)
	}
	if strings.TrimSpace(email) == "" {
		t.Fatalf("AboutEmail returned empty email")
	}
	t.Logf("authenticated against real Google Drive as %s", email)

	// 2. Verify listing children of the isolated test folder works.
	children, err := client.ListFolderChildren(ctx, folderID)
	if err != nil {
		t.Fatalf("ListFolderChildren(%q): %v", folderID, err)
	}
	t.Logf("test folder %q currently contains %d entries", folderID, len(children))

	// 3. Upload a single temporary test file, download it back, and trash it.
	fileName := fmt.Sprintf("driveway-smoke-%d.txt", time.Now().UTC().UnixNano())
	payload := []byte("driveway real Drive API v3 smoke test payload\n")

	uploaded, err := client.UploadNewFile(
		ctx,
		fileName,
		folderID,
		"text/plain",
		"",
		bytes.NewReader(payload),
		int64(len(payload)),
	)
	if err != nil {
		t.Fatalf("UploadNewFile(%q): %v", fileName, err)
	}
	if uploaded == nil || uploaded.ID == "" {
		t.Fatalf("UploadNewFile returned invalid metadata: %+v", uploaded)
	}

	trashed := false
	defer func() {
		if !trashed {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cleanCancel()
			_ = client.TrashFile(cleanCtx, uploaded.ID)
		}
	}()

	var downloaded bytes.Buffer
	if err := client.DownloadFile(ctx, uploaded.ID, &downloaded); err != nil {
		t.Fatalf("DownloadFile(%q): %v", uploaded.ID, err)
	}
	if !bytes.Equal(downloaded.Bytes(), payload) {
		t.Fatalf("downloaded payload mismatch: got %q, want %q", downloaded.String(), string(payload))
	}

	if err := client.TrashFile(ctx, uploaded.ID); err != nil {
		t.Fatalf("TrashFile(%q): %v", uploaded.ID, err)
	}
	trashed = true

	meta, err := client.GetFile(ctx, uploaded.ID)
	if err != nil {
		if !drive.IsNotFound(err) {
			t.Fatalf("GetFile(%q) after TrashFile: %v", uploaded.ID, err)
		}
		return
	}
	if !meta.Trashed {
		t.Fatalf("expected uploaded smoke file %q to be trashed, got Trashed=false", uploaded.ID)
	}
}
