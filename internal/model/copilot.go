package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	ErrCopilotNotLoggedIn  = errors.New("GitHub Copilot is not logged in")
	ErrCopilotLoginExpired = errors.New("GitHub Copilot credentials are no longer valid")
	ErrCopilotAccessDenied = errors.New("GitHub Copilot access denied; check the account entitlement and organization policy")
	ErrCopilotCatalog      = errors.New("GitHub Copilot model catalog unavailable")
)

const (
	copilotAccountURL    = "https://api.github.com/copilot_internal/user"
	copilotResponsesPath = "/responses"
	copilotMessagesPath  = "/v1/messages"
)

type CopilotSession struct {
	state  string
	client http.Client
}

func NewCopilotSession(state string) *CopilotSession {
	return &CopilotSession{state: state, client: http.Client{
		Timeout:       90 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// inferenceSession preserves the shorter control-plane timeout for login,
// account and catalog requests while allowing model responses five minutes.
func (s *CopilotSession) inferenceSession() CopilotSession {
	inference := *s
	inference.client.Timeout = InferenceRequestTimeout
	return inference
}

func copilotOrigin(raw string) (string, error) {
	switch strings.TrimSuffix(raw, "/") {
	case "https://api.githubcopilot.com", "https://api.individual.githubcopilot.com",
		"https://api.business.githubcopilot.com", "https://api.enterprise.githubcopilot.com":
		return strings.TrimSuffix(raw, "/"), nil
	default:
		return "", errors.New("GitHub Copilot account did not return a trusted API origin")
	}
}

// The account and inference APIs are private Copilot contracts. Keep upstream
// bodies, transport errors and credential-bearing requests out of diagnostics.
func (s *CopilotSession) request(ctx context.Context, method, endpoint, auth, accept, contentType string, body io.Reader, headers ...http.Header) (*http.Response, error) {
	resp, err := s.doRequest(ctx, method, endpoint, auth, accept, contentType, body, headers...)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, copilotStatusError(resp.StatusCode)
	}
	return resp, nil
}

func (s *CopilotSession) doRequest(ctx context.Context, method, endpoint, auth, accept, contentType string, body io.Reader, headers ...http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, errors.New("create GitHub Copilot request")
	}
	req.Header.Set("Accept", accept)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if auth != "" {
		origin := req.URL.Scheme + "://" + req.URL.Host
		if origin != "https://api.github.com" {
			if _, err := copilotOrigin(origin); err != nil {
				return nil, err
			}
		}
		if req.URL.User != nil || req.URL.ForceQuery || req.URL.RawQuery != "" || req.URL.Fragment != "" {
			return nil, errors.New("invalid GitHub Copilot authenticated URL")
		}
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("User-Agent", "FlashClaw")
	for _, fields := range headers {
		maps.Copy(req.Header, fields)
	}
	if auth != "" {
		req.Header.Set("Editor-Version", "vscode/1.107.0")
		req.Header.Set("Editor-Plugin-Version", "copilot-chat/0.35.0")
		if endpoint == copilotAccountURL {
			req.Header.Set("X-GitHub-Api-Version", "2025-04-01")
		}
	}
	if req.URL.Host != "github.com" && req.URL.Host != "api.github.com" {
		req.Header.Set("Copilot-Integration-Id", "copilot-developer-cli")
		req.Header.Set("Openai-Organization", "github-copilot")
	}
	if req.URL.Path == copilotMessagesPath {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	resp, err := DoInferenceHTTP(&s.client, req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, RedactedInferenceTransportError("GitHub Copilot HTTP request failed", err)
	}
	return resp, nil
}

func copilotStatusError(status int) error {
	switch status {
	case http.StatusUnauthorized:
		return ErrCopilotLoginExpired
	case http.StatusForbidden:
		return ErrCopilotAccessDenied
	default:
		return copilotHTTPError(status)
	}
}

type copilotHTTPError int

func (e copilotHTTPError) Error() string {
	return fmt.Sprintf("GitHub Copilot returned HTTP %d", int(e))
}

func decodeCopilotJSON(body io.Reader, out any) error {
	const limit = 4 << 20
	const invalid = "invalid GitHub Copilot JSON response"
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return RedactedInferenceTransportError(invalid, err)
	}
	if len(data) > limit || bytes.Equal(bytes.TrimSpace(data), []byte("null")) || json.Unmarshal(data, out) != nil {
		return errors.New(invalid)
	}
	return nil
}

func (s *CopilotSession) get(ctx context.Context, endpoint, auth string, out any) error {
	resp, err := s.request(ctx, http.MethodGet, endpoint, auth, "application/json", "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = decodeCopilotJSON(resp.Body, out)
	// Do not turn an independently malformed response or a cancellation
	// from a live transport into a caller cancellation.
	if ctx.Err() == context.Canceled && InferenceTransportReason(err) == "canceled" {
		return context.Canceled
	}
	return err
}

func (s *CopilotSession) deviceForm(ctx context.Context, path string, form url.Values, out any) error {
	resp, err := s.request(ctx, http.MethodPost, "https://github.com"+path, "", "application/json",
		"application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeCopilotJSON(resp.Body, out)
}

type copilotAccount struct {
	ChatEnabled *bool  `json:"chat_enabled"`
	Plan        string `json:"copilot_plan"`
	Reset       string `json:"quota_reset_date_utc"`
	Endpoints   struct {
		API string `json:"api"`
	} `json:"endpoints"`
	Quotas map[string]struct {
		Remaining *float64 `json:"percent_remaining"`
	} `json:"quota_snapshots"`
}

func (s *CopilotSession) account(ctx context.Context, token string) (copilotAccount, error) {
	var account copilotAccount
	err := s.get(ctx, copilotAccountURL, "Bearer "+token, &account)
	if err == nil && account.ChatEnabled != nil && !*account.ChatEnabled {
		err = ErrCopilotAccessDenied
	}
	return account, err
}

func (s *CopilotSession) Usage(ctx context.Context) (AccountUsage, error) {
	token, err := s.readToken()
	if err != nil {
		return AccountUsage{}, err
	}
	account, err := s.account(ctx, token)
	if err != nil {
		return AccountUsage{}, fmt.Errorf("query GitHub Copilot usage: %w", err)
	}
	group := UsageGroup{Name: "GitHub Copilot"}
	reset, _ := time.Parse(time.RFC3339Nano, account.Reset)
	for _, quota := range []struct{ key, label string }{{"premium_interactions", "Premium"}, {"chat", "Chat"}} {
		window := UsageWindow{Name: quota.label}
		if left := account.Quotas[quota.key].Remaining; left != nil && *left >= 0 && *left <= 100 {
			window.RemainingPercent = left
			window.Reset = reset
		}
		group.Windows = append(group.Windows, window)
	}
	return AccountUsage{Plan: ProviderLabel(account.Plan, token), Groups: []UsageGroup{group}}, nil
}

type copilotCatalogModel struct {
	ID        string   `json:"id"`
	Object    string   `json:"object"`
	Picker    *bool    `json:"model_picker_enabled"`
	Endpoints []string `json:"supported_endpoints"`
	Policy    struct {
		State string `json:"state"`
	} `json:"policy"`
	Capabilities struct {
		Type     string `json:"type"`
		Supports struct {
			Stream *bool `json:"streaming"`
			Tools  bool  `json:"tool_calls"`
			Vision bool  `json:"vision"`
		} `json:"supports"`
		Limits struct {
			Output int `json:"max_output_tokens"`
		} `json:"limits"`
	} `json:"capabilities"`
}

var copilotModelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func (m copilotCatalogModel) protocol() string {
	if (m.Capabilities.Type != "" && m.Capabilities.Type != "chat") ||
		(m.Policy.State != "" && m.Policy.State != "enabled") ||
		!m.Capabilities.Supports.Tools || (m.Capabilities.Supports.Stream != nil && !*m.Capabilities.Supports.Stream) {
		return ""
	}
	var endpoint string
	switch {
	case strings.HasPrefix(m.ID, "gpt-"):
		endpoint = copilotResponsesPath
	case strings.HasPrefix(m.ID, "claude-") && m.Capabilities.Limits.Output > 0:
		endpoint = copilotMessagesPath
	default:
		return ""
	}
	if slices.Contains(m.Endpoints, endpoint) {
		return endpoint
	}
	return ""
}

type copilotAccountAPI struct {
	origin, token string
	models        []copilotCatalogModel
}

func (s *CopilotSession) catalog(ctx context.Context, token string) (copilotAccountAPI, error) {
	account, err := s.account(ctx, token)
	if err != nil {
		return copilotAccountAPI{}, err
	}
	origin, err := copilotOrigin(account.Endpoints.API)
	if err != nil {
		return copilotAccountAPI{}, err
	}
	var payload struct {
		Data []copilotCatalogModel `json:"data"`
	}
	if err := s.get(ctx, origin+"/models", "Bearer "+token, &payload); err != nil {
		return copilotAccountAPI{}, err
	}
	if payload.Data == nil {
		return copilotAccountAPI{}, errors.New("GitHub Copilot model catalog has no data array")
	}
	return copilotAccountAPI{origin, token, payload.Data}, nil
}

func (s *CopilotSession) liveCatalog(ctx context.Context) (copilotAccountAPI, error) {
	token, err := s.readToken()
	if err != nil {
		return copilotAccountAPI{}, err
	}
	api, err := s.catalog(ctx, token)
	if err != nil {
		return copilotAccountAPI{}, fmt.Errorf("%w: %w", ErrCopilotCatalog, err)
	}
	return api, nil
}

func (a copilotAccountAPI) visibleModels() map[string][]copilotCatalogModel {
	groups := make(map[string][]copilotCatalogModel)
	for _, entry := range a.models {
		if !copilotModelID.MatchString(entry.ID) || strings.Contains(entry.ID, a.token) || (entry.Object != "" && entry.Object != "model") {
			continue
		}
		groups[entry.ID] = append(groups[entry.ID], entry)
	}
	// A duplicate is one menu choice. An explicit hide wins regardless of order.
	maps.DeleteFunc(groups, func(_ string, rows []copilotCatalogModel) bool {
		return slices.ContainsFunc(rows, func(m copilotCatalogModel) bool { return m.Picker != nil && !*m.Picker })
	})
	return groups
}

func (s *CopilotSession) DiscoverModels(ctx context.Context) ([]CatalogEntry, error) {
	api, err := s.liveCatalog(ctx)
	if err != nil {
		return nil, err
	}
	var entries []CatalogEntry
	for id := range api.visibleModels() {
		entries = append(entries, CatalogEntry{ID: id})
	}
	slices.SortFunc(entries, func(a, b CatalogEntry) int { return strings.Compare(a.ID, b.ID) })
	return entries, nil
}
