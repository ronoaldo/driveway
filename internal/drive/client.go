package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/netcheck"
)

const (
	defaultBaseURL            = "https://www.googleapis.com/drive/v3"
	defaultUploadURL          = "https://www.googleapis.com/upload/drive/v3"
	defaultRetryBaseDelay     = 500 * time.Millisecond
	defaultMaxRetries         = 5
	defaultResumableThreshold = 5 * 1024 * 1024 // 5 MiB
	defaultChunkSize          = 4 * 1024 * 1024 // 4 MiB (multiple of 256 KiB)
	maxRetryAfterDelay        = 5 * time.Minute
	maxPaginationPages        = 10000
	maxJSONResponseBytes      = 32 << 20 // 32 MiB
	maxDrainBytes             = 64 << 10 // 64 KiB

	fileFields = "id,name,mimeType,parents,md5Checksum,size,modifiedTime,version,trashed,webViewLink,shared,shortcutDetails(targetId,targetMimeType)"
)

// TokenProvider supplies valid OAuth 2.0 Bearer access tokens for Drive API requests.
type TokenProvider interface {
	AccessToken(ctx context.Context) (string, error)
}

// ShortcutDetails identifies the target of a Google Drive shortcut item.
type ShortcutDetails struct {
	TargetID       string `json:"targetId"`
	TargetMimeType string `json:"targetMimeType"`
}

// RemoteFile represents metadata for a Google Drive file, folder, or shortcut.
type RemoteFile struct {
	ID             string           `json:"id"`
	Name           string           `json:"name"`
	MimeType       string           `json:"mimeType"`
	Parents        []string         `json:"parents"`
	MD5Checksum    string           `json:"md5Checksum"`
	Size           int64            `json:"size"`
	ModifiedTime   time.Time        `json:"modifiedTime"`
	Version        int64            `json:"version"`
	Trashed        bool             `json:"trashed"`
	WebViewLink    string           `json:"webViewLink"`
	Shared         bool             `json:"shared"`
	ShortcutTarget *ShortcutDetails `json:"shortcutDetails,omitempty"`
}

// Change represents a single delta event returned by the Google Drive Changes API.
type Change struct {
	FileID  string      `json:"fileId"`
	Removed bool        `json:"removed"`
	File    *RemoteFile `json:"file,omitempty"`
}

// APIError represents an unsuccessful HTTP response from the Google Drive API.
type APIError struct {
	StatusCode int
	Reason     string
	Message    string
	Body       string
}

func (e *APIError) Error() string {
	reason := ""
	if e.Reason != "" {
		reason = " (" + e.Reason + ")"
	}
	if e.Message != "" {
		return fmt.Sprintf("drive API HTTP %d%s: %s", e.StatusCode, reason, e.Message)
	}
	if e.Body != "" {
		body := e.Body
		if len(body) > 240 {
			body = body[:240] + "..."
		}
		return fmt.Sprintf("drive API HTTP %d%s: %s", e.StatusCode, reason, body)
	}
	return fmt.Sprintf("drive API HTTP %d%s", e.StatusCode, reason)
}

// IsNotFound reports whether err represents an HTTP 404 response from the Drive API.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// IsExportSizeLimitError reports whether err represents an HTTP 403 export size limit error.
func IsExportSizeLimitError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		return false
	}
	msg := strings.ToLower(apiErr.Message + " " + apiErr.Body)
	return strings.Contains(msg, "too large to be exported") || strings.Contains(msg, "exportsizelimitexceeded")
}

// IsExportLinkRetryableError reports whether an ExportFile failure may succeed via exportLinks.
func IsExportLinkRetryableError(err error) bool {
	if IsExportSizeLimitError(err) {
		return true
	}
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest
}

// IsPermanentExportError reports whether err represents a non-transient Drive API
// error during Workspace export (such as HTTP 400 Bad Request) where retrying
// the same export is unlikely to succeed.
func IsPermanentExportError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		return true
	default:
		return false
	}
}

