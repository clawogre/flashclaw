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
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/model"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/texttokens"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
	"flashclaw/internal/vision"
)

var (
	ErrQuota       = errors.New("usage exhausted or unavailable on this Codex plan")
	ErrRateLimited = errors.New("rate limited by Codex; try again later")
	ErrProtocol    = errors.New("invalid or incomplete Codex response")
)

// Model implements Responses inference with explicit conversation input.
type Model struct {
	circuit         *model.InferenceCircuit
	session         *Session
	endpoint        *responsesEndpoint
	inference       client
	name            string
	prompt          string
	tools           tools.ToolSet
	reasoningEffort string
	imageBudget     model.ImageRequestBudget
}

func localInferenceRequestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, model.InferenceRequestTimeout)
}

func NewModel(session *Session, name, prompt, reasoningEffort string) (*Model, error) {
	if session == nil {
		return nil, errors.New("missing Codex OAuth session")
	}
	m, err := newResponsesModel(name, prompt, reasoningEffort)
	if err != nil {
		return nil, err
	}
	// Reuse the transport and redirect policy without extending the OAuth timeout.
	m.session = session
	m.inference = session.client
	httpClient := *m.inference.http
	httpClient.Timeout = model.InferenceRequestTimeout
	m.inference.http = &httpClient
	return m, nil
}

func newResponsesModel(name, prompt, reasoningEffort string) (*Model, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("model ID is required")
	}
	if reasoningEffort == "default" {
		reasoningEffort = ""
	}
	return &Model{name: name, prompt: prompt, reasoningEffort: reasoningEffort}, nil
}

func (m *Model) provider() string {
	if m.endpoint != nil {
		return m.endpoint.backend
	}
	return "codex-oauth"
}

func (m *Model) traceTurn(operation string) string {
	if m.endpoint != nil {
		return m.endpoint.backend + "." + operation
	}
	return "codex." + operation
}

// TextCounter returns the default encoding for Codex OAuth requests.
func (m *Model) TextCounter() texttokens.Counter {
	return texttokens.Default()
}

// WithTools configures local function calling before the model is shared.
func (m *Model) WithTools(registry *tools.Registry) *Model {
	if registry != nil {
		m.tools = registry
	}
	return m
}

// ChatTokenBudget returns the configured local chat threshold.
func (m *Model) ChatTokenBudget() int64 { return m.imageBudget.ChatTokenBudget }

// WithImageRequestBudget configures local image request admission.
func (m *Model) WithImageRequestBudget(budget model.ImageRequestBudget) *Model {
	m.imageBudget = budget
	return m
}

// WithInferenceCircuit binds the service-wide gate before the model is shared.
func (m *Model) WithInferenceCircuit(circuit *model.InferenceCircuit) *Model {
	m.circuit = circuit
	return m
}

