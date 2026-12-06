package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ronoaldo/driveway/internal/testutil/fakedrive"
)

const (
	defaultEmulatorAddr      = "127.0.0.1:8080"
	defaultEmulatorAccount   = "qa@example.com"
	defaultAutoApproveOAuth  = true
	defaultShutdownTimeout   = 5 * time.Second
	defaultReadHeaderTimeout = 10 * time.Second
	defaultIdleTimeout       = 60 * time.Second
)

type emulatorConfig struct {
	Addr             string
	DataDir          string
	PublicURL        string
	DefaultAccount   string
	AutoApproveOAuth bool
	SeedFile         string
	SeedDir          string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Getenv, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "drive-emulator: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	if stderr == nil {
		stderr = os.Stderr
	}
	cfg, err := parseConfig(args, getenv, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	emu, err := startEmulator(cfg, logger)
	if err != nil {
		return err
	}

	logger.Info("drive-emulator listening",
		"addr", emu.Addr(),
		"data_dir", cfg.DataDir,
		"public_url", cfg.PublicURL,
		"default_account", cfg.DefaultAccount,
		"auto_approve_oauth", cfg.AutoApproveOAuth,
	)

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer cancel()
		err := emu.Shutdown(shutCtx)
		logger.Info("drive-emulator stopped")
		return err
	case serveErr := <-emu.Done():
		_ = emu.Close()
		return serveErr
	}
}

func parseConfig(args []string, getenv func(string) string, stderr io.Writer) (emulatorConfig, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if stderr == nil {
		stderr = io.Discard
	}

	envOrDefault := func(key, fallback string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return fallback
	}

	autoApproveDefault := defaultAutoApproveOAuth
	var envBoolErr error
	if raw := strings.TrimSpace(getenv("EMULATOR_AUTO_APPROVE_OAUTH")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			envBoolErr = fmt.Errorf("invalid EMULATOR_AUTO_APPROVE_OAUTH %q: %w", raw, err)
		} else {
			autoApproveDefault = parsed
		}
	}

	fs := flag.NewFlagSet("drive-emulator", flag.ContinueOnError)
	fs.SetOutput(stderr)

	addr := fs.String("addr", envOrDefault("EMULATOR_ADDR", defaultEmulatorAddr), "HTTP listen address (env: EMULATOR_ADDR)")
	dataDir := fs.String("data-dir", envOrDefault("EMULATOR_DATA_DIR", ""), "SQLite and blob persistence directory (env: EMULATOR_DATA_DIR)")
	publicURL := fs.String("public-url", envOrDefault("EMULATOR_PUBLIC_URL", ""), "Public base URL for resumable upload Location headers (env: EMULATOR_PUBLIC_URL)")
	defaultAccount := fs.String("default-account", envOrDefault("EMULATOR_DEFAULT_ACCOUNT", defaultEmulatorAccount), "Default Drive account email (env: EMULATOR_DEFAULT_ACCOUNT)")
	autoApproveOAuth := fs.Bool("auto-approve-oauth", autoApproveDefault, "Auto-approve GET /oauth/authorize requests (env: EMULATOR_AUTO_APPROVE_OAUTH)")
	seedFile := fs.String("seed-file", envOrDefault("EMULATOR_SEED_FILE", ""), "Optional JSON seed file applied on first boot when empty (env: EMULATOR_SEED_FILE)")
	seedDir := fs.String("seed-dir", envOrDefault("EMULATOR_SEED_DIR", ""), "Optional directory imported on first boot when empty (env: EMULATOR_SEED_DIR)")

	if err := fs.Parse(args); err != nil {
		return emulatorConfig{}, err
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})
	if !visited["auto-approve-oauth"] && envBoolErr != nil {
		return emulatorConfig{}, envBoolErr
	}

	trimmedAddr := strings.TrimSpace(*addr)
	if trimmedAddr == "" {
		return emulatorConfig{}, errors.New("addr must not be empty")
	}

	trimmedAccount := strings.TrimSpace(*defaultAccount)
	if trimmedAccount == "" {
		trimmedAccount = defaultEmulatorAccount
	}

	return emulatorConfig{
		Addr:             trimmedAddr,
		DataDir:          strings.TrimSpace(*dataDir),
		PublicURL:        strings.TrimSpace(*publicURL),
		DefaultAccount:   trimmedAccount,
		AutoApproveOAuth: *autoApproveOAuth,
		SeedFile:         strings.TrimSpace(*seedFile),
		SeedDir:          strings.TrimSpace(*seedDir),
	}, nil
}

