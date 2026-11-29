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

const budgetSynthesisInstructions = "The local tool budget for this turn is exhausted. Do not call any tools. " +
	"Answer the latest user request using only the available conversation and existing tool results. " +
	"Clearly report what was completed, what remains undone, and the next steps, if any. " +
	"Do not claim that unexecuted steps were completed."

func (m *Model) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	history, err := encodeMessages(messages)
	if err != nil {
		return "", err
	}
	input := make([]any, len(history))
	for i := range history {
		input[i] = history[i]
	}
	appendFollowUps := func(followUps []string) {
		for _, text := range followUps {
			input = append(input, userInput(text))
		}
	}
	req := map[string]any{
		"model": m.name, "store": false, "stream": true, "instructions": m.prompt,
		"text": map[string]string{"verbosity": "low"}, "include": []string{"reasoning.encrypted_content"},
	}
	if conversation.HasReasoningSummarySink(ctx) {
		req["reasoning"] = map[string]string{"summary": "auto"}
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
	firstRequest := true
	var budget protocolReason
	for round := 0; ; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		appendFollowUps(conversation.TakeFollowUps(ctx))
		req["input"] = input
		if budget != "" {
			// Match the established tool-free request shape. A provider
			// that still proposes a call cannot make it run locally.
			delete(req, "tools")
			req["instructions"] = m.prompt + "\n\n" + budgetSynthesisInstructions
		}
		completed, err := m.completeRound(ctx, req)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if firstRequest {
			firstRequest = false
			var rejected *summaryParameterError
			if errors.As(err, &rejected) {
				// Fall back only on an explicit pre-stream validation error
				// on the first request. Poll again before the fallback request.
				delete(req, "reasoning")
				continue
			}
		}
		if err != nil {
			return "", err
		}
		if followUps := conversation.TakeFollowUps(ctx); len(followUps) != 0 {
			appendFollowUps(followUps)
			// Discard an outdated answer even during synthesis. The next
			// generation remains tools-off and keeps the same turn deadline.
			continue
		}
		calls := completed.calls()
		if budget != "" && len(calls) != 0 {
			return "", budget
		}
		if len(calls) == 0 {
			return completed.text, nil
		}
		if len(known) == 0 {
			return "", toolCallsDisabled
		}
		batch := make(map[string]bool, len(calls))
		for _, call := range calls {
			if strings.TrimSpace(call.CallID) == "" || len(call.CallID) > 256 || strings.TrimSpace(call.Name) == "" ||
				call.Arguments == nil || !strings.HasPrefix(strings.TrimSpace(*call.Arguments), "{") ||
				!json.Valid([]byte(*call.Arguments)) || (call.Status != "" && call.Status != "completed") {
				return "", toolCallInvalid
			}
			if seen[call.CallID] || batch[call.CallID] {
				return "", toolCallDuplicate
			}
			if !known[call.Name] {
				return "", toolUnavailable
			}
			batch[call.CallID] = true
		}
		if len(calls) > tools.MaxCallsPerTurn-len(seen) {
			// No part of this batch was executed. Discard the proposal,
			// leaving the committed history intact for the final answer.
			budget = toolBudgetBatchLimit
			continue
		}
		for id := range batch {
			seen[id] = true
		}
		// Replay the provider's output and results using call_id, without
		// previous_response_id or storing these items in SQLite.
		for _, item := range completed.output {
			switch item.Type {
			case "function_call", "reasoning", "message":
				input = append(input, item)
			}
		}
		var followUps []string
		for _, call := range calls {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			output := `{"error":"tool call not executed due to a newer user message"}`
			if len(followUps) == 0 {
				followUps = conversation.TakeFollowUps(ctx)
			}
			if len(followUps) == 0 {
				output = m.tools.Execute(ctx, call.Name, *call.Arguments)
			}
			input = append(input, map[string]string{
				"type": "function_call_output", "call_id": call.CallID, "output": output,
			})
		}
		// Every replayed call needs an output before adding a new user message.
		appendFollowUps(followUps)
		round++
		switch {
		case len(seen) >= tools.MaxCallsPerTurn:
			budget = toolBudgetCallLimit
		case round >= tools.MaxRounds:
			budget = toolBudgetRoundLimit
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
	if _, requested := req["reasoning"]; requested && conversation.HasReasoningSummarySink(ctx) {
		return readResponseWithSummary(resp, func(text string) { conversation.ReportReasoningSummary(ctx, text) })
	}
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
			item = userInput(msg.Content)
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

func userInput(text string) inputItem {
	return inputItem{Type: "message", Role: "user", Content: []map[string]any{{"type": "input_text", "text": text}}}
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

// summaryParameterError is internal retry metadata and retains the normal HTTP error text.
type summaryParameterError struct{ status int }

func (e *summaryParameterError) Error() string {
	return fmt.Sprintf("Codex inference HTTP %d", e.status)
}

func readResponse(resp *http.Response) (completion, error) {
	return readResponseWithSummary(resp, nil)
}

func readResponseWithSummary(resp *http.Response, report func(string)) (completion, error) {
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK {
		var payload struct {
			Error struct{ Code, Type, Param string }
		}
		decodeErr := decodeJSONBody(resp.Body, &payload)
		if e := classifyError(resp.StatusCode, payload.Error.Code, payload.Error.Type); e != nil {
			return completion{}, fmt.Errorf("%w (HTTP %d)", e, resp.StatusCode)
		}
		if report != nil && mt != "text/event-stream" && decodeErr == nil && payload.Error.Param == "reasoning.summary" &&
			(resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) {
			return completion{}, &summaryParameterError{status: resp.StatusCode}
		}
		return completion{}, fmt.Errorf("Codex inference HTTP %d", resp.StatusCode)
	}
	if mt == "text/event-stream" {
		return readCompletion(resp.Body, report)
	}
	// Accept a rewritten content type only if the body starts with SSE framing.
	body := bufio.NewReader(resp.Body)
	b, _ := body.Peek(8)
	if bytes.HasPrefix(b, []byte("data:")) || bytes.HasPrefix(b, []byte("event:")) || bytes.HasPrefix(b, []byte(":")) {
		return readCompletion(body, report)
	}
	return completion{}, sseExpectedStream
}

const (
	maxReasoningSummaryParts = 32
	maxReasoningSummaryBytes = 16 << 10
)

type summaryPart struct{ Type, Text string }

type summaryKey struct {
	itemID string
	index  int
}

// summaryRound only publishes provider-designated, completed summary parts.
// Its deduplication and byte budgets are independent of reply text and tools.
type summaryRound struct {
	report func(string)
	seen   map[summaryKey]struct{}
	bytes  int
}

func (s *summaryRound) enabled() bool {
	return s.report != nil && len(s.seen) < maxReasoningSummaryParts && s.bytes < maxReasoningSummaryBytes
}

func (s *summaryRound) publish(itemID string, index int, text string) {
	if !s.enabled() || itemID == "" || len(itemID) > 256 || index < 0 {
		return
	}
	key := summaryKey{itemID, index}
	text = strings.TrimSpace(text)
	if _, duplicate := s.seen[key]; duplicate || text == "" || len(text) > maxReasoningSummaryBytes-s.bytes {
		return
	}
	if s.seen == nil {
		s.seen = make(map[summaryKey]struct{})
	}
	s.seen[key] = struct{}{}
	s.bytes += len(text)
	s.report(text)
}

func (s *summaryRound) readDoneEvent(typ, data string) {
	if !s.enabled() {
		return
	}
	var event struct {
		ItemID       string `json:"item_id"`
		SummaryIndex *int   `json:"summary_index"`
		Text, Status string
		Part         summaryPart
	}
	if json.Unmarshal([]byte(data), &event) != nil || event.SummaryIndex == nil ||
		(event.Status != "" && event.Status != "completed") {
		return
	}
	// The text-done event has an explicitly typed event name and top-level
	// text; part-done additionally labels the nested part as summary_text.
	switch typ {
	case "response.reasoning_summary_text.done":
		s.publish(event.ItemID, *event.SummaryIndex, event.Text)
	case "response.reasoning_summary_part.done":
		if event.Part.Type == "summary_text" {
			s.publish(event.ItemID, *event.SummaryIndex, event.Part.Text)
		}
	}
}

func (s *summaryRound) readCompletedOutput(output []responseItem) {
	for _, item := range output {
		if !s.enabled() {
			return
		}
		if item.Type != "reasoning" || item.ID == "" || (item.Status != "" && item.Status != "completed") {
			continue
		}
		var parts []json.RawMessage
		if json.Unmarshal(item.Summary, &parts) != nil {
			continue
		}
		for index, raw := range parts {
			if !s.enabled() {
				return
			}
			var part summaryPart
			if json.Unmarshal(raw, &part) == nil && part.Type == "summary_text" {
				s.publish(item.ID, index, part.Text)
			}
		}
	}
}

func readCompletion(body io.Reader, report func(string)) (completion, error) {
	summaries := summaryRound{report: report}
	limited := &io.LimitedReader{R: body, N: 8 << 20}
	s := bufio.NewScanner(limited)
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
					return completion{}, sseEventSizeLimit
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
		if json.Unmarshal([]byte(data), &ev) != nil || ev.Type == "" {
			return completion{}, sseInvalidEvent
		}
		switch ev.Type {
		case "response.output_text.delta":
			deltas.WriteString(ev.Delta)
			if deltas.Len() > 128<<10 {
				return completion{}, sseTextSizeLimit
			}
		case "response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
			summaries.readDoneEvent(ev.Type, data)
		case "response.completed", "response.done":
			if ev.Response.Status != "" && ev.Response.Status != "completed" {
				if e := classifyError(0, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
					return completion{}, e
				}
				return completion{}, sseTerminalStatus
			}
			result := completion{output: ev.Response.Output}
			var final strings.Builder
			for _, item := range result.output {
				if item.Type != "message" {
					continue
				}
				var parts []struct{ Type, Text string }
				if len(item.Content) > 0 && json.Unmarshal(item.Content, &parts) != nil {
					return completion{}, sseInvalidContent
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
				return completion{}, sseEmptyCompletion
			}
			summaries.readCompletedOutput(result.output)
			return result, nil
		case "response.failed", "response.incomplete", "response.cancelled", "error":
			if e := classifyError(0, ev.Code, ev.Error.Code, ev.Error.Type, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
				return completion{}, e
			}
			switch ev.Type {
			case "response.failed":
				return completion{}, sseResponseFailed
			case "response.incomplete":
				return completion{}, sseResponseIncomplete
			case "response.cancelled":
				return completion{}, sseResponseCancelled
			default:
				return completion{}, sseErrorEvent
			}
		}
	}
	if err := s.Err(); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return completion{}, err
		}
		if errors.Is(err, bufio.ErrTooLong) {
			return completion{}, sseEventSizeLimit
		}
		return completion{}, sseReadFailed
	}
	if limited.N == 0 {
		return completion{}, sseStreamSizeLimit
	}
	return completion{}, sseUnexpectedEOF
}
