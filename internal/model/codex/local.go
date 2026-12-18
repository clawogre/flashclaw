package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"flashclaw/internal/model"
)

// ErrLocalProxyProtocol identifies an invalid or incomplete x-proxy response.
var ErrLocalProxyProtocol = errors.New("invalid or incomplete x-proxy response")

var (
	ErrProxyAuthentication = errors.New("a-proxy authentication denied")
	ErrAProxyProtocol      = errors.New("invalid or incomplete a-proxy response")
)

const (
	defaultLocalBaseURL = "http://127.0.0.1:8321/v1"
	xProxyBackend       = "x-proxy"
	aProxyBackend       = "a-proxy"
)

// LocalProxy connects to a loopback Responses API.
type LocalProxy struct {
	baseURL, backend, apiKey string
	http                     *http.Client
}

func NewLocalProxy(baseURL string) (*LocalProxy, error) {
	if baseURL == "" {
		baseURL = defaultLocalBaseURL
	}
	return newLocalProxy(xProxyBackend, baseURL, "")
}

func NewAProxy(baseURL, apiKey string) (*LocalProxy, error) {
	if apiKey != "" && (strings.TrimSpace(apiKey) == "" || strings.ContainsFunc(apiKey, func(r rune) bool { return r < 32 || r == 127 })) {
		return nil, errors.New("a-proxy api_key must be a nonblank, single-line token")
	}
	apiKey = strings.TrimSpace(apiKey)
	if strings.Contains(apiKey, " ") {
		return nil, errors.New("a-proxy api_key must not contain spaces")
	}
	return newLocalProxy(aProxyBackend, baseURL, apiKey)
}

func newLocalProxy(backend, baseURL, apiKey string) (*LocalProxy, error) {
	invalidURL := func() error {
		return fmt.Errorf("%s base_url must be an HTTP numeric loopback URL ending in /v1, without credentials, query, or fragment", backend)
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" ||
		u.RawPath != "" || u.Path != "/v1" && u.Path != "/v1/" ||
		strings.ContainsAny(baseURL, "?#") {
		return nil, invalidURL()
	}
	host := u.Hostname()
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() || ip.Zone() != "" {
		return nil, invalidURL()
	}
	authority := host
	if ip.Is6() {
		authority = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return nil, invalidURL()
		}
		authority += ":" + port
	}
	if u.Host != authority {
		return nil, invalidURL()
	}
	return &LocalProxy{
		baseURL: strings.TrimSuffix(u.String(), "/"),
		backend: backend, apiKey: apiKey,
		http: &http.Client{
			Transport: &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (p *LocalProxy) NewModel(name, prompt, reasoningEffort string) (*Model, error) {
	m, err := newResponsesModel(name, prompt, reasoningEffort)
	if err != nil {
		return nil, err
	}
	m.local = p
	return m, nil
}

func (p *LocalProxy) request(ctx context.Context, method, path, accept string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("construct %s request", p.backend)
	}
	req.Header.Set("Accept", accept)
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("send %s HTTP request", p.backend)
	}
	return resp, nil
}

func (p *LocalProxy) DiscoverModels(ctx context.Context) ([]model.CatalogEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := p.request(ctx, http.MethodGet, "/models", "application/json", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if p.backend == aProxyBackend && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return nil, ErrProxyAuthentication
		}
		return nil, fmt.Errorf("%s model discovery HTTP %d", p.backend, resp.StatusCode)
	}
	var list struct {
		Object string
		Data   []json.RawMessage
	}
	err = decodeJSONBody(resp.Body, &list)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || list.Object != "list" || list.Data == nil {
		return nil, fmt.Errorf("invalid %s model list", p.backend)
	}
	entries := make([]model.CatalogEntry, 0, len(list.Data))
	for _, raw := range list.Data {
		var item struct{ ID string }
		if json.Unmarshal(raw, &item) != nil || item.ID == "" || strings.TrimSpace(item.ID) != item.ID {
			return nil, fmt.Errorf("invalid %s model ID", p.backend)
		}
		entry := model.CatalogEntry{ID: item.ID}
		if p.backend == aProxyBackend && proxyNonChat(raw) {
			entry.Chat = model.ChatUnsupported
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func proxyNonChat(raw json.RawMessage) bool {
	var item struct {
		Category string
		Input    []string `json:"input_modalities"`
		Output   []string `json:"output_modalities"`
	}
	if json.Unmarshal(raw, &item) != nil {
		return false
	}
	return item.Category == "image" || item.Category == "embedding" ||
		len(item.Input) != 0 && !slices.Contains(item.Input, "text") ||
		len(item.Output) != 0 && !slices.Contains(item.Output, "text")
}
