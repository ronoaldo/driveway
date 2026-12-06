//go:build !linux

package desktopui

import "context"

func openNative(_ context.Context, targetURL string, opts Options) error {
	return opts.FallbackOpen(targetURL)
}

// CloseRunningWindow is a no-op on non-Linux platforms where the native GTK window is unavailable.
func CloseRunningWindow() bool {
	return false
}