type runningEmulator struct {
	srv      *fakedrive.Server
	httpSrv  *http.Server
	ln       net.Listener
	doneCh   chan error
	stopOnce sync.Once
}

func startEmulator(cfg emulatorConfig, logger *slog.Logger) (*runningEmulator, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	srv, err := fakedrive.NewHandler(fakedrive.Options{
		DataDir:          cfg.DataDir,
		PublicURL:        cfg.PublicURL,
		DefaultAccount:   cfg.DefaultAccount,
		AutoApproveOAuth: cfg.AutoApproveOAuth,
	})
	if err != nil {
		return nil, fmt.Errorf("init fakedrive handler: %w", err)
	}

	if err := applyInitialSeeds(srv, cfg.SeedFile, cfg.SeedDir, logger); err != nil {
		srv.Close()
		return nil, err
	}

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		srv.Close()
		return nil, fmt.Errorf("listen %q: %w", cfg.Addr, err)
	}

	httpSrv := &http.Server{
		Handler:           loggingMiddleware(logger, srv.Handler()),
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		IdleTimeout:       defaultIdleTimeout,
	}

	emu := &runningEmulator{
		srv:     srv,
		httpSrv: httpSrv,
		ln:      ln,
		doneCh:  make(chan error, 1),
	}

	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		emu.doneCh <- err
		close(emu.doneCh)
	}()

	return emu, nil
}

func (e *runningEmulator) Addr() string {
	return e.ln.Addr().String()
}

func (e *runningEmulator) Done() <-chan error {
	return e.doneCh
}

func (e *runningEmulator) Shutdown(ctx context.Context) error {
	var shutErr error
	e.stopOnce.Do(func() {
		shutErr = e.httpSrv.Shutdown(ctx)
		e.srv.Close()
		if serveErr, ok := <-e.doneCh; ok && serveErr != nil && shutErr == nil {
			shutErr = serveErr
		}
	})
	return shutErr
}

func (e *runningEmulator) Close() error {
	var closeErr error
	e.stopOnce.Do(func() {
		closeErr = e.httpSrv.Close()
		e.srv.Close()
	})
	return closeErr
}

func defaultAccountHasFiles(srv *fakedrive.Server) bool {
	for _, f := range srv.ListAllStoredFiles() {
		if f.ID != "root" {
			return true
		}
	}
	return false
}

func applyInitialSeeds(srv *fakedrive.Server, seedFile, seedDir string, logger *slog.Logger) error {
	if seedFile == "" && seedDir == "" {
		return nil
	}
	if defaultAccountHasFiles(srv) {
		logger.Info("skipping initial seed because default account already has files")
		return nil
	}

	if seedFile != "" {
		data, err := os.ReadFile(seedFile)
		if err != nil {
			return fmt.Errorf("read seed file %q: %w", seedFile, err)
		}
		if err := invokeAdminSeed(srv.Handler(), data); err != nil {
			return fmt.Errorf("apply seed file %q: %w", seedFile, err)
		}
		logger.Info("applied seed file", "path", seedFile)
	}

	if seedDir != "" {
		payload, err := json.Marshal(struct {
			Dir string `json:"dir"`
		}{Dir: seedDir})
		if err != nil {
			return fmt.Errorf("marshal seed dir payload: %w", err)
		}
		if err := invokeAdminSeed(srv.Handler(), payload); err != nil {
			return fmt.Errorf("apply seed dir %q: %w", seedDir, err)
		}
		logger.Info("applied seed dir", "path", seedDir)
	}

	return nil
}

type memResponseWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *memResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *memResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.body.Write(p)
}

func (w *memResponseWriter) WriteHeader(statusCode int) {
	if w.code == 0 {
		w.code = statusCode
	}
}

func invokeAdminSeed(handler http.Handler, payload []byte) error {
	req, err := http.NewRequest(http.MethodPost, "/_admin/seed", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	rec := &memResponseWriter{}
	handler.ServeHTTP(rec, req)
	if rec.code < 200 || rec.code >= 300 {
		return fmt.Errorf("/_admin/seed returned HTTP %d: %s", rec.code, strings.TrimSpace(rec.body.String()))
	}
	return nil
}

type statusResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func loggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusResponseWriter{
			ResponseWriter: w,
			status:         http.StatusOK,
		}
		next.ServeHTTP(sw, r)
		logger.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"duration", time.Since(start).String(),
		)
	})
}
