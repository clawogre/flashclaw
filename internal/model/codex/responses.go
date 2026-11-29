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
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

var (
	ErrQuota       = errors.New("Codex usage is exhausted or not included in this plan")
	ErrRateLimited = errors.New("Codex is rate limited; try again later")
	ErrProtocol    = errors.New("invalid or incomplete Codex response")
)

type localTools interface {
	Definitions() []tools.Definition
	Execute(context.Context, string, string) string
}

// Model implements the Codex Responses transport without creating server-side
// conversation state. Intermediate tool items are retained for one turn only.
type Model struct {
	session *Session
	name    string
	prompt  string
	tools   localTools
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

// WithTools configures local function calling before the model is shared.
func (m *Model) WithTools(registry *tools.Registry) *Model {
	if registry != nil {
		m.tools = registry
	}
	return m
}

func (m *Model) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	history, err := encodeMessages(messages)
	if err != nil {
		return "", err
	}
	input := make([]any, len(history))
	for i := range history {
		input[i] = history[i]
	}
	req := map[string]any{
		"model": m.name, "store": false, "stream": true, "instructions": m.prompt,
		"text": map[string]string{"verbosity": "low"}, "include": []string{"reasoning.encrypted_content"},
	}
	known := map[string]bool{}
	if m.tools != nil {
		defs := m.tools.Definitions()
		functions := make([]map[string]any, 0, len(defs))
		for _, def := range defs {
			functions = append(functions, map[string]any{
				"type": "function", "name": def.Name, "description": def.Description,
				"parameters": def.Parameters, "strict": false,
			})
			known[def.Name] = true
		}
		if len(functions) != 0 {
			req["tools"] = functions
		}
	}
	seen := map[string]bool{}
	for round := 0; ; round++ {
		req["input"] = input
		completed, err := m.completeRound(ctx, req)
		if err != nil {
			return "", err
		}
		calls := completed.calls()
		if len(calls) == 0 {
			return completed.text, nil
		}
		if len(known) == 0 || round >= tools.MaxRounds || len(seen)+len(calls) > tools.MaxCallsPerTurn {
			return "", fmt.Errorf("%w: tool call not enabled or budget exhausted", ErrProtocol)
		}
		for _, call := range calls {
			if strings.TrimSpace(call.CallID) == "" || len(call.CallID) > 256 || seen[call.CallID] ||
				!known[call.Name] || call.Arguments == nil || !strings.HasPrefix(strings.TrimSpace(*call.Arguments), "{") ||
				!json.Valid([]byte(*call.Arguments)) || (call.Status != "" && call.Status != "completed") {
				return "", fmt.Errorf("%w: invalid or duplicate tool call", ErrProtocol)
			}
			seen[call.CallID] = true
		}
		// Replay the provider's output and results using call_id, without
		// previous_response_id or storing these items in SQLite.
		for _, item := range completed.output {
			switch item.Type {
			case "function_call", "reasoning", "message":
				input = append(input, item)
			}
		}
		for _, call := range calls {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			input = append(input, map[string]string{
				"type": "function_call_output", "call_id": call.CallID,
				"output": m.tools.Execute(ctx, call.Name, *call.Arguments),
			})
		}
	}
}

func (m *Model) completeRound(ctx context.Context, req map[string]any) (completion, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return completion{}, errors.New("encode Codex request")
	}
	if len(b) > 2<<20 {
		return completion{}, errors.New("Codex request exceeds size limit")
	}
	cred, err := m.session.credentials(ctx)
	if err != nil {
		return completion{}, err
	}
	c := m.session.client
	resp, err := c.post(ctx, c.endpoints.responses, "application/json", bytes.NewReader(b), map[string]string{
		"Authorization": "Bearer " + cred.Access, "ChatGPT-Account-Id": cred.Account, "OpenAI-Beta": "responses=experimental", "Accept": "text/event-stream",
	})
	if err != nil {
		if ctx.Err() != nil {
			return completion{}, ctx.Err()
		}
		return completion{}, fmt.Errorf("Codex inference request: %w", err)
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

// responseItem keeps fields needed for a stateless continuation. In
// particular, encrypted reasoning is opaque and is never used as tool input.
type responseItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id,omitempty"`
	Role             string          `json:"role,omitempty"`
	Status           string          `json:"status,omitempty"`
	CallID           string          `json:"call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
	Arguments        *string         `json:"arguments,omitempty"`
	Summary          json.RawMessage `json:"summary,omitempty"`
	EncryptedContent string          `json:"encrypted_content,omitempty"`
	Content          json.RawMessage `json:"content,omitempty"`
}

type completion struct {
	text   string
	output []responseItem
}

func (c completion) calls() []responseItem {
	var calls []responseItem
	for _, item := range c.output {
		if item.Type == "function_call" {
			calls = append(calls, item)
		}
	}
	return calls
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
		Output []responseItem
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

func readResponse(resp *http.Response) (completion, error) {
	if resp.StatusCode != http.StatusOK {
		var payload struct{ Error upstreamError }
		_ = decodeJSONBody(resp.Body, &payload)
		if e := classifyError(resp.StatusCode, payload.Error.Code, payload.Error.Type); e != nil {
			return completion{}, fmt.Errorf("%w (HTTP %d)", e, resp.StatusCode)
		}
		return completion{}, fmt.Errorf("Codex inference HTTP %d", resp.StatusCode)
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
	return completion{}, fmt.Errorf("%w: expected an event stream", ErrProtocol)
}

func readCompletion(body io.Reader) (completion, error) {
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
					return completion{}, fmt.Errorf("%w: event exceeds size limit", ErrProtocol)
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
			return completion{}, fmt.Errorf("%w: invalid event", ErrProtocol)
		}
		switch ev.Type {
		case "response.output_text.delta":
			deltas.WriteString(ev.Delta)
			if deltas.Len() > 128<<10 {
				return completion{}, fmt.Errorf("%w: text exceeds size limit", ErrProtocol)
			}
		case "response.completed", "response.done":
			if ev.Response.Status != "" && ev.Response.Status != "completed" {
				if e := classifyError(0, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
					return completion{}, e
				}
				return completion{}, fmt.Errorf("%w: terminal status was not completed", ErrProtocol)
			}
			result := completion{output: ev.Response.Output}
			var final strings.Builder
			for _, item := range result.output {
				if item.Type != "message" {
					continue
				}
				var parts []struct{ Type, Text string }
				if len(item.Content) > 0 && json.Unmarshal(item.Content, &parts) != nil {
					return completion{}, fmt.Errorf("%w: invalid message content", ErrProtocol)
				}
				for _, part := range parts {
					if part.Type == "output_text" {
						final.WriteString(part.Text)
					}
				}
			}
			result.text = strings.TrimSpace(final.String())
			if result.text == "" {
				result.text = strings.TrimSpace(deltas.String())
			}
			if result.text == "" && len(result.calls()) == 0 {
				return completion{}, fmt.Errorf("%w: no completed assistant text or tool calls", ErrProtocol)
			}
			return result, nil
		case "response.failed", "response.incomplete", "response.cancelled", "error":
			if e := classifyError(0, ev.Code, ev.Error.Code, ev.Error.Type, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
				return completion{}, e
			}
			return completion{}, fmt.Errorf("%w: %s", ErrProtocol, ev.Type)
		}
	}
	if err := s.Err(); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return completion{}, err
		}
		return completion{}, fmt.Errorf("%w: stream read failed", ErrProtocol)
	}
	return completion{}, fmt.Errorf("%w: stream ended before completion", ErrProtocol)
}
