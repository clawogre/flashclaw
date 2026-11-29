package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

const maxResponseBytes = 1 << 20

// OpenAI implements the text-only OpenAI-compatible Chat Completions API.
type OpenAI struct {
	endpoint string
	name     string
	key      string
	prompt   string
	http     *http.Client
}

func NewOpenAI(baseURL, name, key, prompt string, client *http.Client) (*OpenAI, error) {
	base, err := url.Parse(baseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, errors.New("model.base_url must be an HTTPS API base URL without credentials, query or fragment")
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("model.name is required")
	}
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\r\n") {
		return nil, errors.New("model.api_key must be a non-empty single line")
	}
	c := http.Client{Timeout: 45 * time.Second}
	if client != nil {
		c = *client
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &OpenAI{endpoint: base.JoinPath("chat", "completions").String(), name: name, key: key, prompt: prompt, http: &c}, nil
}

func (p *OpenAI) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	input := make([]conversation.Message, 1, len(messages)+1)
	input[0] = conversation.Message{Role: "system", Content: p.prompt}
	input = append(input, messages...)
	body, err := json.Marshal(struct {
		Model    string                 `json:"model"`
		Messages []conversation.Message `json:"messages"`
	}{p.name, input})
	if err != nil {
		return "", errors.New("encode model request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", errors.New("create model request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.key)
	resp, err := p.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("model request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("model HTTP status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return "", errors.New("read model response")
	}
	if len(b) > maxResponseBytes {
		return "", errors.New("model response exceeds size limit")
	}
	var result struct {
		Choices []struct {
			Message conversation.Message `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(b, &result); err != nil {
		return "", errors.New("invalid model response")
	}
	if len(result.Choices) == 0 || strings.TrimSpace(result.Choices[0].Message.Content) == "" {
		return "", errors.New("model returned no text")
	}
	return result.Choices[0].Message.Content, nil
}
