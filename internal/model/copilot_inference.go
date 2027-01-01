package model

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/texttokens"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
)

var (
	errCopilotStream          = errors.New("invalid or incomplete GitHub Copilot stream")
	errCopilotEmptyCompletion = fmt.Errorf("%w: completed without usable output", errCopilotStream)
)

type copilotInference struct {
	session                 *CopilotSession
	origin, token, endpoint string
	maxOutput               int
	vision                  bool
}

func (s *CopilotSession) NewModel(name, prompt string) *OpenAI {
	return &OpenAI{name: name, prompt: prompt, textCounter: texttokens.Default(), copilot: s}
}

func (p *OpenAI) resolveCopilot(ctx context.Context) (*OpenAI, error) {
	if p.copilot == nil {
		return p, nil
	}
	api, err := p.copilot.liveCatalog(ctx)
	if err != nil {
		return nil, err
	}
	route := api.inferenceRoute(p.name)
	if route == nil {
		return nil, errors.Join(conversation.ErrTopicModelUnavailable, ErrModelNotFound)
	}
	resolved := *p
	resolved.copilot = nil
	route.session = p.copilot
	resolved.copilotInference = route
	return &resolved, nil
}

// Resolve duplicate rows only when they agree on the usable wire protocol and its limits.
func (a copilotAccountAPI) inferenceRoute(id string) *copilotInference {
	var route *copilotInference
	for _, m := range a.visibleModels()[id] {
		next := copilotInference{origin: a.origin, token: a.token, endpoint: m.protocol(), maxOutput: m.Capabilities.Limits.Output, vision: m.Capabilities.Supports.Vision}
		if next.endpoint == "" || route != nil && *route != next {
			return nil
		}
		route = &next
	}
	return route
}

type copilotObject map[string]any

func (c *copilotInference) wire(r openAIRequest, pixels bool) copilotObject {
	request := copilotObject{"model": r.Model, "stream": true}
	if c.endpoint == copilotMessagesPath {
		return c.messagesRequest(request, r, pixels)
	}
	if r.ReasoningEffort != "" {
		request["reasoning"] = copilotObject{"effort": r.ReasoningEffort}
	}
	request["store"] = false
	if prompt := r.Messages[0].Content; prompt != nil && *prompt != "" {
		request["instructions"] = *prompt
	}
	input := make([]copilotObject, 0, len(r.Messages)-1)
	for i, message := range r.Messages[1:] {
		text := copilotText(message)
		switch message.Role {
		case "tool":
			input = append(input, copilotObject{"type": "function_call_output", "call_id": message.ToolCallID, "output": text})
		case "user", "assistant", "system":
			if pixels && len(message.ToolCalls) != 0 {
				input = append(input, r.copilotReasoning[message.ToolCalls[0].ID]...)
			}
			if parts := r.images[i+1]; len(parts) != 0 {
				content := make([]copilotObject, 0, len(parts))
				for _, part := range parts {
					if part.ImageURL != nil {
						url := ""
						if pixels {
							url = part.ImageURL.URL
						}
						content = append(content, copilotObject{"type": "input_image", "image_url": url, "detail": "auto"})
					} else {
						content = append(content, copilotObject{"type": "input_text", "text": part.Text})
					}
				}
				input = append(input, copilotObject{"role": "user", "content": content})
			} else if text != "" || len(message.ToolCalls) == 0 {
				input = append(input, copilotObject{"role": message.Role, "content": text})
			}
			for _, call := range message.ToolCalls {
				input = append(input, copilotObject{"type": "function_call", "call_id": call.ID,
					"name": call.Function.Name, "arguments": call.Function.Arguments})
			}
		}
	}
	request["input"] = input
	if len(r.Tools) != 0 {
		definitions := make([]copilotObject, 0, len(r.Tools))
		for _, tool := range r.Tools {
			def := tool.Function
			definitions = append(definitions, copilotObject{"type": "function", "name": def.Name,
				"description": def.Description, "parameters": def.Parameters, "strict": false})
		}
		request["tools"] = definitions
		request["include"] = []string{"reasoning.encrypted_content"}
	}
	return request
}

func copilotText(message openAIMessage) string {
	if message.Content == nil {
		return ""
	}
	return *message.Content
}

type claudeMessage struct {
	Role    string          `json:"role"`
	Content []copilotObject `json:"content"`
}

