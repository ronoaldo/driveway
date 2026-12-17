package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoadCredentials_FakeFixture(t *testing.T) {
	creds, err := LoadCredentials(filepath.Join("..", "..", "testdata", "credentials_fake.json"))
	if err != nil {
		t.Fatalf("LoadCredentials failed: %v", err)
	}
	if creds.ClientID != "1234567890-fakeclientid.apps.googleusercontent.com" {
		t.Errorf("unexpected ClientID: %q", creds.ClientID)
	}
	if creds.ClientSecret != "GOCSPX-fake-secret-for-tests-only" {
		t.Errorf("unexpected ClientSecret: %q", creds.ClientSecret)
	}
	if creds.AuthURI != "https://accounts.google.com/o/oauth2/auth" {
		t.Errorf("unexpected AuthURI: %q", creds.AuthURI)
	}
	if creds.TokenURI != "https://oauth2.googleapis.com/token" {
		t.Errorf("unexpected TokenURI: %q", creds.TokenURI)
	}
}

func TestLoadAndSaveCredentials_FormatsAndErrors(t *testing.T) {
	dir := t.TempDir()

	// "web" format with omitted auth_uri/token_uri should populate defaults.
	webRaw := []byte(`{"web":{"client_id":"web-client-id","client_secret":"web-secret"}}`)
	webPath := filepath.Join(dir, "nested", "creds.json")

	creds, err := SaveCredentials(webPath, webRaw)
	if err != nil {
		t.Fatalf("SaveCredentials(web) failed: %v", err)
	}
	if creds.ClientID != "web-client-id" || creds.ClientSecret != "web-secret" {
		t.Errorf("unexpected parsed web creds: %+v", creds)
	}
	if creds.AuthURI != defaultAuthURI || creds.TokenURI != defaultTokenURI {
		t.Errorf("expected default URIs, got auth=%q token=%q", creds.AuthURI, creds.TokenURI)
	}

	// Verify 0600 file permissions and 0700 parent dir permissions.
	info, err := os.Stat(webPath)
	if err != nil {
		t.Fatalf("stat saved creds: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("expected creds file perm 0600, got %04o", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(webPath))
	if err != nil {
		t.Fatalf("stat parent dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("expected parent dir perm 0700, got %04o", perm)
	}

	// Reload from disk.
	reloaded, err := LoadCredentials(webPath)
	if err != nil {
		t.Fatalf("LoadCredentials reload failed: %v", err)
	}
	if *reloaded != *creds {
		t.Errorf("reloaded creds mismatch: got %+v want %+v", reloaded, creds)
	}

	// Invalid inputs must fail without writing file.
	invalidCases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"bad json", "{not json"},
		{"no installed or web", `{"other":{"client_id":"x"}}`},
		{"missing client_id", `{"installed":{"client_secret":"only"}}`},
		{"invalid auth_uri", `{"installed":{"client_id":"x","auth_uri":"ftp://invalid"}}`},
		{"invalid token_uri", `{"installed":{"client_id":"x","token_uri":"not-a-url"}}`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".json")
			if _, err := SaveCredentials(p, []byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("invalid credentials should not create file %q", p)
			}
		})
	}
}

func TestTokenPersistence(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "secrets", "token.json")

	expiry := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	want := &Token{
		AccessToken:  "ya29.access",
		RefreshToken: "1//refresh",
		TokenType:    "Bearer",
		Expiry:       expiry,
	}

	if err := SaveToken(tokPath, want); err != nil {
		t.Fatalf("SaveToken failed: %v", err)
	}
	info, err := os.Stat(tokPath)
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("expected token perm 0600, got %04o", perm)
	}

	got, err := LoadToken(tokPath)
	if err != nil {
		t.Fatalf("LoadToken failed: %v", err)
	}
	if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken ||
		got.TokenType != want.TokenType || !got.Expiry.Equal(want.Expiry) {
		t.Errorf("loaded token mismatch: got %+v want %+v", got, want)
	}

	if err := DeleteToken(tokPath); err != nil {
		t.Fatalf("DeleteToken failed: %v", err)
	}
	if _, err := os.Stat(tokPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected token file removed, stat err=%v", err)
	}
	// Idempotent delete on missing file.
	if err := DeleteToken(tokPath); err != nil {
		t.Errorf("DeleteToken on missing file should not error: %v", err)
	}
	if err := SaveToken(tokPath, nil); err == nil {
		t.Error("SaveToken(nil) should return error")
	}
}