func (m *Model) Complete(ctx context.Context, messages []conversation.Message) (reply string, err error) {
	defer func() { err = conversation.WorkInterruption(ctx, err) }()
	inference := m.circuit.Sequence()
	defer func() { err = inference.Finish(ctx, err) }()
	if err := inference.Begin(ctx); err != nil {
		return "", err
	}
	ctx, turn := tracing.StartTurn(ctx, m.traceTurn("complete"), "")
	defer func() { turn.End(err) }()
	messageImages, err := conversation.TakeModelImages(ctx, messages)
	if err != nil {
		return "", err
	}
	deferredTicker := conversation.HasTickerFirstRequestGate(ctx)
	if !deferredTicker {
		if len(messages) == 0 {
			return "", errors.New("expected Codex input")
		}
		current := messages[len(messages)-1]
		if current.Role != "user" && current.Role != "system" {
			return "", errors.New("expected Codex input to end with a user message or restart event")
		}
	}
	boundary, recoverPrefix := conversation.ModelPrefixRecovery(ctx, len(messages))
	var ids conversation.ToolCallIDs
	input, imageParts, wireBoundary, err := encodeInput(messages, &ids, messageImages, boundary, conversation.ActiveRestartEvent(ctx))
	if err != nil {
		return "", err
	}
	originalMessages := messages
	replacePrefix := func(messages []conversation.Message) error {
		urls, err := conversation.TakeModelImages(ctx, messages)
		if err != nil {
			return err
		}
		prefix, wireImages, newBoundary, err := encodeInput(messages, &ids, urls, len(messages), "")
		if err != nil {
			return err
		}
		input = append(prefix, input[wireBoundary:]...)
		imageParts = model.ReplaceImageIndexes(imageParts, wireImages, wireBoundary, newBoundary)
		if boundary < len(originalMessages) && originalMessages[boundary].ImageGroupID != "" {
			current := originalMessages[boundary]
			delete(imageParts, newBoundary)
			if conversation.ImageGroupInPrefix(messages, current) {
				input[newBoundary] = userInput(conversation.TelegramImageGroupReference(current))
			} else {
				parts := messageImages[boundary]
				input[newBoundary] = userInputWithImages(current.Content, parts, conversation.ImageReferenceLabel(current))
				imageParts[newBoundary] = parts
			}
		}
		wireBoundary = newBoundary
		return nil
	}
	appendFollowUps := func(batch []conversation.Message) error {
		parts, err := conversation.TakeModelImages(ctx, batch)
		if err != nil {
			return err
		}
		for i, message := range batch {
			if images := parts[i]; len(images) != 0 {
				if imageParts == nil {
					imageParts = make(map[int][]vision.ModelImage)
				}
				imageParts[len(input)] = images
				input = append(input, userInputWithImages(message.Content, images, conversation.ImageReferenceLabel(message)))
			} else {
				input = append(input, userInput(message.Content))
			}
		}
		return nil
	}

	var routing *turnRouting
	var shellDisabled bool
	req := map[string]any{"model": m.name, "stream": true, "instructions": m.prompt}
	if m.endpoint == nil {
		sessionID, resolveErr := conversation.SessionID(ctx)
		if resolveErr != nil {
			shellDisabled = resolveErr != conversation.ErrNoSessionIDScope
			sessionID = generatedid.New(generatedid.Session)
		}
		routing = &turnRouting{sessionID: sessionID}
		req["prompt_cache_key"] = sessionID
		req["store"] = false
		req["text"] = map[string]string{"verbosity": "low"}
		req["include"] = []string{"reasoning.encrypted_content"}
	}
	if m.endpoint != nil && m.endpoint.backend == arkPlanBackend {
		req["store"] = false
	}
	reasoning := map[string]string{}
	if m.reasoningEffort != "" {
		reasoning["effort"] = m.reasoningEffort
	}
	if (m.endpoint == nil || m.endpoint.backend == arkPlanBackend || m.endpoint.backend == aProxyBackend) && conversation.HasReasoningSummarySink(ctx) {
		reasoning["summary"] = "auto"
	}
	if len(reasoning) != 0 {
		req["reasoning"] = reasoning
	}
	known := map[string]bool{}
	turnTools := tools.ForTurn(ctx, m.tools)
	if shellDisabled && !conversation.IsIncognito(ctx) {
		turnTools = turnTools.WithoutShell(ctx)
		// Return a tool error if the provider sends a shell call anyway.
		known[tools.ExecCommandName] = true
	}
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
			if m.endpoint != nil {
				req["tool_choice"] = "auto"
			}
		}
	}
	seen := map[string]bool{}
	encode := func() ([]byte, error) {
		req["input"] = input
		return m.encodeRequest(req, len(imageParts) != 0)
	}
	requestLogCtx := servicelog.WithRequest(ctx)
	for ctx.Err() == nil {
		if err := inference.Begin(ctx); err != nil {
			return "", err
		}
		prompt, err := turnTools.WithSkillCatalog(conversation.SystemPrompt(ctx, m.prompt))
		if err != nil {
			return "", err
		}
		req["instructions"] = prompt
		recoverRoom := func(serialize func() ([]byte, error)) ([]byte, error) {
			return model.EncodeWithPrefixRecovery(ctx, serialize, &recoverPrefix, replacePrefix)
		}
		requestCtx := conversation.WithTickerRequestProbe(ctx, func(text string) error {
			candidate := append(input, userInput(text))
			request := maps.Clone(req)
			request["input"] = candidate
			_, err := m.encodeRequest(request, len(imageParts) != 0)
			if model.IsLocalImageOverflow(err) || errors.Is(err, model.ErrChatRequestTooLarge) {
				return conversation.TickerRequestOverBudget(err)
			}
			return err
		})
		requestCtx = conversation.WithPrefixEditor(requestCtx, replacePrefix)
		body, err := conversation.PrepareModelRequestWithMessages(requestCtx, m.imageBudget.Limit, appendFollowUps, func() ([]byte, error) {
			return recoverRoom(encode)
		}, encode, recoverRoom)
		if err != nil {
			return "", err
		}
		options := responseOptions{routing: routing, imageCount: model.ImagePartCount(imageParts)}
		if conversation.HasReasoningSummarySink(ctx) {
			options.reportSummary = func(text string) { conversation.ReportReasoningSummary(ctx, text) }
			options.reportPublicSummary = func(text string, ref servicelog.PublicSummary) { conversation.ReportPublicSummary(ctx, text, ref) }
		}
		var calls []responseItem
		completed, err := m.completeRound(inference.Transport(conversation.InputTransport(requestLogCtx)), body, options, func(completed completion) error {
			calls = completed.calls()
			if len(calls) != 0 {
				for _, item := range completed.output {
					if item.Type == "message" && (item.Role == "system" || item.Role == "developer") {
						return fmt.Errorf("%w: unsupported message role in tool continuation", ErrProtocol)
					}
				}
			}
			return validateCalls(calls, known, seen)
		})
		if ended := ctx.Err(); ended != nil && (!conversation.IsShutdown(ctx) || err != nil ||
			len(calls) != 0 || completed.finalAssistantText() == "") {
			return "", inference.FinishInterrupted(ctx, err, ended)
		}
		err = inference.Finish(ctx, err)
		if inference.Retry(ctx, err) {
			continue
		}
		if err != nil {
			return "", err
		}
		requestLogCtx = servicelog.WithRequest(ctx)
		if len(calls) == 0 {
			text := completed.text
			if final := completed.finalAssistantText(); final != "" {
				conversation.MarkValidatedFinal(ctx)
				text = conversation.FilterFinalReplyParts(ctx, strings.TrimSuffix(text, final), final)
			} else {
				text = conversation.FilterFinalReplyParts(ctx, text, "")
			}
			return conversation.NormalizeReplyWhitespace(ctx, text), nil
		}
		// Keep the provider's continuation items in memory and pair outputs by call_id.
		wireIDs := make([]string, 0, len(calls))
		for _, item := range completed.output {
			switch item.Type {
			case "function_call":
				item.CallID = ids.Add(item.CallID)
				if m.endpoint != nil {
					item = responseItem{Type: item.Type, CallID: item.CallID, Name: item.Name, Arguments: item.Arguments, Status: item.Status}
				}
				wireIDs = append(wireIDs, item.CallID)
				input = append(input, item)
			case "reasoning":
				if m.endpoint == nil {
					input = append(input, item)
				} else if m.endpoint.backend == arkPlanBackend && item.EncryptedContent != "" {
					// Carry provider-issued opaque continuation state, not raw reasoning text.
					input = append(input, responseItem{Type: "reasoning", EncryptedContent: item.EncryptedContent, Summary: json.RawMessage("[]")})
				}
			case "message":
				if m.endpoint != nil {
					item = responseItem{Type: item.Type, Role: item.Role, Content: item.Content, Status: item.Status}
				}
				input = append(input, item)
			}
		}
		terminalIndex := slices.IndexFunc(calls, func(call responseItem) bool {
			return known[call.Name] && turnTools.IsTerminal(call.Name)
		})
		var skippedForTerminal string
		if terminalIndex >= 0 {
			skippedForTerminal = tools.SkipTerminalPeers(calls[terminalIndex].Name)
		}
		// Reserve every tool output on the actual wire before dispatching any call.
		outputs := make([]map[string]string, len(wireIDs))
		for i, id := range wireIDs {
			output := model.ToolResultOverflow
			if terminalIndex >= 0 && i != terminalIndex {
				output = skippedForTerminal
			}
			outputs[i] = functionOutput(id, output)
			input = append(input, outputs[i])
		}
		encodeContinuation := func() ([]byte, error) {
			return inference.PrepareContinuation(ctx, func() ([]byte, error) { return recoverRoom(encode) })
		}
		reserved, err := encodeContinuation()
		if err != nil {
			return "", err
		}
		historyCalls := codexHistoryCalls(calls)
		record, err := conversation.RecordToolRound(ctx, completed.text, historyCalls)
		if err != nil {
			return "", err
		}
		fallback, _ := json.Marshal(model.ToolResultOverflow)
		var bounded []model.WireToolResult
		var terminal *tools.TerminalReply
		var retrieved []*tools.RetrievedImage
		for i := range calls {
			if err := ctx.Err(); err != nil {
				conversation.LogRemainingToolsSkipped(ctx, historyCalls, i, "context_ended")
				return "", err
			}
			output := skippedForTerminal
			var result tools.TurnResult
			if terminalIndex < 0 || i == terminalIndex {
				if known[historyCalls[i].Name] {
					result = turnTools.ExecuteLogged(ctx, historyCalls[i], i)
				} else {
					result = tools.UnadvertisedCall(ctx, historyCalls[i], i)
				}
				output, terminal = result.Output, result.Terminal
			} else {
				conversation.LogToolExecution(ctx, historyCalls[i], i, "skipped", "terminal_peer")
			}
			if err := record(i, output); err != nil {
				conversation.LogRemainingToolsSkipped(ctx, historyCalls, i+1, "prior_result_store_failed")
				return "", err
			}
			if err := ctx.Err(); err != nil {
				conversation.LogRemainingToolsSkipped(ctx, historyCalls, i+1, "context_ended")
				return "", err
			}
			if result.Err != nil {
				conversation.LogRemainingToolsSkipped(ctx, historyCalls, i+1, "prior_execution_failed")
				return "", result.Err
			}
			if result.Image != nil {
				retrieved = append(retrieved, result.Image)
				outputs[i]["output"] = output
			} else if terminalIndex < 0 || i == terminalIndex {
				wire, _ := json.Marshal(output)
				bounded = append(bounded, model.WireToolResult{Position: i, Output: output, Extra: len(wire) - len(fallback)})
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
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
			reserved, err = encodeContinuation()
			if err != nil {
				return "", err
			}
		}
		model.FitWireToolResults(m.imageBudget.Limit()-len(reserved), bounded, func(result model.WireToolResult) {
			outputs[result.Position]["output"] = result.Output
		})
	}
	return "", ctx.Err()
}

