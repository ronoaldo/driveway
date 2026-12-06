package tray

import (
	"context"
	"errors"
	"fmt"
	"html"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
	"github.com/ronoaldo/driveway/internal/model"
)

const (
	// NotificationsBusName is the D-Bus service name for FreeDesktop desktop notifications.
	NotificationsBusName = "org.freedesktop.Notifications"
	// NotificationsPath is the D-Bus object path for FreeDesktop desktop notifications.
	NotificationsPath dbus.ObjectPath = "/org/freedesktop/Notifications"
	// NotificationsInterface is the D-Bus interface for FreeDesktop desktop notifications.
	NotificationsInterface = "org.freedesktop.Notifications"

	notificationAppName         = "driveway"
	notificationAppIcon         = "driveway"
	notificationExpireTimeout   = int32(5000)
	dbusCallTimeout             = 4 * time.Second
	maxNotificationSummaryRunes = 160
	maxNotificationBodyRunes    = 360
)

// SendNotification sends a desktop notification via org.freedesktop.Notifications.Notify,
// escaping HTML/RichText markup and truncating overly long payloads.
func SendNotification(conn *dbus.Conn, summary, body string) error {
	return sendNotificationRaw(
		conn,
		html.EscapeString(truncateRunes(summary, maxNotificationSummaryRunes)),
		html.EscapeString(truncateRunes(body, maxNotificationBodyRunes)),
	)
}

func sendNotificationRaw(conn *dbus.Conn, summary, body string) error {
	if conn == nil {
		return errors.New("tray: nil dbus connection")
	}

	ctx, cancel := context.WithTimeout(context.Background(), dbusCallTimeout)
	defer cancel()

	obj := conn.Object(NotificationsBusName, NotificationsPath)
	call := obj.CallWithContext(
		ctx,
		NotificationsInterface+".Notify",
		0,
		notificationAppName,
		uint32(0),
		notificationAppIcon,
		truncateRunes(summary, maxNotificationSummaryRunes*2),
		truncateRunes(body, maxNotificationBodyRunes*2),
		[]string{},
		map[string]dbus.Variant{},
		notificationExpireTimeout,
	)
	if call.Err != nil {
		return fmt.Errorf("tray: send notification: %w", call.Err)
	}
	return nil
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes-1 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// Notification represents a desktop notification payload derived from a sync activity event.
type Notification struct {
	ActivityID int64
	Action     string
	Summary    string
	Body       string
}

// NotificationTracker filters sync activity entries for desktop notifications
// and prevents duplicate notifications by tracking the highest seen activity ID.
type NotificationTracker struct {
	mu         sync.Mutex
	lastSeenID int64
	seeded     bool
}

// NewNotificationTracker creates a new NotificationTracker.
func NewNotificationTracker() *NotificationTracker {
	return &NotificationTracker{}
}

// Seed records the highest activity ID already present in initial daemon state
// so historical errors or conflicts do not trigger notifications on startup.
func (t *NotificationTracker) Seed(entries []model.ActivityEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, entry := range entries {
		if entry.ID > t.lastSeenID {
			t.lastSeenID = entry.ID
		}
	}
	t.seeded = true
}

// Seeded reports whether Seed has been called.
func (t *NotificationTracker) Seeded() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.seeded
}

// LastSeenID returns the highest activity ID observed so far.
func (t *NotificationTracker) LastSeenID() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastSeenID
}

// Check evaluates a single activity entry and returns a Notification if the entry is new
// and represents a conflict or error.
func (t *NotificationTracker) Check(entry model.ActivityEntry) (Notification, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.checkLocked(entry)
}

// CheckBatch evaluates multiple activity entries (in any order) and returns notifications
// for new conflict or error entries ordered by ascending activity ID.
func (t *NotificationTracker) CheckBatch(entries []model.ActivityEntry) []Notification {
	if len(entries) == 0 {
		return nil
	}

	ordered := make([]model.ActivityEntry, len(entries))
	copy(ordered, entries)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].ID < ordered[j].ID
	})

	t.mu.Lock()
	defer t.mu.Unlock()

	var out []Notification
	for _, entry := range ordered {
		if n, ok := t.checkLocked(entry); ok {
			out = append(out, n)
		}
	}
	return out
}

func (t *NotificationTracker) checkLocked(entry model.ActivityEntry) (Notification, bool) {
	if entry.ID > 0 {
		if entry.ID <= t.lastSeenID {
			return Notification{}, false
		}
		t.lastSeenID = entry.ID
	}

	if !shouldNotifyAction(entry.Action) {
		return Notification{}, false
	}
	return FormatActivityNotification(entry), true
}

func shouldNotifyAction(action string) bool {
	return action == "conflict" || action == "error"
}

// FormatActivityNotification formats a conflict or error ActivityEntry into a PT-BR Notification.
func FormatActivityNotification(entry model.ActivityEntry) Notification {
	summary := "driveway"
	fallbackBody := "Evento de sincronização."

	switch entry.Action {
	case "conflict":
		summary = "driveway — Conflito detectado"
		fallbackBody = "Um conflito de sincronização foi detectado."
	case "error":
		summary = "driveway — Erro de sincronização"
		fallbackBody = "Ocorreu um erro durante a sincronização."
	}

	path := strings.TrimSpace(entry.Path)
	detail := strings.TrimSpace(entry.Detail)
	var body string
	switch {
	case path != "" && detail != "":
		body = fmt.Sprintf("%s: %s", path, detail)
	case path != "":
		body = path
	case detail != "":
		body = detail
	default:
		body = fallbackBody
	}

	return Notification{
		ActivityID: entry.ID,
		Action:     entry.Action,
		Summary:    html.EscapeString(truncateRunes(summary, maxNotificationSummaryRunes)),
		Body:       html.EscapeString(truncateRunes(body, maxNotificationBodyRunes)),
	}
}
