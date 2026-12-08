package autostart

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewManager_WithXDGEnvAndExplicitExec(t *testing.T) {
	base := t.TempDir()
	cfgHome := filepath.Join(base, "cfg")
	dataHome := filepath.Join(base, "data")
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)

	m, err := NewManager("/usr/local/bin/driveway")
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	if m.ExecPath != "/usr/local/bin/driveway" {
		t.Errorf("ExecPath = %q, want /usr/local/bin/driveway", m.ExecPath)
	}
	if m.ConfigHome != cfgHome {
		t.Errorf("ConfigHome = %q, want %q", m.ConfigHome, cfgHome)
	}
	if m.DataHome != dataHome {
		t.Errorf("DataHome = %q, want %q", m.DataHome, dataHome)
	}
	if !m.RunSystemctl {
		t.Error("RunSystemctl = false, want true")
	}
}

func TestNewManager_Defaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")

	m, err := NewManager("")
	if err != nil {
		t.Fatalf("NewManager(\"\") error = %v", err)
	}
	if m.ExecPath == "" {
		t.Error("ExecPath should default to os.Executable(), got empty")
	}
	if want := filepath.Join(home, ".config"); m.ConfigHome != want {
		t.Errorf("ConfigHome = %q, want %q", m.ConfigHome, want)
	}
	if want := filepath.Join(home, ".local", "share"); m.DataHome != want {
		t.Errorf("DataHome = %q, want %q", m.DataHome, want)
	}
}

func TestManager_EnableIsEnabledDisable(t *testing.T) {
	base := t.TempDir()
	cfgHome := filepath.Join(base, "config")
	dataHome := filepath.Join(base, "data")
	execPath := "/opt/driveway/bin/driveway"

	m := &Manager{
		ExecPath:     execPath,
		ConfigHome:   cfgHome,
		DataHome:     dataHome,
		RunSystemctl: false,
	}

	if m.IsEnabled() {
		t.Fatal("IsEnabled() = true before Enable(), want false")
	}

	if err := m.Enable(); err != nil {
		t.Fatalf("Enable() error = %v", err)
	}

	if !m.IsEnabled() {
		t.Fatal("IsEnabled() = false after Enable(), want true")
	}

	// Verify systemd service unit contents.
	servicePath := filepath.Join(cfgHome, "systemd", "user", "drivewayd.service")
	serviceBytes, err := os.ReadFile(servicePath)
	if err != nil {
		t.Fatalf("read service file %q: %v", servicePath, err)
	}
	serviceText := string(serviceBytes)
	for _, want := range []string{
		"[Unit]",
		"[Service]",
		"ExecStart=" + execPath + " daemon",
		"Restart=on-failure",
		"NoNewPrivileges=yes",
		"[Install]",
		"WantedBy=default.target",
	} {
		if !strings.Contains(serviceText, want) {
			t.Errorf("service file missing %q:\n%s", want, serviceText)
		}
	}

	// Verify tray autostart desktop file contents.
	trayPath := filepath.Join(cfgHome, "autostart", "driveway-tray.desktop")
	trayBytes, err := os.ReadFile(trayPath)
	if err != nil {
		t.Fatalf("read tray desktop file %q: %v", trayPath, err)
	}
	trayText := string(trayBytes)
	for _, want := range []string{
		"[Desktop Entry]",
		"Exec=" + execPath + " ui --minimized",
		"X-KDE-autostart-after=panel",
	} {
		if !strings.Contains(trayText, want) {
			t.Errorf("tray desktop file missing %q:\n%s", want, trayText)
		}
	}

	// Verify application desktop entry contents.
	appPath := filepath.Join(dataHome, "applications", "driveway.desktop")
	appBytes, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatalf("read app desktop file %q: %v", appPath, err)
	}
	appText := string(appBytes)
	for _, want := range []string{
		"[Desktop Entry]",
		"Exec=" + execPath + " ui",
	} {
		if !strings.Contains(appText, want) {
			t.Errorf("app desktop file missing %q:\n%s", want, appText)
		}
	}

	// Verify partial state returns IsEnabled() == false.
	if err := os.Remove(trayPath); err != nil {
		t.Fatalf("remove tray file: %v", err)
	}
	if m.IsEnabled() {
		t.Error("IsEnabled() = true when tray autostart file is missing, want false")
	}

	// Re-enable before testing Disable().
	if err := m.Enable(); err != nil {
		t.Fatalf("second Enable() error = %v", err)
	}
	if !m.IsEnabled() {
		t.Fatal("IsEnabled() = false after re-Enable(), want true")
	}

	// Disable should remove service & tray files and keep app launcher.
	if err := m.Disable(); err != nil {
		t.Fatalf("Disable() error = %v", err)
	}
	if m.IsEnabled() {
		t.Error("IsEnabled() = true after Disable(), want false")
	}
	if _, err := os.Stat(servicePath); !os.IsNotExist(err) {
		t.Errorf("expected service file to be removed, stat err = %v", err)
	}
	if _, err := os.Stat(trayPath); !os.IsNotExist(err) {
		t.Errorf("expected tray desktop file to be removed, stat err = %v", err)
	}
	if _, err := os.Stat(appPath); err != nil {
		t.Errorf("expected application desktop file to remain, stat err = %v", err)
	}

	// Calling Disable() again when files are already gone should succeed.
	if err := m.Disable(); err != nil {
		t.Fatalf("idempotent Disable() error = %v", err)
	}
}