func TestStartAuthFlow_PKCEAndTokenExchange(t *testing.T) {
	var (
		mu             sync.Mutex
		gotGrantType   string
		gotCode        string
		gotRedirectURI string
		gotClientID    string
		gotSecret      string
		gotVerifier    string
	)

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST to token endpoint, got %s", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm failed: %v", err)
		}
		mu.Lock()
		gotGrantType = r.Form.Get("grant_type")
		gotCode = r.Form.Get("code")
		gotRedirectURI = r.Form.Get("redirect_uri")
		gotClientID = r.Form.Get("client_id")
		gotSecret = r.Form.Get("client_secret")
		gotVerifier = r.Form.Get("code_verifier")
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.fresh-token",
			"refresh_token": "1//fresh-refresh",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	baseCreds, err := LoadCredentials(filepath.Join("..", "..", "testdata", "credentials_fake.json"))
	if err != nil {
		t.Fatalf("LoadCredentials fixture failed: %v", err)
	}
	baseCreds.TokenURI = tokenSrv.URL

	tokPath := filepath.Join(t.TempDir(), "token.json")
	mgr := NewManager(baseCreds, tokPath, tokenSrv.Client())
	if mgr.HasToken() {
		t.Fatal("expected HasToken() == false before auth")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	authURL, waitFn, err := mgr.StartAuthFlow(ctx)
	if err != nil {
		t.Fatalf("StartAuthFlow failed: %v", err)
	}

	parsedAuth, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	q := parsedAuth.Query()
	if q.Get("client_id") != baseCreds.ClientID {
		t.Errorf("unexpected client_id: %q", q.Get("client_id"))
	}
	if q.Get("response_type") != "code" {
		t.Errorf("unexpected response_type: %q", q.Get("response_type"))
	}
	if q.Get("access_type") != "offline" {
		t.Errorf("unexpected access_type: %q", q.Get("access_type"))
	}
	if q.Get("prompt") != "consent" {
		t.Errorf("unexpected prompt: %q", q.Get("prompt"))
	}
	if q.Get("code_challenge_method") != "S256" {
		t.Errorf("unexpected code_challenge_method: %q", q.Get("code_challenge_method"))
	}
	scopes := q.Get("scope")
	if !strings.Contains(scopes, ScopeDrive) || !strings.Contains(scopes, ScopeUserEmail) {
		t.Errorf("missing expected scopes: %q", scopes)
	}

	challenge := q.Get("code_challenge")
	state := q.Get("state")
	redirectURI := q.Get("redirect_uri")
	if challenge == "" || state == "" || !strings.HasPrefix(redirectURI, "http://127.0.0.1:") || !strings.HasSuffix(redirectURI, "/callback") {
		t.Fatalf("unexpected auth params: challenge=%q state=%q redirect=%q", challenge, state, redirectURI)
	}

	// Simulate browser redirect to local loopback callback.
	cbURL := redirectURI + "?code=auth-code-xyz&state=" + url.QueryEscape(state)
	resp, err := http.Get(cbURL)
	if err != nil {
		t.Fatalf("GET callback failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from callback, got %d", resp.StatusCode)
	}
	bodyStr := string(bodyBytes)
	if !strings.Contains(bodyStr, "Autenticação concluída! Você já pode fechar esta aba.") {
		t.Errorf("callback HTML missing PT-BR confirmation text: %q", bodyStr)
	}
	if strings.Contains(bodyStr, "style=") {
		t.Errorf("callback HTML must not contain inline styles: %q", bodyStr)
	}

	tok, err := waitFn(ctx)
	if err != nil {
		t.Fatalf("waitFn failed: %v", err)
	}
	if tok.AccessToken != "ya29.fresh-token" || tok.RefreshToken != "1//fresh-refresh" {
		t.Errorf("unexpected token: %+v", tok)
	}

	// Verify PKCE S256 challenge matches verifier sent during token exchange.
	mu.Lock()
	defer mu.Unlock()
	if gotGrantType != "authorization_code" || gotCode != "auth-code-xyz" ||
		gotRedirectURI != redirectURI || gotClientID != baseCreds.ClientID || gotSecret != baseCreds.ClientSecret {
		t.Errorf("unexpected token exchange form: grant=%q code=%q redirect=%q client=%q",
			gotGrantType, gotCode, gotRedirectURI, gotClientID)
	}
	if len(gotVerifier) < 43 {
		t.Errorf("PKCE verifier too short: len=%d", len(gotVerifier))
	}
	sum := sha256.Sum256([]byte(gotVerifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if wantChallenge != challenge {
		t.Errorf("PKCE mismatch: sha256(verifier)=%q != challenge=%q", wantChallenge, challenge)
	}

	if !mgr.HasToken() {
		t.Error("expected HasToken() == true after auth flow")
	}
	persisted, err := LoadToken(tokPath)
	if err != nil {
		t.Fatalf("expected token persisted at %s: %v", tokPath, err)
	}
	if persisted.AccessToken != "ya29.fresh-token" {
		t.Errorf("unexpected persisted token: %+v", persisted)
	}
}

func TestStartAuthFlow_StateMismatchAndErrorAndCancel(t *testing.T) {
	creds := &Credentials{
		ClientID:     "cid",
		ClientSecret: "csec",
		AuthURI:      defaultAuthURI,
		TokenURI:     "http://127.0.0.1:1/unused",
	}

	t.Run("no credentials", func(t *testing.T) {
		mgr := NewManager(nil, "", nil)
		if _, _, err := mgr.StartAuthFlow(context.Background()); !errors.Is(err, ErrNoCredentials) {
			t.Fatalf("expected ErrNoCredentials, got %v", err)
		}
	})

	t.Run("state mismatch and unauthenticated error do not abort flow", func(t *testing.T) {
		mgr := NewManager(creds, "", nil)
		authURL, waitFn, err := mgr.StartAuthFlow(context.Background())
		if err != nil {
			t.Fatalf("StartAuthFlow failed: %v", err)
		}
		u, _ := url.Parse(authURL)
		redirectURI := u.Query().Get("redirect_uri")

		// Non-GET method must be rejected with 405.
		postResp, err := http.Post(redirectURI+"?code=abc&state=wrong-state", "text/plain", nil)
		if err != nil {
			t.Fatalf("POST callback failed: %v", err)
		}
		postResp.Body.Close()
		if postResp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("expected 405 on POST callback, got %d", postResp.StatusCode)
		}

		// Invalid state must return 400 with security headers and NOT abort active flow.
		resp, err := http.Get(redirectURI + "?code=abc&state=wrong-state")
		if err != nil {
			t.Fatalf("GET callback failed: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("expected 400 on state mismatch, got %d", resp.StatusCode)
		}
		if resp.Header.Get("X-Frame-Options") != "DENY" ||
			resp.Header.Get("Referrer-Policy") != "no-referrer" ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("missing callback security headers: %+v", resp.Header)
		}

		// Unauthenticated error param without valid state must also NOT abort active flow.
		errResp, err := http.Get(redirectURI + "?error=access_denied&state=wrong-state")
		if err != nil {
			t.Fatalf("GET callback error without valid state failed: %v", err)
		}
		errResp.Body.Close()
		if errResp.StatusCode != http.StatusBadRequest {
			t.Errorf("expected 400 on error with invalid state, got %d", errResp.StatusCode)
		}

		waitCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		if _, err := waitFn(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected active flow to remain open (DeadlineExceeded), got %v", err)
		}
	})

	t.Run("provider error with valid state", func(t *testing.T) {
		mgr := NewManager(creds, "", nil)
		authURL, waitFn, err := mgr.StartAuthFlow(context.Background())
		if err != nil {
			t.Fatalf("StartAuthFlow failed: %v", err)
		}
		u, _ := url.Parse(authURL)
		redirectURI := u.Query().Get("redirect_uri")
		state := u.Query().Get("state")

		resp, err := http.Get(redirectURI + "?error=access_denied&error_description=user+cancelled&state=" + url.QueryEscape(state))
		if err != nil {
			t.Fatalf("GET callback failed: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("expected 400 on provider error, got %d", resp.StatusCode)
		}
		if _, err := waitFn(context.Background()); err == nil || !strings.Contains(err.Error(), "access_denied") {
			t.Errorf("expected access_denied error, got %v", err)
		}
	})

	t.Run("context cancelled before waitFn closes listener", func(t *testing.T) {
		mgr := NewManager(creds, "", nil)
		ctx, cancel := context.WithCancel(context.Background())
		authURL, waitFn, err := mgr.StartAuthFlow(ctx)
		if err != nil {
			t.Fatalf("StartAuthFlow failed: %v", err)
		}
		u, _ := url.Parse(authURL)
		redirectURI := u.Query().Get("redirect_uri")

		cancel()
		deadline := time.Now().Add(time.Second)
		closed := false
		for time.Now().Before(deadline) {
			r, err := http.Get(redirectURI)
			if err != nil {
				closed = true
				break
			}
			r.Body.Close()
			time.Sleep(10 * time.Millisecond)
		}
		if !closed {
			t.Fatal("expected callback listener to close after StartAuthFlow ctx cancel")
		}
		if _, err := waitFn(context.Background()); !errors.Is(err, context.Canceled) {
			t.Errorf("expected Canceled after ctx cancel, got %v", err)
		}
	})

	t.Run("context cancelled", func(t *testing.T) {
		mgr := NewManager(creds, "", nil)
		_, waitFn, err := mgr.StartAuthFlow(context.Background())
		if err != nil {
			t.Fatalf("StartAuthFlow failed: %v", err)
		}
		waitCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		if _, err := waitFn(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected DeadlineExceeded, got %v", err)
		}
	})
}

func TestAccessToken_CacheAutoRefreshConcurrencyAndLogout(t *testing.T) {
	var refreshCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls := refreshCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm failed: %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" {
			t.Errorf("expected grant_type=refresh_token, got %q", r.Form.Get("grant_type"))
		}
		if r.Form.Get("refresh_token") != "1//original-refresh" {
			t.Errorf("unexpected refresh_token: %q", r.Form.Get("refresh_token"))
		}
		// Omit refresh_token from response (just like Google does on refresh) to ensure we preserve it.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "ya29.refreshed-" + string(rune('0'+calls)),
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer tokenSrv.Close()

	tokPath := filepath.Join(t.TempDir(), "token.json")
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// Start with a valid token (> 60s remaining).
	initial := &Token{
		AccessToken:  "ya29.cached",
		RefreshToken: "1//original-refresh",
		TokenType:    "Bearer",
		Expiry:       now.Add(10 * time.Minute),
	}
	if err := SaveToken(tokPath, initial); err != nil {
		t.Fatalf("SaveToken failed: %v", err)
	}

	creds := &Credentials{
		ClientID:     "cid",
		ClientSecret: "csec",
		AuthURI:      defaultAuthURI,
		TokenURI:     tokenSrv.URL,
	}
	mgr := NewManager(nil, tokPath, tokenSrv.Client())
	mgr.SetCredentials(creds)
	mgr.now = func() time.Time { return now }

	if !mgr.HasToken() {
		t.Fatal("expected HasToken() == true after loading persisted token")
	}

	// Should return cached token without hitting server.
	got, err := mgr.AccessToken(context.Background())
	if err != nil {
		t.Fatalf("AccessToken(cached) failed: %v", err)
	}
	if got != "ya29.cached" {
		t.Errorf("expected cached token, got %q", got)
	}
	if refreshCalls.Load() != 0 {
		t.Errorf("expected 0 refresh calls while cached, got %d", refreshCalls.Load())
	}

	// Advance clock so only 30s remain (< 60s threshold) -> triggers refresh.
	// Call concurrently from 8 goroutines to verify race safety and single refresh.
	now = initial.Expiry.Add(-30 * time.Second)
	var wg sync.WaitGroup
	results := make([]string, 8)
	errs := make([]error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = mgr.AccessToken(context.Background())
		}(i)
	}
	wg.Wait()

	for i := range 8 {
		if errs[i] != nil {
			t.Fatalf("goroutine %d AccessToken failed: %v", i, errs[i])
		}
		if results[i] != "ya29.refreshed-1" {
			t.Errorf("goroutine %d got %q, want ya29.refreshed-1", i, results[i])
		}
	}
	if refreshCalls.Load() != 1 {
		t.Errorf("expected exactly 1 refresh call across concurrent callers, got %d", refreshCalls.Load())
	}

	// Verify persisted token kept original refresh token and updated access token + expiry.
	saved, err := LoadToken(tokPath)
	if err != nil {
		t.Fatalf("LoadToken after refresh: %v", err)
	}
	if saved.AccessToken != "ya29.refreshed-1" {
		t.Errorf("persisted access token mismatch: %q", saved.AccessToken)
	}
	if saved.RefreshToken != "1//original-refresh" {
		t.Errorf("refresh token was not preserved: %q", saved.RefreshToken)
	}
	if !saved.Expiry.Equal(now.Add(3600 * time.Second)) {
		t.Errorf("unexpected persisted expiry: %v", saved.Expiry)
	}

	// Logout should clear memory and delete token file.
	if err := mgr.Logout(); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if mgr.HasToken() {
		t.Error("expected HasToken() == false after Logout")
	}
	if _, err := mgr.AccessToken(context.Background()); !errors.Is(err, ErrNoToken) {
		t.Errorf("expected ErrNoToken after Logout, got %v", err)
	}
	if _, err := os.Stat(tokPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected token file deleted after Logout, stat err=%v", err)
	}
}