// ExportLinkClient is an optional extension of Client that supports exporting
// large Workspace files via the file metadata's exportLinks URLs.
type ExportLinkClient interface {
	ExportFileViaLink(ctx context.Context, fileID, exportMime string, w io.Writer) error
}

// Client defines the Google Drive API v3 operations required by driveway.
type Client interface {
	AboutEmail(ctx context.Context) (string, error)
	GetRootID(ctx context.Context) (string, error)
	ListFolderChildren(ctx context.Context, folderID string) ([]RemoteFile, error)
	ListSharedWithMeFolders(ctx context.Context) ([]RemoteFile, error)
	GetFile(ctx context.Context, fileID string) (*RemoteFile, error)
	DownloadFile(ctx context.Context, fileID string, w io.Writer) error
	ExportFile(ctx context.Context, fileID, exportMime string, w io.Writer) error
	CreateFolder(ctx context.Context, name, parentID string) (*RemoteFile, error)
	UploadNewFile(ctx context.Context, name, parentID, contentMime, targetDriveMime string, r io.Reader, size int64) (*RemoteFile, error)
	UpdateFileContent(ctx context.Context, fileID, contentMime string, r io.Reader, size int64) (*RemoteFile, error)
	MoveOrRenameFile(ctx context.Context, fileID, newName, addParent, removeParent string) (*RemoteFile, error)
	TrashFile(ctx context.Context, fileID string) error
	GetStartPageToken(ctx context.Context) (string, error)
	ListChanges(ctx context.Context, pageToken string) (changes []Change, nextPageToken string, newStartToken string, err error)
}

// BulkLister is an optional extension of Client that lists all non-trashed
// files and folders visible to the account in paginated batches.
type BulkLister interface {
	ListAllFiles(ctx context.Context, onPage func(loaded int)) ([]RemoteFile, error)
}

// BatchFolderLister is an optional extension of Client that lists non-trashed
// children for multiple parent folders in a single batched OR query.
type BatchFolderLister interface {
	ListMultiFolderChildren(ctx context.Context, folderIDs []string) ([]RemoteFile, error)
}

// QuotaClient is an optional extension of Client that queries the account's
// Google Drive storage quota via GET /drive/v3/about.
type QuotaClient interface {
	AboutQuota(ctx context.Context) (model.StorageQuota, error)
}

// OnlineProber is an optional extension of Client that checks whether the Drive
// API endpoint is reachable over the network.
type OnlineProber interface {
	ProbeOnline(ctx context.Context) error
}

// Option configures an HTTPClient.
type Option func(*HTTPClient)

// WithBaseURL overrides the Google Drive v3 API base URL (useful for testing).
func WithBaseURL(u string) Option {
	return func(c *HTTPClient) {
		if u != "" {
			c.baseURL = strings.TrimRight(u, "/")
		}
	}
}

// WithUploadURL overrides the Google Drive v3 upload API base URL (useful for testing).
func WithUploadURL(u string) Option {
	return func(c *HTTPClient) {
		if u != "" {
			c.uploadURL = strings.TrimRight(u, "/")
		}
	}
}

// WithHTTPClient supplies a custom underlying *http.Client.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *HTTPClient) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithRetryBaseDelay sets the base delay for exponential backoff retries on HTTP 429/5xx.
func WithRetryBaseDelay(d time.Duration) Option {
	return func(c *HTTPClient) {
		if d > 0 {
			c.retryBaseDelay = d
		}
	}
}

// WithResumableThreshold sets the maximum file size (in bytes) uploaded via multipart instead of resumable upload.
func WithResumableThreshold(threshold int64) Option {
	return func(c *HTTPClient) {
		if threshold >= 0 {
			c.resumableThreshold = threshold
		}
	}
}

// HTTPClient is a standard-library Google Drive API v3 Client implementation.
type HTTPClient struct {
	tokens             TokenProvider
	baseURL            string
	uploadURL          string
	httpClient         *http.Client
	retryBaseDelay     time.Duration
	maxRetries         int
	resumableThreshold int64
	chunkSize          int64
}

var _ Client = (*HTTPClient)(nil)

func newDefaultHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			first := via[0]
			last := via[len(via)-1]
			if first.URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("protocol downgrade strictly forbidden")
			}
			if req.URL.Host != last.URL.Host {
				req.Header.Del("Authorization")
			}
			if !strings.EqualFold(req.URL.Host, first.URL.Host) && !isGoogleAllowedHost(strings.ToLower(req.URL.Hostname())) {
				return fmt.Errorf("untrusted cross-host redirect to %q", req.URL.Hostname())
			}
			return nil
		},
	}
}

// NewHTTPClient creates a Google Drive v3 REST client backed by the given TokenProvider.
func NewHTTPClient(tokens TokenProvider, opts ...Option) *HTTPClient {
	c := &HTTPClient{
		tokens:             tokens,
		baseURL:            defaultBaseURL,
		uploadURL:          defaultUploadURL,
		httpClient:         newDefaultHTTPClient(),
		retryBaseDelay:     defaultRetryBaseDelay,
		maxRetries:         defaultMaxRetries,
		resumableThreshold: defaultResumableThreshold,
		chunkSize:          defaultChunkSize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// flexInt64 unmarshals either a JSON string (as returned by Google Drive v3 for int64 fields)
// or a JSON number.
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" || s == `""` {
		*f = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		unquoted, err := strconv.Unquote(s)
		if err != nil {
			return err
		}
		if unquoted == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseInt(unquoted, 10, 64)
		if err != nil {
			return err
		}
		*f = flexInt64(v)
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	*f = flexInt64(v)
	return nil
}

type apiFile struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	MimeType        string           `json:"mimeType"`
	Parents         []string         `json:"parents"`
	MD5Checksum     string           `json:"md5Checksum"`
	Size            flexInt64        `json:"size"`
	ModifiedTime    string           `json:"modifiedTime"`
	Version         flexInt64        `json:"version"`
	Trashed         bool             `json:"trashed"`
	WebViewLink     string           `json:"webViewLink"`
	Shared          bool             `json:"shared"`
	ShortcutDetails *ShortcutDetails `json:"shortcutDetails,omitempty"`
}

func (f *apiFile) toRemoteFile() (RemoteFile, error) {
	var modTime time.Time
	if f.ModifiedTime != "" {
		t, err := time.Parse(time.RFC3339Nano, f.ModifiedTime)
		if err != nil {
			return RemoteFile{}, fmt.Errorf("drive: parse modifiedTime %q: %w", f.ModifiedTime, err)
		}
		modTime = t
	}
	return RemoteFile{
		ID:             f.ID,
		Name:           f.Name,
		MimeType:       f.MimeType,
		Parents:        f.Parents,
		MD5Checksum:    f.MD5Checksum,
		Size:           int64(f.Size),
		ModifiedTime:   modTime,
		Version:        int64(f.Version),
		Trashed:        f.Trashed,
		WebViewLink:    f.WebViewLink,
		Shared:         f.Shared,
		ShortcutTarget: f.ShortcutDetails,
	}, nil
}

// AboutEmail returns the email address of the authenticated Google Drive account.
func (c *HTTPClient) AboutEmail(ctx context.Context) (string, error) {
	q := url.Values{"fields": {"user(emailAddress)"}}
	endpoint := c.baseURL + "/about?" + q.Encode()

	var resp struct {
		User struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"user"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return "", err
	}
	return resp.User.EmailAddress, nil
}