func TestManager_EnableQuotesExecPathWithSpaces(t *testing.T) {
	base := t.TempDir()
	m := &Manager{
		ExecPath:     "/opt/my apps/driveway",
		ConfigHome:   filepath.Join(base, "cfg"),
		DataHome:     filepath.Join(base, "data"),
		RunSystemctl: false,
	}

	if err := m.Enable(); err != nil {
		t.Fatalf("Enable() error = %v", err)
	}

	serviceBytes, err := os.ReadFile(m.ServicePath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serviceBytes), `ExecStart="/opt/my apps/driveway" daemon`) {
		t.Errorf("expected quoted ExecStart, got:\n%s", string(serviceBytes))
	}

	trayBytes, err := os.ReadFile(m.TrayDesktopPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(trayBytes), `Exec="/opt/my apps/driveway" ui --minimized`) {
		t.Errorf("expected quoted Exec, got:\n%s", string(trayBytes))
	}
}

func TestManager_EnableValidationErrors(t *testing.T) {
	base := t.TempDir()

	cases := []struct {
		name string
		mgr  *Manager
	}{
		{
			name: "missing ExecPath",
			mgr:  &Manager{ConfigHome: base, DataHome: base, RunSystemctl: false},
		},
		{
			name: "relative ExecPath",
			mgr:  &Manager{ExecPath: "bin/driveway", ConfigHome: base, DataHome: base, RunSystemctl: false},
		},
		{
			name: "newline in ExecPath",
			mgr:  &Manager{ExecPath: "/bin/driveway\nExecStartPost=/bin/evil", ConfigHome: base, DataHome: base, RunSystemctl: false},
		},
		{
			name: "carriage return in ExecPath",
			mgr:  &Manager{ExecPath: "/bin/driveway\revil", ConfigHome: base, DataHome: base, RunSystemctl: false},
		},
		{
			name: "nul byte in ExecPath",
			mgr:  &Manager{ExecPath: "/bin/driveway\x00evil", ConfigHome: base, DataHome: base, RunSystemctl: false},
		},
		{
			name: "missing ConfigHome",
			mgr:  &Manager{ExecPath: "/bin/driveway", DataHome: base, RunSystemctl: false},
		},
		{
			name: "missing DataHome",
			mgr:  &Manager{ExecPath: "/bin/driveway", ConfigHome: base, RunSystemctl: false},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.mgr.Enable(); err == nil {
				t.Errorf("Enable() expected error for %s, got nil", tc.name)
			}
		})
	}

	m := &Manager{ConfigHome: "", RunSystemctl: false}
	if err := m.Disable(); err == nil {
		t.Error("Disable() expected error when ConfigHome is empty")
	}
}

func TestFormatExecArgs(t *testing.T) {
	if got := formatSystemdExecArg(`/opt/my%dir/app"1`); got != `"/opt/my%%dir/app\"1"` {
		t.Errorf("formatSystemdExecArg = %q", got)
	}
	if got := formatSystemdExecArg(`/opt/app%1`); got != `/opt/app%%1` {
		t.Errorf("formatSystemdExecArg unquoted = %q", got)
	}
	if got := formatDesktopExecArg("/opt/dir$1/`x`/%f/app"); got != "\"/opt/dir\\$1/\\`x\\`/%%f/app\"" {
		t.Errorf("formatDesktopExecArg = %q", got)
	}
	if got := formatDesktopExecArg(`/opt/app%u`); got != `/opt/app%%u` {
		t.Errorf("formatDesktopExecArg unquoted = %q", got)
	}
}
