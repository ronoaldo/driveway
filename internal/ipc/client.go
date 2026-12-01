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
	sockPath   string
	transport  *http.Transport
	httpClient *http.Client
}

// NewClient creates a new IPC Client targeting sockPath.
func NewClient(sockPath string) *Client {
	dialer := &net.Dialer{Timeout: clientDialTimeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", sockPath)
		},
	}
	return &Client{
		sockPath:   sockPath,
		transport:  transport,
		httpClient: &http.Client{Transport: transport},
	}
}

// Close closes any idle connections held by the client transport.
func (c *Client) Close() error {
	c.transport.CloseIdleConnections()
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

// Logout signs out of Google Drive and clears stored tokens.
func (c *Client) Logout(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/auth/logout", nil, nil)
}

// ListRemoteFolders lists remote Google Drive folders under parentID (or shared-with-me when shared is true).
func (c *Client) ListRemoteFolders(ctx context.Context, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	q := url.Values{}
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
	var out []model.SelectedFolder
	err := c.doJSON(ctx, http.MethodGet, "/v1/folders/selected", nil, &out)
	return out, err
}

// SetSelectedFolders updates the list of remote folders selected for synchronization.
func (c *Client) SetSelectedFolders(ctx context.Context, folders []model.SelectedFolder, trashUnselected bool) error {
	reqBody := SetSelectedFoldersRequest{
		Folders:         folders,
		TrashUnselected: trashUnselected,
	}
	return c.doJSON(ctx, http.MethodPut, "/v1/folders/selected", reqBody, nil)
}

// SetAutostart enables or disables desktop autostart integration.
func (c *Client) SetAutostart(ctx context.Context, enabled bool) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/autostart", AutostartRequest{Enabled: enabled}, nil)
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

	resp, err := c.httpClient.Do(req)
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
