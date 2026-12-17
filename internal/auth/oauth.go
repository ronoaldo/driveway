// Package auth implements Google OAuth 2.0 PKCE authentication,
// credential persistence, and thread-safe token refresh.
package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/netcheck"
)

const (
	defaultAuthURI  = "https://accounts.google.com/o/oauth2/auth"
	defaultTokenURI = "https://oauth2.googleapis.com/token"

	// ScopeDrive grants full access to Google Drive files.
	ScopeDrive = "https://www.googleapis.com/auth/drive"
	// ScopeUserEmail grants read access to the authenticated user's email address.
	ScopeUserEmail = "https://www.googleapis.com/auth/userinfo.email"

	tokenExpiryLeeway     = 60 * time.Second
	maxTokenErrorBodySize = 512
)

var (
	// ErrNoCredentials is returned when an operation requires OAuth credentials that have not been configured.
	ErrNoCredentials = errors.New("auth: credentials not configured")
	// ErrNoToken is returned when no OAuth token is available or no refresh token exists.
	ErrNoToken = errors.New("auth: not authenticated")
	// ErrTokenExpired is returned when the OAuth provider rejects a refresh token (invalid_grant).
	ErrTokenExpired = errors.New("auth: token expired or revoked")
	// ErrInvalidState is returned when the OAuth callback state parameter does not match.
	ErrInvalidState = errors.New("auth: invalid oauth state")
)

// IsReauthRequired reports whether err indicates that the user must sign in again.
func IsReauthRequired(err error) bool {
	return errors.Is(err, ErrTokenExpired) || errors.Is(err, ErrNoToken)
}

// Credentials holds Google Cloud OAuth 2.0 client credentials.
type Credentials struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	AuthURI      string `json:"auth_uri"`
	TokenURI     string `json:"token_uri"`
}

// Token holds OAuth 2.0 access and refresh tokens along with expiry metadata.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type"`
	Expiry       time.Time `json:"expiry"`
}

// String returns a redacted representation of Credentials safe for logging.
func (c Credentials) String() string {
	secret := ""
	if c.ClientSecret != "" {
		secret = "[REDACTED]"
	}
	return fmt.Sprintf("Credentials{ClientID:%q ClientSecret:%q AuthURI:%q TokenURI:%q}",
		c.ClientID, secret, c.AuthURI, c.TokenURI)
}

// GoString implements fmt.GoStringer with ClientSecret redacted.
func (c Credentials) GoString() string {
	return c.String()
}

// String returns a redacted representation of Token safe for logging.
func (t Token) String() string {
	access := ""
	if t.AccessToken != "" {
		access = "[REDACTED]"
	}
	refresh := ""
	if t.RefreshToken != "" {
		refresh = "[REDACTED]"
	}
	return fmt.Sprintf("Token{AccessToken:%q RefreshToken:%q TokenType:%q Expiry:%v}",
		access, refresh, t.TokenType, t.Expiry)
}

// GoString implements fmt.GoStringer with AccessToken and RefreshToken redacted.
func (t Token) GoString() string {
	return t.String()
}

// credentialsEnvelope supports Google Cloud JSON exports using either "installed" or "web".
type credentialsEnvelope struct {
	Installed *Credentials `json:"installed"`
	Web       *Credentials `json:"web"`
}

// parseCredentials validates and normalizes raw Google Cloud OAuth JSON credentials.
func parseCredentials(raw []byte) (*Credentials, error) {
	if len(raw) == 0 {
		return nil, errors.New("auth: empty credentials JSON")
	}

	var env credentialsEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("auth: parse credentials JSON: %w", err)
	}

	var creds *Credentials
	switch {
	case env.Installed != nil:
		creds = env.Installed
	case env.Web != nil:
		creds = env.Web
	default:
		return nil, errors.New("auth: credentials JSON must contain an \"installed\" or \"web\" object")
	}

	creds.ClientID = strings.TrimSpace(creds.ClientID)
	creds.ClientSecret = strings.TrimSpace(creds.ClientSecret)
	creds.AuthURI = strings.TrimSpace(creds.AuthURI)
	creds.TokenURI = strings.TrimSpace(creds.TokenURI)

	if creds.ClientID == "" {
		return nil, errors.New("auth: credentials missing client_id")
	}
	if creds.AuthURI == "" {
		creds.AuthURI = defaultAuthURI
	}
	if creds.TokenURI == "" {
		creds.TokenURI = defaultTokenURI
	}
	if err := validateHTTPURL(creds.AuthURI); err != nil {
		return nil, fmt.Errorf("auth: invalid auth_uri: %w", err)
	}
	if err := validateHTTPURL(creds.TokenURI); err != nil {
		return nil, fmt.Errorf("auth: invalid token_uri: %w", err)
	}

	return creds, nil
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be an absolute http(s) URL: %q", raw)
	}
	if u.Scheme == "http" && !model.IsLoopbackHost(u.Hostname()) && strings.TrimSpace(os.Getenv("DRIVEWAY_DRIVE_BASE_URL")) == "" {
		return fmt.Errorf("insecure http URL %q is only allowed for loopback hosts", raw)
	}
	return nil
}

