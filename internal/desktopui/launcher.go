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
	defaultWidth  = 1080
	defaultHeight = 720
	minWidth      = 480
	minHeight     = 600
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
	}
	if opts.Height <= 0 {
		opts.Height = defaultHeight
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
// (127.0.0.1 or localhost and the same port) as allowedOrigin.
func IsLocalWebUIURL(rawURL, allowedOrigin string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	allowed, err := url.Parse(strings.TrimSpace(allowedOrigin))
	if err != nil {
		return false
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Scheme != allowed.Scheme {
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
	return host == "127.0.0.1" || host == "localhost"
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
	if strings.TrimSpace(target) == "" {
		return errors.New("desktopui: empty target for xdg-open")
	}
	cmd := exec.Command("xdg-open", target)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