func codexHistoryCalls(calls []responseItem) []conversation.ToolCall {
	history := make([]conversation.ToolCall, len(calls))
	for i, call := range calls {
		history[i] = conversation.ToolCall{ID: call.CallID, Name: call.Name, Arguments: *call.Arguments}
	}
	return history
}

type invalidResponseToolCall struct {
	call  responseItem
	cause protocolReason
}

func (e *invalidResponseToolCall) Error() string { return e.cause.Error() }

func validateCalls(calls []responseItem, known, seen map[string]bool) error {
	reject := func(call responseItem, cause protocolReason) error {
		return &invalidResponseToolCall{call, cause}
	}
	for _, call := range calls {
		if strings.TrimSpace(call.CallID) == "" || len(call.CallID) > 256 || (!known[call.Name] && !tools.ValidFunctionName(call.Name)) ||
			call.Arguments == nil || !strings.HasPrefix(strings.TrimSpace(*call.Arguments), "{") ||
			!json.Valid([]byte(*call.Arguments)) || (call.Status != "" && call.Status != "completed") {
			return reject(call, toolCallInvalid)
		}
		if seen[call.CallID] {
			return reject(call, toolCallDuplicate)
		}
		seen[call.CallID] = true
	}
	return nil
}

func marshalRequest(req map[string]any) ([]byte, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, errors.New("encode Codex request")
	}
	return b, nil
}

