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

const defaultLocalBaseURL = "http://127.0.0.1:8321/v1"

// LocalProxy connects to an unauthenticated loopback Responses API.
type LocalProxy struct {
	baseURL string
	http    *http.Client
}

func NewLocalProxy(baseURL string) (*LocalProxy, error) {
	if baseURL == "" {
		baseURL = defaultLocalBaseURL
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" ||
		u.RawPath != "" || u.Path != "/v1" && u.Path != "/v1/" ||
		strings.ContainsAny(baseURL, "?#") {
		return nil, invalidLocalURL()
	}
	host := u.Hostname()
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() || ip.Zone() != "" {
		return nil, invalidLocalURL()
	}
	authority := host
	if ip.Is6() {
		authority = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return nil, invalidLocalURL()
		}
		authority += ":" + port
	}
	if u.Host != authority {
		return nil, invalidLocalURL()
	}
	return &LocalProxy{
		baseURL: strings.TrimSuffix(u.String(), "/"),
		http: &http.Client{
			Transport: &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func invalidLocalURL() error {
	return errors.New("x-proxy base_url must be an HTTP numeric loopback URL ending in /v1, without credentials, query, or fragment")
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
		return nil, errors.New("construct x-proxy request")
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("send x-proxy HTTP request")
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
		return nil, fmt.Errorf("x-proxy model discovery HTTP %d", resp.StatusCode)
	}
	var list struct {
		Object string
		Data   []struct{ ID string }
	}
	err = decodeJSONBody(resp.Body, &list)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || list.Object != "list" || list.Data == nil {
		return nil, errors.New("invalid x-proxy model list")
	}
	entries := make([]model.CatalogEntry, 0, len(list.Data))
	for _, item := range list.Data {
		if item.ID == "" || strings.TrimSpace(item.ID) != item.ID {
			return nil, errors.New("invalid x-proxy model ID")
		}
		entries = append(entries, model.CatalogEntry{ID: item.ID})
	}
	return entries, nil
}