// AboutQuota returns the Google Drive cloud storage quota for the authenticated account.
func (c *HTTPClient) AboutQuota(ctx context.Context) (model.StorageQuota, error) {
	q := url.Values{"fields": {"storageQuota(limit,usage,usageInDrive,usageInDriveTrash)"}}
	endpoint := c.baseURL + "/about?" + q.Encode()

	var resp struct {
		StorageQuota struct {
			Limit             flexInt64 `json:"limit"`
			Usage             flexInt64 `json:"usage"`
			UsageInDrive      flexInt64 `json:"usageInDrive"`
			UsageInDriveTrash flexInt64 `json:"usageInDriveTrash"`
		} `json:"storageQuota"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return model.StorageQuota{}, err
	}
	return model.StorageQuota{
		Limit:             int64(resp.StorageQuota.Limit),
		Usage:             int64(resp.StorageQuota.Usage),
		UsageInDrive:      int64(resp.StorageQuota.UsageInDrive),
		UsageInDriveTrash: int64(resp.StorageQuota.UsageInDriveTrash),
	}, nil
}

// GetRootID resolves the real Drive file ID of the user's "My Drive" root folder.
func (c *HTTPClient) GetRootID(ctx context.Context) (string, error) {
	q := url.Values{"fields": {"id"}}
	endpoint := c.baseURL + "/files/root?" + q.Encode()

	var resp struct {
		ID string `json:"id"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

// ListFolderChildren lists all non-trashed children inside folderID, handling pagination transparently.
func (c *HTTPClient) ListFolderChildren(ctx context.Context, folderID string) ([]RemoteFile, error) {
	if err := validateFileID(folderID); err != nil {
		return nil, err
	}
	query := fmt.Sprintf("'%s' in parents and trashed = false", escapeQueryValue(folderID))
	return c.listFilesQuery(ctx, query)
}

// ListMultiFolderChildren lists all non-trashed children inside any of folderIDs
// using a batched OR query, handling pagination transparently.
func (c *HTTPClient) ListMultiFolderChildren(ctx context.Context, folderIDs []string) ([]RemoteFile, error) {
	if len(folderIDs) == 0 {
		return nil, nil
	}
	if len(folderIDs) == 1 {
		return c.ListFolderChildren(ctx, folderIDs[0])
	}
	clauses := make([]string, 0, len(folderIDs))
	for _, id := range folderIDs {
		if err := validateFileID(id); err != nil {
			return nil, err
		}
		clauses = append(clauses, fmt.Sprintf("'%s' in parents", escapeQueryValue(id)))
	}
	query := fmt.Sprintf("(%s) and trashed = false", strings.Join(clauses, " or "))
	return c.listFilesQuery(ctx, query)
}

// ListSharedWithMeFolders lists all non-trashed folders shared with the authenticated user.
func (c *HTTPClient) ListSharedWithMeFolders(ctx context.Context) ([]RemoteFile, error) {
	query := fmt.Sprintf("sharedWithMe = true and mimeType = '%s' and trashed = false", FolderMimeType)
	return c.listFilesQuery(ctx, query)
}

// ListAllFiles lists all non-trashed files and folders visible to the account in
// paginated batches, invoking onPage (if non-nil) after each page with the
// cumulative item count.
func (c *HTTPClient) ListAllFiles(ctx context.Context, onPage func(loaded int)) ([]RemoteFile, error) {
	return c.listFilesQueryWithProgress(ctx, "trashed = false", onPage)
}

func (c *HTTPClient) listFilesQuery(ctx context.Context, query string) ([]RemoteFile, error) {
	return c.listFilesQueryWithProgress(ctx, query, nil)
}

func (c *HTTPClient) listFilesQueryWithProgress(ctx context.Context, query string, onPage func(loaded int)) ([]RemoteFile, error) {
	var all []RemoteFile
	pageToken := ""
	seenTokens := make(map[string]struct{})

	for page := 0; ; page++ {
		if page >= maxPaginationPages {
			return nil, fmt.Errorf("drive: files listing exceeded max pages (%d)", maxPaginationPages)
		}
		if pageToken != "" {
			seenTokens[pageToken] = struct{}{}
		}

		q := url.Values{
			"q":                         {query},
			"fields":                    {"nextPageToken,files(" + fileFields + ")"},
			"pageSize":                  {"1000"},
			"supportsAllDrives":         {"true"},
			"includeItemsFromAllDrives": {"true"},
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := c.baseURL + "/files?" + q.Encode()

		var resp struct {
			NextPageToken string    `json:"nextPageToken"`
			Files         []apiFile `json:"files"`
		}
		if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			return nil, err
		}
		for i := range resp.Files {
			rf, err := resp.Files[i].toRemoteFile()
			if err != nil {
				return nil, err
			}
			all = append(all, rf)
		}
		if onPage != nil {
			onPage(len(all))
		}

		if resp.NextPageToken == "" {
			break
		}
		if _, seen := seenTokens[resp.NextPageToken]; seen {
			return nil, fmt.Errorf("drive: files pagination token cycle detected (%q)", resp.NextPageToken)
		}
		pageToken = resp.NextPageToken
	}

	return all, nil
}

// GetFile fetches metadata for a single Drive file or folder by ID.
func (c *HTTPClient) GetFile(ctx context.Context, fileID string) (*RemoteFile, error) {
	if err := validateFileID(fileID); err != nil {
		return nil, err
	}
	q := url.Values{
		"fields":            {fileFields},
		"supportsAllDrives": {"true"},
	}
	endpoint := c.baseURL + "/files/" + url.PathEscape(fileID) + "?" + q.Encode()

	var af apiFile
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &af); err != nil {
		return nil, err
	}
	rf, err := af.toRemoteFile()
	if err != nil {
		return nil, err
	}
	return &rf, nil
}

// DownloadFile streams the binary content of fileID into w.
func (c *HTTPClient) DownloadFile(ctx context.Context, fileID string, w io.Writer) error {
	if err := validateFileID(fileID); err != nil {
		return err
	}
	q := url.Values{
		"alt":               {"media"},
		"supportsAllDrives": {"true"},
	}
	endpoint := c.baseURL + "/files/" + url.PathEscape(fileID) + "?" + q.Encode()
	return c.streamGET(ctx, endpoint, w)
}

// ExportFile exports a native Google Workspace file to exportMime and streams the result into w.
func (c *HTTPClient) ExportFile(ctx context.Context, fileID, exportMime string, w io.Writer) error {
	if err := validateFileID(fileID); err != nil {
		return err
	}
	q := url.Values{
		"mimeType": {exportMime},
	}
	endpoint := c.baseURL + "/files/" + url.PathEscape(fileID) + "/export?" + q.Encode()
	return c.streamGET(ctx, endpoint, w)
}

// ExportFileViaLink fetches exportLinks for fileID and streams the exportMime URL into w.
// This can succeed for Workspace exports exceeding the 10 MB limit of files.export.
func (c *HTTPClient) ExportFileViaLink(ctx context.Context, fileID, exportMime string, w io.Writer) error {
	if err := validateFileID(fileID); err != nil {
		return err
	}
	q := url.Values{
		"fields":            {"exportLinks"},
		"supportsAllDrives": {"true"},
	}
	endpoint := c.baseURL + "/files/" + url.PathEscape(fileID) + "?" + q.Encode()

	var resp struct {
		ExportLinks map[string]string `json:"exportLinks"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return err
	}
	link := strings.TrimSpace(resp.ExportLinks[exportMime])
	if link == "" {
		return fmt.Errorf("drive: export link not available for %s", exportMime)
	}
	trustedLink, err := c.validateTrustedURL(link, c.baseURL)
	if err != nil {
		return fmt.Errorf("drive: untrusted export link for %s: %w", exportMime, err)
	}
	return c.streamGET(ctx, trustedLink, w)
}

func (c *HTTPClient) streamGET(ctx context.Context, endpoint string, w io.Writer) error {
	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	}, isStatus2xx)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if _, err := io.Copy(w, resp.Body); err != nil {
		return fmt.Errorf("drive: stream response body: %w", err)
	}
	return nil
}

// CreateFolder creates a new Google Drive folder inside parentID (if non-empty).
func (c *HTTPClient) CreateFolder(ctx context.Context, name, parentID string) (*RemoteFile, error) {
	if parentID != "" {
		if err := validateFileID(parentID); err != nil {
			return nil, err
		}
	}
	q := url.Values{
		"fields":            {fileFields},
		"supportsAllDrives": {"true"},
	}
	endpoint := c.baseURL + "/files?" + q.Encode()

	payload := map[string]any{
		"name":     name,
		"mimeType": FolderMimeType,
	}
	if parentID != "" {
		payload["parents"] = []string{parentID}
	}

	var af apiFile
	if err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &af); err != nil {
		return nil, err
	}
	rf, err := af.toRemoteFile()
	if err != nil {
		return nil, err
	}
	return &rf, nil
}

// MoveOrRenameFile updates a file's name and/or parent folder membership.
func (c *HTTPClient) MoveOrRenameFile(ctx context.Context, fileID, newName, addParent, removeParent string) (*RemoteFile, error) {
	if err := validateFileID(fileID); err != nil {
		return nil, err
	}
	if addParent != "" {
		if err := validateFileID(addParent); err != nil {
			return nil, err
		}
	}
	if removeParent != "" {
		if err := validateFileID(removeParent); err != nil {
			return nil, err
		}
	}
	q := url.Values{
		"fields":            {fileFields},
		"supportsAllDrives": {"true"},
	}
	if addParent != "" {
		q.Set("addParents", addParent)
	}
	if removeParent != "" {
		q.Set("removeParents", removeParent)
	}
	endpoint := c.baseURL + "/files/" + url.PathEscape(fileID) + "?" + q.Encode()

	payload := map[string]any{}
	if newName != "" {
		payload["name"] = newName
	}

	var af apiFile
	if err := c.doJSON(ctx, http.MethodPatch, endpoint, payload, &af); err != nil {
		return nil, err
	}
	rf, err := af.toRemoteFile()
	if err != nil {
		return nil, err
	}
	return &rf, nil
}

// TrashFile moves fileID to Google Drive's trash (recoverable, never permanent delete).
func (c *HTTPClient) TrashFile(ctx context.Context, fileID string) error {
	if err := validateFileID(fileID); err != nil {
		return err
	}
	q := url.Values{
		"supportsAllDrives": {"true"},
	}
	endpoint := c.baseURL + "/files/" + url.PathEscape(fileID) + "?" + q.Encode()
	payload := map[string]any{"trashed": true}
	return c.doJSON(ctx, http.MethodPatch, endpoint, payload, nil)
}

// GetStartPageToken obtains the initial page token for future Drive Changes API polling.
func (c *HTTPClient) GetStartPageToken(ctx context.Context) (string, error) {
	q := url.Values{
		"supportsAllDrives": {"true"},
	}
	endpoint := c.baseURL + "/changes/startPageToken?" + q.Encode()

	var resp struct {
		StartPageToken string `json:"startPageToken"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return "", err
	}
	return resp.StartPageToken, nil
}

// ListChanges fetches all change pages starting from pageToken transparently and returns
// the aggregated changes along with the new start page token.
func (c *HTTPClient) ListChanges(ctx context.Context, pageToken string) (changes []Change, nextPageToken string, newStartToken string, err error) {
	curToken := pageToken
	seenTokens := make(map[string]struct{})

	for page := 0; ; page++ {
		if page >= maxPaginationPages {
			return nil, "", "", fmt.Errorf("drive: changes listing exceeded max pages (%d)", maxPaginationPages)
		}
		if curToken != "" {
			seenTokens[curToken] = struct{}{}
		}

		q := url.Values{
			"pageToken":                 {curToken},
			"pageSize":                  {"1000"},
			"includeRemoved":            {"true"},
			"restrictToMyDrive":         {"false"},
			"supportsAllDrives":         {"true"},
			"includeItemsFromAllDrives": {"true"},
			"fields":                    {"nextPageToken,newStartPageToken,changes(fileId,removed,file(" + fileFields + "))"},
		}
		endpoint := c.baseURL + "/changes?" + q.Encode()

		var resp struct {
			NextPageToken     string `json:"nextPageToken"`
			NewStartPageToken string `json:"newStartPageToken"`
			Changes           []struct {
				FileID  string   `json:"fileId"`
				Removed bool     `json:"removed"`
				File    *apiFile `json:"file"`
			} `json:"changes"`
		}
		if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			return nil, "", "", err
		}

		for i := range resp.Changes {
			item := resp.Changes[i]
			ch := Change{
				FileID:  item.FileID,
				Removed: item.Removed,
			}
			if item.File != nil {
				rf, convErr := item.File.toRemoteFile()
				if convErr != nil {
					return nil, "", "", convErr
				}
				ch.File = &rf
			}
			changes = append(changes, ch)
		}

		if resp.NewStartPageToken != "" {
			newStartToken = resp.NewStartPageToken
		}
		if resp.NextPageToken == "" {
			return changes, "", newStartToken, nil
		}
		if _, seen := seenTokens[resp.NextPageToken]; seen {
			return nil, "", "", fmt.Errorf("drive: changes pagination token cycle detected (%q)", resp.NextPageToken)
		}
		curToken = resp.NextPageToken
	}
}

