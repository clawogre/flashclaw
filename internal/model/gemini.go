package model

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"flashclaw/internal/texttokens"
)

const (
	geminiBase                  = "https://generativelanguage.googleapis.com/v1beta"
	geminiCatalogPages          = 16
	geminiInlineLimit           = 20_000_000
	geminiCatalogRequestTimeout = 45 * time.Second
)

var (
	geminiKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	geminiID  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// Gemini connects to the fixed Gemini Developer API endpoint.
type Gemini struct {
	key  string
	http http.Client
}

func NewGemini(key string, client *http.Client) (*Gemini, error) {
	if !geminiKey.MatchString(key) {
		return nil, errors.New("api_key must be a non-empty Gemini API key on one line")
	}
	c := http.Client{Timeout: InferenceRequestTimeout}
	if client != nil {
		c = *client
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Gemini{key: key, http: c}, nil
}

// ModelID normalizes the API's resource name to a single safe path segment.
func (g *Gemini) ModelID(name string) string {
	id := strings.TrimPrefix(strings.TrimSpace(name), "models/")
	if !geminiID.MatchString(id) || strings.Contains(id, g.key) {
		return ""
	}
	return id
}

func (g *Gemini) NewModel(name, prompt string) (*OpenAI, error) {
	name = g.ModelID(name)
	if name == "" {
		return nil, errors.New("invalid Gemini model ID")
	}
	return &OpenAI{gemini: g, name: name, prompt: prompt, textCounter: texttokens.Default()}, nil
}

func (g *Gemini) request(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, geminiBase+path, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("create Gemini request")
	}
	req.Header.Set("x-goog-api-key", g.key)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := DoInferenceHTTP(&g.http, req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, RedactedInferenceTransportError("Gemini request failed", err)
	}
	return resp, nil
}

func (g *Gemini) DiscoverModels(ctx context.Context) ([]CatalogEntry, error) {
	ids := make(map[string]bool)
	tokens := make(map[string]bool)
	var token string
	for range geminiCatalogPages {
		page, err := g.catalogPage(ctx, token)
		if err != nil {
			return nil, err
		}
		for _, listed := range page.Models {
			if id := g.ModelID(listed.Name); id != "" {
				ids[id] = true
			}
		}
		token = page.Next
		if token == "" {
			entries := make([]CatalogEntry, 0, len(ids))
			for id := range ids {
				entries = append(entries, CatalogEntry{ID: id})
			}
			slices.SortFunc(entries, func(a, b CatalogEntry) int { return strings.Compare(a.ID, b.ID) })
			return entries, nil
		}
		if tokens[token] || len(token) > 4096 || strings.Contains(token, g.key) {
			return nil, errors.New("invalid Gemini model page token")
		}
		tokens[token] = true
	}
	return nil, errors.New("Gemini model catalog exceeds page limit")
}

type geminiModelPage struct {
	Models []struct {
		Name string `json:"name"`
	} `json:"models"`
	Next string `json:"nextPageToken"`
}

func (g *Gemini) catalogPage(ctx context.Context, token string) (geminiModelPage, error) {
	requestCtx, cancel := context.WithTimeout(ctx, geminiCatalogRequestTimeout)
	defer cancel()
	query := url.Values{"pageSize": {"100"}}
	if token != "" {
		query.Set("pageToken", token)
	}
	resp, err := g.request(requestCtx, http.MethodGet, "/models?"+query.Encode(), nil)
	if err != nil {
		return geminiModelPage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return geminiModelPage{}, fmt.Errorf("Gemini catalog HTTP status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil && requestCtx.Err() != nil {
		return geminiModelPage{}, requestCtx.Err()
	}
	var page geminiModelPage
	if err != nil || len(raw) > maxResponseBytes || jsonv2.Unmarshal(raw, &page) != nil {
		return geminiModelPage{}, errors.New("invalid Gemini catalog response")
	}
	return page, nil
}