func (c *copilotInference) messagesRequest(request copilotObject, r openAIRequest, pixels bool) copilotObject {
	if r.ReasoningEffort != "" {
		request["output_config"] = copilotObject{"effort": r.ReasoningEffort}
	}
	request["max_tokens"] = c.maxOutput
	if prompt := r.Messages[0].Content; prompt != nil && *prompt != "" {
		request["system"] = *prompt
	}
	messages := make([]claudeMessage, 0, len(r.Messages)-1)
	appendBlocks := func(role string, blocks ...copilotObject) {
		if len(blocks) == 0 {
			return
		}
		if len(messages) > 0 && messages[len(messages)-1].Role == role {
			last := &messages[len(messages)-1]
			last.Content = append(last.Content, blocks...)
			return
		}
		messages = append(messages, claudeMessage{Role: role, Content: blocks})
	}
	for i, message := range r.Messages[1:] {
		switch message.Role {
		case "system":
			system, _ := request["system"].(string)
			request["system"] = strings.TrimSpace(system + "\n\n" + copilotText(message))
		case "tool":
			appendBlocks("user", copilotObject{"type": "tool_result", "tool_use_id": message.ToolCallID, "content": copilotText(message)})
		case "user", "assistant":
			if parts := r.images[i+1]; len(parts) != 0 {
				for _, part := range parts {
					if part.ImageURL == nil {
						appendBlocks("user", copilotObject{"type": "text", "text": part.Text})
						continue
					}
					media, data, _ := strings.Cut(strings.TrimPrefix(part.ImageURL.URL, "data:"), ";base64,")
					if !pixels {
						data = ""
					}
					appendBlocks("user", copilotObject{"type": "image", "source": copilotObject{
						"type": "base64", "media_type": media, "data": data,
					}})
				}
				continue
			}
			if text := copilotText(message); text != "" {
				appendBlocks(message.Role, copilotObject{"type": "text", "text": text})
			}
			for _, call := range message.ToolCalls {
				appendBlocks("assistant", copilotObject{"type": "tool_use", "id": call.ID,
					"name": call.Function.Name, "input": json.RawMessage(call.Function.Arguments)})
			}
		}
	}
	request["messages"] = messages
	if len(r.Tools) != 0 {
		definitions := make([]copilotObject, 0, len(r.Tools))
		for _, tool := range r.Tools {
			def := tool.Function
			definitions = append(definitions, copilotObject{"name": def.Name, "description": def.Description, "input_schema": def.Parameters})
		}
		request["tools"] = definitions
	}
	return request
}

