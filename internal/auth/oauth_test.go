package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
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

	t.Run("state mismatch", func(t *testing.T) {
		mgr := NewManager(creds, "", nil)
		authURL, waitFn, err := mgr.StartAuthFlow(context.Background())
		if err != nil {
			t.Fatalf("StartAuthFlow failed: %v", err)
		}
		u, _ := url.Parse(authURL)
		redirectURI := u.Query().Get("redirect_uri")

		resp, err := http.Get(redirectURI + "?code=abc&state=wrong-state")
		if err != nil {
			t.Fatalf("GET callback failed: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("expected 400 on state mismatch, got %d", resp.StatusCode)
		}
		if _, err := waitFn(context.Background()); !errors.Is(err, ErrInvalidState) {
			t.Errorf("expected ErrInvalidState, got %v", err)
		}
	})

	t.Run("provider error", func(t *testing.T) {
		mgr := NewManager(creds, "", nil)
		authURL, waitFn, err := mgr.StartAuthFlow(context.Background())
		if err != nil {
			t.Fatalf("StartAuthFlow failed: %v", err)
		}
		u, _ := url.Parse(authURL)
		redirectURI := u.Query().Get("redirect_uri")

		resp, err := http.Get(redirectURI + "?error=access_denied&error_description=user+cancelled")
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