func (c *HTTPClient) doJSON(ctx context.Context, method, endpoint string, body any, out any) error {
	var rawBody []byte
	if body != nil {
		var err error
		rawBody, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("drive: marshal request body: %w", err)
		}
	}

	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		var reader io.Reader
		if rawBody != nil {
			reader = bytes.NewReader(rawBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
		if err != nil {
			return nil, err
		}
		if rawBody != nil {
			req.Header.Set("Content-Type", "application/json; charset=UTF-8")
		}
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, isStatus2xx)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONResponseBytes)).Decode(out); err != nil {
		return fmt.Errorf("drive: decode response JSON: %w", err)
	}
	return nil
}

func isStatus2xx(code int) bool {
	return code >= 200 && code < 300
}

func isRetryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || (code >= 500 && code <= 599)
}

const probeOnlineTimeout = 5 * time.Second

// ProbeOnline performs a lightweight network reachability check against the configured
// Drive API base URL without requiring an OAuth token refresh.
func (c *HTTPClient) ProbeOnline(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var host string
	if u, err := url.Parse(c.baseURL); err == nil {
		host = u.Hostname()
	}
	if !netcheck.HasActiveNetworkInterface(host) {
		return &net.OpError{Op: "probe", Net: "ip", Err: syscall.ENETUNREACH}
	}

	probeCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		probeCtx, cancel = context.WithTimeout(ctx, probeOnlineTimeout)
		defer cancel()
	}

	endpoint := strings.TrimRight(c.baseURL, "/") + "/about?fields=user(emailAddress)"
	req, err := http.NewRequestWithContext(probeCtx, http.MethodHead, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
	_ = resp.Body.Close()

	if resp.StatusCode >= 500 {
		return &APIError{
			StatusCode: resp.StatusCode,
			Message:    http.StatusText(resp.StatusCode),
		}
	}
	return nil
}