func (c *copilotInference) chat(ctx context.Context, body []byte, operation, name string, imageCount int, fromTool bool,
	validate func(openAIChoice) error) (result openAIChoice, err error) {
	if imageCount != 0 && !c.vision {
		return openAIChoice{}, &ImageInputUnsupportedError{Summary: operation != "model.complete"}
	}
	initiator := "user"
	if fromTool {
		initiator = "agent"
	}
	headers := http.Header{"X-Initiator": {initiator}}
	if imageCount != 0 {
		headers.Set("Copilot-Vision-Request", "true")
	}
	if strings.Contains(name, c.token) {
		name = ""
	}
	var attempt *servicelog.InferenceAttempt
	generation := tracing.StartGeneration(ctx, "github-copilot", operation, name, nil)
	// Leave room for the wire encoding without dropping the whole span on
	// oversized input. Capture only the request body, never its headers.
	if generation != nil {
		switch {
		case len(body) > tracing.PayloadLimit/2:
			generation.OmitRequest("size_limit")
		default:
			generation.CaptureRequest(body)
		}
	}
	phase, loss := "request", "no_response"
	var diagnostic *InferenceDiagnostic
	var preview []byte
	defer func() { err = diagnostic.Wrap(ctx, err) }()
	defer func() {
		if err == nil {
			phase = ""
		}
		generation.Interrupted(err)
		generation.OmitWireResponse(loss, preview)
		attempt.Finish(phase, "", err)
		generation.End(phase, "")
	}()
	dispatch, release, err := conversation.DispatchModelRequest(ctx)
	if err != nil {
		generation.NotDispatched()
		return openAIChoice{}, err
	}
	defer release()
	attempt = servicelog.StartInference(dispatch, "github-copilot", operation, name, len(body), imageCount, zap.String("protocol", c.endpoint))
	if c.endpoint == copilotMessagesPath {
		attempt.UseMessagesUsage()
	}
	inference := c.session.inferenceSession()
	diagnostic = BeginInferenceDiagnostic()
	resp, err := inference.doRequest(dispatch, http.MethodPost, c.origin+c.endpoint, "Bearer "+c.token,
		"text/event-stream", "application/json", bytes.NewReader(body), headers)
	if err != nil {
		return openAIChoice{}, err
	}
	defer resp.Body.Close()
	diagnostic.Response(resp, true)
	attempt.HTTP(resp.StatusCode)
	generation.HTTPStatus(resp.StatusCode)
	if resp.StatusCode != http.StatusOK {
		phase, loss = "http_status", "untrusted_error_body"
		err = copilotStatusError(resp.StatusCode)
		if errors.Is(err, copilotHTTPError(http.StatusNotFound)) {
			err = errors.Join(conversation.ErrTopicModelUnavailable, ErrModelNotFound)
		} else if IsUnboundedSummaryInput(operation) && errors.Is(err, copilotHTTPError(http.StatusRequestEntityTooLarge)) {
			err = conversation.ErrCompactionInputTooLarge
		}
		return openAIChoice{}, MarkHTTPRejection(resp, err)
	}
	phase, loss = "response", "untrusted_response_body"
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if media != "text/event-stream" {
		diagnostic.Mark(InferenceWrongMedia)
		return openAIChoice{}, errCopilotStream
	}
	// The parsed preview excludes ignored events, opaque reasoning and tool
	// arguments. Raw SSE may contain credentials anywhere, including in fields
	// deliberately ignored by both protocol parsers.
	loss = "untrusted_sse_wire"
	choice, err := c.readStream(resp.Body, generation, IsBackgroundMemory(operation), attempt, diagnostic)
	if err != nil {
		if dispatch.Err() != nil {
			return openAIChoice{}, dispatch.Err()
		}
		if errors.Is(err, errCopilotEmptyCompletion) {
			diagnostic.Mark(InferenceEmpty)
		}
		return openAIChoice{}, err
	}
	diagnostic.Stage = InferenceValidate
	calls, err := choice.toolCalls()
	if err != nil {
		return openAIChoice{}, errInvalidOpenAIToolCall
	}
	for _, call := range calls {
		if operation == "model.complete" && (!strings.HasPrefix(strings.TrimSpace(call.Function.Arguments), "{") || !json.Valid([]byte(call.Function.Arguments))) {
			tools.ReportInvalidToolCall(ctx, call.Function.Name, call.Function.Arguments)
			return openAIChoice{}, errInvalidOpenAIToolCall
		}
		if strings.Contains(call.ID, c.token) || strings.Contains(call.Function.Name, c.token) {
			return openAIChoice{}, errInvalidOpenAIToolCall
		}
		// The embedded argument document must pass strict validation before
		// dispatch, even when its enclosing event was valid JSON.
		var args any
		if jsonv2.Unmarshal([]byte(call.Function.Arguments), &args) != nil {
			if operation == "model.complete" {
				tools.ReportInvalidToolCall(ctx, call.Function.Name, call.Function.Arguments)
			}
			return openAIChoice{}, errInvalidOpenAIToolCall
		}
		if copilotValueContains(args, c.token, false) {
			return openAIChoice{}, errInvalidOpenAIToolCall
		}
	}
	if strings.Contains(choice.Message.Content, c.token) {
		return openAIChoice{}, errCopilotStream
	}
	if err := validate(choice); err != nil {
		return openAIChoice{}, err
	}
	if generation != nil && len(choice.Message.Content) <= tracing.PayloadLimit/6 && !strings.Contains(choice.Message.Content, "\\") {
		output, _ := json.Marshal(map[string]string{"text": choice.Message.Content})
		if !bytes.Contains(output, []byte(c.token)) {
			preview = output
		}
	}
	return choice, nil
}

func copilotValueContains(value any, token string, rejectEscapes bool) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, token) || rejectEscapes && strings.Contains(v, "\\")
	case []any:
		for _, item := range v {
			if copilotValueContains(item, token, rejectEscapes) {
				return true
			}
		}
	case map[string]any:
		for key, item := range v {
			if copilotValueContains(key, token, rejectEscapes) || copilotValueContains(item, token, rejectEscapes) {
				return true
			}
		}
	}
	return false
}