func TestStartAuthFlow_CustomCallbackConfig(t *testing.T) {
	var (
		mu             sync.Mutex
		gotRedirectURI string
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm failed: %v", err)
		}
		mu.Lock()
		gotRedirectURI = r.Form.Get("redirect_uri")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.custom-cb",
			"refresh_token": "1//custom-cb",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	creds := &Credentials{
		ClientID:     "cid",
		ClientSecret: "csec",
		AuthURI:      defaultAuthURI,
		TokenURI:     tokenSrv.URL,
	}

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe listen: %v", err)
	}
	customAddr := probe.Addr().String()
	_, customPort, _ := net.SplitHostPort(customAddr)
	_ = probe.Close()

	mgr := NewManager(creds, "", tokenSrv.Client())
	mgr.SetCallbackConfig(customAddr, "qa.example.local")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	authURL, waitFn, err := mgr.StartAuthFlow(ctx)
	if err != nil {
		t.Fatalf("StartAuthFlow failed: %v", err)
	}

	parsedAuth, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	q := parsedAuth.Query()
	wantRedirectURI := "http://qa.example.local:" + customPort + "/callback"
	if got := q.Get("redirect_uri"); got != wantRedirectURI {
		t.Fatalf("redirect_uri = %q, want %q", got, wantRedirectURI)
	}

	// Hit the actual bound listener address (customAddr) to simulate container port forwarding.
	cbURL := "http://" + customAddr + "/callback?code=cb-code&state=" + url.QueryEscape(q.Get("state"))
	resp, err := http.Get(cbURL)
	if err != nil {
		t.Fatalf("GET callback failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", resp.StatusCode)
	}

	tok, err := waitFn(ctx)
	if err != nil {
		t.Fatalf("waitFn failed: %v", err)
	}
	if tok.AccessToken != "ya29.custom-cb" {
		t.Fatalf("AccessToken = %q, want ya29.custom-cb", tok.AccessToken)
	}

	mu.Lock()
	exchangedRedirect := gotRedirectURI
	mu.Unlock()
	if exchangedRedirect != wantRedirectURI {
		t.Fatalf("token exchange redirect_uri = %q, want %q", exchangedRedirect, wantRedirectURI)
	}

	// Empty SetCallbackConfig resets to 127.0.0.1 defaults.
	mgr.SetCallbackConfig("", "")
	authURL2, waitFn2, err := mgr.StartAuthFlow(ctx)
	if err != nil {
		t.Fatalf("StartAuthFlow default reset failed: %v", err)
	}
	parsed2, _ := url.Parse(authURL2)
	if got := parsed2.Query().Get("redirect_uri"); !strings.HasPrefix(got, "http://127.0.0.1:") {
		t.Fatalf("expected default 127.0.0.1 redirect_uri after reset, got %q", got)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer waitCancel()
	_, _ = waitFn2(waitCtx)
}

