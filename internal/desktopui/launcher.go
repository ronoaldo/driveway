// Package desktopui provides the native Linux GTK3/WebKit2GTK window and browser fallback for the driveway Web UI.
package desktopui

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

const (
	defaultTitle  = "driveway"
	defaultWidth  = 900
	defaultHeight = 1060
	minWidth      = 480
	minHeight     = 600
	maxWidth      = 7680
	maxHeight     = 4320
)

var errNativeUnavailable = errors.New("desktopui: native webview backend unavailable")

// Options configures how the local Web UI window or browser fallback is opened.
type Options struct {
	Title        string
	Width        int
	Height       int
	ForceBrowser bool
	FallbackOpen func(string) error
}

// Open opens targetURL in a native GTK3/WebKitGTK window when available,
// falling back to the default system browser (xdg-open) when ForceBrowser is set,
// no graphical display is available, or GTK3/WebKitGTK libraries cannot be loaded.
func Open(ctx context.Context, targetURL string, opts Options) error {
	return openWithBackend(ctx, targetURL, opts, openNative)
}

func openWithBackend(
	ctx context.Context,
	targetURL string,
	opts Options,
	nativeFn func(context.Context, string, Options) error,
) error {
	if strings.TrimSpace(targetURL) == "" {
		return errors.New("desktopui: target URL is empty")
	}

	opts = normalizeOptions(opts)

	if opts.ForceBrowser || !hasGraphicalDisplay(os.Getenv) {
		return opts.FallbackOpen(targetURL)
	}

	if err := nativeFn(ctx, targetURL, opts); err != nil {
		if errors.Is(err, errNativeUnavailable) {
			return opts.FallbackOpen(targetURL)
		}
		return err
	}
	return nil
}

func normalizeOptions(opts Options) Options {
	if strings.TrimSpace(opts.Title) == "" {
		opts.Title = defaultTitle
	}
	if opts.Width <= 0 {
		opts.Width = defaultWidth
	} else if opts.Width > maxWidth {
		opts.Width = maxWidth
	}
	if opts.Height <= 0 {
		opts.Height = defaultHeight
	} else if opts.Height > maxHeight {
		opts.Height = maxHeight
	}
	if opts.FallbackOpen == nil {
		opts.FallbackOpen = openWithXDG
	}
	return opts
}

func hasGraphicalDisplay(getenv func(string) string) bool {
	return strings.TrimSpace(getenv("DISPLAY")) != "" ||
		strings.TrimSpace(getenv("WAYLAND_DISPLAY")) != ""
}

// IsLocalWebUIURL reports whether rawURL points to the same loopback origin
// (127.0.0.1, localhost, or ::1 and the same port) as allowedOrigin.
func IsLocalWebUIURL(rawURL, allowedOrigin string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	allowed, err := url.Parse(strings.TrimSpace(allowedOrigin))
	if err != nil {
		return false
	}
	if u.User != nil || allowed.User != nil {
		return false
	}

	uScheme := strings.ToLower(u.Scheme)
	allowedScheme := strings.ToLower(allowed.Scheme)
	if uScheme != "http" && uScheme != "https" {
		return false
	}
	if uScheme != allowedScheme {
		return false
	}

	if !isLoopbackHost(u.Hostname()) || !isLoopbackHost(allowed.Hostname()) {
		return false
	}

	uPort := effectivePort(u)
	allowedPort := effectivePort(allowed)
	return uPort != "" && uPort == allowedPort
}

func isLoopbackHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "127.0.0.1", "localhost", "::1":
		return true
	default:
		return false
	}
}

func isAllowedExternalURI(rawURI string) bool {
	trimmed := strings.TrimSpace(rawURI)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") || strings.HasPrefix(trimmed, "-") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && u.Host != ""
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch u.Scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func openWithXDG(target string) error {
	trimmed := strings.TrimSpace(target)
	if !isAllowedExternalURI(trimmed) {
		return errors.New("desktopui: disallowed or empty target URI for xdg-open")
	}
	cmd := exec.Command("xdg-open", trimmed)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
