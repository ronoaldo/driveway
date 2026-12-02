//go:build !linux

package desktopui

import "context"

func openNative(_ context.Context, targetURL string, opts Options) error {
	return opts.FallbackOpen(targetURL)
}