func (c *HTTPClient) doWithRetry(
	ctx context.Context,
	buildReq func() (*http.Request, error),
	acceptStatus func(int) bool,
) (*http.Response, error) {
	var lastErr error

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		req, err := buildReq()
		if err != nil {
			return nil, err
		}
		reqHost := req.URL.Hostname()

		if c.tokens != nil {
			tok, err := c.tokens.AccessToken(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				wrapped := fmt.Errorf("drive: get access token: %w", err)
				if netcheck.IsTransientNetworkError(err) && netcheck.HasActiveNetworkInterface(reqHost) && attempt < c.maxRetries {
					lastErr = wrapped
					if waitErr := sleepWithContext(ctx, c.backoffDelay(attempt, "")); waitErr != nil {
						return nil, waitErr
					}
					continue
				}
				return nil, wrapped
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			if !netcheck.HasActiveNetworkInterface(reqHost) || attempt == c.maxRetries {
				return nil, err
			}
			if waitErr := sleepWithContext(ctx, c.backoffDelay(attempt, "")); waitErr != nil {
				return nil, waitErr
			}
			continue
		}

		if acceptStatus(resp.StatusCode) {
			return resp, nil
		}

		apiErr := parseAPIError(resp)
		retryAfter := resp.Header.Get("Retry-After")
		_ = resp.Body.Close()

		if isRetryableStatus(resp.StatusCode) && attempt < c.maxRetries {
			lastErr = apiErr
			if waitErr := sleepWithContext(ctx, c.backoffDelay(attempt, retryAfter)); waitErr != nil {
				return nil, waitErr
			}
			continue
		}
		return nil, apiErr
	}

	return nil, lastErr
}

