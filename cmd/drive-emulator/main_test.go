package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg, err := parseConfig(nil, func(string) string { return "" }, io.Discard)
		if err != nil {
			t.Fatalf("parseConfig defaults: %v", err)
		}
		if cfg.Addr != "127.0.0.1:8080" || cfg.DefaultAccount != "qa@example.com" || !cfg.AutoApproveOAuth {
			t.Fatalf("unexpected defaults: %+v", cfg)
		}
		if cfg.DataDir != "" || cfg.PublicURL != "" || cfg.SeedFile != "" || cfg.SeedDir != "" {
			t.Fatalf("expected empty optional fields, got %+v", cfg)
		}
	})

	t.Run("env_fallbacks", func(t *testing.T) {
		env := map[string]string{
			"EMULATOR_ADDR":               "127.0.0.1:9090",
			"EMULATOR_DATA_DIR":           "/tmp/emu-data",
			"EMULATOR_PUBLIC_URL":         "http://drive-emulator:9090",
			"EMULATOR_DEFAULT_ACCOUNT":    "alice@example.com",
			"EMULATOR_AUTO_APPROVE_OAUTH": "false",
			"EMULATOR_SEED_FILE":          "/tmp/seed.json",
			"EMULATOR_SEED_DIR":           "/tmp/seed-dir",
		}
		cfg, err := parseConfig(nil, func(k string) string { return env[k] }, io.Discard)
		if err != nil {
			t.Fatalf("parseConfig env: %v", err)
		}
		if cfg.Addr != "127.0.0.1:9090" ||
			cfg.DataDir != "/tmp/emu-data" ||
			cfg.PublicURL != "http://drive-emulator:9090" ||
			cfg.DefaultAccount != "alice@example.com" ||
			cfg.AutoApproveOAuth ||
			cfg.SeedFile != "/tmp/seed.json" ||
			cfg.SeedDir != "/tmp/seed-dir" {
			t.Fatalf("unexpected env config: %+v", cfg)
		}
	})

	t.Run("flags_override_env", func(t *testing.T) {
		env := map[string]string{
			"EMULATOR_ADDR":               "127.0.0.1:9090",
			"EMULATOR_AUTO_APPROVE_OAUTH": "invalid-ignored-when-flag-set",
		}
		args := []string{
			"--addr", "127.0.0.1:18080",
			"--default-account", "bob@example.com",
			"--auto-approve-oauth=true",
		}
		cfg, err := parseConfig(args, func(k string) string { return env[k] }, io.Discard)
		if err != nil {
			t.Fatalf("parseConfig flags override: %v", err)
		}
		if cfg.Addr != "127.0.0.1:18080" || cfg.DefaultAccount != "bob@example.com" || !cfg.AutoApproveOAuth {
			t.Fatalf("unexpected flag override config: %+v", cfg)
		}
	})

	t.Run("invalid_env_bool", func(t *testing.T) {
		_, err := parseConfig(nil, func(k string) string {
			if k == "EMULATOR_AUTO_APPROVE_OAUTH" {
				return "notabool"
			}
			return ""
		}, io.Discard)
		if err == nil {
			t.Fatalf("expected error for invalid EMULATOR_AUTO_APPROVE_OAUTH")
		}
	})
}

func TestEmulatorStartupHealthLoggingAndShutdown(t *testing.T) {
	dataDir := t.TempDir()
	seedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(seedDir, "hello.txt"), []byte("hello from dir"), 0o644); err != nil {
		t.Fatalf("write seed dir file: %v", err)
	}

	seedFile := filepath.Join(t.TempDir(), "seed.json")
	if err := os.WriteFile(seedFile, []byte(`{"files":[{"name":"from-json.txt","content":"hello from json"}]}`), 0o644); err != nil {
		t.Fatalf("write seed json file: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg := emulatorConfig{
		Addr:             "127.0.0.1:0",
		DataDir:          dataDir,
		DefaultAccount:   "qa@example.com",
		AutoApproveOAuth: true,
		SeedFile:         seedFile,
		SeedDir:          seedDir,
	}

	emu, err := startEmulator(cfg, logger)
	if err != nil {
		t.Fatalf("startEmulator: %v", err)
	}

	baseURL := "http://" + emu.Addr()
	resp, err := http.Get(baseURL + "/_admin/health")
	if err != nil {
		_ = emu.Close()
		t.Fatalf("GET /_admin/health: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = emu.Close()
		t.Fatalf("health status = %d", resp.StatusCode)
	}

	var health struct {
		OK       bool     `json:"ok"`
		Accounts []string `json:"accounts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		_ = emu.Close()
		t.Fatalf("decode health: %v", err)
	}
	if !health.OK || len(health.Accounts) != 1 || health.Accounts[0] != "qa@example.com" {
		_ = emu.Close()
		t.Fatalf("unexpected health response: %+v", health)
	}

	stateResp, err := http.Get(baseURL + "/_admin/state")
	if err != nil {
		_ = emu.Close()
		t.Fatalf("GET /_admin/state: %v", err)
	}
	defer stateResp.Body.Close()

	var state struct {
		Files []struct {
			Name string `json:"name"`
		} `json:"files"`
	}
	if err := json.NewDecoder(stateResp.Body).Decode(&state); err != nil {
		_ = emu.Close()
		t.Fatalf("decode state: %v", err)
	}
	// root + from-json.txt + hello.txt = 3 files
	if len(state.Files) != 3 {
		_ = emu.Close()
		t.Fatalf("expected 3 seeded files (including root), got %d: %+v", len(state.Files), state.Files)
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := emu.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "method=GET") || !strings.Contains(logs, "path=/_admin/health") || !strings.Contains(logs, "status=200") {
		t.Fatalf("expected structured request log, got: %s", logs)
	}

	// Restarting on the same DataDir must preserve seeded data without duplicating seed files.
	emu2, err := startEmulator(cfg, logger)
	if err != nil {
		t.Fatalf("restart startEmulator: %v", err)
	}
	defer func() {
		c, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		_ = emu2.Shutdown(c)
	}()

	stateResp2, err := http.Get("http://" + emu2.Addr() + "/_admin/state")
	if err != nil {
		t.Fatalf("GET /_admin/state after restart: %v", err)
	}
	defer stateResp2.Body.Close()
	var state2 struct {
		Files []struct {
			Name string `json:"name"`
		} `json:"files"`
	}
	if err := json.NewDecoder(stateResp2.Body).Decode(&state2); err != nil {
		t.Fatalf("decode state2: %v", err)
	}
	if len(state2.Files) != 3 {
		t.Fatalf("expected 3 files after restart (no duplicate seed), got %d: %+v", len(state2.Files), state2.Files)
	}
}
