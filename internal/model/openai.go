package model

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/texttokens"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
	"flashclaw/internal/vision"
)

const (
	maxResponseBytes        = 1 << 20
	maxToolRequestBytes     = 1 << 20
	maxToolResultBytes      = 256 << 10
	errorBodyTimeout        = 250 * time.Millisecond
	providerOriginalTimeout = 15 * time.Second
)

// OpenAI runs the shared completion and tool loop for Chat Completions and its provider adapters.
type OpenAI struct {
	reasoningEffort  string
	gemini           *Gemini
	copilot          *CopilotSession
	copilotInference *copilotInference
	endpoint         string
	name             string
	key              string
	prompt           string
	http             *http.Client
	tools            tools.ToolSet
	imageBudget      ImageRequestBudget
	textCounter      texttokens.Counter
}

// ValidateOpenAIConnection checks provider settings without constructing a model.
func ValidateOpenAIConnection(baseURL, key string) error {
	_, err := openAIEndpoint(baseURL, key)
	return err
}

func openAIEndpoint(baseURL, key string) (*url.URL, error) {
	base, err := url.Parse(baseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, errors.New("base_url must be an HTTPS API base URL without credentials, query or fragment")
	}
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\r\n") {
		return nil, errors.New("api_key must be a non-empty single line")
	}
	return base, nil
}

func NewOpenAI(baseURL, name, key, prompt string, client *http.Client) (*OpenAI, error) {
	base, err := openAIEndpoint(baseURL, key)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("model ID is required")
	}
	c := http.Client{Timeout: InferenceRequestTimeout}
	if client != nil {
		c = *client
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &OpenAI{endpoint: base.JoinPath("chat", "completions").String(), name: name, key: key, prompt: prompt, http: &c,
		textCounter: texttokens.ForOpenAI(base, name)}, nil
}

// TextCounter provides the local text counter for this endpoint and model.
func (p *OpenAI) TextCounter() texttokens.Counter {
	return p.textCounter
}

// WithTools configures optional function calling. Call it before using the
// provider concurrently. A nil registry leaves the provider in text-only mode.
func (p *OpenAI) WithTools(registry *tools.Registry) *OpenAI {
	p.tools = nil
	if registry != nil {
		p.tools = registry
	}
	return p
}

// ChatTokenBudget returns the configured local chat threshold.
func (p *OpenAI) ChatTokenBudget() int64 { return p.imageBudget.ChatTokenBudget }

// WithImageRequestBudget configures local image request admission.
func (p *OpenAI) WithImageRequestBudget(budget ImageRequestBudget) *OpenAI {
	p.imageBudget = budget
	return p
}

func (p *OpenAI) WithReasoningEffort(effort string) *OpenAI {
	copy := *p
	copy.reasoningEffort = effort
	return &copy
}

type openAIRequest struct {
	ReasoningEffort  string `json:"reasoning_effort,omitempty"`
	geminiThoughts   bool
	gemini           bool
	copilotReasoning map[string][]copilotObject
	copilot          *copilotInference
	Model            string          `json:"model"`
	Messages         []openAIMessage `json:"messages"`
	Tools            []openAITool    `json:"tools,omitempty"`
	images           map[int][]openAIContentPart
	imageBudget      ImageRequestBudget
	textCounter      texttokens.Counter
}