func parseAPIError(resp *http.Response) *APIError {
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	apiErr := &APIError{
		StatusCode: resp.StatusCode,
		Body:       strings.TrimSpace(string(bodyBytes)),
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	if err := json.Unmarshal(bodyBytes, &envelope); err == nil {
		if envelope.Error.Message != "" {
			apiErr.Message = envelope.Error.Message
		}
		if len(envelope.Error.Errors) > 0 {
			apiErr.Reason = strings.TrimSpace(envelope.Error.Errors[0].Reason)
		}
	}
	if apiErr.Message == "" {
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		lowerBody := strings.ToLower(apiErr.Body)
		if strings.Contains(ct, "text/html") || strings.HasPrefix(lowerBody, "<!doctype") || strings.HasPrefix(lowerBody, "<html") {
			if st := http.StatusText(resp.StatusCode); st != "" {
				apiErr.Message = st
			} else {
				apiErr.Message = "HTML error response"
			}
		}
	}
	return apiErr
}

func (c *HTTPClient) backoffDelay(attempt int, retryAfter string) time.Duration {
	if retryAfter != "" {
		if secs, err := strconv.ParseInt(strings.TrimSpace(retryAfter), 10, 64); err == nil && secs > 0 {
			if secs > int64(maxRetryAfterDelay/time.Second) {
				return maxRetryAfterDelay
			}
			return time.Duration(secs) * time.Second
		}
	}
	shift := min(attempt, 10)
	delay := c.retryBaseDelay << shift
	if delay <= 0 || delay > maxRetryAfterDelay {
		delay = maxRetryAfterDelay
	}
	if jitterRange := int64(delay / 2); jitterRange > 0 {
		delay += time.Duration(rand.Int64N(jitterRange))
	}
	if delay > maxRetryAfterDelay {
		delay = maxRetryAfterDelay
	}
	return delay
}

func validateFileID(fileID string) error {
	if fileID == "" || fileID == "." || fileID == ".." {
		return fmt.Errorf("drive: invalid file ID %q", fileID)
	}
	for i := 0; i < len(fileID); i++ {
		b := fileID[i]
		if b == '/' || b == '\\' || b < 0x20 || b == 0x7f {
			return fmt.Errorf("drive: invalid character in file ID %q", fileID)
		}
	}
	return nil
}

func (c *HTTPClient) validateTrustedURL(rawURL, configuredBase string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("empty URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse URL: %w", err)
	}
	if u.User != nil || u.Host == "" {
		return "", errors.New("URL must have host and no userinfo")
	}

	baseURL, baseErr := url.Parse(strings.TrimSpace(configuredBase))
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
	case "http":
		if baseErr != nil || !strings.EqualFold(baseURL.Scheme, "http") || !strings.EqualFold(u.Host, baseURL.Host) {
			return "", fmt.Errorf("insecure http URL %q not matching configured base", u.Host)
		}
		return u.String(), nil
	default:
		return "", fmt.Errorf("disallowed URL scheme %q", u.Scheme)
	}

	if baseErr == nil && baseURL.Host != "" && strings.EqualFold(u.Host, baseURL.Host) {
		return u.String(), nil
	}
	if isGoogleAllowedHost(strings.ToLower(u.Hostname())) {
		return u.String(), nil
	}
	return "", fmt.Errorf("untrusted host %q", u.Hostname())
}

func isGoogleAllowedHost(host string) bool {
	if host == "" || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	switch host {
	case "www.googleapis.com", "docs.google.com", "drive.google.com":
		return true
	}
	if strings.HasSuffix(host, ".googleapis.com") && len(host) > len(".googleapis.com") {
		return true
	}
	if strings.HasSuffix(host, ".googleusercontent.com") && len(host) > len(".googleusercontent.com") {
		return true
	}
	return false
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func escapeQueryValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}