// LoadCredentials reads and validates Google Cloud OAuth credentials JSON from path.
func LoadCredentials(path string) (*Credentials, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("auth: read credentials %q: %w", path, err)
	}
	return parseCredentials(raw)
}

// SaveCredentials validates raw Google Cloud OAuth JSON and writes it atomically to path with mode 0600.
func SaveCredentials(path string, raw []byte) (*Credentials, error) {
	creds, err := parseCredentials(raw)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("auth: save credentials: %w", err)
	}
	if _, _, err := fsutil.WriteFileAtomic(path, bytes.NewReader(raw), 0o600); err != nil {
		return nil, fmt.Errorf("auth: save credentials: %w", err)
	}
	return creds, nil
}

// LoadToken reads a persisted OAuth token JSON file from path.
func LoadToken(path string) (*Token, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("auth: read token %q: %w", path, err)
	}
	var tok Token
	if err := json.Unmarshal(raw, &tok); err != nil {
		return nil, fmt.Errorf("auth: parse token JSON: %w", err)
	}
	return &tok, nil
}

// SaveToken persists tok atomically to path as JSON with mode 0600.
func SaveToken(path string, tok *Token) error {
	if tok == nil {
		return errors.New("auth: cannot save nil token")
	}
	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return fmt.Errorf("auth: marshal token: %w", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("auth: save token: %w", err)
	}
	if _, _, err := fsutil.WriteFileAtomic(path, bytes.NewReader(data), 0o600); err != nil {
		return fmt.Errorf("auth: save token: %w", err)
	}
	return nil
}

// DeleteToken removes the token file at path. Missing files are not treated as an error.
func DeleteToken(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("auth: delete token %q: %w", path, err)
	}
	return nil
}

// Manager coordinates OAuth 2.0 PKCE authentication, token persistence, and thread-safe token refresh.
type Manager struct {
	mu           sync.Mutex
	creds        *Credentials
	tokenPath    string
	token        *Token
	httpClient   *http.Client
	now          func() time.Time
	callbackAddr string
	redirectHost string
}

// NewManager creates an OAuth token manager. If tokenPath already contains a valid token file, it is loaded.
func NewManager(creds *Credentials, tokenPath string, httpClient *http.Client) *Manager {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if httpClient.CheckRedirect == nil {
		httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if len(via) == 0 {
				return nil
			}
			first := via[0]
			last := via[len(via)-1]
			if first.URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("protocol downgrade strictly forbidden")
			}
			if req.URL.Host != last.URL.Host {
				req.Header.Del("Authorization")
			}
			if !strings.EqualFold(req.URL.Host, first.URL.Host) {
				hostname := strings.ToLower(req.URL.Hostname())
				if !(hostname == "www.googleapis.com" || hostname == "docs.google.com" || hostname == "drive.google.com" || hostname == "oauth2.googleapis.com" || hostname == "accounts.google.com" || (strings.HasSuffix(hostname, ".googleapis.com") && len(hostname) > len(".googleapis.com"))) {
					return fmt.Errorf("untrusted cross-host redirect to %q", hostname)
				}
			}
			return nil
		}
	}
	m := &Manager{
		tokenPath:  tokenPath,
		httpClient: httpClient,
		now:        time.Now,
	}
	if creds != nil {
		cp := *creds
		m.creds = &cp
	}
	if tokenPath != "" {
		if tok, err := LoadToken(tokenPath); err == nil {
			m.token = tok
		}
	}
	return m
}

