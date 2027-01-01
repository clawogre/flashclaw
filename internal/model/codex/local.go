package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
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
	arkPlanBackend      = "ark-agent-plan"
)

// LocalProxy connects to a loopback Responses API.
type LocalProxy struct{ *responsesEndpoint }

// responsesEndpoint sends Responses requests without Codex OAuth session state.
type responsesEndpoint struct {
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

// NewArkPlanModel uses only the plan inference key at the fixed HTTPS endpoint.
// Catalog and usage requests have a separate IAM-authenticated client.
func NewArkPlanModel(name, prompt, effort, key string) (*Model, error) {
	if key == "" || strings.ContainsAny(key, "\r\n") {
		return nil, errors.New("invalid Ark Agent Plan inference key")
	}
	p := responsesEndpoint{
		backend: arkPlanBackend, baseURL: "https://ark.cn-beijing.volces.com/api/plan/v3", apiKey: key,
		http: &http.Client{Timeout: model.InferenceRequestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	return p.NewModel(name, prompt, effort)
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
	return &LocalProxy{&responsesEndpoint{
		baseURL: strings.TrimSuffix(u.String(), "/"),
		backend: backend, apiKey: apiKey,
		http: &http.Client{
			Transport: &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}}, nil
}

func (p *responsesEndpoint) NewModel(name, prompt, reasoningEffort string) (*Model, error) {
	m, err := newResponsesModel(name, prompt, reasoningEffort)
	if err != nil {
		return nil, err
	}
	m.endpoint = p
	return m, nil
}

func (p *responsesEndpoint) request(ctx context.Context, method, path, accept string, body io.Reader) (*http.Response, error) {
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
	resp, err := model.DoInferenceHTTP(p.http, req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, model.RedactedInferenceTransportError("send "+p.backend+" HTTP request", err)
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
		Data   []struct {
			ID        string `json:"id"`
			Reasoning struct {
				Efforts []string `json:"supported_efforts"`
			} `json:"reasoning"`
			Policy struct {
				Efforts []string `json:"reasoning_efforts"`
			} `json:"asi_request_policy"`
		}
	}
	err = decodeJSONBody(resp.Body, &list)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || list.Object != "list" || list.Data == nil {
		return nil, fmt.Errorf("invalid %s model list", p.backend)
	}
	entries := make([]model.CatalogEntry, 0, len(list.Data))
	for _, item := range list.Data {
		if item.ID == "" || strings.TrimSpace(item.ID) != item.ID {
			return nil, fmt.Errorf("invalid %s model ID", p.backend)
		}
		efforts := item.Reasoning.Efforts
		if p.backend == aProxyBackend {
			efforts = item.Policy.Efforts
		}
		entries = append(entries, model.CatalogEntry{ID: item.ID, Efforts: efforts})
	}
	return entries, nil
}
