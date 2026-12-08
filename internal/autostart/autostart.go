// Package autostart manages systemd user service units and FreeDesktop autostart entries.
package autostart

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ronoaldo/driveway/internal/fsutil"
)

const (
	serviceUnitName  = "drivewayd.service"
	trayDesktopName  = "driveway-tray.desktop"
	appDesktopName   = "driveway.desktop"
	systemctlTimeout = 5 * time.Second
)

// Manager manages systemd user units and FreeDesktop autostart/application entries.
type Manager struct {
	ExecPath     string
	ConfigHome   string
	DataHome     string
	RunSystemctl bool
}

// NewManager creates a Manager resolving ExecPath (defaulting to os.Executable()),
// XDG_CONFIG_HOME (~/.config fallback), and XDG_DATA_HOME (~/.local/share fallback).
func NewManager(execPath string) (*Manager, error) {
	resolvedExec := strings.TrimSpace(execPath)
	if resolvedExec == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable path: %w", err)
		}
		resolvedExec = exe
	}

	var homeDir string
	getHome := func() (string, error) {
		if homeDir != "" {
			return homeDir, nil
		}
		h, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve user home directory: %w", err)
		}
		homeDir = h
		return homeDir, nil
	}

	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" || !filepath.IsAbs(configHome) {
		h, err := getHome()
		if err != nil {
			return nil, err
		}
		configHome = filepath.Join(h, ".config")
	}

	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" || !filepath.IsAbs(dataHome) {
		h, err := getHome()
		if err != nil {
			return nil, err
		}
		dataHome = filepath.Join(h, ".local", "share")
	}

	return &Manager{
		ExecPath:     resolvedExec,
		ConfigHome:   configHome,
		DataHome:     dataHome,
		RunSystemctl: true,
	}, nil
}

// ServicePath returns the path to the user systemd service unit file.
func (m *Manager) ServicePath() string {
	return filepath.Join(m.ConfigHome, "systemd", "user", serviceUnitName)
}

// TrayDesktopPath returns the path to the XDG autostart desktop entry for the tray icon.
func (m *Manager) TrayDesktopPath() string {
	return filepath.Join(m.ConfigHome, "autostart", trayDesktopName)
}

// AppDesktopPath returns the path to the FreeDesktop application launcher entry.
func (m *Manager) AppDesktopPath() string {
	return filepath.Join(m.DataHome, "applications", appDesktopName)
}

// Enable writes the systemd user service unit, tray autostart desktop entry,
// and application launcher desktop entry. If RunSystemctl is true, it also
// runs systemctl --user daemon-reload and enable on a best-effort basis.
func (m *Manager) Enable() error {
	execPath := strings.TrimSpace(m.ExecPath)
	if execPath == "" {
		return errors.New("autostart: ExecPath must not be empty")
	}
	if strings.ContainsAny(m.ExecPath, "\n\r\x00") {
		return errors.New("autostart: ExecPath must not contain newline or NUL characters")
	}
	if !filepath.IsAbs(execPath) {
		return fmt.Errorf("autostart: ExecPath must be an absolute path: %q", m.ExecPath)
	}
	if strings.TrimSpace(m.ConfigHome) == "" {
		return errors.New("autostart: ConfigHome must not be empty")
	}
	if strings.TrimSpace(m.DataHome) == "" {
		return errors.New("autostart: DataHome must not be empty")
	}

	systemdExec := formatSystemdExecArg(execPath)
	desktopExec := formatDesktopExecArg(execPath)

	serviceContent := fmt.Sprintf(`[Unit]
Description=driveway — Daemon de Sincronização do Google Drive
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s daemon
Restart=on-failure
RestartSec=5
NoNewPrivileges=yes

[Install]
WantedBy=default.target
`, systemdExec)

	trayDesktopContent := fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=driveway (Bandeja)
Comment=Ícone na bandeja do sistema para o driveway
Exec=%s ui --minimized
Icon=driveway
Terminal=false
Categories=Network;Utility;
X-KDE-autostart-after=panel
`, desktopExec)

	appDesktopContent := fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=driveway
Comment=Configurar e monitorar a sincronização do Google Drive
Exec=%s ui
Icon=driveway
Terminal=false
Categories=Network;FileTransfer;
`, desktopExec)

	if _, _, err := fsutil.WriteFileAtomic(m.ServicePath(), strings.NewReader(serviceContent), 0o644); err != nil {
		return fmt.Errorf("write systemd service unit: %w", err)
	}
	if _, _, err := fsutil.WriteFileAtomic(m.TrayDesktopPath(), strings.NewReader(trayDesktopContent), 0o644); err != nil {
		return fmt.Errorf("write tray autostart desktop file: %w", err)
	}
	if _, _, err := fsutil.WriteFileAtomic(m.AppDesktopPath(), strings.NewReader(appDesktopContent), 0o644); err != nil {
		return fmt.Errorf("write application desktop file: %w", err)
	}

	if m.RunSystemctl {
		runSystemctl("--user", "daemon-reload")
		runSystemctl("--user", "enable", serviceUnitName)
	}

	return nil
}

// Disable disables autostart by running systemctl --user disable (best-effort
// when RunSystemctl is true) and removing the systemd service unit and tray
// autostart desktop entry.
func (m *Manager) Disable() error {
	if strings.TrimSpace(m.ConfigHome) == "" {
		return errors.New("autostart: ConfigHome must not be empty")
	}

	if m.RunSystemctl {
		runSystemctl("--user", "disable", serviceUnitName)
	}

	if err := removeIfExists(m.ServicePath()); err != nil {
		return fmt.Errorf("remove systemd service unit: %w", err)
	}
	if err := removeIfExists(m.TrayDesktopPath()); err != nil {
		return fmt.Errorf("remove tray autostart desktop file: %w", err)
	}

	if m.RunSystemctl {
		runSystemctl("--user", "daemon-reload")
	}

	return nil
}

// IsEnabled reports whether both the systemd user service file and the tray
// autostart desktop entry exist.
func (m *Manager) IsEnabled() bool {
	return regularFileExists(m.ServicePath()) && regularFileExists(m.TrayDesktopPath())
}

func formatSystemdExecArg(p string) string {
	if !strings.ContainsAny(p, " \t\n\r\"'\\") {
		return strings.ReplaceAll(p, "%", "%%")
	}
	escaped := strings.ReplaceAll(p, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, `%`, `%%`)
	return `"` + escaped + `"`
}

func formatDesktopExecArg(p string) string {
	// FreeDesktop Desktop Entry Spec reserved characters for Exec arguments.
	const reserved = " \t\n\r'\"\\><~|&;$*?#()`"
	if !strings.ContainsAny(p, reserved) {
		return strings.ReplaceAll(p, "%", "%%")
	}
	escaped := strings.ReplaceAll(p, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, "`", "\\`")
	escaped = strings.ReplaceAll(escaped, `$`, `\$`)
	escaped = strings.ReplaceAll(escaped, `%`, `%%`)
	return `"` + escaped + `"`
}

func removeIfExists(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func regularFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func runSystemctl(args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), systemctlTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	_, _ = cmd.CombinedOutput()
}