// SetCredentials replaces the manager's OAuth client credentials in a thread-safe manner.
func (m *Manager) SetCredentials(creds *Credentials) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if creds == nil {
		m.creds = nil
		return
	}
	cp := *creds
	m.creds = &cp
}

// SetCallbackConfig sets the OAuth callback listener address and advertised redirect host
// in a thread-safe manner. Empty values default to "127.0.0.1:0" and "127.0.0.1".
func (m *Manager) SetCallbackConfig(listenAddr, redirectHost string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callbackAddr = strings.TrimSpace(listenAddr)
	m.redirectHost = strings.TrimSpace(redirectHost)
}

// HasToken reports whether the manager currently holds an access or refresh token.
func (m *Manager) HasToken() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.token == nil && m.tokenPath != "" {
		if tok, err := LoadToken(m.tokenPath); err == nil {
			m.token = tok
		}
	}
	return m.token != nil && (m.token.AccessToken != "" || m.token.RefreshToken != "")
}

// Logout clears the cached token and removes the persisted token file.
func (m *Manager) Logout() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.token = nil
	return DeleteToken(m.tokenPath)
}

// AccessToken returns a valid OAuth access token, refreshing and persisting it if fewer than 60s remain.
func (m *Manager) AccessToken(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.token == nil && m.tokenPath != "" {
		if tok, err := LoadToken(m.tokenPath); err == nil {
			m.token = tok
		}
	}
	if m.token == nil {
		return "", ErrNoToken
	}

	now := m.now()
	if m.token.AccessToken != "" && !m.token.Expiry.IsZero() && m.token.Expiry.After(now.Add(tokenExpiryLeeway)) {
		return m.token.AccessToken, nil
	}

	if m.creds == nil {
		return "", ErrNoCredentials
	}
	if m.token.RefreshToken == "" {
		return "", fmt.Errorf("%w: missing refresh token", ErrNoToken)
	}

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {m.token.RefreshToken},
		"client_id":     {m.creds.ClientID},
	}
	if m.creds.ClientSecret != "" {
		form.Set("client_secret", m.creds.ClientSecret)
	}

	refreshed, err := m.exchangeTokenForm(ctx, m.creds.TokenURI, form)
	if err != nil {
		return "", fmt.Errorf("auth: refresh access token: %w", err)
	}
	if refreshed.RefreshToken == "" {
		refreshed.RefreshToken = m.token.RefreshToken
	}
	if refreshed.TokenType == "" {
		refreshed.TokenType = m.token.TokenType
	}

	if m.tokenPath != "" {
		if err := SaveToken(m.tokenPath, refreshed); err != nil {
			return "", err
		}
	}
	m.token = refreshed
	return refreshed.AccessToken, nil
}

type callbackResult struct {
	code  string
	state string
	err   error
}

// StartAuthFlow launches a local OAuth 2.0 PKCE callback listener (defaulting to 127.0.0.1:0)
// and returns the authorization URL along with a wait function that completes the code exchange.
func (m *Manager) StartAuthFlow(ctx context.Context) (string, func(context.Context) (*Token, error), error) {
	return m.StartAuthFlowWithHint(ctx, "")
}

