package ipc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ronoaldo/driveway/internal/model"
)

const (
	ipcBaseURL        = "http://unix"
	clientDialTimeout = 5 * time.Second
	maxSSELineBytes   = 4 << 20 // 4 MiB
)

// Client communicates with a running driveway daemon over its local Unix domain socket.
type Client struct {
	sockPath      string
	transport     *http.Transport
	httpClient    *http.Client
	longTransport *http.Transport
	longClient    *http.Client
}

// NewClient creates a new IPC Client targeting sockPath.
func NewClient(sockPath string) *Client {
	dialer := &net.Dialer{Timeout: clientDialTimeout}
	dialUnix := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", sockPath)
	}
	transport := &http.Transport{
		DialContext:           dialUnix,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       60 * time.Second,
	}
	longTransport := &http.Transport{
		DialContext:     dialUnix,
		IdleConnTimeout: 60 * time.Second,
	}
	return &Client{
		sockPath:      sockPath,
		transport:     transport,
		httpClient:    &http.Client{Transport: transport},
		longTransport: longTransport,
		longClient:    &http.Client{Transport: longTransport},
	}
}

// Close closes any idle connections held by the client transport.
func (c *Client) Close() error {
	c.transport.CloseIdleConnections()
	if c.longTransport != nil {
		c.longTransport.CloseIdleConnections()
	}
	return nil
}

// Ping verifies that the daemon is reachable and responding on the IPC socket.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.Status(ctx)
	return err
}

// Status retrieves the current daemon StatusSnapshot.
func (c *Client) Status(ctx context.Context) (model.StatusSnapshot, error) {
	var out model.StatusSnapshot
	err := c.doJSON(ctx, http.MethodGet, "/v1/status", nil, &out)
	return out, err
}

// GetConfig retrieves the current daemon configuration.
func (c *Client) GetConfig(ctx context.Context) (model.Config, error) {
	var out model.Config
	err := c.doJSON(ctx, http.MethodGet, "/v1/config", nil, &out)
	return out, err
}

// UpdateConfig persists and applies an updated daemon configuration.
func (c *Client) UpdateConfig(ctx context.Context, cfg model.Config) (model.Config, error) {
	var out model.Config
	err := c.doJSON(ctx, http.MethodPut, "/v1/config", cfg, &out)
	return out, err
}

// SyncNow requests an immediate synchronization pass.
func (c *Client) SyncNow(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/sync/now", nil, nil)
}

// Pause pauses automatic synchronization.
func (c *Client) Pause(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/sync/pause", nil, nil)
}

// Resume resumes automatic synchronization.
func (c *Client) Resume(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/sync/resume", nil, nil)
}

// SaveCredentials uploads raw OAuth client credentials JSON bytes to the daemon.
func (c *Client) SaveCredentials(ctx context.Context, raw []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ipcBaseURL+"/v1/auth/credentials", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp)
	}
	return nil
}

// StartAuth begins the OAuth flow and returns the authorization URL for the user.
func (c *Client) StartAuth(ctx context.Context) (string, error) {
	var out AuthStartResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/auth/start", nil, &out); err != nil {
		return "", err
	}
	return out.AuthURL, nil
}

// ReconnectAccount begins an OAuth flow targeting an existing account (pre-filling login_hint).
func (c *Client) ReconnectAccount(ctx context.Context, accountID string) (string, error) {
	var out AuthStartResponse
	path := "/v1/accounts/" + url.PathEscape(accountID) + "/reconnect"
	if err := c.doJSON(ctx, http.MethodPost, path, nil, &out); err != nil {
		return "", err
	}
	return out.AuthURL, nil
}

// Logout signs out of Google Drive and clears stored tokens.
func (c *Client) Logout(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/auth/logout", nil, nil)
}

// ListRemoteFolders lists remote Google Drive folders under parentID (or shared-with-me when shared is true).
func (c *Client) ListRemoteFolders(ctx context.Context, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	return c.ListAccountRemoteFolders(ctx, "", parentID, shared)
}