func (m *Model) encodeRequest(req map[string]any, hasImages bool) ([]byte, error) {
	b, err := marshalRequest(req)
	if err != nil {
		return nil, err
	}
	if err := m.imageBudget.CheckChat(len(b), hasImages); err != nil {
		return nil, err
	}
	return b, nil
}

func (m *Model) completeRound(ctx context.Context, b []byte, options responseOptions, validate func(completion) error) (result completion, err error) {
	var cred credentials
	if m.endpoint != nil {
		options.backend = m.endpoint.backend
	}
	if options.backend == "" {
		cred, err = m.session.credentials(ctx)
		if err != nil {
			return completion{}, err
		}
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
	generation := tracing.StartGeneration(ctx, m.provider(), operation, m.name, b)
	options.generation = generation
	phase := "request"
	var requestReason string
	var attempt *servicelog.InferenceAttempt
	var diagnostic *model.InferenceDiagnostic
	// Keep the diagnostic outside the backend's existing provider-error wrapper.
	defer func() { err = diagnostic.Wrap(ctx, err) }()
	if options.backend != "" {
		defer func() {
			if reason := ProtocolReason(err); reason != "" {
				protocol := ErrLocalProxyProtocol
				switch options.backend {
				case arkPlanBackend:
					protocol = ErrArkPlanProtocol
				case aProxyBackend:
					protocol = ErrAProxyProtocol
				}
				err = model.WrapProviderError(err, func(cause error) error {
					return &backendProtocolError{backend: protocol, reason: reason, cause: cause}
				})
			}
		}()
	}
	defer func() {
		if err == nil {
			phase = ""
		} else {
			generation.Interrupted(err)
			generation.Interrupted(ctx.Err())
		}
		reason := ProtocolReason(err)
		switch {
		case requestReason != "":
			reason = requestReason
		case errors.Is(err, ErrRateLimited):
			reason = "rate_limited"
		case errors.Is(err, ErrQuota):
			reason = "quota"
		case errors.Is(err, ErrLoginRequired):
			reason = "login_required"
		}
		attempt.Finish(phase, reason, err)
		generation.End(phase, reason)
	}()

	if err := ctx.Err(); err != nil {
		generation.NotDispatched()
		return completion{}, err
	}
	m.imageBudget.WarnOutbound(operation, len(b), options.imageCount)
	dispatch, release, err := model.DispatchInference(ctx)
	if err != nil {
		generation.NotDispatched()
		return completion{}, err
	}
	defer release()
	diagnostic = model.BeginInferenceDiagnostic()
	options.diagnostic = diagnostic
	attempt = servicelog.StartInference(dispatch, m.provider(), operation, m.name, len(b), options.imageCount)
	options.attempt = attempt
	var resp *http.Response
	if options.backend != "" {
		requestCtx, cancel := localInferenceRequestContext(dispatch)
		defer cancel()
		resp, err = m.endpoint.request(requestCtx, http.MethodPost, "/responses", "text/event-stream", bytes.NewReader(b))
		if err != nil {
			return completion{}, err
		}
	} else {
		resp, err = m.postOAuth(dispatch, b, options.routing, cred)
		if err != nil {
			if resp == nil {
				requestReason = classifyRequestFailure(err)
				if requestReason == "request_construction" {
					diagnostic.Mark(model.InferenceNotBuilt)
				}
			} else {
				diagnostic.Status = resp.StatusCode
			}
			if ctx.Err() != nil {
				return completion{}, ctx.Err()
			}
			if requestReason != "" {
				return completion{}, &inferenceRequestError{cause: err, reason: requestReason}
			}
			return completion{}, fmt.Errorf("send Codex inference request: %w", err)
		}
	}
	defer resp.Body.Close()
	diagnostic.Response(resp, true)
	attempt.HTTP(resp.StatusCode)
	generation.HTTPStatus(resp.StatusCode)
	generation.CaptureResponse(resp)
	phase = "stream"
	if resp.StatusCode != http.StatusOK {
		phase = "http_status"
	}
	result, err = readResponse(resp, options)
	if err != nil {
		if !errors.Is(err, ErrQuota) {
			err = model.MarkHTTPRejection(resp, err)
		}
		return completion{}, err
	}
	phase = "validate_response"
	if err := dispatch.Err(); err != nil {
		return completion{}, err
	}
	diagnostic.Stage = model.InferenceValidate
	err = validate(result)
	if bad, ok := errors.AsType[*invalidResponseToolCall](err); ok {
		var args string
		if bad.call.Arguments != nil {
			args = *bad.call.Arguments
		}
		tools.ReportInvalidToolCall(ctx, bad.call.Name, args)
		err = bad.cause
	}
	return result, err
}

func (m *Model) postOAuth(ctx context.Context, body []byte, routing *turnRouting, cred credentials) (*http.Response, error) {
	headers := map[string]string{
		"Authorization": "Bearer " + cred.Access, "ChatGPT-Account-Id": cred.Account, "OpenAI-Beta": "responses=experimental", "Accept": "text/event-stream",
	}
	if routing != nil {
		headers["session-id"] = routing.sessionID
		if routing.authorizationGeneration != cred.authorizationGeneration {
			routing.authorizationGeneration = cred.authorizationGeneration
			routing.state = ""
		}
		if routing.state != "" {
			headers[turnStateHeader] = routing.state
		}
	}
	return m.inference.post(ctx, m.inference.endpoints.responses, "application/json", bytes.NewReader(body), headers)
}

type inputItem struct {
	Type    string           `json:"type"`
	Role    string           `json:"role"`
	Status  string           `json:"status,omitempty"`
	Content []map[string]any `json:"content"`
}

func encodeInput(messages []conversation.Message, ids *conversation.ToolCallIDs, imageParts map[int][]vision.ModelImage, boundary int, restartEvent string) ([]any, map[int][]vision.ModelImage, int, error) {
	wireImages := make(map[int][]vision.ModelImage)
	wireBoundary := 0
	out := make([]any, 0, len(messages))
	for index, msg := range messages {
		if index == boundary {
			wireBoundary = len(out)
		}
		if msg.Role == "assistant" && msg.ToolRound != nil {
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
			out = append(out, userInputWithImages(msg.Content, urls, conversation.ImageReferenceLabel(msg)))
		case "system":
			if restartEvent == "" || index != boundary || index != len(messages)-1 ||
				msg.Content != restartEvent || msg.ToolRound != nil {
				return nil, nil, 0, errors.New("unsupported Codex system input")
			}
			item := userInput(msg.Content)
			item.Role = "developer"
			out = append(out, item)
		case "assistant":
			out = append(out, assistantInput(msg.Content))
		default:
			return nil, nil, 0, errors.New("unsupported role in Codex input")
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

func (c completion) finalAssistantText() string {
	if !c.completed {
		return ""
	}
	// Only validated final assistant text can supply a trailer.
	if text, err := completedText(c.output, validatedText); err != nil || text != c.text {
		return ""
	}
	for i, item := range slices.Backward(c.output) {
		if item.Type != "message" {
			continue
		}
		if item.Phase != "" && item.Phase != "final_answer" {
			return ""
		}
		text, err := completedText(c.output[i:i+1], validatedText)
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
		Model             string
		Usage             json.RawMessage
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
		case "model_not_found", "model_not_supported", "unsupported_model":
			return model.ErrModelNotFound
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

const turnStateHeader = "x-codex-turn-state"

// turnRouting belongs to one Complete call and is never used for summaries.
type turnRouting struct {
	sessionID               string
	authorizationGeneration uint64
	state                   string
}

type responseOptions struct {
	backend             string // empty for Codex OAuth
	routing             *turnRouting
	imageCount          int
	operation           string
	reportSummary       func(string)
	reportPublicSummary func(string, servicelog.PublicSummary)
	attempt             *servicelog.InferenceAttempt
	diagnostic          *model.InferenceDiagnostic
	compaction          bool
	generation          *tracing.Generation
}

func (o responseOptions) httpDiagnostic(cause error, resp *http.Response, mediaType string, raw []byte, readErr error) error {
	const limit = maxJSONResponseBytes
	data := string(raw)
	status := resp.StatusCode
	partial := resp.Header.Get("Content-Range") != ""
	switch {
	case status < 400 || status > 599 || partial:
		// A task receipt, redirect or byte range is not an upstream error.
		if o.backend != "" {
			return cause
		}
		if readErr != nil {
			return model.WithProviderDiagnostic(cause, data, readErr, limit)
		}
		return model.WithProviderEventDiagnostic(cause, data, "", limit)
	case isErrorEventStream(mediaType, resp.Header.Get("Content-Type"), data):
		if readErr != nil || len(raw) > limit {
			break // Existing diagnostic marks the body as incomplete/oversized.
		}
		message := httpStreamErrorMessage(data)
		if o.backend == "" {
			return model.WithProviderEventDiagnostic(cause, data, message, limit)
		}
		return model.WithProviderStreamOriginal(cause, message, limit)
	}
	if o.backend != "" {
		return model.WithProviderOriginal(cause, data, readErr, limit)
	}
	return model.WithProviderDiagnostic(cause, data, readErr, limit)
}

func (o responseOptions) classifyError(status int, codes ...string) error {
	if o.backend == "" {
		return classifyError(status, codes...)
	}
	if slices.Contains(codes, "model_not_found") {
		return model.ErrModelNotFound
	}
	return nil
}

func (o responseOptions) streamFailure(cause error, data string, ev streamEvent) error {
	if len(data) > maxSSEEventBytes {
		if o.backend != "" {
			return cause
		}
		return model.WithProviderEventDiagnostic(cause, data, "", maxSSEEventBytes)
	}
	if !jsontext.Value(data).IsValid() {
		return fmt.Errorf("%w: provider diagnostic omitted (invalid or ambiguous event JSON)", cause)
	}
	message := streamFailureMessage(ev)
	if o.backend != "" {
		return model.WithProviderStreamOriginal(cause, message, maxSSEEventBytes)
	}
	return model.WithProviderEventDiagnostic(cause, data, message, maxSSEEventBytes)
}

func streamFailureMessage(event streamEvent) string {
	text := event.Response.Error.Message
	if text == "" {
		text = event.Error.Message
	}
	if text == "" {
		text = event.Message
	}
	return text
}

func readResponse(resp *http.Response, options responseOptions) (completion, error) {
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK {
		tooLarge := options.compaction && resp.StatusCode == http.StatusRequestEntityTooLarge
		raw, readErr := model.ReadProviderErrorBody(resp, maxJSONResponseBytes)
		options.diagnostic.ObserveBody(len(raw))
		var payload struct{ Error model.InferenceError }
		var decodeErr error
		if readErr == nil && len(raw) <= maxJSONResponseBytes {
			decodeErr = json.Unmarshal(raw, &payload)
		}
		options.generation.Interrupted(readErr)
		withDiagnostic := func(cause error) error {
			return options.httpDiagnostic(cause, resp, mt, raw, readErr)
		}
		if tooLarge || (options.compaction && decodeErr == nil && model.IsContextOverflow(payload.Error.Code, payload.Error.Type)) {
			return completion{}, withDiagnostic(fmt.Errorf("%w (HTTP %d)", conversation.ErrCompactionInputTooLarge, resp.StatusCode))
		}
		if e := options.classifyError(resp.StatusCode, payload.Error.Code, payload.Error.Type); e != nil {
			return completion{}, withDiagnostic(fmt.Errorf("%w (HTTP %d)", e, resp.StatusCode))
		}
		if options.imageCount != 0 && model.IsImageRefusalStatus(resp.StatusCode) && decodeErr == nil && jsontext.Value(raw).IsValid() && payload.Error.RefusesImageInput() {
			cause := &model.ImageInputUnsupportedError{Summary: options.compaction}
			return completion{}, withDiagnostic(fmt.Errorf("%w (HTTP %d)", cause, resp.StatusCode))
		}
		if options.backend != "" {
			if options.backend == aProxyBackend && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
				return completion{}, withDiagnostic(ErrProxyAuthentication)
			}

			return completion{}, withDiagnostic(fmt.Errorf("%s inference HTTP %d", options.backend, resp.StatusCode))
		}
		return completion{}, withDiagnostic(fmt.Errorf("Codex inference HTTP %d", resp.StatusCode)) //nolint:staticcheck // Preserve the provider diagnostic prefix.
	}
	// Codex OAuth streams sometimes arrive without a Content-Type header, so an
	// undeclared type is accepted only when the body starts with SSE framing.
	// A response that declares another type is never treated as an event stream.
	stream := options.diagnostic.TrackBody(resp.Body)
	if mt != "text/event-stream" {
		if resp.Header.Get("Content-Type") != "" {
			options.diagnostic.Mark(model.InferenceWrongMedia)
			return completion{}, sseExpectedStream
		}
		body := bufio.NewReader(stream)
		b, err := body.Peek(8)
		options.generation.Interrupted(err)
		if !bytes.HasPrefix(b, []byte("data:")) && !bytes.HasPrefix(b, []byte("event:")) && !bytes.HasPrefix(b, []byte(":")) {
			switch {
			case err != nil && !errors.Is(err, io.EOF):
				options.diagnostic.ReadError(err)
			case len(b) == 0 && errors.Is(err, io.EOF):
				options.diagnostic.Mark(model.InferenceEmpty)
			default:
				options.diagnostic.Mark(model.InferenceWrongMedia)
			}
			return completion{}, sseExpectedStream
		}
		stream = body
	}
	if routing := options.routing; routing != nil && routing.state == "" {
		for _, value := range resp.Header.Values(turnStateHeader) {
			if value != "" {
				routing.state = value
				break
			}
		}
	}
	return readCompletion(stream, options)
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

// summaryRound streams completed summary parts and defers any text fallback.
// Its deduplication and byte budgets are independent of reply text and tools.
type summaryRound struct {
	hadSummary   bool
	preview      model.ResponsesPreview
	report       func(string)
	reportPublic func(string, servicelog.PublicSummary)
	attempt      *servicelog.InferenceAttempt
	seen         map[summaryKey]servicelog.PublicSummary
	bytes        int
}

func (s *summaryRound) enabled() bool {
	return s.report != nil && len(s.seen) < maxReasoningSummaryParts && s.bytes < maxReasoningSummaryBytes
}

func (s *summaryRound) publish(itemID string, index int, text string) {
	if s.report == nil {
		return
	}
	key := summaryKey{itemID, index}
	ref, duplicate := s.seen[key]
	if !duplicate {
		ref = s.attempt.PublicSummary(index)
	}
	ref.Log("provider", "received", zap.Int("segment_bytes", len(text)))
	var reason string
	switch {
	case itemID == "" || len(itemID) > 256 || index < 0:
		reason = "invalid_segment_identity"
	case duplicate:
		reason = "duplicate"
	case strings.TrimSpace(text) == "":
		reason = "empty"
	case !s.enabled() || len(text) > maxReasoningSummaryBytes-s.bytes:
		s.hadSummary = true
		reason = "budget_exceeded"
	}
	if reason != "" {
		ref.Log("provider", "skipped", zap.String("reason", reason), zap.Int("used_parts", len(s.seen)),
			zap.Int("used_bytes", s.bytes), zap.Int("max_parts", maxReasoningSummaryParts), zap.Int("max_bytes", maxReasoningSummaryBytes))
		return
	}
	if s.seen == nil {
		s.seen = make(map[summaryKey]servicelog.PublicSummary)
	}
	s.seen[key] = ref
	s.hadSummary = true
	s.bytes += len(text)
	ref.Log("provider", "accepted")
	if s.reportPublic != nil {
		s.reportPublic(text, ref)
	} else {
		s.report(text)
	}
}

func (s *summaryRound) readDoneEvent(typ, data string) {
	if s.report == nil || (!s.enabled() && s.attempt == nil) {
		return
	}
	var event struct {
		ItemID       string `json:"item_id"`
		SummaryIndex *int   `json:"summary_index"`
		Text, Status string
		Part         summaryPart
	}
	if !jsontext.Value(data).IsValid() || json.Unmarshal([]byte(data), &event) != nil || event.SummaryIndex == nil ||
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
	for pos, item := range output {
		if s.report == nil || (!s.enabled() && s.attempt == nil) {
			return
		}
		if item.Type != "reasoning" || (item.Status != "" && item.Status != "completed") {
			continue
		}
		var content []summaryPart
		if json.Unmarshal(item.Content, &content) == nil {
			for i, part := range content {
				if part.Type == "reasoning_text" {
					s.preview.TextPart(item.ID, pos, i, part.Text, false)
				}
			}
		}
		var parts []json.RawMessage
		if json.Unmarshal(item.Summary, &parts) != nil {
			continue
		}
		for index, raw := range parts {
			if s.report == nil || (!s.enabled() && s.attempt == nil) {
				return
			}
			var part summaryPart
			if json.Unmarshal(raw, &part) == nil && part.Type == "summary_text" {
				s.publish(model.ResponsesItemKey(item.ID, pos), index, part.Text)
			}
		}
	}
}

const maxSSEEventBytes = 512 << 10

func readCompletion(body io.Reader, options responseOptions) (completion, error) {
	summaries := summaryRound{report: options.reportSummary, reportPublic: options.reportPublicSummary, attempt: options.attempt}
	capture := newStreamCapture(options.generation)
	defer capture.finish()
	limited := &io.LimitedReader{R: body, N: 8 << 20}
	unbounded := model.IsBackgroundMemory(options.operation)
	if !unbounded {
		body = limited
	}
	s := model.NewInferenceLines(body, 8192, maxSSEEventBytes, unbounded)
	var frame strings.Builder
	deltaBytes := 0
	refused := false
	var items compactionItems
	for s.Scan() {
		line := string(s.Bytes())
		if line != "" {
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				if frame.Len() > 0 {
					frame.WriteByte('\n')
				}
				frame.WriteString(strings.TrimPrefix(data, " "))
				if !unbounded && frame.Len() > maxSSEEventBytes {
					options.diagnostic.Mark(model.InferenceReadLimit)
					return completion{}, sseEventSizeLimit
				}
			}
			continue
		}
		if frame.Len() == 0 {
			continue
		}
		arrived := time.Now()
		data := frame.String()
		frame.Reset()
		options.generation.FirstEvent()
		if data == "[DONE]" {
			options.attempt.StreamFrame(arrived, "done", len(data))
			continue
		}
		var ev streamEvent
		if json.Unmarshal([]byte(data), &ev) != nil || ev.Type == "" {
			options.attempt.StreamFrame(arrived, "malformed", len(data))
			options.diagnostic.Mark(model.InferenceMalformed)
			return completion{}, sseInvalidEvent
		}
		options.attempt.StreamFrame(arrived, ev.Type, len(data))
		// TODO: map any local proxy-specific counters once their wire contract
		// is verified; standard Responses usage needs no extra mapping.
		options.attempt.Usage(ev.Response.Usage)
		capture.event(ev.Type, data)
		options.generation.ResponseDetails(ev.Response.Model, ev.Response.Usage)
		switch ev.Type {
		case "response.output_item.done", "response.completed", "response.done",
			"response.output_text.done", "response.function_call_arguments.done", "response.custom_tool_call_input.done",
			"response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.refusal.done", "response.content_part.done":
			options.generation.CompletionStarted()
		case "response.output_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta",
			"response.reasoning_summary_text.delta", "response.refusal.delta":
			if ev.Delta != "" {
				options.generation.CompletionStarted()
			}
		}
		if options.compaction && items.hasNonTextOutput(ev.Type, data) {
			return completion{}, sseNonTextCompaction
		}
		switch ev.Type {
		case "response.refusal.delta", "response.refusal.done":
			refused = true
		case "response.output_text.delta":
			if options.operation != "model.compaction" && !unbounded {
				deltaBytes += len(ev.Delta)
				if deltaBytes > 128<<10 {
					options.diagnostic.Mark(model.InferenceReadLimit)
					return completion{}, sseTextSizeLimit
				}
			}
		case "response.reasoning_text.delta", "response.reasoning_text.done", "response.content_part.done", "response.output_item.done":
			if summaries.report != nil {
				summaries.preview.Event(ev.Type, []byte(data), summaries.publish)
			}
		case "response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
			summaries.readDoneEvent(ev.Type, data)
		case "response.completed":
			options.diagnostic.ObserveTerminal(ev.Type)
			if ev.Response.Status != "completed" && (options.backend != "" || options.compaction || ev.Response.Status != "") {
				if options.compaction && ev.contextOverflow() {
					return completion{}, options.streamFailure(conversation.ErrCompactionInputTooLarge, data, ev)
				}
				if e := options.classifyError(0, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
					return completion{}, options.streamFailure(e, data, ev)
				}
				if options.imageCount != 0 && ev.Response.Status == "failed" && jsontext.Value(data).IsValid() && ev.Response.Error.RefusesImageInput() {
					return completion{}, options.streamFailure(&model.ImageInputUnsupportedError{Summary: options.compaction}, data, ev)
				}
				return completion{}, options.streamFailure(sseTerminalStatus, data, ev)
			}
			result := completion{
				output:    ev.Response.Output,
				completed: ev.Response.Status == "completed" && !refused && jsontext.Value(data).IsValid(),
			}
			if (options.backend != "" || options.operation == "model.compaction") && !result.completed {
				return completion{}, sseInvalidEvent
			}
			mode := chatText
			if options.compaction {
				mode = summaryText
			}
			text, err := completedText(result.output, mode)
			if err != nil {
				return completion{}, err
			}
			result.text = text
			if strings.TrimSpace(result.text) == "" && len(result.calls()) == 0 {
				options.diagnostic.Mark(model.InferenceEmpty)
				return completion{}, sseEmptyCompletion
			}
			if jsontext.Value(data).IsValid() {
				summaries.readCompletedOutput(result.output)
				if result.completed && summaries.report != nil && !summaries.hadSummary {
					if text := summaries.preview.Text(); text != "" {
						summaries.report(text)
					}
				}
			}
			return result, nil
		case "response.failed", "response.incomplete", "response.cancelled", "error":
			options.diagnostic.ObserveTerminal(ev.Type)
			options.diagnostic.Mark(model.InferenceExplicitFailure)
			if options.compaction && ev.contextOverflow() {
				return completion{}, options.streamFailure(conversation.ErrCompactionInputTooLarge, data, ev)
			}
			if e := options.classifyError(0, ev.Code, ev.Error.Code, ev.Error.Type, ev.Response.Error.Code, ev.Response.Error.Type); e != nil {
				return completion{}, options.streamFailure(e, data, ev)
			}
			if options.imageCount != 0 && jsontext.Value(data).IsValid() {
				switch ev.Type {
				case "response.failed":
					if ev.Response.Error.RefusesImageInput() {
						return completion{}, options.streamFailure(&model.ImageInputUnsupportedError{Summary: options.compaction}, data, ev)
					}
				case "error":
					refusal := ev.Error
					if refusal == (model.InferenceError{}) {
						refusal = model.InferenceError{Code: ev.Code, Message: ev.Message}
					}
					if refusal.RefusesImageInput() {
						return completion{}, options.streamFailure(&model.ImageInputUnsupportedError{Summary: options.compaction}, data, ev)
					}
				}
			}
			switch ev.Type {
			case "response.failed":
				return completion{}, options.streamFailure(sseResponseFailed, data, ev)
			case "response.incomplete":
				return completion{}, options.streamFailure(sseResponseIncomplete, data, ev)
			case "response.cancelled":
				return completion{}, options.streamFailure(sseResponseCancelled, data, ev)
			default:
				return completion{}, options.streamFailure(sseErrorEvent, data, ev)
			}
		}
	}
	if capture != nil && frame.Len() != 0 {
		// A complete JSON value may remain when its SSE delimiter is missing.
		var tail struct{ Type string }
		if json.Unmarshal([]byte(frame.String()), &tail) == nil {
			capture.event(tail.Type, frame.String())
		}
	}
	if err := s.Err(); err != nil {
		options.diagnostic.ReadError(err)
		options.generation.Interrupted(err)
		switch {
		case err == context.Canceled || err == context.DeadlineExceeded:
			return completion{}, err
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return completion{}, &transportError{cause: err}
		}
		if errors.Is(err, bufio.ErrTooLong) {
			return completion{}, sseEventSizeLimit
		}
		return completion{}, sseReadFailed
	}
	if !unbounded && limited.N == 0 {
		options.diagnostic.Mark(model.InferenceReadLimit)
		return completion{}, sseStreamSizeLimit
	}
	options.diagnostic.EndStream()
	return completion{}, sseUnexpectedEOF
}

type textMode uint8

const (
	chatText      textMode = iota
	validatedText          // same text, but require valid text-only assistant output
	summaryText            // validate all items; retain only final or unphased assistant text
)

func completedText(output []responseItem, mode textMode) (string, error) {
	var text strings.Builder
	for _, item := range output {
		if mode != chatText && item.Status != "" && item.Status != "completed" {
			return "", sseTerminalStatus
		}
		if item.Type != "message" {
			if mode != chatText && item.Type != "reasoning" {
				return "", sseNonTextCompaction
			}
			continue
		}
		if mode != chatText && item.Role != "assistant" {
			return "", sseNonTextCompaction
		}
		var parts []struct{ Type, Text string }
		if len(item.Content) > 0 && json.Unmarshal(item.Content, &parts) != nil {
			return "", sseInvalidContent
		}
		for _, part := range parts {
			if part.Type == "output_text" {
				if mode != summaryText || item.Phase == "" || item.Phase == "final_answer" {
					text.WriteString(part.Text)
				}
			} else if mode != chatText {
				return "", sseNonTextCompaction
			}
		}
	}
	return text.String(), nil
}