// Consume only completed output. Partial calls must never reach the tool loop.
func (c *copilotInference) readStream(body io.Reader, generation *tracing.Generation, unbounded bool, attempt *servicelog.InferenceAttempt, diagnostic *InferenceDiagnostic) (openAIChoice, error) {
	body = diagnostic.TrackBody(body)
	const streamLimit = 16 << 20
	limited := &io.LimitedReader{R: body, N: streamLimit + 1}
	if !unbounded {
		body = limited
	}
	reader := NewInferenceLines(body, 4096, 4<<20, unbounded)
	var data bytes.Buffer
	var claude claudeStream
	var preview copilotProgress
	total := 0
	for reader.Scan() {
		line := reader.Bytes()
		if !unbounded {
			total += len(line) + 1
			if total > streamLimit {
				diagnostic.Mark(InferenceReadLimit)
				return openAIChoice{}, errCopilotStream
			}
		}
		if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.Write(bytes.TrimPrefix(payload, []byte(" ")))
			continue
		}
		if len(line) != 0 || data.Len() == 0 {
			continue
		}
		arrived := time.Now()
		var envelope struct {
			Type string `json:"type"`
		}
		if !jsontext.Value(data.Bytes()).IsValid() || jsonv2.Unmarshal(data.Bytes(), &envelope) != nil {
			attempt.StreamFrame(arrived, "malformed", data.Len())
			diagnostic.Mark(InferenceMalformed)
			return openAIChoice{}, errCopilotStream
		}
		attempt.StreamFrame(arrived, envelope.Type, data.Len())
		if attempt != nil || generation.GenAIEnabled() {
			raw := c.frameUsage(envelope.Type, data.Bytes())
			attempt.Usage(raw)
			generation.GenAIStreamUsage(raw, c.endpoint == copilotMessagesPath)
		}
		generation.FirstEvent()
		switch envelope.Type {
		case "response.output_text.delta", "response.function_call_arguments.delta", "response.completed",
			"content_block_start", "content_block_delta":
			generation.CompletionStarted()
		}
		if c.endpoint == copilotMessagesPath {
			switch envelope.Type {
			case "message_stop":
				diagnostic.ObserveTerminal(envelope.Type)
			case "error":
				diagnostic.Mark(InferenceExplicitFailure)
			}
			choice, done, err := claude.consume(envelope.Type, data.Bytes())
			if done {
				switch claude.stop {
				case "end_turn", "tool_use", "max_tokens", "stop_sequence", "pause_turn", "refusal", "model_context_window_exceeded":
					attempt.UpstreamCompletion(arrived, "stop_reason", claude.stop)
				}
			}
			if done || err != nil {
				return choice, err
			}
		} else {
			switch envelope.Type {
			case "response.completed", "response.failed", "response.incomplete", "response.cancelled":
				diagnostic.ObserveTerminal(envelope.Type)
				if envelope.Type != "response.completed" {
					diagnostic.Mark(InferenceExplicitFailure)
				}
				return readCopilotResponse(data.Bytes(), c.token, envelope.Type, arrived, attempt, &preview)
			case "error":
				diagnostic.Mark(InferenceExplicitFailure)
				return openAIChoice{}, errCopilotStream
			default:
				if !unbounded {
					preview.Event(envelope.Type, data.Bytes(), preview.addSummary)
				}
			}
		}
		data.Reset()
	}
	switch err := reader.Err(); {
	case err != nil:
		diagnostic.ReadError(err)
	case !unbounded && limited.N == 0:
		// The scanner strips CR from CRLF, so the line lengths above can
		// undercount the bytes consumed before the local reader reached EOF.
		diagnostic.Mark(InferenceReadLimit)
	default:
		diagnostic.EndStream()
	}
	return openAIChoice{}, errCopilotStream
}

