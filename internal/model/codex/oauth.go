package codex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"flashclaw/internal/model"
)

// Public Codex OAuth client identifier also used by OpenClaw. This is not a secret.
const codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
const userAgent = "FlashClaw"
const loginURL = "https://auth.openai.com/codex/device"
const tokenFile = "tokens.json"

var liveEndpoints = endpoints{auth: "https://auth.openai.com", responses: "https://chatgpt.com/backend-api/codex/responses"}

type endpoints struct{ auth, responses string }
type client struct {
	http      *http.Client
	endpoints endpoints
}
type credentials struct {
	Access                  string    `json:"access_token"`
	Refresh                 string    `json:"refresh_token"`
	Expires                 time.Time `json:"expires_at"`
	Account                 string    `json:"account_id"`
	refreshSource           []string
	authorizationGeneration uint64
}
type oauthResponse struct {
	Access    string      `json:"access_token"`
	Refresh   string      `json:"refresh_token"`
	ExpiresIn json.Number `json:"expires_in"`
}
type deviceCode struct {
	ID             string      `json:"device_auth_id"`
	UserCode       string      `json:"user_code"`
	LegacyUserCode string      `json:"usercode"`
	Interval       json.Number `json:"interval"`
}

// Verification is the short-lived authorization challenge for the user.
type Verification struct{ URL, Code string }

// ErrLoginRequired means the operator must complete flashclaw login again.
var ErrLoginRequired = errors.New("Codex login required: run flashclaw login") //nolint:staticcheck // Preserve the CLI login instruction shown to operators.

// Session manages one private credential directory. Distinct processes using the
// same directory hold the same lock across refresh and persistence.
type Session struct {
	state  string
	client client
	// Track which credentials own the current inference routing state.
	authorizationMu         sync.Mutex
	current                 []string
	authorizationGeneration uint64
}

func NewSession(state string) (*Session, error) {
	if !filepath.IsAbs(state) {
		return nil, errors.New("expected an absolute path for the Codex state directory")
	}
	c := &http.Client{Timeout: 75 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Session{state: filepath.Clean(state), client: client{http: c, endpoints: liveEndpoints}}, nil
}

func (s *Session) Login(ctx context.Context, show func(Verification) error) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	lock, err := lockState(ctx, s.state)
	if err != nil {
		return err
	}
	defer lock.Close()
	return s.client.login(ctx, s.state, show)
}

func (s *Session) credentials(ctx context.Context) (credentials, error) {
	lock, err := lockState(ctx, s.state)
	if err != nil {
		return credentials{}, err
	}
	defer lock.Close()
	cred, err := s.client.loadOrRefresh(ctx, s.state)
	if err != nil {
		return credentials{}, err
	}
	s.authorizationMu.Lock()
	defer s.authorizationMu.Unlock()
	current := []string{cred.Access, cred.Refresh, cred.Account}
	loaded := current
	if len(cred.refreshSource) != 0 {
		// A refresh preserves ownership only if it started from the credentials
		// this process already knew.
		loaded = cred.refreshSource
	}
	if !slices.Equal(s.current, loaded) {
		s.authorizationGeneration++
	}
	cred.authorizationGeneration = s.authorizationGeneration
	s.current = current
	return cred, nil
}

type exchangeCode struct {
	Code     string `json:"authorization_code"`
	Verifier string `json:"code_verifier"`
}

// Transport errors can include URLs, proxy credentials, and implementation
// diagnostics. Keep the cause available without including them in Error().
type transportError struct {
	cause        error
	construction bool
}

func (*transportError) Error() string   { return "Codex HTTP request failed" }
func (e *transportError) Unwrap() error { return e.cause }

func (c client) post(ctx context.Context, uri, contentType string, body io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uri, body)
	if err != nil {
		return nil, &transportError{cause: err, construction: true}
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("originator", "flashclaw")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := model.DoInferenceHTTP(c.http, req)
	if err != nil {
		return resp, &transportError{cause: err}
	}
	return resp, nil
}