// StartAuthFlowWithHint launches a local OAuth 2.0 PKCE callback listener and optionally
// pre-populates the provider's login_hint query parameter (e.g. when reconnecting an account).
func (m *Manager) StartAuthFlowWithHint(ctx context.Context, loginHint string) (string, func(context.Context) (*Token, error), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}

	m.mu.Lock()
	var creds Credentials
	hasCreds := m.creds != nil
	if hasCreds {
		creds = *m.creds
	}
	callbackAddr := m.callbackAddr
	redirectHost := m.redirectHost
	m.mu.Unlock()

	if !hasCreds {
		return "", nil, ErrNoCredentials
	}
	if callbackAddr == "" {
		callbackAddr = "127.0.0.1:0"
	}
	if redirectHost == "" {
		redirectHost = "127.0.0.1"
	}

	verifier, err := randomBase64URL(32)
	if err != nil {
		return "", nil, fmt.Errorf("auth: generate PKCE verifier: %w", err)
	}
	challenge := pkceChallengeS256(verifier)

	state, err := randomBase64URL(24)
	if err != nil {
		return "", nil, fmt.Errorf("auth: generate OAuth state: %w", err)
	}

	ln, err := net.Listen("tcp", callbackAddr)
	if err != nil {
		return "", nil, fmt.Errorf("auth: listen loopback callback (%s): %w", callbackAddr, err)
	}

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return "", nil, errors.New("auth: unexpected non-TCP listener address")
	}
	redirectURI := fmt.Sprintf("http://%s/callback", net.JoinHostPort(redirectHost, strconv.Itoa(tcpAddr.Port)))

	authURL, err := buildAuthURL(creds, redirectURI, state, challenge, loginHint)
	if err != nil {
		_ = ln.Close()
		return "", nil, err
	}

	resultCh := make(chan callbackResult, 1)
	var sendOnce sync.Once
	deliver := func(res callbackResult) {
		sendOnce.Do(func() {
			resultCh <- res
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		gotState := q.Get("state")
		if subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			writeCallbackHTML(w, http.StatusBadRequest, "Estado inválido", "Parâmetro de segurança (state) inválido. Tente iniciar a autenticação novamente.")
			return
		}

		if oauthErr := q.Get("error"); oauthErr != "" {
			desc := q.Get("error_description")
			msg := oauthErr
			if desc != "" {
				msg = oauthErr + ": " + desc
			}
			writeCallbackHTML(w, http.StatusBadRequest, "Falha na autenticação", "Não foi possível concluir a autenticação: "+msg)
			deliver(callbackResult{err: fmt.Errorf("auth: provider returned error: %s", msg)})
			return
		}

		code := q.Get("code")
		if code == "" {
			writeCallbackHTML(w, http.StatusBadRequest, "Código ausente", "Nenhum código de autorização foi recebido.")
			deliver(callbackResult{err: errors.New("auth: missing authorization code in callback")})
			return
		}

		writeCallbackHTML(w, http.StatusOK, "driveway — Autenticação concluída!", "Autenticação concluída! Você já pode fechar esta aba.")
		deliver(callbackResult{code: code, state: gotState})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       15 * time.Second,
	}

	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			deliver(callbackResult{err: fmt.Errorf("auth: callback server error: %w", serveErr)})
		}
	}()

	var closeOnce sync.Once
	shutdownServer := func() {
		closeOnce.Do(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		})
	}

	stopAfter := context.AfterFunc(ctx, func() {
		deliver(callbackResult{err: ctx.Err()})
		shutdownServer()
	})

	waitFn := func(waitCtx context.Context) (*Token, error) {
		defer stopAfter()
		defer shutdownServer()

		var res callbackResult
		select {
		case res = <-resultCh:
		case <-waitCtx.Done():
			return nil, waitCtx.Err()
		}

		if res.err != nil {
			return nil, res.err
		}
		if subtle.ConstantTimeCompare([]byte(res.state), []byte(state)) != 1 {
			return nil, ErrInvalidState
		}

		form := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {res.code},
			"redirect_uri":  {redirectURI},
			"client_id":     {creds.ClientID},
			"code_verifier": {verifier},
		}
		if creds.ClientSecret != "" {
			form.Set("client_secret", creds.ClientSecret)
		}

		tok, err := m.exchangeTokenForm(waitCtx, creds.TokenURI, form)
		if err != nil {
			return nil, fmt.Errorf("auth: exchange authorization code: %w", err)
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		if m.tokenPath != "" {
			if err := SaveToken(m.tokenPath, tok); err != nil {
				return nil, err
			}
		}
		cp := *tok
		m.token = &cp
		return tok, nil
	}

	return authURL, waitFn, nil
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

const (
	maxRefreshRetries     = 2
	refreshRetryBaseDelay = 300 * time.Millisecond
)

