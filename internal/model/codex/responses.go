package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

var (
	ErrQuota       = errors.New("Codex usage is exhausted or not included in this plan")
	ErrRateLimited = errors.New("Codex is rate limited; try again later")
	ErrProtocol    = errors.New("invalid or incomplete Codex response")
)

// Model implements the text-only Codex Responses transport. No tools or
// server-side conversation state are requested.
type Model struct {
	session *Session
	name    string
	prompt  string
}

func NewModel(session *Session, name, prompt string) (*Model, error) {
	if session == nil {
		return nil, errors.New("Codex OAuth session is required")
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("model.name is required")
	}
	return &Model{session: session, name: name, prompt: prompt}, nil
}

func (m *Model) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	input, err := encodeMessages(messages)
	if err != nil {
		return "", err
	}
	req := map[string]any{
		"model": m.name, "store": false, "stream": true, "instructions": m.prompt, "input": input,
		"text": map[string]string{"verbosity": "low"}, "include": []string{"reasoning.encrypted_content"},
	}
	b, err := json.Marshal(req)
	if err != nil {
		return "", errors.New("encode Codex request")
	}
	cred, err := m.session.credentials(ctx)
	if err != nil {
		return "", err
	}
	c := m.session.client
	resp, err := c.post(ctx, c.endpoints.responses, "application/json", bytes.NewReader(b), map[string]string{
		"Authorization": "Bearer " + cred.Access, "ChatGPT-Account-Id": cred.Account, "OpenAI-Beta": "responses=experimental", "Accept": "text/event-stream",
	})
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("Codex inference request: %w", err)
	}
	defer resp.Body.Close()
	return readResponse(resp)
}

type inputItem struct {
	Type    string           `json:"type"`
	Role    string           `json:"role"`
	Status  string           `json:"status,omitempty"`
	Content []map[string]any `json:"content"`
}

func encodeMessages(messages []conversation.Message) ([]inputItem, error) {
	if len(messages) == 0 || messages[len(messages)-1].Role != "user" {
		return nil, errors.New("Codex input must end with a user message")
	}
	out := make([]inputItem, 0, len(messages))
	for _, msg := range messages {
		item := inputItem{Type: "message", Role: msg.Role}
		switch msg.Role {
		case "user":
			item.Content = []map[string]any{{"type": "input_text", "text": msg.Content}}
		case "assistant":
			item.Status = "completed"
			item.Content = []map[string]any{{"type": "output_text", "text": msg.Content, "annotations": []any{}}}
		default:
			return nil, errors.New("Codex input contains an unsupported role")
		}
		out = append(out, item)
	}
	return out, nil
}

type upstreamError struct{ Code, Type string }

type streamEvent struct {
	Type     string
	Delta    string
	Code     string
	Error    upstreamError
	Response struct {
		Status string
		Error  upstreamError
		Output []struct {
			Type    string
			Content []struct{ Type, Text string }
		}
	}
}

func classifyError(status int, codes ...string) error {
	for _, code := range codes {
		switch strings.ToLower(code) {
		case "usage_limit_reached", "usage_not_included", "insufficient_quota":
			return ErrQuota
		case "rate_limit_exceeded":
			return ErrRateLimited
		case "token_expired", "invalid_token", "invalid_api_key":
			return ErrLoginRequired
		}
	}
	switch status {
	case http.StatusUnauthorized:
		return ErrLoginRequired
	case http.StatusTooManyRequests:
		return ErrRateLimited
	}
	return nil
}

func readResponse(resp *http.Response) (string, error) {
	if resp.StatusCode != http.StatusOK {
		var payload struct{ Error upstreamError }
		_ = decodeJSONBody(resp.Body, &payload)
		if e := classifyError(resp.StatusCode, payload.Error.Code, payload.Error.Type); e != nil {
			return "", fmt.Errorf("%w (HTTP %d)", e, resp.StatusCode)
		}
		return "", fmt.Errorf("Codex inference HTTP %d", resp.StatusCode)
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt == "text/event-stream" {
		return readCompletion(resp.Body)
	}
	// Accept a rewritten content type only if the body starts with SSE framing.
	body := bufio.NewReader(resp.Body)
	b, _ := body.Peek(8)
	if bytes.HasPrefix(b, []byte("data:")) || bytes.HasPrefix(b, []byte("event:")) || bytes.HasPrefix(b, []byte(":")) {
		return readCompletion(body)
	}
	return "", fmt.Errorf("%w: expected an event stream", ErrProtocol)
}

func readCompletion(body io.Reader) (string, error) {
	s := bufio.NewScanner(io.LimitReader(body, 8<<20))
	s.Buffer(make([]byte, 8192), 512<<10)
	var frame, deltas strings.Builder
	for s.Scan() {
		line := s.Text()
		if line != "" {
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				if frame.Len() > 0 {
					frame.WriteByte('\n')
				}
				frame.WriteString(strings.TrimPrefix(data, " "))
				if frame.Len() > 512<<10 {
					return "", fmt.Errorf("%w: event exceeds size limit", ErrProtocol)
				}
			}
			continue
		}
		if frame.Len() == 0 {
			continue
		}
		data := frame.String()
		frame.Reset()
		if data == "[DONE]" {
			continue
		}
		var ev streamEvent
		if json.Unmarshal([]byte(data), &ev) != nil {
			return "", fmt.Errorf("%w: invalid event", ErrProtocol)
		}
		switch ev.Type {
		case "response.output_text.delta":
			deltas.WriteString(ev.Delta)
			if deltas.Len() > 128<<10 {
				return "", fmt.Errorf("%w: text exceeds size limit", ErrProtocol)
			}
		case "response.completed", "response.done":
			if ev.Response.Status != "" && ev.Response.Status != "completed" {
				if e := classifyError(0, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
					return "", e
				}
				return "", fmt.Errorf("%w: terminal status was not completed", ErrProtocol)
			}
			var final strings.Builder
			for _, item := range ev.Response.Output {
				if item.Type != "message" {
					continue
				}
				for _, part := range item.Content {
					if part.Type == "output_text" {
						final.WriteString(part.Text)
					}
				}
			}
			text := strings.TrimSpace(final.String())
			if text == "" {
				text = strings.TrimSpace(deltas.String())
			}
			if text == "" {
				return "", fmt.Errorf("%w: no completed assistant text", ErrProtocol)
			}
			return text, nil
		case "response.failed", "response.incomplete", "response.cancelled", "error":
			if e := classifyError(0, ev.Code, ev.Error.Code, ev.Error.Type, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
				return "", e
			}
			return "", fmt.Errorf("%w: %s", ErrProtocol, ev.Type)
		}
	}
	if err := s.Err(); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", fmt.Errorf("%w: stream read failed", ErrProtocol)
	}
	return "", fmt.Errorf("%w: stream ended before completion", ErrProtocol)
}