const maxJSONResponseBytes = 256 << 10

func decodeJSONBody(body io.Reader, out any) error {
	b, err := io.ReadAll(io.LimitReader(body, maxJSONResponseBytes+1))
	if err != nil {
		return err
	}
	if len(b) > maxJSONResponseBytes {
		return errors.New("response body exceeded limit")
	}
	return json.Unmarshal(b, out)
}

func (c client) authJSON(ctx context.Context, path string, payload any, out any) (int, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	resp, err := c.post(ctx, c.endpoints.auth+path, "application/json", bytes.NewReader(b), nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return resp.StatusCode, nil
	}
	if err := decodeJSONBody(resp.Body, out); err != nil {
		return resp.StatusCode, errors.New("invalid JSON response")
	}
	return resp.StatusCode, nil
}

func (c client) fetchToken(ctx context.Context, form url.Values, previous credentials) (credentials, error) {
	resp, err := c.post(ctx, c.endpoints.auth+"/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), nil)
	if err != nil {
		return credentials{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var details struct{ Error json.RawMessage }
		var code string
		if decodeJSONBody(resp.Body, &details) == nil {
			if json.Unmarshal(details.Error, &code) != nil {
				var inner struct {
					Code string `json:"code"`
				}
				if json.Unmarshal(details.Error, &inner) == nil {
					code = inner.Code
				}
			}
		}
		switch code {
		case "invalid_grant", "invalid_client", "refresh_token_reused", "invalid_refresh_token", "refresh_token_expired", "refresh_token_invalidated":
		default:
			code = "unknown"
		}
		switch code {
		case "invalid_grant", "refresh_token_reused", "invalid_refresh_token", "refresh_token_expired", "refresh_token_invalidated":
			if form.Get("grant_type") == "refresh_token" {
				return credentials{}, fmt.Errorf("%w (HTTP %d: %s)", ErrLoginRequired, resp.StatusCode, code)
			}
		}
		return credentials{}, fmt.Errorf("HTTP %d (%s)", resp.StatusCode, code)
	}
	var token oauthResponse
	if err := decodeJSONBody(resp.Body, &token); err != nil {
		if ctx.Err() == context.Canceled && errors.Is(err, context.Canceled) {
			return credentials{}, context.Canceled
		}
		return credentials{}, errors.New("invalid token response")
	}
	if token.Refresh == "" {
		token.Refresh = previous.Refresh
	}
	if token.Access == "" || token.Refresh == "" {
		return credentials{}, errors.New("response did not contain OAuth credentials")
	}
	account, expiry, err := tokenMetadata(token.Access)
	if err != nil {
		return credentials{}, err
	}
	if previous.Account != "" && account != previous.Account {
		return credentials{}, errors.New("refresh changed the authorized workspace")
	}
	if secs, err := token.ExpiresIn.Int64(); err == nil && secs > 0 && secs < 86400*30 {
		expiry = time.Now().Add(time.Duration(secs) * time.Second)
	}
	if !expiry.After(time.Now()) {
		return credentials{}, errors.New("new token has no future expiry")
	}
	return credentials{Access: token.Access, Refresh: token.Refresh, Account: account, Expires: expiry}, nil
}

// This extracts a routing hint from the HTTPS OAuth response, not a verified
// local identity. OpenAI validates the access token on inference requests.
func tokenMetadata(token string) (string, time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", time.Time{}, errors.New("unexpected access token format")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", time.Time{}, errors.New("invalid access token metadata")
	}
	var metadata struct {
		Exp  int64 `json:"exp"`
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(b, &metadata) != nil || metadata.Auth.AccountID == "" {
		return "", time.Time{}, errors.New("access token did not identify a ChatGPT workspace")
	}
	return metadata.Auth.AccountID, time.Unix(metadata.Exp, 0), nil
}

func (c client) login(ctx context.Context, state string, show func(Verification) error) error {
	if show == nil {
		return errors.New("missing verification callback for Codex login")
	}
	var dc deviceCode
	status, err := c.authJSON(ctx, "/api/accounts/deviceauth/usercode", map[string]string{"client_id": codexClientID}, &dc)
	if err != nil {
		return fmt.Errorf("device authorization start: %w", err)
	}
	if status != 200 {
		return fmt.Errorf("device authorization start: HTTP %d", status)
	}
	if dc.UserCode == "" {
		dc.UserCode = dc.LegacyUserCode
	}
	if dc.ID == "" || dc.UserCode == "" {
		return errors.New("device authorization start: incomplete challenge")
	}
	if !validUserCode(dc.UserCode) {
		return errors.New("device authorization start: invalid user code")
	}
	if err := show(Verification{URL: loginURL, Code: dc.UserCode}); err != nil {
		return err
	}
	interval := 5 * time.Second
	if secs, err := strconv.ParseFloat(string(dc.Interval), 64); err == nil && secs >= 1 && secs <= 60 {
		interval = time.Duration(secs * float64(time.Second))
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for device authorization: %w", ctx.Err())
		case <-time.After(interval):
		}
		var x exchangeCode
		status, err = c.authJSON(ctx, "/api/accounts/deviceauth/token", map[string]string{"device_auth_id": dc.ID, "user_code": dc.UserCode}, &x)
		if err != nil {
			return fmt.Errorf("poll device authorization: %w", err)
		}
		if status == 403 || status == 404 {
			continue
		}
		if status != 200 {
			return fmt.Errorf("poll device authorization: HTTP %d", status)
		}
		if x.Code == "" || x.Verifier == "" {
			return errors.New("poll device authorization: incomplete authorization")
		}
		form := url.Values{"grant_type": {"authorization_code"}, "client_id": {codexClientID}, "code": {x.Code}, "code_verifier": {x.Verifier}, "redirect_uri": {liveEndpoints.auth + "/deviceauth/callback"}}
		cred, err := c.fetchToken(ctx, form, credentials{})
		if err != nil {
			return fmt.Errorf("exchange OAuth token: %w", err)
		}
		return writePrivate(filepath.Join(state, tokenFile), cred)
	}
}

func validUserCode(s string) bool {
	if len(s) < 4 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func (c client) loadOrRefresh(ctx context.Context, state string) (credentials, error) {
	path := filepath.Join(state, tokenFile)
	var cred credentials
	if err := readPrivate(path, &cred); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return credentials{}, ErrLoginRequired
		}
		return credentials{}, fmt.Errorf("load Codex credentials: %w", err)
	}
	if cred.Access == "" || cred.Refresh == "" || cred.Account == "" {
		return credentials{}, errors.New("stored credentials are incomplete")
	}
	if time.Until(cred.Expires) > 30*time.Second {
		return cred, nil
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {cred.Refresh}, "client_id": {codexClientID}}
	refreshed, err := c.fetchToken(ctx, form, cred)
	if err != nil {
		return credentials{}, fmt.Errorf("refresh OAuth token: %w", err)
	}
	if err := writePrivate(path, refreshed); err != nil {
		return credentials{}, fmt.Errorf("persist refreshed credentials: %w", err)
	}
	refreshed.refreshSource = []string{cred.Access, cred.Refresh, cred.Account}
	return refreshed, nil
}

func writePrivate(path string, data any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".flashclaw-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func readPrivate(path string, dst any) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	m, err := f.Stat()
	if err != nil {
		return err
	}
	if !m.Mode().IsRegular() || m.Mode().Perm()&0077 != 0 {
		return errors.New("credential file must be private and regular")
	}
	if err := decodeJSONBody(f, dst); err != nil {
		return errors.New("invalid credential file")
	}
	return nil
}

func lockState(ctx context.Context, state string) (*os.File, error) {
	if state == "" || !filepath.IsAbs(state) {
		return nil, errors.New("-state must name a dedicated absolute directory")
	}
	if err := os.MkdirAll(state, 0700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(state)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("state directory must be private and must not be a symlink")
	}
	f, err := os.OpenFile(filepath.Join(state, ".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("lock Codex state: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
