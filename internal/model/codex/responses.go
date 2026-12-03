package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/redact"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

var (
	ErrQuota       = errors.New("Codex usage is exhausted or not included in this plan")
	ErrRateLimited = errors.New("Codex is rate limited; try again later")
	ErrProtocol    = errors.New("invalid or incomplete Codex response")
)

const maxCodexRequestBytes = 2 << 20

// Model implements the Codex Responses transport without creating server-side
// conversation state. Provider reasoning items are retained for one turn only.
type Model struct {
	session          *Session
	inference        client
	name             string
	prompt           string
	tools            tools.ToolSet
	reasoningEffort  string
	compactionEffort bool
	imageBudget      model.ImageRequestBudget
}

func NewModel(session *Session, name, prompt, reasoningEffort string) (*Model, error) {
	if session == nil {
		return nil, errors.New("Codex OAuth session is required")
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("model.name is required")
	}
	reasoningEffort = strings.ToLower(strings.TrimSpace(reasoningEffort))
	switch reasoningEffort {
	case "", "none", "minimal", "low", "medium", "high", "xhigh":
	default:
		return nil, errors.New("model.reasoning_effort must be one of none, minimal, low, medium, high, xhigh, or unset")
	}
	// Reuse the transport and redirect policy without extending the OAuth timeout.
	inference := session.client
	httpClient := *inference.http
	httpClient.Timeout = 10 * time.Minute
	inference.http = &httpClient
	return &Model{session: session, inference: inference, name: name, prompt: prompt, reasoningEffort: reasoningEffort}, nil
}

// WithTools configures local function calling before the model is shared.
func (m *Model) WithTools(registry *tools.Registry) *Model {
	if registry != nil {
		m.tools = registry
	}
	return m
}

// WithImageRequestBudget configures the endpoint's image POST limit and logger.
func (m *Model) WithImageRequestBudget(budget model.ImageRequestBudget) *Model {
	m.imageBudget = budget
	return m
}