func TestValidateHTTPURLAndRedactionAndExchangeErrors(t *testing.T) {
	t.Run("validateHTTPURL restricts plaintext http to loopback unless QA env set", func(t *testing.T) {
		t.Setenv("DRIVEWAY_DRIVE_BASE_URL", "")
		for _, okURL := range []string{
			"https://accounts.google.com/o/oauth2/auth",
			"http://127.0.0.1:8080/oauth",
			"http://localhost:8080/oauth",
			"http://[::1]:8080/oauth",
		} {
			if err := validateHTTPURL(okURL); err != nil {
				t.Errorf("validateHTTPURL(%q) unexpected error: %v", okURL, err)
			}
		}
		if err := validateHTTPURL("http://emulator:8080/oauth"); err == nil {
			t.Error("expected external http URL to be rejected without DRIVEWAY_DRIVE_BASE_URL")
		}

		t.Setenv("DRIVEWAY_DRIVE_BASE_URL", "http://emulator:8080/drive/v3")
		if err := validateHTTPURL("http://emulator:8080/oauth"); err != nil {
			t.Errorf("expected external http URL allowed in QA mode, got: %v", err)
		}
	})

	t.Run("Credentials and Token redact secrets in String and GoString", func(t *testing.T) {
		creds := Credentials{
			ClientID:     "pub-id",
			ClientSecret: "super-secret-value",
			AuthURI:      defaultAuthURI,
			TokenURI:     defaultTokenURI,
		}
		for _, formatted := range []string{
			fmt.Sprintf("%s", creds),
			fmt.Sprintf("%v", creds),
			fmt.Sprintf("%+v", creds),
			fmt.Sprintf("%#v", creds),
		} {
			if strings.Contains(formatted, "super-secret-value") {
				t.Errorf("Credentials leaked ClientSecret in %q", formatted)
			}
			if !strings.Contains(formatted, "[REDACTED]") {
				t.Errorf("Credentials missing [REDACTED] in %q", formatted)
			}
		}

		tok := Token{
			AccessToken:  "ya29.secret-access",
			RefreshToken: "1//secret-refresh",
			TokenType:    "Bearer",
		}
		for _, formatted := range []string{
			fmt.Sprintf("%s", tok),
			fmt.Sprintf("%v", tok),
			fmt.Sprintf("%+v", tok),
			fmt.Sprintf("%#v", tok),
		} {
			if strings.Contains(formatted, "ya29.secret-access") || strings.Contains(formatted, "1//secret-refresh") {
				t.Errorf("Token leaked secret in %q", formatted)
			}
			if !strings.Contains(formatted, "[REDACTED]") {
				t.Errorf("Token missing [REDACTED] in %q", formatted)
			}
		}
	})

	t.Run("exchangeTokenForm truncates non-JSON error and rejects invalid HTTP 200 JSON", func(t *testing.T) {
		longBody := strings.Repeat("x", 1024)
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/bad200" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{not-json"))
				return
			}
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(longBody))
		}))
		defer errSrv.Close()

		mgr := NewManager(&Credentials{ClientID: "cid", AuthURI: defaultAuthURI, TokenURI: errSrv.URL}, "", errSrv.Client())
		_, err := mgr.exchangeTokenForm(context.Background(), errSrv.URL+"/err", url.Values{"grant_type": {"refresh_token"}})
		if err == nil {
			t.Fatal("expected error for HTTP 502")
		}
		if len(err.Error()) > 600 || !strings.HasSuffix(err.Error(), "...") {
			t.Errorf("expected truncated error body, got len=%d: %q", len(err.Error()), err.Error())
		}

		_, err = mgr.exchangeTokenForm(context.Background(), errSrv.URL+"/bad200", url.Values{"grant_type": {"refresh_token"}})
		if err == nil || !strings.Contains(err.Error(), "invalid JSON") {
			t.Errorf("expected invalid JSON error for HTTP 200, got %v", err)
		}
	})

	t.Run("invalid_grant returns ErrTokenExpired and IsReauthRequired", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`))
		}))
		defer srv.Close()

		mgr := NewManager(&Credentials{ClientID: "cid", AuthURI: defaultAuthURI, TokenURI: srv.URL}, "", srv.Client())
		_, err := mgr.exchangeTokenForm(context.Background(), srv.URL, url.Values{"grant_type": {"refresh_token"}})
		if !errors.Is(err, ErrTokenExpired) {
			t.Fatalf("expected ErrTokenExpired, got %v", err)
		}
		if !IsReauthRequired(err) {
			t.Fatalf("expected IsReauthRequired(err) == true, got false")
		}
	})

	t.Run("StartAuthFlowWithHint includes login_hint", func(t *testing.T) {
		mgr := NewManager(&Credentials{ClientID: "cid", AuthURI: defaultAuthURI, TokenURI: defaultTokenURI}, "", nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		authURL, waitFn, err := mgr.StartAuthFlowWithHint(ctx, "user@ronoaldo.com")
		if err != nil {
			t.Fatalf("StartAuthFlowWithHint failed: %v", err)
		}
		parsed, err := url.Parse(authURL)
		if err != nil {
			t.Fatalf("parse authURL: %v", err)
		}
		if got := parsed.Query().Get("login_hint"); got != "user@ronoaldo.com" {
			t.Fatalf("login_hint = %q, want %q", got, "user@ronoaldo.com")
		}
		cancel()
		_, _ = waitFn(ctx)
	})
}

type flakyTokenTransport struct {
	attempts atomic.Int32
}

func (f *flakyTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	n := f.attempts.Add(1)
	if n == 1 {
		return nil, io.ErrUnexpectedEOF
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"access_token":"recovered-tok","token_type":"Bearer","expires_in":3600}`)),
		Request:    req,
	}, nil
}

func TestExchangeTokenForm_RetriesTransientNetworkError(t *testing.T) {
	transport := &flakyTokenTransport{}
	hc := &http.Client{Transport: transport}
	mgr := NewManager(&Credentials{ClientID: "cid", AuthURI: defaultAuthURI, TokenURI: "http://127.0.0.1:9/token"}, "", hc)

	tok, err := mgr.exchangeTokenForm(context.Background(), "http://127.0.0.1:9/token", url.Values{"grant_type": {"refresh_token"}})
	if err != nil {
		t.Fatalf("expected transient error retry to succeed, got %v", err)
	}
	if tok.AccessToken != "recovered-tok" {
		t.Fatalf("AccessToken = %q, want recovered-tok", tok.AccessToken)
	}
	if got := transport.attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}
