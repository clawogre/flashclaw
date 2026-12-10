package model

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	jsonv2 "encoding/json/v2"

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
	geminiID  = regexp.MustCompile(`^gemini-[a-z0-9][a-z0-9.-]*$`)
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

// ChatModelID normalizes the API's resource name and excludes specialized models.
func (g *Gemini) ChatModelID(name string) string {
	id := strings.TrimPrefix(strings.TrimSpace(name), "models/")
	if !geminiID.MatchString(id) || strings.Contains(id, g.key) {
		return ""
	}
	for _, marker := range []string{
		"-embedding", "-embed-", "-image", "-tts", "-audio", "-live", "-robotics",
		"-computer-use", "-deep-research", "-aqa", "-realtime", "-video", "-vision",
	} {
		if strings.Contains(id, marker) {
			return ""
		}
	}
	return id
}

func (g *Gemini) NewModel(name, prompt string) (*OpenAI, error) {
	name = g.ChatModelID(name)
	if name == "" {
		return nil, errors.New("invalid Gemini chat model ID")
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
	resp, err := g.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Gemini request failed")
	}
	return resp, nil
}

func (g *Gemini) DiscoverModels(ctx context.Context) ([]CatalogEntry, error) {
	ids := make(map[string]ChatCapability)
	tokens := make(map[string]bool)
	var token string
	for range geminiCatalogPages {
		page, err := g.catalogPage(ctx, token)
		if err != nil {
			return nil, err
		}
		for _, listed := range page.Models {
			if id := g.ChatModelID(listed.Name); id != "" {
				chat := ChatUnsupported
				if slices.Contains(listed.Methods, "generateContent") {
					chat = ChatSupported
				}
				ids[id] = max(ids[id], chat)
			}
		}
		token = page.Next
		if token == "" {
			entries := make([]CatalogEntry, 0, len(ids))
			for id, chat := range ids {
				entries = append(entries, CatalogEntry{ID: id, Chat: chat})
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
		Name    string   `json:"name"`
		Methods []string `json:"supportedGenerationMethods"`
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