func (m *Model) Complete(ctx context.Context, messages []conversation.Message) (reply string, err error) {
	ctx, turn := tracing.StartTurn(ctx, "codex.complete", "")
	defer func() { turn.End(err) }()
	ctx, messageImages, err := conversation.TakeModelImages(ctx, messages)
	if err != nil {
		return "", err
	}
	if len(messageImages) != 0 {
		ctx = tracing.OmitVisionContent(ctx)
	}
	if len(messages) == 0 || messages[len(messages)-1].Role != "user" {
		return "", errors.New("Codex input must end with a user message")
	}
	var ids conversation.ToolCallIDs
	boundary, recoverPrefix := conversation.ModelPrefixRecovery(ctx, len(messages))
	input, imageParts, wireBoundary, err := encodeInput(messages, &ids, messageImages, boundary)
	if err != nil {
		return "", err
	}
	var retiredImages map[int][]vision.ModelImage
	originalMessages := messages
	replacePrefix := func(messages []conversation.Message) error {
		_, urls, err := conversation.TakeModelImages(ctx, messages)
		if err != nil {
			return err
		}
		prefix, wireImages, newBoundary, err := encodeInput(messages, &ids, urls, len(messages))
		if err != nil {
			return err
		}
		input = append(prefix, input[wireBoundary:]...)
		retiredImages = model.PrefixImages(imageParts, wireBoundary)
		imageParts = model.ReplaceImageIndexes(imageParts, wireImages, wireBoundary, newBoundary)
		if boundary < len(originalMessages) && originalMessages[boundary].ImageGroupID != "" {
			current := originalMessages[boundary]
			delete(imageParts, newBoundary)
			if conversation.ImageGroupInPrefix(messages, current) {
				input[newBoundary] = userInput(conversation.TelegramImageGroupReference(current))
			} else {
				parts := messageImages[boundary]
				input[newBoundary] = userInputWithImages(current.Content, parts, conversation.TelegramImageLabel(current))
				imageParts[newBoundary] = parts
			}
		}
		return nil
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
	reasoning := map[string]string{}
	if m.reasoningEffort != "" {
		reasoning["effort"] = m.reasoningEffort
	}
	// Do not stream partial reasoning from a visual request to Telegram before
	// the completed response has been validated.
	if len(imageParts) == 0 && conversation.HasReasoningSummarySink(ctx) {
		reasoning["summary"] = "auto"
	}
	if len(reasoning) != 0 {
		req["reasoning"] = reasoning
	}
	known := map[string]bool{}
	turnTools := tools.ForTurn(ctx, m.tools)
	if turnTools != nil {
		defs := turnTools.Definitions()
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
	encode := func() ([]byte, error) {
		req["input"] = input
		return m.encodeInference(req, "model.complete", input, imageParts)
	}
	firstRequest := true
	for {
		prompt, err := tools.WithSkillCatalog(m.prompt, m.tools, known["load_skill"])
		if err != nil {
			return "", err
		}
		req["instructions"] = prompt
		body, err := conversation.PrepareModelRequest(ctx, func() int {
			if len(imageParts) != 0 {
				return m.imageBudget.Limit()
			}
			return maxCodexRequestBytes
		}, appendFollowUps, func() ([]byte, error) {
			return model.EncodeWithPrefixRecovery(encode, &recoverPrefix, replacePrefix)
		})
		if err != nil {
			return "", err
		}
		var followUps []string
		options := responseOptions{imageCount: model.ImagePartCount(imageParts)}
		if reasoning["summary"] != "" {
			options.reportSummary = func(text string) { conversation.ReportReasoningSummary(ctx, text) }
		}
		var calls []responseItem
		completed, err := m.completeRound(ctx, body, options, func(completed completion) error {
			for _, byIndex := range [...]map[int][]vision.ModelImage{imageParts, retiredImages} {
				for _, urls := range byIndex {
					for _, url := range urls {
						if err := completed.rejectImageEcho(url.DataURL()); err != nil {
							return err
						}
					}
				}
			}
			var err error
			followUps, err = conversation.TakeFollowUps(ctx)
			if err != nil || len(followUps) != 0 {
				return err
			}
			calls = completed.calls()
			return validateCalls(calls, known, seen)
		})
		// A validation checkpoint may fail to save input as the context ends.
		if errors.Is(err, conversation.ErrHistory) {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if firstRequest {
			firstRequest = false
			var rejected *summaryParameterError
			if errors.As(err, &rejected) {
				// Fall back only on an explicit pre-stream validation error
				// on the first request. Poll again before the fallback request.
				delete(reasoning, "summary")
				if len(reasoning) == 0 {
					delete(req, "reasoning")
				}
				continue
			}
		}
		if err != nil {
			return "", err
		}
		if len(followUps) != 0 {
			appendFollowUps(followUps)
			// Discard the outdated completion and continue on the same turn.
			continue
		}
		if len(calls) == 0 {
			text := completed.text
			if final := completed.finalAssistantText(); final != "" {
				text = strings.TrimSuffix(text, final) + conversation.FilterFinalReply(ctx, final)
			}
			return strings.TrimSpace(text), nil
		}
		record, err := conversation.RecordToolRound(ctx, completed.text, codexHistoryCalls(calls))
		if err != nil {
			return "", err
		}
		// Keep the provider's continuation items in memory and pair outputs by call_id.
		wireIDs := make([]string, 0, len(calls))
		for _, item := range completed.output {
			switch item.Type {
			case "function_call":
				item.CallID = ids.Add(item.CallID)
				wireIDs = append(wireIDs, item.CallID)
				input = append(input, item)
			case "reasoning", "message":
				input = append(input, item)
			}
		}
		terminalIndex := slices.IndexFunc(calls, func(call responseItem) bool {
			return turnTools.IsTerminal(call.Name)
		})
		var skippedForTerminal string
		if terminalIndex >= 0 {
			skippedForTerminal = tools.SkipTerminalPeers(calls[terminalIndex].Name)
		}
		var terminal *tools.TerminalReply
		var retrieved []*tools.RetrievedImage
		for i, call := range calls {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			output := skippedForTerminal
			var result tools.TurnResult
			if terminalIndex < 0 || i == terminalIndex {
				output = `{"error":"tool call not executed due to a newer user message"}`
				if len(followUps) == 0 {
					followUps, err = conversation.TakeFollowUps(ctx)
					if err != nil {
						return "", err
					}
				}
				if len(followUps) == 0 {
					result = turnTools.Execute(ctx, call.Name, *call.Arguments)
					output, terminal = result.Output, result.Terminal
				}
			}
			if err := record(i, output); err != nil {
				return "", err
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if result.Err != nil {
				return "", result.Err
			}
			if result.Image != nil {
				retrieved = append(retrieved, result.Image)
			}
			input = append(input, functionOutput(wireIDs[i], output))
		}
		if terminal != nil {
			return terminal.Text, nil
		}
		// Pair every call with its text result before adding image input.
		for _, image := range retrieved {
			urls := []vision.ModelImage{image.Image.ForModel()}
			imageParts[len(input)] = urls
			input = append(input, userInputWithImages(image.Label(), urls))
		}
		if len(retrieved) != 0 {
			ctx = tracing.OmitVisionContent(ctx)
			delete(reasoning, "summary")
			if len(reasoning) == 0 {
				delete(req, "reasoning")
			}
		}
		appendFollowUps(followUps)
	}
}

func codexHistoryCalls(calls []responseItem) []conversation.ToolCall {
	history := make([]conversation.ToolCall, len(calls))
	for i, call := range calls {
		history[i] = conversation.ToolCall{ID: call.CallID, Name: call.Name, Arguments: *call.Arguments}
	}
	return history
}

func validateCalls(calls []responseItem, known, seen map[string]bool) error {
	if len(calls) != 0 && len(known) == 0 {
		return toolCallsDisabled
	}
	for _, call := range calls {
		if strings.TrimSpace(call.CallID) == "" || len(call.CallID) > 256 || strings.TrimSpace(call.Name) == "" ||
			call.Arguments == nil || !strings.HasPrefix(strings.TrimSpace(*call.Arguments), "{") ||
			!json.Valid([]byte(*call.Arguments)) || (call.Status != "" && call.Status != "completed") {
			return toolCallInvalid
		}
		if seen[call.CallID] {
			return toolCallDuplicate
		}
		if !known[call.Name] {
			return toolUnavailable
		}
		seen[call.CallID] = true
	}
	return nil
}

var errCodexRequestTooLarge = errors.New("Codex request exceeds size limit")

// imageEstimateModel selects a provisional profile for local Codex image budgets.
func imageEstimateModel(name string) string {
	switch name {
	case "gpt-6.1-terra":
		return "gpt-5.6-terra"
	case "gpt-6.1-sol", "gpt-6-sol":
		return "gpt-5.6-sol"
	case "gpt-6-luna":
		return "gpt-5.6-luna"
	default:
		return name
	}
}

func (m *Model) encodeInference(req map[string]any, operation string, input []any, parts map[int][]vision.ModelImage) ([]byte, error) {
	if len(parts) != 0 {
		textRequest := maps.Clone(req)
		textInput := slices.Clone(input)
		for i, item := range textInput {
			switch item := item.(type) {
			case inputItem:
				if len(parts[i]) != 0 {
					item.Content = slices.Clone(item.Content)
					for j, content := range item.Content {
						if content["type"] == "input_image" {
							part := maps.Clone(content)
							part["image_url"] = ""
							item.Content[j] = part
						}
					}
					textInput[i] = item
				}
			case responseItem:
				// The opaque encrypted reasoning state is carried unchanged
				// on the wire, but cannot be estimated as natural-language text.
				if item.Type == "reasoning" {
					item.EncryptedContent = ""
					textInput[i] = item
				}
			}
		}
		textRequest["input"] = textInput
		if err := m.imageBudget.CheckImageTokens(imageEstimateModel(m.name), operation, parts, textRequest); err != nil {
			return nil, err
		}
	}
	return m.encodeRequest(req, len(parts) != 0)
}

func (m *Model) encodeRequest(req map[string]any, hasImages bool) ([]byte, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, errors.New("encode Codex request")
	}
	if hasImages {
		if err := m.imageBudget.Check(len(b)); err != nil {
			return nil, err
		}
	} else if len(b) > maxCodexRequestBytes {
		return nil, errCodexRequestTooLarge
	}
	return b, nil
}

func (m *Model) completeRound(ctx context.Context, b []byte, options responseOptions, validate func(completion) error) (result completion, err error) {
	cred, err := m.session.credentials(ctx)
	if err != nil {
		return completion{}, err
	}
	if err := ctx.Err(); err != nil {
		return completion{}, err
	}
	operation := "model.complete"
	if options.compaction {
		operation = "model.compaction"
	}
	if options.operation != "" {
		operation = options.operation
	}
	generation := tracing.StartGeneration(ctx, "codex-oauth", operation, m.name, b, cred.Access, cred.Refresh, cred.Account)
	options.generation = generation
	options.scrubError = func(text string) string {
		return redact.Text(redact.WithSecrets(ctx, cred.Access, cred.Refresh, cred.Account, m.inference.endpoints.responses), text)
	}
	phase := "request"
	defer func() {
		if generation == nil {
			return
		}
		if err == nil {
			phase = ""
		} else {
			generation.Interrupted(err)
			generation.Interrupted(ctx.Err())
		}
		reason := ProtocolReason(err)
		var summary *summaryParameterError
		switch {
		case errors.Is(err, sseEventSizeLimit), errors.Is(err, sseTextSizeLimit), errors.Is(err, sseStreamSizeLimit):
			generation.LoseOutput("upstream_stream_limit")
		case errors.As(err, &summary):
			reason = "reasoning_summary_rejected"
		case errors.Is(err, ErrRateLimited):
			reason = "rate_limited"
		case errors.Is(err, ErrQuota):
			reason = "quota"
		case errors.Is(err, ErrLoginRequired):
			reason = "login_required"
		}
		generation.End(phase, reason)
	}()
	c := m.inference
	if err := ctx.Err(); err != nil {
		return completion{}, err
	}
	m.imageBudget.WarnOutbound(operation, len(b), options.imageCount)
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
	generation.HTTPStatus(resp.StatusCode)
	phase = "stream"
	if resp.StatusCode != http.StatusOK {
		phase = "http_status"
	}
	result, err = readResponse(resp, options)
	if err != nil {
		return completion{}, err
	}
	phase = "validate_response"
	if err := ctx.Err(); err != nil {
		return completion{}, err
	}
	return result, validate(result)
}

type inputItem struct {
	Type    string           `json:"type"`
	Role    string           `json:"role"`
	Status  string           `json:"status,omitempty"`
	Content []map[string]any `json:"content"`
}

func encodeInput(messages []conversation.Message, ids *conversation.ToolCallIDs, imageParts map[int][]vision.ModelImage, boundary int) ([]any, map[int][]vision.ModelImage, int, error) {
	wireImages := make(map[int][]vision.ModelImage)
	wireBoundary := 0
	out := make([]any, 0, len(messages))
	for index, msg := range messages {
		if index == boundary {
			wireBoundary = len(out)
		}
		if msg.ToolRound != nil {
			if msg.Content != "" {
				out = append(out, assistantInput(msg.Content))
			}
			outputs := make([]any, 0, len(msg.ToolRound.Calls))
			for _, call := range msg.ToolRound.Calls {
				id := ids.Add(call.ID)
				out = append(out, responseItem{Type: "function_call", Status: "completed", CallID: id, Name: call.Name, Arguments: &call.Arguments})
				outputs = append(outputs, functionOutput(id, call.HistoryResult()))
			}
			out = append(out, outputs...)
			continue
		}
		switch msg.Role {
		case "user":
			urls := imageParts[index]
			if len(urls) != 0 {
				if conversation.ImageGroupInPrefix(messages[:index], msg) {
					out = append(out, userInput(conversation.TelegramImageGroupReference(msg)))
					continue
				}
				wireImages[len(out)] = urls
			}
			out = append(out, userInputWithImages(msg.Content, urls, conversation.TelegramImageLabel(msg)))
		case "assistant":
			out = append(out, assistantInput(msg.Content))
		default:
			return nil, nil, 0, errors.New("Codex input contains an unsupported role")
		}
	}
	if boundary == len(messages) {
		wireBoundary = len(out)
	}
	return out, wireImages, wireBoundary, nil
}

func assistantInput(text string) inputItem {
	return inputItem{
		Type: "message", Role: "assistant", Status: "completed",
		Content: []map[string]any{{"type": "output_text", "text": text, "annotations": []any{}}},
	}
}

func functionOutput(id, output string) map[string]string {
	return map[string]string{"type": "function_call_output", "call_id": id, "output": output}
}

func userInput(text string) inputItem {
	return inputItem{Type: "message", Role: "user", Content: []map[string]any{{"type": "input_text", "text": text}}}
}

func userInputWithImages(text string, urls []vision.ModelImage, labels ...string) inputItem {
	item := userInput(text)
	if len(urls) != 0 && text == "" {
		item.Content = nil
	}
	for _, label := range labels {
		if label != "" {
			item.Content = append(item.Content, map[string]any{"type": "input_text", "text": label})
		}
	}
	for _, url := range urls {
		item.Content = append(item.Content, map[string]any{"type": "input_image", "image_url": url.DataURL(), "detail": "auto"})
	}
	return item
}

// responseItem keeps fields needed for a stateless continuation. In
// particular, encrypted reasoning is opaque and is never used as tool input.
type responseItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id,omitempty"`
	Role             string          `json:"role,omitempty"`
	Phase            string          `json:"phase,omitempty"`
	Status           string          `json:"status,omitempty"`
	CallID           string          `json:"call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
	Arguments        *string         `json:"arguments,omitempty"`
	Summary          json.RawMessage `json:"summary,omitempty"`
	EncryptedContent string          `json:"encrypted_content,omitempty"`
	Content          json.RawMessage `json:"content,omitempty"`
}

type completion struct {
	text      string
	output    []responseItem
	completed bool
}

func (c completion) rejectImageEcho(url string) error {
	if err := vision.RejectEcho(url, c.text); err != nil {
		return err
	}
	for _, item := range c.output {
		if err := vision.RejectEcho(url, item.Type, item.ID, item.Status, item.Role, item.Phase, item.CallID, item.Name, item.EncryptedContent); err != nil {
			return err
		}
		for _, raw := range []json.RawMessage{item.Content, item.Summary} {
			if err := vision.RejectJSONEcho(url, string(raw)); err != nil {
				return err
			}
		}
		if item.Arguments != nil {
			if err := vision.RejectJSONEcho(url, *item.Arguments); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c completion) finalAssistantText() string {
	if !c.completed {
		return ""
	}
	// Text assembled from deltas has no final message role. A completed
	// tool, refusal, or other non-text item cannot supply a trailer.
	if text, err := completedText(c.output, true); err != nil || text != c.text {
		return ""
	}
	for i := len(c.output) - 1; i >= 0; i-- {
		item := c.output[i]
		if item.Type != "message" {
			continue
		}
		if item.Phase != "" && item.Phase != "final_answer" {
			return ""
		}
		text, err := completedText(c.output[i:i+1], true)
		if err == nil {
			return text
		}
		return ""
	}
	return ""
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

type streamEvent struct {
	Type     string
	Delta    string
	Code     string
	Message  string
	Error    model.InferenceError
	Response struct {
		Status            string
		Error             model.InferenceError
		Output            []responseItem
		IncompleteDetails struct{ Reason string } `json:"incomplete_details"`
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

func (ev streamEvent) contextOverflow() bool {
	return model.IsContextOverflow(ev.Code, ev.Error.Code, ev.Error.Type,
		ev.Response.Error.Code, ev.Response.Error.Type, ev.Response.IncompleteDetails.Reason)
}

// summaryParameterError is internal retry metadata and retains the normal HTTP error text.
type summaryParameterError struct{ status int }

func (e *summaryParameterError) Error() string {
	return fmt.Sprintf("Codex inference HTTP %d", e.status)
}

type responseOptions struct {
	imageCount    int
	operation     string
	reportSummary func(string)
	compaction    bool
	generation    *tracing.Generation
	scrubError    func(string) string
}

var upstreamCode = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)

// streamFailure exposes only structured diagnostics from a valid event.
func (o responseOptions) streamFailure(cause error, diagnostic model.InferenceError, data string) error {
	if !jsontext.Value(data).IsValid() {
		return cause
	}
	code := diagnostic.Code
	if code == "" {
		code = diagnostic.Type
	}
	if !upstreamCode.MatchString(code) {
		code = ""
	}
	text := strings.TrimSpace(diagnostic.Message)
	if code != "" {
		if text != "" {
			text = code + ": " + text
		} else {
			text = code
		}
	}
	if text == "" {
		return cause
	}
	if o.scrubError != nil {
		text = o.scrubError(text)
	} else {
		text = redact.Text(context.Background(), text)
	}
	return fmt.Errorf("%w: %s", cause, text)
}

func readResponse(resp *http.Response, options responseOptions) (completion, error) {
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK {
		tooLarge := options.compaction && resp.StatusCode == http.StatusRequestEntityTooLarge
		if tooLarge && options.generation == nil {
			return completion{}, fmt.Errorf("%w (HTTP %d)", conversation.ErrCompactionInputTooLarge, resp.StatusCode)
		}
		var payload struct{ Error model.InferenceError }
		var recorded bytes.Buffer
		var body io.Reader = resp.Body
		if options.generation.CapturesOutput() {
			body = io.TeeReader(body, &recorded)
		}
		checkImageRefusal := options.imageCount != 0 && model.IsImageRefusalStatus(resp.StatusCode)
		var raw json.RawMessage
		var decodeErr error
		if checkImageRefusal {
			decodeErr = decodeJSONBody(body, &raw)
			if decodeErr == nil {
				decodeErr = json.Unmarshal(raw, &payload)
			}
		} else {
			decodeErr = decodeJSONBody(body, &payload)
		}
		options.generation.Interrupted(decodeErr)
		if recorded.Len() > maxJSONResponseBytes {
			options.generation.LoseOutput("upstream_body_limit")
		} else {
			options.generation.Output(recorded.Bytes())
		}
		if tooLarge || (options.compaction && decodeErr == nil && model.IsContextOverflow(payload.Error.Code, payload.Error.Type)) {
			return completion{}, fmt.Errorf("%w (HTTP %d)", conversation.ErrCompactionInputTooLarge, resp.StatusCode)
		}
		if e := classifyError(resp.StatusCode, payload.Error.Code, payload.Error.Type); e != nil {
			return completion{}, fmt.Errorf("%w (HTTP %d)", e, resp.StatusCode)
		}
		if checkImageRefusal && decodeErr == nil && jsontext.Value(raw).IsValid() && payload.Error.RefusesImageInput() {
			return completion{}, &model.ImageInputUnsupportedError{Summary: options.compaction}
		}
		if options.reportSummary != nil && mt != "text/event-stream" && decodeErr == nil && payload.Error.Param == "reasoning.summary" &&
			(resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) {
			return completion{}, &summaryParameterError{status: resp.StatusCode}
		}
		return completion{}, fmt.Errorf("Codex inference HTTP %d", resp.StatusCode)
	}
	if mt == "text/event-stream" {
		return readCompletion(resp.Body, options)
	}
	// Accept a rewritten content type only if the body starts with SSE framing.
	body := bufio.NewReader(resp.Body)
	b, err := body.Peek(8)
	options.generation.Interrupted(err)
	if bytes.HasPrefix(b, []byte("data:")) || bytes.HasPrefix(b, []byte("event:")) || bytes.HasPrefix(b, []byte(":")) {
		return readCompletion(body, options)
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

func readCompletion(body io.Reader, options responseOptions) (completion, error) {
	summaries := summaryRound{report: options.reportSummary}
	capture := newStreamCapture(options.generation)
	defer capture.finish()
	limited := &io.LimitedReader{R: body, N: 8 << 20}
	s := bufio.NewScanner(limited)
	s.Buffer(make([]byte, 8192), 512<<10)
	var frame, deltas strings.Builder
	refused := false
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
		options.generation.FirstEvent()
		if data == "[DONE]" {
			continue
		}
		var ev streamEvent
		if json.Unmarshal([]byte(data), &ev) != nil || ev.Type == "" {
			return completion{}, sseInvalidEvent
		}
		capture.event(ev.Type, data)
		if options.compaction && hasNonTextOutput(ev.Type, data) {
			return completion{}, sseNonTextCompaction
		}
		switch ev.Type {
		case "response.refusal.delta", "response.refusal.done":
			refused = true
		case "response.output_text.delta":
			deltas.WriteString(ev.Delta)
			if deltas.Len() > 128<<10 {
				return completion{}, sseTextSizeLimit
			}
		case "response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
			summaries.readDoneEvent(ev.Type, data)
		case "response.completed", "response.done":
			if ev.Response.Status != "completed" && (options.compaction || ev.Response.Status != "") {
				diagnostic := ev.Response.Error
				if options.compaction && ev.contextOverflow() {
					return completion{}, options.streamFailure(conversation.ErrCompactionInputTooLarge, diagnostic, data)
				}
				if e := classifyError(0, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
					return completion{}, options.streamFailure(e, diagnostic, data)
				}
				if options.imageCount != 0 && ev.Response.Status == "failed" && jsontext.Value(data).IsValid() && ev.Response.Error.RefusesImageInput() {
					return completion{}, options.streamFailure(&model.ImageInputUnsupportedError{Summary: options.compaction}, diagnostic, data)
				}
				return completion{}, options.streamFailure(sseTerminalStatus, diagnostic, data)
			}
			result := completion{
				output:    ev.Response.Output,
				completed: ev.Response.Status == "completed" && !refused && jsontext.Value(data).IsValid(),
			}
			text, err := completedText(result.output, options.compaction)
			if err != nil {
				return completion{}, err
			}
			result.text = text
			if strings.TrimSpace(result.text) == "" && !options.compaction && deltas.Len() != 0 {
				result.text = deltas.String()
			}
			if strings.TrimSpace(result.text) == "" && len(result.calls()) == 0 {
				return completion{}, sseEmptyCompletion
			}
			summaries.readCompletedOutput(result.output)
			return result, nil
		case "response.failed", "response.incomplete", "response.cancelled", "error":
			diagnostic := ev.Response.Error
			if ev.Type == "error" || diagnostic == (model.InferenceError{}) {
				diagnostic = ev.Error
			}
			if diagnostic.Code == "" {
				diagnostic.Code = ev.Code
			}
			if diagnostic.Message == "" {
				diagnostic.Message = ev.Message
			}
			if options.compaction && ev.contextOverflow() {
				return completion{}, options.streamFailure(conversation.ErrCompactionInputTooLarge, diagnostic, data)
			}
			if e := classifyError(0, ev.Code, ev.Error.Code, ev.Error.Type, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
				return completion{}, options.streamFailure(e, diagnostic, data)
			}
			if options.imageCount != 0 && jsontext.Value(data).IsValid() {
				switch ev.Type {
				case "response.failed":
					if ev.Response.Error.RefusesImageInput() {
						return completion{}, options.streamFailure(&model.ImageInputUnsupportedError{Summary: options.compaction}, diagnostic, data)
					}
				case "error":
					refusal := ev.Error
					if refusal == (model.InferenceError{}) {
						refusal = model.InferenceError{Code: ev.Code, Message: ev.Message}
					}
					if refusal.RefusesImageInput() {
						return completion{}, options.streamFailure(&model.ImageInputUnsupportedError{Summary: options.compaction}, diagnostic, data)
					}
				}
			}
			switch ev.Type {
			case "response.failed":
				return completion{}, options.streamFailure(sseResponseFailed, diagnostic, data)
			case "response.incomplete":
				return completion{}, options.streamFailure(sseResponseIncomplete, diagnostic, data)
			case "response.cancelled":
				return completion{}, options.streamFailure(sseResponseCancelled, diagnostic, data)
			default:
				return completion{}, options.streamFailure(sseErrorEvent, diagnostic, data)
			}
		}
	}
	if capture != nil && frame.Len() != 0 {
		// Preserve a final complete JSON value if the SSE delimiter was lost.
		// Only the ordinary parser can accept a terminal event as success.
		var tail struct{ Type string }
		if json.Unmarshal([]byte(frame.String()), &tail) == nil && tail.Type != "" {
			options.generation.FirstEvent()
			capture.event(tail.Type, frame.String())
		}
	}
	if err := s.Err(); err != nil {
		options.generation.Interrupted(err)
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

func completedText(output []responseItem, compaction bool) (string, error) {
	var text strings.Builder
	for _, item := range output {
		if compaction && item.Status != "" && item.Status != "completed" {
			return "", sseTerminalStatus
		}
		if item.Type != "message" {
			if compaction && item.Type != "reasoning" {
				return "", sseNonTextCompaction
			}
			continue
		}
		if compaction && item.Role != "assistant" {
			return "", sseNonTextCompaction
		}
		var parts []struct{ Type, Text string }
		if len(item.Content) > 0 && json.Unmarshal(item.Content, &parts) != nil {
			return "", sseInvalidContent
		}
		for _, part := range parts {
			if part.Type == "output_text" {
				text.WriteString(part.Text)
			} else if compaction {
				return "", sseNonTextCompaction
			}
		}
	}
	return text.String(), nil
}
