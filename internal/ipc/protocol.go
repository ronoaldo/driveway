package ipc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/ronoaldo/driveway/internal/model"
)

const (
	// EventTypeStatus indicates an Event carrying a StatusSnapshot payload.
	EventTypeStatus = "status"
	// EventTypeActivity indicates an Event carrying an ActivityEntry payload.
	EventTypeActivity = "activity"

	defaultSubscriberBuffer = 32
)

// ErrAlreadyRunning is returned by Server.Start when another live daemon is already listening on the socket path.
var ErrAlreadyRunning = errors.New("ipc: daemon already running on socket")

// Event represents a server-sent event streamed to IPC clients.
type Event struct {
	Type     string                `json:"type"`
	Status   *model.StatusSnapshot `json:"status,omitempty"`
	Activity *model.ActivityEntry  `json:"activity,omitempty"`
}

// Controller defines the daemon operations exposed over the local IPC socket.
type Controller interface {
	Status(ctx context.Context) model.StatusSnapshot
	GetConfig(ctx context.Context) model.Config
	UpdateConfig(ctx context.Context, cfg model.Config) (model.Config, error)
	SyncNow(ctx context.Context) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	SaveCredentials(ctx context.Context, raw []byte) error
	StartAuth(ctx context.Context) (string, error)
	Logout(ctx context.Context) error
	ListRemoteFolders(ctx context.Context, parentID string, shared bool) ([]model.RemoteFolderInfo, error)
	GetSelectedFolders(ctx context.Context) ([]model.SelectedFolder, error)
	SetSelectedFolders(ctx context.Context, folders []model.SelectedFolder, trashUnselected bool) error
	SetAutostart(ctx context.Context, enabled bool) error
	Shutdown(ctx context.Context) error
}

// AuthStartResponse is the JSON response for POST /v1/auth/start.
type AuthStartResponse struct {
	AuthURL string `json:"auth_url"`
}

// SetSelectedFoldersRequest is the JSON request body for PUT /v1/folders/selected.
type SetSelectedFoldersRequest struct {
	Folders         []model.SelectedFolder `json:"folders"`
	TrashUnselected bool                   `json:"trash_unselected"`
}

// AutostartRequest is the JSON request body for POST /v1/autostart.
type AutostartRequest struct {
	Enabled bool `json:"enabled"`
}

// ErrorResponse is the JSON error payload returned by IPC endpoints on failure.
type ErrorResponse struct {
	Error string `json:"error"`
}

// OKResponse is the JSON acknowledgement payload returned by action endpoints on success.
type OKResponse struct {
	OK bool `json:"ok"`
}

// APIError represents an HTTP error returned by the IPC server.
type APIError struct {
	StatusCode int
	Message    string
}

// Error implements the error interface.
func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("ipc: HTTP %d %s", e.StatusCode, http.StatusText(e.StatusCode))
}

// Broadcaster fans out Event values to multiple concurrent subscribers without blocking on slow consumers.
type Broadcaster struct {
	mu      sync.Mutex
	subs    map[chan Event]struct{}
	bufSize int
}

// NewBroadcaster creates a new Broadcaster ready to accept subscriptions.
func NewBroadcaster() *Broadcaster {
	return &Broadcaster{
		subs:    make(map[chan Event]struct{}),
		bufSize: defaultSubscriberBuffer,
	}
}

// Subscribe registers a new event listener and returns a receive-only channel along with a cancel function.
// Calling cancel is idempotent and closes the returned channel.
func (b *Broadcaster) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, b.bufSize)

	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			if _, ok := b.subs[ch]; ok {
				delete(b.subs, ch)
				close(ch)
			}
			b.mu.Unlock()
		})
	}
	return ch, cancel
}

// Publish sends ev to all active subscribers without blocking.
// If a subscriber's buffer is full, the oldest buffered event is dropped to make room for ev.
func (b *Broadcaster) Publish(ev Event) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
			// Drop oldest event so slow consumers receive the freshest updates without deadlocking.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}