// ListAccountRemoteFolders lists remote Google Drive folders for accountID (or the primary account if empty).
func (c *Client) ListAccountRemoteFolders(ctx context.Context, accountID, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	q := url.Values{}
	if accountID != "" {
		q.Set("account", accountID)
	}
	if parentID != "" {
		q.Set("parent_id", parentID)
	}
	q.Set("shared", strconv.FormatBool(shared))

	var out []model.RemoteFolderInfo
	err := c.doJSON(ctx, http.MethodGet, "/v1/folders/remote?"+q.Encode(), nil, &out)
	return out, err
}

// GetSelectedFolders retrieves the list of remote folders currently selected for synchronization.
func (c *Client) GetSelectedFolders(ctx context.Context) ([]model.SelectedFolder, error) {
	return c.GetAccountSelectedFolders(ctx, "")
}

// GetAccountSelectedFolders retrieves selected folders for accountID (or the primary account if empty).
func (c *Client) GetAccountSelectedFolders(ctx context.Context, accountID string) ([]model.SelectedFolder, error) {
	path := "/v1/folders/selected"
	if accountID != "" {
		path += "?account=" + url.QueryEscape(accountID)
	}
	var out []model.SelectedFolder
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// SetSelectedFolders updates the list of remote folders selected for synchronization.
func (c *Client) SetSelectedFolders(ctx context.Context, folders []model.SelectedFolder, trashUnselected bool) error {
	return c.SetAccountSelectedFolders(ctx, "", folders, trashUnselected)
}

// SetAccountSelectedFolders updates selected folders for accountID (or the primary account if empty).
func (c *Client) SetAccountSelectedFolders(ctx context.Context, accountID string, folders []model.SelectedFolder, trashUnselected bool) error {
	path := "/v1/folders/selected"
	if accountID != "" {
		path += "?account=" + url.QueryEscape(accountID)
	}
	reqBody := SetSelectedFoldersRequest{
		Folders:         folders,
		TrashUnselected: trashUnselected,
	}
	return c.doJSON(ctx, http.MethodPut, path, reqBody, nil)
}

// ImportAccountLocal imports already-downloaded local files into the account's sync root.
func (c *Client) ImportAccountLocal(ctx context.Context, accountID string, req model.ImportRequest) (model.ImportReport, error) {
	path := "/v1/import"
	if accountID != "" {
		path += "?account=" + url.QueryEscape(accountID)
	}
	var out model.ImportReport
	err := c.doJSONWithClient(ctx, c.longClient, http.MethodPost, path, req, &out)
	return out, err
}

// ListActivity retrieves filtered and paginated activity history along with the audit log path.
func (c *Client) ListActivity(ctx context.Context, action, query string, limit, offset int) (ActivityListResponse, error) {
	return c.ListAccountActivity(ctx, "", action, query, limit, offset)
}

// ListAccountActivity retrieves filtered and paginated activity history for accountID (or all accounts if empty).
func (c *Client) ListAccountActivity(ctx context.Context, accountID, action, query string, limit, offset int) (ActivityListResponse, error) {
	q := url.Values{}
	if accountID != "" {
		q.Set("account", accountID)
	}
	if action != "" {
		q.Set("action", action)
	}
	if query != "" {
		q.Set("q", query)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	path := "/v1/activity"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}

	var out ActivityListResponse
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// ListAccounts retrieves the status of all connected Google accounts.
func (c *Client) ListAccounts(ctx context.Context) ([]model.AccountStatus, error) {
	var out []model.AccountStatus
	err := c.doJSON(ctx, http.MethodGet, "/v1/accounts", nil, &out)
	return out, err
}

// RemoveAccount disconnects and removes the specified account from synchronization.
func (c *Client) RemoveAccount(ctx context.Context, accountID string) error {
	return c.doJSON(ctx, http.MethodDelete, "/v1/accounts/"+url.PathEscape(accountID), nil, nil)
}

// SyncAccount triggers an immediate sync pass for accountID (or all accounts when empty).
func (c *Client) SyncAccount(ctx context.Context, accountID string) error {
	if accountID == "" {
		return c.SyncNow(ctx)
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/accounts/"+url.PathEscape(accountID)+"/sync", nil, nil)
}

// PauseAccount pauses automatic synchronization for accountID (or all accounts when empty).
func (c *Client) PauseAccount(ctx context.Context, accountID string) error {
	if accountID == "" {
		return c.Pause(ctx)
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/accounts/"+url.PathEscape(accountID)+"/pause", nil, nil)
}

// ResumeAccount resumes automatic synchronization for accountID (or all accounts when empty).
func (c *Client) ResumeAccount(ctx context.Context, accountID string) error {
	if accountID == "" {
		return c.Resume(ctx)
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/accounts/"+url.PathEscape(accountID)+"/resume", nil, nil)
}

// UpdateAccountSyncSettings updates per-account root sync settings for accountID.
func (c *Client) UpdateAccountSyncSettings(ctx context.Context, accountID string, syncAllMyDrive, syncRootFiles bool) (model.AccountStatus, error) {
	reqBody := AccountSyncSettingsRequest{
		SyncAllMyDrive: syncAllMyDrive,
		SyncRootFiles:  syncRootFiles,
	}
	var out model.AccountStatus
	err := c.doJSON(ctx, http.MethodPut, "/v1/accounts/"+url.PathEscape(accountID)+"/sync-settings", reqBody, &out)
	return out, err
}

// SetAutostart enables or disables desktop autostart integration.
func (c *Client) SetAutostart(ctx context.Context, enabled bool) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/autostart", AutostartRequest{Enabled: enabled}, nil)
}

// Restart requests the daemon to gracefully shut down and re-exec itself.
func (c *Client) Restart(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/restart", nil, nil)
}

// Shutdown requests the daemon to shut down cleanly.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/shutdown", nil, nil)
}

// SubscribeEvents connects to the daemon's SSE stream and returns a channel of Event updates.
// The returned channel is closed when ctx is canceled or the stream ends.
func (c *Client) SubscribeEvents(ctx context.Context) (<-chan Event, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ipcBaseURL+"/v1/events", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		apiErr := parseAPIError(resp)
		drainAndClose(resp.Body)
		return nil, apiErr
	}

	ch := make(chan Event, defaultSubscriberBuffer)
	go func() {
		defer resp.Body.Close()
		defer close(ch)

		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

		var dataLines []string
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if len(dataLines) == 0 {
					continue
				}
				payload := strings.Join(dataLines, "\n")
				dataLines = dataLines[:0]

				var ev Event
				if err := json.Unmarshal([]byte(payload), &ev); err != nil {
					continue
				}
				select {
				case ch <- ev:
				case <-ctx.Done():
					return
				}
				continue
			}

			if strings.HasPrefix(line, ":") {
				continue
			}
			if strings.HasPrefix(line, "data:") {
				val := strings.TrimPrefix(line, "data:")
				val = strings.TrimPrefix(val, " ")
				dataLines = append(dataLines, val)
			}
		}
	}()

	return ch, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, respBody any) error {
	return c.doJSONWithClient(ctx, c.httpClient, method, path, reqBody, respBody)
}

func (c *Client) doJSONWithClient(ctx context.Context, httpClient *http.Client, method, path string, reqBody any, respBody any) error {
	if httpClient == nil {
		httpClient = c.httpClient
	}
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("ipc: encode request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, ipcBaseURL+path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp)
	}

	if respBody != nil {
		if err := json.NewDecoder(resp.Body).Decode(respBody); err != nil {
			return fmt.Errorf("ipc: decode response: %w", err)
		}
	}
	return nil
}

func parseAPIError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	var errResp ErrorResponse
	if err := json.Unmarshal(body, &errResp); err == nil && errResp.Error != "" {
		return &APIError{
			StatusCode: resp.StatusCode,
			Message:    errResp.Error,
		}
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &APIError{
		StatusCode: resp.StatusCode,
		Message:    msg,
	}
}

func drainAndClose(r io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r, 64*1024))
	_ = r.Close()
}