type openAIMessage struct {
	gemini     *geminiRound
	Role       string           `json:"role"`
	Content    *string          `json:"content"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *openAIImageURL `json:"image_url,omitempty"`
}

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAITool struct {
	Type     string           `json:"type"`
	Function tools.Definition `json:"function"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIChoice struct {
	publicSummary    string
	reasoningText    string
	gemini           *geminiRound
	copilotReasoning []copilotObject
	Message          struct {
		Role               string          `json:"role"`
		Phase              string          `json:"phase"`
		Content            string          `json:"content"`
		ToolCalls          json.RawMessage `json:"tool_calls"`
		LegacyFunctionCall json.RawMessage `json:"function_call"`
		Refusal            json.RawMessage `json:"refusal"`
		Reasoning          json.RawMessage `json:"reasoning"`
		ReasoningContent   json.RawMessage `json:"reasoning_content"`
		ReasoningSummary   json.RawMessage `json:"reasoning_summary"`
		ReasoningDetails   json.RawMessage `json:"reasoning_details"`
	} `json:"message"`
	FinishReason json.RawMessage `json:"finish_reason"`
}

func (p *OpenAI) Complete(ctx context.Context, messages []conversation.Message) (reply string, err error) {
	defer func() { err = conversation.WorkInterruption(ctx, err) }()
	p, err = p.resolveCopilot(ctx)
	if err != nil {
		return "", err
	}
	span := "openai.complete"
	if p.copilotInference != nil {
		span = "github-copilot.complete"
	}
	if p.gemini != nil {
		span = "google-gemini.complete"
	}
	if p.copilotInference != nil || p.gemini != nil {
		ctx = tracing.WithToolMetadataOnly(ctx)
	}
	ctx, turn := tracing.StartTurn(ctx, span, "")
	defer func() { turn.End(err) }()
	ctx, messageImages, err := conversation.TakeModelImages(ctx, messages)
	if err != nil {
		return "", err
	}
	boundary, recoverPrefix := conversation.ModelPrefixRecovery(ctx, len(messages))
	input := openAIRequest{geminiThoughts: p.gemini != nil && geminiThoughtSummaries(p.name) && conversation.HasReasoningSummarySink(ctx), gemini: p.gemini != nil, copilot: p.copilotInference, Model: p.name, ReasoningEffort: p.reasoningEffort, imageBudget: p.imageBudget, textCounter: p.TextCounter(), Messages: make([]openAIMessage, 0, len(messages)+1)}
	input.Messages = append(input.Messages, openAIMessage{Role: "system", Content: &p.prompt})
	var ids conversation.ToolCallIDs
	imageParts := make(map[int][]vision.ModelImage)
	wireBoundary := input.appendMessages(messages, &ids, messageImages, imageParts, boundary)
	originalMessages := messages
	replacePrefix := func(messages []conversation.Message) error {
		_, urls, err := conversation.TakeModelImages(ctx, messages)
		if err != nil {
			return err
		}
		prefix := openAIRequest{gemini: input.gemini, Messages: []openAIMessage{input.Messages[0]}}
		wireImages := make(map[int][]vision.ModelImage)
		newBoundary := prefix.appendMessages(messages, &ids, urls, wireImages, len(messages))
		input.Messages = append(prefix.Messages, input.Messages[wireBoundary:]...)
		input.images = ReplaceImageIndexes(input.images, prefix.images, wireBoundary, newBoundary)
		imageParts = ReplaceImageIndexes(imageParts, wireImages, wireBoundary, newBoundary)
		if boundary < len(originalMessages) && originalMessages[boundary].ImageGroupID != "" {
			current := originalMessages[boundary]
			text := current.Content
			delete(input.images, newBoundary)
			delete(imageParts, newBoundary)
			if conversation.ImageGroupInPrefix(messages, current) {
				text = conversation.TelegramImageGroupReference(current)
			} else {
				parts := messageImages[boundary]
				input.setImages(newBoundary, text, parts, conversation.ImageReferenceLabel(current))
				imageParts[newBoundary] = parts
			}
			input.Messages[newBoundary].Content = &text
		}
		wireBoundary = newBoundary
		return nil
	}
	encode := func(serialize func() ([]byte, error)) ([]byte, error) {
		return EncodeWithPrefixRecovery(ctx, serialize, &recoverPrefix, replacePrefix)
	}
	allowed := make(map[string]bool)
	turnTools := tools.ForTurn(ctx, p.tools)
	if turnTools != nil {
		for _, def := range turnTools.Definitions() {
			input.Tools = append(input.Tools, openAITool{Type: "function", Function: def})
			allowed[def.Name] = true
		}
	}
	enabled := len(input.Tools) > 0
	used := make(map[string]bool)
	var geminiSequence int
	appendUser := func(batch []conversation.Message) error {
		_, parts, err := conversation.TakeModelImages(ctx, batch)
		if err != nil {
			return err
		}
		input.appendMessages(batch, &ids, parts, imageParts, len(batch))
		return nil
	}

	retryUsed := false
	for ctx.Err() == nil {
		prompt, err := turnTools.WithSkillCatalog(conversation.SystemPrompt(ctx, p.prompt))
		if err != nil {
			return "", err
		}
		input.Messages[0].Content = &prompt
		encodeBatch := func() ([]byte, error) { return input.encode() }
		requestCtx := conversation.WithTickerRequestProbe(ctx, func(text string) error {
			candidate := input
			candidate.Messages = append(candidate.Messages, openAIMessage{Role: "user", Content: &text})
			_, err := candidate.encode()
			if IsLocalImageOverflow(err) || errors.Is(err, errOpenAIToolRequestTooLarge) || errors.Is(err, errGeminiRequestTooLarge) {
				return conversation.TickerRequestOverBudget(err)
			}
			return err
		})
		requestCtx = conversation.WithPrefixEditor(requestCtx, replacePrefix)
		body, err := conversation.PrepareModelRequestWithMessages(requestCtx, func() int {
			return input.requestLimit(len(imageParts) != 0)
		}, appendUser, func() ([]byte, error) {
			return encode(encodeBatch)
		}, encodeBatch, encode)
		if err != nil {
			return "", err
		}
		var calls []openAIToolCall
		choice, err := p.chat(conversation.InputTransport(ctx), body, enabled, "model.complete", ImagePartCount(imageParts), input.endsWithToolResult(), func(choice openAIChoice) error {
			conversation.ReportReasoning(ctx, choice.publicSummary, choice.reasoningText)
			var err error
			if enabled {
				calls, err = choice.toolCallsReporting(func(name, args string) {
					tools.ReportInvalidToolCall(ctx, name, args)
				})
				if err != nil {
					return err
				}
				// Validate the entire batch before the first Execute, including
				// IDs from prior rounds and functions we did not advertise.
				for i, call := range calls {
					if choice.gemini != nil {
						geminiSequence++
						call.ID = fmt.Sprintf("gemini_call_%d", geminiSequence)
						calls[i].ID = call.ID
					}
					if used[call.ID] || !call.valid(allowed) {
						tools.ReportInvalidToolCall(ctx, call.Function.Name, call.Function.Arguments)
						return errInvalidOpenAIToolCall
					}
					used[call.ID] = true
				}
			} else if !conversation.IsIncognito(ctx) && choice.Message.Role == "assistant" {
				// Preserve the text-only protocol: observe unexpected calls
				// without accepting them, executing them, or failing a reply.
				if unexpected, parseErr := choice.toolCalls(); parseErr == nil && len(unexpected) != 0 {
					tools.ReportInvalidToolCall(ctx, unexpected[0].Function.Name, unexpected[0].Function.Arguments)
				}
			}
			if len(calls) == 0 && strings.TrimSpace(choice.Message.Content) == "" {
				return errors.New("model returned no text")
			}
			return nil
		})
		if RetryRejected(ctx, err, &retryUsed) {
			continue
		}
		if err != nil {
			return "", err
		}
		if ctx.Err() != nil && (!conversation.IsShutdown(ctx) || !choice.isFinalAssistant()) {
			return "", ctx.Err()
		}
		if len(calls) != 0 {
			terminal, err := appendToolRound(ctx, turnTools, &input, choice.Message.Content, calls, choice, &ids, &imageParts, encode)
			if err != nil {
				return "", err
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if terminal != nil {
				return terminal.Text, nil
			}
			continue
		}
		if choice.isFinalAssistant() {
			conversation.MarkValidatedFinal(ctx)
			return conversation.FilterFinalReply(ctx, choice.Message.Content), nil
		}
		return choice.Message.Content, nil
	}
	return "", ctx.Err()
}

// Summarize makes one text-only request for a compaction transcript.
func (p *OpenAI) Summarize(ctx context.Context, transcript string) (summary string, err error) {
	return p.summarize(ctx, "model.compaction", conversation.CompactionPrompt, transcript, nil)
}

// SummarizeWithImages compacts a transcript and its typed attachments.
func (p *OpenAI) SummarizeWithImages(ctx context.Context, transcript string, imageIDs []string) (string, error) {
	if len(imageIDs) == 0 {
		return p.Summarize(ctx, transcript)
	}
	return p.summarize(ctx, "model.compaction", conversation.CompactionPrompt+conversation.ImageCompactionPrompt(ctx), transcript, imageIDs)
}

// SummarizeMemory runs a text-only memory consolidation request.
func (p *OpenAI) SummarizeMemory(ctx context.Context, kind, input string) (string, error) {
	return p.summarize(ctx, "model.memory."+kind, conversation.MemorySummaryPrompt, input, nil)
}

// SummarizeDailyMemoryWithImages extracts daily memory from a typed epoch transcript.
func (p *OpenAI) SummarizeDailyMemoryWithImages(ctx context.Context, input string, imageIDs []string) (string, error) {
	if len(imageIDs) == 0 {
		return p.SummarizeMemory(ctx, "day", input)
	}
	return p.summarize(ctx, "model.memory.day", conversation.MemorySummaryPrompt+conversation.DailyMemoryImagePrompt, input, imageIDs)
}

func (p *OpenAI) summarize(ctx context.Context, operation, prompt, transcript string, imageIDs []string) (summary string, err error) {
	p, err = p.resolveCopilot(ctx)
	if err != nil {
		return "", err
	}
	span := "openai.summarize"
	if p.copilotInference != nil {
		span = "github-copilot.summarize"
	}
	if p.gemini != nil {
		span = "google-gemini.summarize"
	}
	ctx, turn := tracing.StartTurn(ctx, span, "")
	defer func() { turn.End(err) }()
	input := openAIRequest{gemini: p.gemini != nil, copilot: p.copilotInference, Model: p.name, ReasoningEffort: p.reasoningEffort, imageBudget: p.imageBudget, textCounter: p.TextCounter(), Messages: []openAIMessage{
		{Role: "system", Content: &prompt},
		{Role: "user", Content: &transcript},
	}}
	var imageParts map[int][]vision.ModelImage
	if len(imageIDs) != 0 {
		var messages []conversation.Message
		var err error
		ctx, messages, imageParts, err = conversation.TakeSummaryImages(ctx, transcript, imageIDs)
		if err != nil {
			return "", err
		}
		for i, message := range messages[1:] {
			index := len(input.Messages)
			input.Messages = append(input.Messages, openAIMessage{Role: "user"})
			input.setImages(index, message.Content, imageParts[i+1])
		}
	}
	body, err := input.encodeSummary(operation, imageParts)
	if err != nil {
		if IsLocalImageOverflow(err) {
			err = errors.Join(conversation.ErrCompactionInputTooLarge, err)
		}
		return "", err
	}
	_, err = p.chat(ctx, body, true, operation, ImagePartCount(imageParts), false, func(choice openAIChoice) error {
		var finish, refusal string
		refusalField := choice.Message.Refusal
		if json.Unmarshal(choice.FinishReason, &finish) != nil || finish != "stop" || choice.Message.Role != "assistant" ||
			(len(refusalField) != 0 && (json.Unmarshal(refusalField, &refusal) != nil || refusal != "")) {
			return errors.New("model did not return a completed text summary")
		}
		if calls, err := choice.toolCalls(); err != nil || len(calls) != 0 {
			return errInvalidOpenAIToolCall
		}
		summary, err = conversation.ValidateCompactionSummary(choice.Message.Content)
		return err
	})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return summary, err
}

var errOpenAIToolRequestTooLarge = errors.New("model tool request exceeds size limit")

var errInvalidOpenAIToolCall = errors.New("invalid model tool call")

func (c openAIChoice) isFinalAssistant() bool {
	var finish, refusal string
	if c.Message.Role != "assistant" || (c.Message.Phase != "" && c.Message.Phase != "final_answer") ||
		json.Unmarshal(c.FinishReason, &finish) != nil || finish != "stop" {
		return false
	}
	if len(c.Message.Refusal) != 0 && (json.Unmarshal(c.Message.Refusal, &refusal) != nil || refusal != "") {
		return false
	}
	calls, err := c.toolCalls()
	return err == nil && len(calls) == 0
}

func (r *openAIRequest) appendMessages(messages []conversation.Message, ids *conversation.ToolCallIDs, urls, wireImages map[int][]vision.ModelImage, boundary int) int {
	wireBoundary := len(r.Messages)
	for i, message := range messages {
		index := len(r.Messages)
		if i == boundary {
			wireBoundary = index
		}
		if images := urls[i]; len(images) != 0 {
			if conversation.ImageGroupInPrefix(messages[:i], message) {
				message.Content = conversation.TelegramImageGroupReference(message)
			} else {
				r.setImages(index, message.Content, images, conversation.ImageReferenceLabel(message))
				wireImages[index] = images
			}
		}
		r.appendHistory(message, ids)
	}
	if boundary == len(messages) {
		return len(r.Messages)
	}
	return wireBoundary
}

func (r *openAIRequest) appendHistory(message conversation.Message, ids *conversation.ToolCallIDs) {
	if r.gemini && message.ToolRound != nil {
		r.appendGeminiHistory(message)
		return
	}
	if message.ToolRound == nil {
		r.Messages = append(r.Messages, openAIMessage{Role: message.Role, Content: &message.Content})
		return
	}
	calls := make([]openAIToolCall, len(message.ToolRound.Calls))
	for i, call := range message.ToolRound.Calls {
		calls[i].ID, calls[i].Type = ids.Add(call.ID), "function"
		calls[i].Function.Name, calls[i].Function.Arguments = call.Name, call.Arguments
	}
	r.Messages = append(r.Messages, toolAssistantMessage(message.Content, calls))
	for i, call := range message.ToolRound.Calls {
		output := call.HistoryResult()
		r.Messages = append(r.Messages, openAIMessage{Role: "tool", Content: &output, ToolCallID: calls[i].ID})
	}
}

func openAIHistoryCalls(calls []openAIToolCall) []conversation.ToolCall {
	history := make([]conversation.ToolCall, len(calls))
	for i, call := range calls {
		history[i] = conversation.ToolCall{ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments}
	}
	return history
}

func (c openAIToolCall) valid(allowed map[string]bool) bool {
	args := strings.TrimSpace(c.Function.Arguments)
	return c.ID != "" && strings.TrimSpace(c.ID) == c.ID &&
		c.Type == "function" && allowed[c.Function.Name] &&
		strings.HasPrefix(args, "{") && json.Valid([]byte(c.Function.Arguments))
}

func (c openAIChoice) toolCalls() ([]openAIToolCall, error) {
	return c.toolCallsReporting(nil)
}

func (c openAIChoice) toolCallsReporting(reject func(string, string)) ([]openAIToolCall, error) {
	var calls []openAIToolCall
	var finish string
	if len(c.FinishReason) > 0 && json.Unmarshal(c.FinishReason, &finish) != nil {
		return nil, errInvalidOpenAIToolCall
	}
	if finish == "function_call" || (len(c.Message.LegacyFunctionCall) > 0 && string(c.Message.LegacyFunctionCall) != "null") {
		if reject != nil && finish == "function_call" && c.Message.Role == "assistant" &&
			(len(c.Message.ToolCalls) == 0 || string(c.Message.ToolCalls) == "null") {
			var legacy struct {
				Name      string  `json:"name"`
				Arguments *string `json:"arguments"`
			}
			if jsonv2.Unmarshal(c.Message.LegacyFunctionCall, &legacy) == nil && strings.TrimSpace(legacy.Name) != "" && legacy.Arguments != nil {
				reject(legacy.Name, *legacy.Arguments)
			}
		}
		return nil, errInvalidOpenAIToolCall
	}
	if len(c.Message.ToolCalls) > 0 && json.Unmarshal(c.Message.ToolCalls, &calls) != nil {
		if reject != nil && c.Message.Role == "assistant" && (finish == "" || finish == "tool_calls" || finish == "stop") {
			reportMalformedOpenAIToolCall(c.Message.ToolCalls, reject)
		}
		return nil, errInvalidOpenAIToolCall
	}
	if len(calls) == 0 {
		if finish == "tool_calls" {
			return nil, errInvalidOpenAIToolCall
		}
	} else if c.Message.Role != "assistant" || (finish != "" && finish != "tool_calls" && finish != "stop") {
		// Do not execute a partial/filtered response or a non-assistant call.
		return nil, errInvalidOpenAIToolCall
	}
	return calls, nil
}

// Inspect the first item that fails decoding, for display only. Do not use
// partially decoded calls for dispatch or guess a name from ambiguous JSON.
func reportMalformedOpenAIToolCall(batch json.RawMessage, reject func(string, string)) {
	var items []json.RawMessage
	if jsonv2.Unmarshal(batch, &items) != nil {
		return
	}
	for _, item := range items {
		var call openAIToolCall
		if json.Unmarshal(item, &call) == nil {
			continue
		}
		var fields struct {
			Function struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		}
		if jsonv2.Unmarshal(item, &fields) == nil && strings.TrimSpace(fields.Function.Name) != "" {
			args := string(fields.Function.Arguments)
			if strings.HasPrefix(args, `"`) {
				_ = json.Unmarshal(fields.Function.Arguments, &args)
			}
			reject(fields.Function.Name, args)
		}
		return
	}
}

func (r *openAIRequest) setImages(index int, text string, urls []vision.ModelImage, labels ...string) {
	parts := make([]openAIContentPart, 0, 1+len(urls))
	if text != "" {
		parts = append(parts, openAIContentPart{Type: "text", Text: text})
	}
	for _, label := range labels {
		if label != "" {
			parts = append(parts, openAIContentPart{Type: "text", Text: label})
		}
	}
	for _, url := range urls {
		parts = append(parts, openAIContentPart{Type: "image_url", ImageURL: &openAIImageURL{URL: url.DataURL()}})
	}
	if r.images == nil {
		r.images = make(map[int][]openAIContentPart)
	}
	r.images[index] = parts
}

func (r openAIRequest) encode() ([]byte, error) {
	return r.encodeForBudget(len(r.images) != 0)
}

func (r openAIRequest) requestLimit(hasImages bool) int {
	if hasImages {
		if r.gemini {
			return min(r.imageBudget.Limit(), geminiInlineLimit)
		}
		return r.imageBudget.Limit()
	}
	return maxToolRequestBytes
}

func (r openAIRequest) encodeSummary(operation string, parts map[int][]vision.ModelImage) ([]byte, error) {
	if IsUnboundedSummaryInput(operation) && (!r.gemini || len(parts) == 0) {
		return r.marshalWireRequest()
	}
	if r.gemini && len(parts) != 0 && operation == "model.compaction" {
		// Native Gemini compaction retains its existing visual checks.
		budget := r.imageBudget
		budget.ChatTokenBudget = 0
		if err := budget.CheckImageTokens(r.Model, parts, r.wireRequest(false), r.textCounter); err != nil {
			return nil, err
		}
	}
	return r.encode()
}

func (r openAIRequest) endsWithToolResult() bool {
	for i := len(r.Messages) - 1; i > 0; i-- {
		if len(r.images[i]) != 0 && r.Messages[i].Content == nil {
			continue
		}
		return r.Messages[i].Role == "tool"
	}
	return false
}

func (r openAIRequest) wireRequest(includePixels bool) any {
	if r.gemini {
		return r.geminiWire(includePixels)
	}
	if r.copilot != nil {
		return r.copilot.wire(r, includePixels)
	}
	var request any = r
	if len(r.images) != 0 {
		messages := make([]any, len(r.Messages))
		for i, message := range r.Messages {
			if parts, ok := r.images[i]; ok {
				if !includePixels {
					parts = slices.Clone(parts)
					for j := range parts {
						if parts[j].ImageURL != nil {
							parts[j].ImageURL = &openAIImageURL{}
						}
					}
				}
				messages[i] = struct {
					Role    string              `json:"role"`
					Content []openAIContentPart `json:"content"`
				}{Role: "user", Content: parts}
			} else {
				messages[i] = message
			}
		}
		request = struct {
			Model           string       `json:"model"`
			Messages        []any        `json:"messages"`
			Tools           []openAITool `json:"tools,omitempty"`
			ReasoningEffort string       `json:"reasoning_effort,omitempty"`
		}{r.Model, messages, r.Tools, r.ReasoningEffort}
	}
	return request
}

func (r openAIRequest) marshalWireRequest() ([]byte, error) {
	body, err := json.Marshal(r.wireRequest(true))
	if err != nil {
		return nil, errors.New("encode model request")
	}
	return body, nil
}

func (r openAIRequest) encodeForBudget(hasImages bool) ([]byte, error) {
	body, err := r.marshalWireRequest()
	if err != nil {
		return nil, err
	}
	if hasImages {
		if err := r.imageBudget.Check(len(body)); err != nil {
			return nil, err
		}
		if r.gemini && len(body) > geminiInlineLimit {
			return nil, &conversation.RequestBudgetExceeded{Cause: &LocalImageRequestOverflow{}, Check: "gemini_inline_wire", Unit: "bytes", Value: int64(len(body)), Limit: geminiInlineLimit}
		}
	} else if limit := r.requestLimit(false); (r.gemini || len(r.Tools) > 0) && len(body) > limit {
		cause := errOpenAIToolRequestTooLarge
		if r.gemini {
			cause = errGeminiRequestTooLarge
		}
		return nil, &conversation.RequestBudgetExceeded{Cause: cause, Check: "text_request_wire", Unit: "bytes", Value: int64(len(body)), Limit: int64(limit)}
	}
	return body, nil
}

func toolAssistantMessage(content string, calls []openAIToolCall) openAIMessage {
	assistant := openAIMessage{Role: "assistant", ToolCalls: calls}
	if content != "" {
		assistant.Content = &content
	}
	return assistant
}

func appendToolRound(ctx context.Context, turnTools *tools.TurnTools, input *openAIRequest, content string, calls []openAIToolCall, choice openAIChoice, ids *conversation.ToolCallIDs, imageParts *map[int][]vision.ModelImage, encode func(func() ([]byte, error)) ([]byte, error)) (*tools.TerminalReply, error) {
	wireCalls := slices.Clone(calls)
	for i := range wireCalls {
		wireCalls[i].ID = ids.Add(wireCalls[i].ID)
	}
	if reasoning := choice.copilotReasoning; len(reasoning) != 0 {
		if input.copilotReasoning == nil {
			input.copilotReasoning = make(map[string][]copilotObject)
		}
		input.copilotReasoning[wireCalls[0].ID] = reasoning
	}
	message := toolAssistantMessage(content, wireCalls)
	message.gemini = choice.gemini
	input.Messages = append(input.Messages, message)
	// Reserve space for all result envelopes (and their fallback content)
	// before executing anything. Bound actual output by its JSON wire size.
	fallback := `{"error":"tool result exceeds size limit"}`
	terminalIndex := slices.IndexFunc(calls, func(call openAIToolCall) bool {
		return turnTools.IsTerminal(call.Function.Name)
	})
	var skippedForTerminal string
	if terminalIndex >= 0 {
		skippedForTerminal = tools.SkipTerminalPeers(calls[terminalIndex].Function.Name)
	}
	for i, call := range wireCalls {
		output := fallback
		if terminalIndex >= 0 && i != terminalIndex {
			output = skippedForTerminal
		}
		input.Messages = append(input.Messages, openAIMessage{Role: "tool", Content: &output, ToolCallID: call.ID})
	}
	// A pending lookup can justify reserving a larger request envelope,
	// but only actual image parts can trigger recovery.
	var body []byte
	var err error
	if len(input.images) != 0 {
		body, err = encode(func() ([]byte, error) { return input.encode() })
	} else {
		mayRetrieve := terminalIndex < 0 && input.imageBudget.Limit() > maxToolRequestBytes && slices.ContainsFunc(calls, func(call openAIToolCall) bool {
			return call.Function.Name == conversation.ImageRetrievalTool
		})
		body, err = input.encodeForBudget(mayRetrieve)
		if _, ok := errors.AsType[*LocalImageRequestOverflow](err); ok {
			err = errOpenAIToolRequestTooLarge
		}
	}
	if err != nil {
		return nil, err
	}
	firstResult := len(input.Messages) - len(calls)
	fallbackJSON, _ := json.Marshal(fallback)
	historyCalls := openAIHistoryCalls(calls)
	record, err := conversation.RecordToolRound(ctx, content, historyCalls)
	if err != nil {
		return nil, err
	}
	var retrieved []*tools.RetrievedImage
	type boundedResult struct {
		position int
		output   string
		extra    int
	}
	var bounded []boundedResult
	var terminal *tools.TerminalReply
	for i := range calls {
		if terminalIndex >= 0 && i != terminalIndex {
			conversation.LogToolExecution(ctx, historyCalls[i], i, "skipped", "terminal_peer")
			if err := record(i, skippedForTerminal); err != nil {
				conversation.LogRemainingToolsSkipped(ctx, historyCalls, i+1, "prior_result_store_failed")
				return nil, err
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			conversation.LogRemainingToolsSkipped(ctx, historyCalls, i, "context_ended")
			return nil, err
		}
		result := turnTools.ExecuteLogged(ctx, historyCalls[i], i)
		if err := record(i, result.Output); err != nil {
			conversation.LogRemainingToolsSkipped(ctx, historyCalls, i+1, "prior_result_store_failed")
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			conversation.LogRemainingToolsSkipped(ctx, historyCalls, i+1, "context_ended")
			return nil, err
		}
		if result.Err != nil {
			conversation.LogRemainingToolsSkipped(ctx, historyCalls, i+1, "prior_execution_failed")
			return nil, result.Err
		}
		if result.Terminal != nil {
			terminal = result.Terminal
			continue
		}
		if result.Image != nil {
			retrieved = append(retrieved, result.Image)
		}
		if result.Image != nil || len(result.Output) <= maxToolResultBytes {
			resultJSON, _ := json.Marshal(result.Output)
			if result.Image != nil || len(resultJSON) <= maxToolResultBytes {
				bounded = append(bounded, boundedResult{i, result.Output, len(resultJSON) - len(fallbackJSON)})
			}
		}
	}
	// Preserve bounded outputs on visual requests and let exact serialization
	// recover the space taken by old history. For text, keep the usual
	// remaining-transcript limit and fallback behavior.
	visual := len(input.images) != 0 || len(retrieved) != 0
	remaining := maxToolRequestBytes - len(body)
	for _, result := range bounded {
		if visual || result.extra <= remaining {
			input.Messages[firstResult+result.position].Content = &result.output
			remaining -= result.extra
		}
	}
	// Chat Completions tool results must remain text. Add the labeled image
	// messages only after every result in the batch has been paired.
	for _, image := range retrieved {
		index := len(input.Messages)
		urls := []vision.ModelImage{image.Image.ForModel()}
		input.Messages = append(input.Messages, openAIMessage{Role: "user"})
		input.setImages(index, image.Label(), urls)
		(*imageParts)[index] = urls
	}
	return terminal, nil
}

func (p *OpenAI) chat(ctx context.Context, body []byte, strict bool, operation string, imageCount int, fromTool bool, validate func(openAIChoice) error) (choice openAIChoice, err error) {
	if err := ctx.Err(); err != nil {
		return choice, err
	}
	if p.gemini != nil {
		p.imageBudget.WarnOutbound(operation, len(body), imageCount)
		return p.gemini.chat(ctx, body, strict, operation, p.name, imageCount, validate)
	}
	if p.copilotInference != nil {
		p.imageBudget.WarnOutbound(operation, len(body), imageCount)
		return p.copilotInference.chat(ctx, body, strict, operation, p.name, imageCount, fromTool, validate)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return choice, errors.New("create model request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.key)
	compaction := operation == "model.compaction"
	const backend = "openai-compatible"
	var attempt *servicelog.InferenceAttempt
	generation := tracing.StartGeneration(ctx, backend, operation, p.name, body)
	phase := "request"
	defer func() {
		if err == nil {
			phase = ""
		} else {
			generation.Interrupted(err)
		}
		attempt.Finish(phase, "", err)
		generation.End(phase, "")
	}()
	p.imageBudget.WarnOutbound(operation, len(body), imageCount)
	dispatch, release, err := conversation.DispatchModelRequest(ctx)
	if err != nil {
		generation.NotDispatched()
		return choice, err
	}
	defer release()
	requestCtx, cancel := context.WithCancelCause(dispatch)
	defer cancel(nil)
	attempt = servicelog.StartInference(dispatch, backend, operation, p.name, len(body), imageCount)
	req = req.WithContext(requestCtx)
	logOpenAIJSONBody(attempt, "request", req.Header.Get("Content-Type"), body, nil, false)
	resp, err := p.http.Do(req)
	if err != nil {
		outcome := "no_response"
		if resp != nil {
			attempt.HTTP(resp.StatusCode)
			outcome = "response_unavailable"
		}
		attempt.JSONFailure("transport", outcome, err)
		generation.Interrupted(err)
		if requestCtx.Err() != nil {
			return choice, requestCtx.Err()
		}
		return choice, errors.New("model request failed")
	}
	defer resp.Body.Close()
	attempt.HTTP(resp.StatusCode)
	generation.HTTPStatus(resp.StatusCode)
	rawBody := resp.Body
	generation.CaptureResponse(resp)
	if resp.StatusCode != http.StatusOK {
		phase = "http_status"
		classifyInputLimit := IsUnboundedSummaryInput(operation)
		tooLarge := classifyInputLimit && resp.StatusCode == http.StatusRequestEntityTooLarge
		checkImageRefusal := imageCount != 0 && IsImageRefusalStatus(resp.StatusCode)
		timer := time.AfterFunc(errorBodyTimeout, func() { cancel(context.DeadlineExceeded) })
		b, readErr := ReadProviderErrorBody(resp, maxResponseBytes)
		timer.Stop()
		logOpenAIJSONBody(attempt, "response", resp.Header.Get("Content-Type"), b, readErr, len(b) > maxResponseBytes)
		if readErr != nil {
			generation.Interrupted(readErr)
			generation.Interrupted(context.Cause(req.Context()))
		}
		withDiagnostic := func(cause error) error {
			if readErr != nil || len(b) <= maxResponseBytes {
				return WithProviderDiagnostic(cause, string(b), readErr, maxResponseBytes)
			}
			// Keep the previously consumed prefix as the log and trace limit.
			// Subsequent reads are solely for the authorized error notice.
			logError := providerLogDiagnostic(cause, string(b), nil, maxResponseBytes)
			limit := providerOriginalLimit(ctx)
			if resp.ContentLength > int64(limit) {
				return &providerFailure{cause: logError, local: cause, state: ProviderOriginalExceedsDeliveryLimit}
			}
			timer := time.AfterFunc(providerOriginalTimeout, func() { cancel(context.DeadlineExceeded) })
			defer timer.Stop()
			var original strings.Builder
			if resp.ContentLength > int64(len(b)) {
				original.Grow(int(resp.ContentLength))
			}
			original.Write(b)
			_, err := io.Copy(&original, io.LimitReader(rawBody, int64(limit+1-len(b))))
			if original.Len() > limit {
				return &providerFailure{cause: logError, local: cause, state: ProviderOriginalExceedsDeliveryLimit}
			}
			if err == nil && resp.ContentLength > int64(original.Len()) {
				err = io.ErrUnexpectedEOF
			}
			return withProviderOriginal(logError, cause, original.String(), err, limit)
		}
		if readErr == nil && len(b) <= maxResponseBytes {
			var payload struct {
				Error InferenceError `json:"error"`
			}
			if json.Unmarshal(b, &payload) == nil {
				if resp.StatusCode == http.StatusTooManyRequests && (payload.Error.Code == "insufficient_quota" || payload.Error.Type == "insufficient_quota") {
					return choice, withDiagnostic(fmt.Errorf("model HTTP status %d", resp.StatusCode))
				}
				if payload.Error.Code == "model_not_found" || payload.Error.Type == "model_not_found" {
					return choice, withDiagnostic(fmt.Errorf("%w (HTTP %d)", ErrModelNotFound, resp.StatusCode))
				}
				tooLarge = tooLarge || classifyInputLimit && IsContextOverflow(payload.Error.Code, payload.Error.Type)
			}
			if !tooLarge && checkImageRefusal {
				payload.Error = InferenceError{}
				if jsonv2.Unmarshal(b, &payload) == nil && payload.Error.RefusesImageInput() {
					cause := &ImageInputUnsupportedError{Summary: strings.HasPrefix(operation, "model.memory.") || compaction}
					return choice, withDiagnostic(fmt.Errorf("%w (HTTP %d)", cause, resp.StatusCode))
				}
			}
		}
		if tooLarge {
			return choice, withDiagnostic(fmt.Errorf("%w (HTTP %d)", conversation.ErrCompactionInputTooLarge, resp.StatusCode))
		}
		return choice, MarkHTTPRejection(resp, withDiagnostic(fmt.Errorf("model HTTP status %d", resp.StatusCode)))
	}
	phase = "read_response"
	var response io.Reader = resp.Body
	unbounded := IsBackgroundMemory(operation)
	if !unbounded {
		response = io.LimitReader(response, maxResponseBytes+1)
	}
	b, err := io.ReadAll(response)
	logOpenAIJSONBody(attempt, "response", resp.Header.Get("Content-Type"), b, err, !unbounded && len(b) > maxResponseBytes)
	if err != nil {
		generation.Interrupted(err)
		generation.Interrupted(requestCtx.Err())
		return choice, errors.New("read model response")
	}
	if !unbounded && len(b) > maxResponseBytes {
		return choice, errors.New("model response exceeds size limit")
	}
	phase = "decode_response"
	var result struct {
		Choices []openAIChoice  `json:"choices"`
		Usage   json.RawMessage `json:"usage"`
	}
	if strict {
		// Duplicate fields could affect tool execution or a compaction commit.
		// Keep the legacy parser for ordinary text-only replies.
		err = jsonv2.Unmarshal(b, &result)
	} else {
		err = json.Unmarshal(b, &result)
	}
	if err != nil {
		logOpenAIDecodeFailure(attempt, b, err)
		return choice, errors.New("invalid model response")
	}
	attempt.Usage(result.Usage)
	if len(result.Choices) > 0 {
		choice = result.Choices[0]
		if operation == "model.complete" && choice.Message.Role == "assistant" && conversation.HasReasoningSummarySink(ctx) {
			choice.readChatProgress()
		}

	}
	phase = "validate_response"
	if err := requestCtx.Err(); err != nil {
		return choice, err
	}
	err = validate(choice)
	if err != nil {
		attempt.JSONFailure("validate_response", "response_rejected", errors.New(redactOpenAIString(err.Error(), "content", 0)))
	}
	return choice, err
}

// These are optional provider extensions. A different shape in an optional
// field must not make an otherwise valid chat reply fail to decode.
func (c *openAIChoice) readChatProgress() {
	text := func(raw json.RawMessage) string { var s string; _ = json.Unmarshal(raw, &s); return s }
	c.publicSummary = text(c.Message.ReasoningSummary)
	c.reasoningText = text(c.Message.ReasoningContent)
	if strings.TrimSpace(c.reasoningText) == "" {
		c.reasoningText = text(c.Message.Reasoning)
	}
	var parts []struct{ Type, Summary, Text string }
	_ = json.Unmarshal(c.Message.ReasoningDetails, &parts)
	for _, p := range parts {
		switch p.Type {
		case "reasoning.summary":
			if strings.TrimSpace(c.publicSummary) == "" {
				c.publicSummary = p.Summary
			}
		case "reasoning.text":
			if strings.TrimSpace(c.reasoningText) == "" {
				c.reasoningText = p.Text
			}
		}
	}
}