// frameUsage reads only the usage locations defined by the selected protocol,
// independently of frame debug logging.
func (c *copilotInference) frameUsage(event string, data []byte) json.RawMessage {
	// TODO: map any Copilot-specific extensions once their contract is verified.
	switch c.endpoint {
	case copilotResponsesPath:
		switch event {
		case "response.created", "response.in_progress", "response.completed", "response.failed", "response.incomplete", "response.cancelled":
			var frame struct {
				Response struct {
					Usage json.RawMessage `json:"usage"`
				} `json:"response"`
			}
			if json.Unmarshal(data, &frame) == nil {
				return frame.Response.Usage
			}
		}
	case copilotMessagesPath:
		switch event {
		case "message_start":
			var frame struct {
				Message struct {
					Usage json.RawMessage `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(data, &frame) == nil {
				return frame.Message.Usage
			}
		case "message_delta":
			var frame struct {
				Usage json.RawMessage `json:"usage"`
			}
			if json.Unmarshal(data, &frame) == nil {
				return frame.Usage
			}
		}
	}
	return nil
}

func copilotChoice(text string, calls []openAIToolCall) (openAIChoice, error) {
	var choice openAIChoice
	choice.Message.Role, choice.Message.Content = "assistant", text
	choice.FinishReason = json.RawMessage(`"stop"`)
	if len(calls) != 0 {
		choice.FinishReason = json.RawMessage(`"tool_calls"`)
		choice.Message.ToolCalls, _ = json.Marshal(calls)
	} else if strings.TrimSpace(text) == "" {
		return openAIChoice{}, errCopilotEmptyCompletion
	}
	return choice, nil
}

func copilotCall(id, name, args string) openAIToolCall {
	call := openAIToolCall{ID: id, Type: "function"}
	call.Function.Name, call.Function.Arguments = name, args
	return call
}

// Copilot reports one joined summary at completion. Preserve arrival order
// and deduplicate repeats of the same item and summary part across events.
type copilotSummaryKey struct {
	item  string
	index int
}

type copilotProgress struct {
	ResponsesPreview
	seen  map[copilotSummaryKey]bool
	parts []string
}

func (p *copilotProgress) addSummary(item string, index int, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	key := copilotSummaryKey{item, index}
	if p.seen[key] {
		return
	}
	if p.seen == nil {
		p.seen = make(map[copilotSummaryKey]bool)
	}
	p.seen[key] = true
	p.parts = append(p.parts, text)
}

func readCopilotResponse(data []byte, token, kind string, arrived time.Time, attempt *servicelog.InferenceAttempt, preview *copilotProgress) (openAIChoice, error) {
	var event struct {
		Response struct {
			Status string `json:"status"`
			Output []struct {
				Type      string          `json:"type"`
				Role      string          `json:"role"`
				Status    string          `json:"status"`
				ItemID    string          `json:"id"`
				ID        string          `json:"call_id"`
				Name      string          `json:"name"`
				Args      string          `json:"arguments"`
				Encrypted string          `json:"encrypted_content"`
				Summary   json.RawMessage `json:"summary"`
				Content   []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		} `json:"response"`
	}
	if jsonv2.Unmarshal(data, &event) != nil {
		return openAIChoice{}, errCopilotStream
	}
	switch status := event.Response.Status; status {
	case "completed", "failed", "incomplete", "cancelled":
		attempt.UpstreamCompletion(arrived, "response_status", status)
	}
	if kind != "response.completed" || event.Response.Status != "completed" {
		return openAIChoice{}, errCopilotStream
	}
	var text, summary strings.Builder
	var calls []openAIToolCall
	var reasoning []copilotObject
	for pos, item := range event.Response.Output {
		switch item.Type {
		case "reasoning":
			if item.Status == "" || item.Status == "completed" {
				for i, part := range item.Content {
					if part.Type == "reasoning_text" {
						preview.TextPart(item.ItemID, pos, i, part.Text, false)
					}
				}
				var parts []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if jsonv2.Unmarshal(item.Summary, &parts) == nil {
					for i, part := range parts {
						if part.Type == "summary_text" {
							preview.addSummary(ResponsesItemKey(item.ItemID, pos), i, part.Text)
						}
					}
				}
			}
			// Keep only opaque state produced by this turn for its own tool
			// rounds. Replay uses no Responses item IDs or stored response ID.
			if item.Encrypted != "" && (item.Status == "" || item.Status == "completed") {
				if strings.Contains(item.Encrypted, token) {
					return openAIChoice{}, errCopilotStream
				}
				reasoning = append(reasoning, copilotObject{"type": "reasoning", "summary": []string{}, "encrypted_content": item.Encrypted})
			}
		case "message":
			if item.Role != "assistant" || item.Status != "completed" {
				return openAIChoice{}, errCopilotStream
			}
			for _, part := range item.Content {
				if part.Type != "output_text" {
					return openAIChoice{}, errCopilotStream
				}
				text.WriteString(part.Text)
			}
		case "function_call":
			if item.Status != "" && item.Status != "completed" {
				return openAIChoice{}, errCopilotStream
			}
			calls = append(calls, copilotCall(item.ID, item.Name, item.Args))
		default:
			return openAIChoice{}, errCopilotStream
		}
	}
	choice, err := copilotChoice(text.String(), calls)
	choice.reasoningText = preview.Text()
	for _, part := range preview.parts {
		if strings.Contains(part, token) {
			continue
		}
		if summary.Len() != 0 {
			summary.WriteByte('\n')
		}
		summary.WriteString(part)
	}
	if !strings.Contains(summary.String(), token) {
		choice.publicSummary = summary.String()
	}
	if len(calls) > 0 {
		choice.copilotReasoning = reasoning
	}
	return choice, err
}

type claudeStream struct {
	started bool
	stop    string
	blocks  []*claudeBlock
}

type claudeBlock struct {
	Thinking string `json:"thinking"`
	preview  conversation.ReasoningLine
	Type     string          `json:"type"`
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Text     string          `json:"text"`
	Input    json.RawMessage `json:"input"`
	deltas   strings.Builder
	closed   bool
}

func (s *claudeStream) consume(typ string, data []byte) (openAIChoice, bool, error) {
	var event struct {
		Index   *int         `json:"index"`
		Block   *claudeBlock `json:"content_block"`
		Message struct {
			Role string `json:"role"`
		} `json:"message"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
			Partial  string `json:"partial_json"`
			Stop     string `json:"stop_reason"`
		} `json:"delta"`
	}
	if jsonv2.Unmarshal(data, &event) != nil {
		return openAIChoice{}, false, errCopilotStream
	}
	var block *claudeBlock
	if event.Index != nil && *event.Index >= 0 && *event.Index < len(s.blocks) {
		block = s.blocks[*event.Index]
	}
	switch typ {
	case "message_start":
		if s.started || event.Message.Role != "assistant" {
			return openAIChoice{}, false, errCopilotStream
		}
		s.started = true
	case "content_block_start":
		if !s.started || s.stop != "" || event.Index == nil || *event.Index != len(s.blocks) || event.Block == nil {
			return openAIChoice{}, false, errCopilotStream
		}
		if event.Block.Type == "thinking" {
			event.Block.preview.Append(event.Block.Thinking)
			event.Block.Thinking = ""
		}
		s.blocks = append(s.blocks, event.Block)
	case "content_block_delta":
		if block == nil || block.closed {
			return openAIChoice{}, false, errCopilotStream
		}
		switch {
		case block.Type == "text" && event.Delta.Type == "text_delta":
			block.deltas.WriteString(event.Delta.Text)
		case block.Type == "thinking" && event.Delta.Type == "thinking_delta":
			block.preview.Append(event.Delta.Thinking)
		case block.Type == "tool_use" && event.Delta.Type == "input_json_delta":
			block.deltas.WriteString(event.Delta.Partial)
		}
	case "content_block_stop":
		if block == nil || block.closed {
			return openAIChoice{}, false, errCopilotStream
		}
		block.closed = true
	case "message_delta":
		if !s.started {
			return openAIChoice{}, false, errCopilotStream
		}
		if event.Delta.Stop != "" {
			s.stop = event.Delta.Stop
		}
	case "message_stop":
		choice, err := s.finish()
		return choice, true, err
	case "error":
		return openAIChoice{}, false, errCopilotStream
	}
	return openAIChoice{}, false, nil
}

func (s *claudeStream) finish() (openAIChoice, error) {
	var preview string
	var text strings.Builder
	var calls []openAIToolCall
	for _, block := range s.blocks {
		if !block.closed {
			return openAIChoice{}, errCopilotStream
		}
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
			text.WriteString(block.deltas.String())
		case "tool_use":
			args := block.deltas.String()
			if args == "" {
				args = string(block.Input)
			}
			calls = append(calls, copilotCall(block.ID, block.Name, args))
		case "thinking":
			if preview == "" {
				preview = block.preview.String()
			}
		case "redacted_thinking":
			continue
		default:
			return openAIChoice{}, errCopilotStream
		}
	}
	if !s.started || (s.stop != "end_turn" && s.stop != "tool_use") || (s.stop == "tool_use") != (len(calls) != 0) {
		return openAIChoice{}, errCopilotStream
	}
	choice, err := copilotChoice(text.String(), calls)
	choice.reasoningText = preview
	return choice, err
}