func (m *Manager) exchangeTokenForm(ctx context.Context, tokenURI string, form url.Values) (*Token, error) {
	encodedForm := form.Encode()
	var tokenHost string
	if u, parseErr := url.Parse(tokenURI); parseErr == nil {
		tokenHost = u.Hostname()
	}

	var lastErr error
	for attempt := 0; attempt <= maxRefreshRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(encodedForm))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")

		resp, err := m.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			if !netcheck.IsTransientNetworkError(err) || !netcheck.HasActiveNetworkInterface(tokenHost) || attempt == maxRefreshRetries {
				return nil, err
			}
			if waitErr := sleepAuthWithContext(ctx, refreshRetryBaseDelay<<attempt); waitErr != nil {
				return nil, waitErr
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if netcheck.IsTransientNetworkError(readErr) && netcheck.HasActiveNetworkInterface(tokenHost) && attempt < maxRefreshRetries {
				if waitErr := sleepAuthWithContext(ctx, refreshRetryBaseDelay<<attempt); waitErr != nil {
					return nil, waitErr
				}
				continue
			}
			return nil, readErr
		}

		var tr tokenResponse
		unmarshalErr := json.Unmarshal(body, &tr)

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if unmarshalErr == nil && tr.Error != "" {
				if tr.Error == "invalid_grant" {
					if tr.ErrorDescription != "" {
						return nil, fmt.Errorf("%w: token endpoint HTTP %d: %s (%s)", ErrTokenExpired, resp.StatusCode, tr.Error, tr.ErrorDescription)
					}
					return nil, fmt.Errorf("%w: token endpoint HTTP %d: %s", ErrTokenExpired, resp.StatusCode, tr.Error)
				}
				if tr.ErrorDescription != "" {
					return nil, fmt.Errorf("token endpoint HTTP %d: %s (%s)", resp.StatusCode, tr.Error, tr.ErrorDescription)
				}
				return nil, fmt.Errorf("token endpoint HTTP %d: %s", resp.StatusCode, tr.Error)
			}
			if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) && attempt < maxRefreshRetries {
				msg := strings.TrimSpace(string(body))
				if len(msg) > maxTokenErrorBodySize {
					msg = msg[:maxTokenErrorBodySize] + "..."
				}
				lastErr = fmt.Errorf("token endpoint HTTP %d: %s", resp.StatusCode, msg)
				if waitErr := sleepAuthWithContext(ctx, refreshRetryBaseDelay<<attempt); waitErr != nil {
					return nil, waitErr
				}
				continue
			}
			msg := strings.TrimSpace(string(body))
			if len(msg) > maxTokenErrorBodySize {
				msg = msg[:maxTokenErrorBodySize] + "..."
			}
			return nil, fmt.Errorf("token endpoint HTTP %d: %s", resp.StatusCode, msg)
		}
		if unmarshalErr != nil {
			return nil, fmt.Errorf("token endpoint invalid JSON response: %w", unmarshalErr)
		}

		if tr.AccessToken == "" {
			return nil, errors.New("token endpoint returned empty access_token")
		}

		tokenType := tr.TokenType
		if tokenType == "" {
			tokenType = "Bearer"
		}

		var expiry time.Time
		if tr.ExpiresIn > 0 {
			expiry = m.now().Add(time.Duration(tr.ExpiresIn) * time.Second).UTC()
		}

		return &Token{
			AccessToken:  tr.AccessToken,
			RefreshToken: tr.RefreshToken,
			TokenType:    tokenType,
			Expiry:       expiry,
		}, nil
	}

	return nil, lastErr
}

func sleepAuthWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func buildAuthURL(creds Credentials, redirectURI, state, challenge, loginHint string) (string, error) {
	u, err := url.Parse(creds.AuthURI)
	if err != nil {
		return "", fmt.Errorf("auth: parse auth_uri: %w", err)
	}
	q := u.Query()
	q.Set("client_id", creds.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", ScopeDrive+" "+ScopeUserEmail)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	if hint := strings.TrimSpace(loginHint); hint != "" {
		q.Set("login_hint", hint)
	}
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func randomBase64URL(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

const callbackHTMLTemplate = `<!DOCTYPE html>
<html lang="pt-BR">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%s</title>
<style>
body { font-family: system-ui, -apple-system, sans-serif; background: #f5f7fa; color: #1f2937; display: flex; align-items: center; justify-content: center; min-height: 100vh; margin: 0; }
main { background: #ffffff; border: 1px solid #e5e7eb; border-radius: 12px; padding: 2rem 2.5rem; max-width: 440px; text-align: center; box-shadow: 0 4px 16px rgba(0,0,0,0.06); }
h1 { font-size: 1.25rem; margin: 0 0 0.75rem 0; }
p { margin: 0; line-height: 1.5; color: #4b5563; }
</style>
</head>
<body>
<main>
<h1>%s</h1>
<p>%s</p>
</main>
</body>
</html>
`

func writeCallbackHTML(w http.ResponseWriter, status int, title, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	escTitle := html.EscapeString(title)
	escMsg := html.EscapeString(message)
	_, _ = fmt.Fprintf(w, callbackHTMLTemplate, escTitle, escTitle, escMsg)
}
