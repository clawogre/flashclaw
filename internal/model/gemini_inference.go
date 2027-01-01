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
	"strconv"
	"strings"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
)

type geminiContent struct {
	Role  string `json:"role,omitempty"`
	Parts []any  `json:"parts"`
}

type geminiTool struct {
	FunctionDeclarations []geminiDeclaration `json:"functionDeclarations"`
}

type geminiDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"parametersJsonSchema"`
}

type geminiRequest struct {
	GenerationConfig map[string]any  `json:"generationConfig,omitempty"`
	System           *geminiContent  `json:"systemInstruction,omitempty"`
	Contents         []geminiContent `json:"contents"`
	Tools            []geminiTool    `json:"tools,omitempty"`
}

type geminiPart map[string]any

type geminiFunction struct {
	ID           string          `json:"id,omitempty"`
	Name         string          `json:"name"`
	Args         json.RawMessage `json:"args"`
	PartialArgs  json.RawMessage `json:"partialArgs"`
	WillContinue json.RawMessage `json:"willContinue"`
}

type geminiResult struct {
	ID       string            `json:"id,omitempty"`
	Name     string            `json:"name"`
	Response map[string]string `json:"response"`
}

// geminiRound is retained in the shared tool loop only until Complete returns.
// The parts are kept opaque so a signature stays on the exact part that carried it.
type geminiRound struct {
	parts []json.RawMessage
	calls []geminiFunction
}

// Request thought summaries only from known thinking model families.
func geminiThoughtSummaries(name string) bool {
	return strings.HasPrefix(name, "gemini-2.5-") || strings.HasPrefix(name, "gemini-3") || strings.HasPrefix(name, "gemini-4-hydrogen")
}

func (r openAIRequest) geminiWire(pixels bool) geminiRequest {
	var wire geminiRequest
	if r.geminiThoughts || r.ReasoningEffort != "" {
		thinking := map[string]any{}
		if r.geminiThoughts {
			thinking["includeThoughts"] = true
		}
		if r.ReasoningEffort != "" {
			thinking["thinkingLevel"] = r.ReasoningEffort
		}
		wire.GenerationConfig = map[string]any{"thinkingConfig": thinking}
	}
	var calls map[string]geminiFunction
	var system []any
	if prompt := copilotText(r.Messages[0]); prompt != "" {
		system = append(system, geminiPart{"text": prompt})
	}
	for index := 1; index < len(r.Messages); index++ {
		message := r.Messages[index]
		text := copilotText(message)
		role := "user"
		var parts []any
		switch {
		case message.Role == "system":
			system = append(system, geminiPart{"text": text})
			continue
		case message.gemini != nil:
			role = "model"
			calls = make(map[string]geminiFunction, len(message.ToolCalls))
			for i, call := range message.ToolCalls {
				calls[call.ID] = message.gemini.calls[i]
			}
			for _, part := range message.gemini.parts {
				parts = append(parts, part)
			}
		case message.Role == "tool":
			// The provider expects the full batch in one user content and in
			// the order of the model's functionCall parts, including repeats.
			for ; index < len(r.Messages) && r.Messages[index].Role == "tool"; index++ {
				result := r.Messages[index]
				call := calls[result.ToolCallID]
				parts = append(parts, geminiPart{"functionResponse": geminiResult{
					ID: call.ID, Name: call.Name, Response: map[string]string{"output": copilotText(result)},
				}})
			}
			index--
		case len(r.images[index]) > 0:
			for _, part := range r.images[index] {
				if part.ImageURL == nil {
					parts = append(parts, geminiPart{"text": part.Text})
					continue
				}
				media, data, _ := strings.Cut(strings.TrimPrefix(part.ImageURL.URL, "data:"), ";base64,")
				if !pixels {
					data = ""
				}
				parts = append(parts, geminiPart{"inlineData": map[string]string{"mimeType": media, "data": data}})
			}
		default:
			if message.Role == "assistant" {
				role = "model"
			}
			if text != "" {
				parts = append(parts, geminiPart{"text": text})
			}
		}
		if len(parts) != 0 {
			wire.Contents = append(wire.Contents, geminiContent{Role: role, Parts: parts})
		}
	}
	if len(system) != 0 {
		wire.System = &geminiContent{Parts: system}
	}
	if len(r.Tools) != 0 {
		var declarations []geminiDeclaration
		for _, tool := range r.Tools {
			def := tool.Function
			declarations = append(declarations, geminiDeclaration{def.Name, def.Description, def.Parameters})
		}
		wire.Tools = []geminiTool{{FunctionDeclarations: declarations}}
	}
	return wire
}

func (r *openAIRequest) appendGeminiHistory(message conversation.Message) {
	// Stored tool rounds may come from any provider or an interrupted turn.
	// Preserve their transcript without presenting them as active Gemini calls.
	raw, _ := json.Marshal(message.ToolRound)
	text := message.Content + "\nHistorical tool round: " + string(raw)
	r.Messages = append(r.Messages, openAIMessage{Role: "assistant", Content: &text})
}

var (
	errGeminiStream         = errors.New("invalid or incomplete Gemini stream")
	errGeminiMalformedFrame = fmt.Errorf("%w: malformed JSON frame", errGeminiStream)
	errGeminiProviderFrame  = fmt.Errorf("%w: provider error frame", errGeminiStream)
)

func (g *Gemini) chat(ctx context.Context, body []byte, operation, name string, imageCount int,
	validate func(openAIChoice) error) (choice openAIChoice, err error) {
	var attempt *servicelog.InferenceAttempt
	generation := tracing.StartGeneration(ctx, "google-gemini", operation, name, nil)
	generation.OmitRequest("gemini_opaque_state")
	generation.OmitWireResponse("gemini_opaque_state", nil)
	phase := "request"
	var diagnostic *InferenceDiagnostic
	defer func() { err = diagnostic.Wrap(ctx, err) }()
	defer func() {
		if err == nil {
			phase = ""
		}
		generation.Interrupted(err)
		reason := ""
		switch {
		case errors.Is(err, errGeminiMalformedFrame):
			reason = "malformed_frame"
		case errors.Is(err, errGeminiProviderFrame):
			reason = "provider_error_frame"
		case errors.Is(err, errGeminiStream):
			reason = "invalid_stream"
		}
		attempt.Finish(phase, reason, err)
		generation.End(phase, "")
	}()
	dispatch, release, err := conversation.DispatchModelRequest(ctx)
	if err != nil {
		generation.NotDispatched()
		return choice, err
	}
	defer release()
	requestCtx, cancel := context.WithTimeout(dispatch, InferenceRequestTimeout)
	defer cancel()
	attempt = servicelog.StartInference(dispatch, "google-gemini", operation, name, len(body), imageCount)
	diagnostic = BeginInferenceDiagnostic()
	resp, err := g.request(requestCtx, http.MethodPost, "/models/"+name+":streamGenerateContent?alt=sse", body)
	if err != nil {
		return choice, err
	}
	defer resp.Body.Close()
	diagnostic.Response(resp, true)
	attempt.HTTP(resp.StatusCode)
	generation.HTTPStatus(resp.StatusCode)
	if resp.StatusCode != http.StatusOK {
		phase = "http_status"
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return choice, ErrModelNotFound
		case IsUnboundedSummaryInput(operation) && resp.StatusCode == http.StatusRequestEntityTooLarge:
			return choice, conversation.ErrCompactionInputTooLarge
		default:
			return choice, MarkHTTPRejection(resp, fmt.Errorf("Gemini inference HTTP status %d", resp.StatusCode))
		}
	}
	phase = "decode_response"
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if media != "text/event-stream" {
		diagnostic.Mark(InferenceWrongMedia)
		return choice, errGeminiStream
	}
	choice, err = readGeminiStream(resp.Body, name, generation,
		operation == "model.complete" && conversation.HasReasoningSummarySink(ctx), IsBackgroundMemory(operation), attempt, diagnostic, func(name, args string) {
			if operation == "model.complete" {
				tools.ReportInvalidToolCall(ctx, name, args)
			}
		})
	if requestCtx.Err() != nil {
		return openAIChoice{}, requestCtx.Err()
	}
	if dispatch.Err() != nil {
		return openAIChoice{}, dispatch.Err()
	}
	if err != nil {
		return choice, err
	}
	phase = "validate_response"
	diagnostic.Stage = InferenceValidate
	if err := validate(choice); err != nil {
		return openAIChoice{}, err
	}
	return choice, nil
}

type geminiEvent struct {
	Error        json.RawMessage `json:"error"`
	ModelVersion string          `json:"modelVersion"`
	Candidates   []struct {
		Index   int `json:"index"`
		Content struct {
			Role  string            `json:"role"`
			Parts []json.RawMessage `json:"parts"`
		} `json:"content"`
		Finish string `json:"finishReason"`
	} `json:"candidates"`
	Usage geminiUsage `json:"usageMetadata"`
}

type geminiUsage struct {
	Prompt            *int64           `json:"promptTokenCount"`
	Candidates        *int64           `json:"candidatesTokenCount"`
	Cached            *int64           `json:"cachedContentTokenCount"`
	Thoughts          *int64           `json:"thoughtsTokenCount"`
	ToolPrompt        *int64           `json:"toolUsePromptTokenCount"`
	Total             *int64           `json:"totalTokenCount"`
	PromptDetails     *json.RawMessage `json:"promptTokensDetails"`
	CacheDetails      *json.RawMessage `json:"cacheTokensDetails"`
	CandidatesDetails *json.RawMessage `json:"candidatesTokensDetails"`
	ToolPromptDetails *json.RawMessage `json:"toolUsePromptTokensDetails"`
}

func (u geminiUsage) trace(generation *tracing.Generation) {
	// Keep the actual counters distinct, including auxiliary tool input.
	raw, _ := json.Marshal(map[string]*int64{
		"prompt_token_count": u.Prompt, "candidates_token_count": u.Candidates,
		"cached_content_token_count": u.Cached, "thoughts_token_count": u.Thoughts,
		"tool_use_prompt_token_count": u.ToolPrompt, "total_tokens": u.Total,
	})
	generation.ResponseDetails("", raw)
}

func readGeminiStream(body io.Reader, name string, generation *tracing.Generation, includeThoughts, unbounded bool, attempt *servicelog.InferenceAttempt, diagnostic *InferenceDiagnostic, rejectCall func(string, string)) (openAIChoice, error) {
	body = diagnostic.TrackBody(body)
	const limit = 16 << 20
	limited := &io.LimitedReader{R: body, N: limit + 1}
	if !unbounded {
		body = limited
	}
	scanner := NewInferenceLines(body, 4096, maxResponseBytes, unbounded)
	var data bytes.Buffer
	hasData := false
	var text, summary strings.Builder
	round := &geminiRound{}
	finished := false
	requiresSignature := strings.HasPrefix(name, "gemini-3")
	seenIDs := make(map[string]bool)
	var calls []openAIToolCall
	firstSigned := false
	for scanner.Scan() {
		line := scanner.Bytes()
		// A named error terminates inference even when its data is absent or
		// uses an error shape other than the ordinary JSON envelope.
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		if string(field) == "event" && string(value) == "error" {
			attempt.StreamFrame(time.Now(), "error", 0)
			diagnostic.Mark(InferenceExplicitFailure)
			return openAIChoice{}, errGeminiProviderFrame
		}
		if string(field) == "data" {
			if hasData {
				data.WriteByte('\n')
			}
			hasData = true
			data.Write(value)
			if !unbounded && data.Len() > maxResponseBytes {
				diagnostic.Mark(InferenceReadLimit)
				return openAIChoice{}, errGeminiStream
			}
			continue
		}
		if len(line) != 0 || !hasData {
			continue
		}
		arrived := time.Now()
		generation.FirstEvent()
		raw := data.Bytes()
		var event geminiEvent
		if !jsontext.Value(raw).IsValid() || jsonv2.Unmarshal(raw, &event) != nil {
			attempt.StreamFrame(arrived, "malformed", len(raw))
			diagnostic.Mark(InferenceMalformed)
			return openAIChoice{}, errGeminiMalformedFrame
		}
		if len(event.Error) != 0 {
			attempt.StreamFrame(arrived, "error", len(raw))
			diagnostic.Mark(InferenceExplicitFailure)
			return openAIChoice{}, errGeminiProviderFrame
		}
		requiresSignature = requiresSignature || strings.HasPrefix(event.ModelVersion, "gemini-3")
		if event.Usage != (geminiUsage{}) {
			event.Usage.trace(generation)
		}
		kind := "gemini_data"
		if len(event.Candidates) == 0 && event.Usage != (geminiUsage{}) {
			kind = "gemini_usage"
		}
		attempt.StreamFrame(arrived, kind, len(raw))
		if attempt != nil && event.Usage != (geminiUsage{}) {
			usage, _ := json.Marshal(event.Usage)
			attempt.Usage(usage)
		}
		data.Reset()
		hasData = false
		if len(event.Candidates) == 0 {
			continue
		}
		if finished || len(event.Candidates) != 1 {
			return openAIChoice{}, errGeminiStream
		}
		candidate := event.Candidates[0]
		if candidate.Index != 0 || (candidate.Content.Role != "" && candidate.Content.Role != "model") {
			return openAIChoice{}, errGeminiStream
		}
		for _, rawPart := range candidate.Content.Parts {
			var part struct {
				Text      *string         `json:"text"`
				Thought   bool            `json:"thought"`
				Signature string          `json:"thoughtSignature"`
				Function  *geminiFunction `json:"functionCall"`
			}
			if jsonv2.Unmarshal(rawPart, &part, jsonv2.RejectUnknownMembers(true)) != nil {
				return openAIChoice{}, errGeminiStream
			}
			round.parts = append(round.parts, rawPart)
			switch {
			case part.Function != nil:
				f := *part.Function
				// Omitted args represent a no-argument call. An explicit
				// value must be a complete JSON object. Only an absent or
				// false continuation flag is valid for this request mode.
				if len(f.Args) == 0 {
					f.Args = json.RawMessage("{}")
				}
				var obj map[string]json.RawMessage
				if part.Thought || part.Text != nil || f.Name == "" || len(f.PartialArgs) != 0 ||
					(len(f.WillContinue) != 0 && string(f.WillContinue) != "false") ||
					jsonv2.Unmarshal(f.Args, &obj) != nil || obj == nil ||
					(f.ID != "" && (seenIDs[f.ID] || strings.TrimSpace(f.ID) != f.ID)) {
					rejectCall(f.Name, string(f.Args))
					return openAIChoice{}, errInvalidOpenAIToolCall
				}
				if len(calls) == 0 {
					firstSigned = part.Signature != ""
				}
				seenIDs[f.ID] = true
				round.calls = append(round.calls, f)
				call := openAIToolCall{ID: "gemini_call_" + strconv.Itoa(len(calls)+1), Type: "function"}
				call.Function.Name, call.Function.Arguments = f.Name, string(f.Args)
				calls = append(calls, call)
			case part.Text != nil:
				if part.Thought {
					if includeThoughts {
						summary.WriteString(*part.Text)
					}
				} else {
					if !unbounded && text.Len()+len(*part.Text) > maxResponseBytes {
						diagnostic.Mark(InferenceReadLimit)
						return openAIChoice{}, errGeminiStream
					}
					generation.CompletionStarted()
					text.WriteString(*part.Text)
				}
			case part.Signature == "":
				return openAIChoice{}, errGeminiStream
			}
		}
		if candidate.Finish != "" {
			diagnostic.ObserveTerminal("finishReason")
			if candidate.Finish != "STOP" {
				diagnostic.Mark(InferenceExplicitFailure)
				return openAIChoice{}, errGeminiStream
			}
			finished = true
		}
	}
	if err := scanner.Err(); err != nil {
		diagnostic.ReadError(err)
		generation.Interrupted(err)
		return openAIChoice{}, errGeminiStream
	}
	switch {
	case !unbounded && limited.N <= 0:
		diagnostic.Mark(InferenceReadLimit)
		return openAIChoice{}, errGeminiStream
	case hasData || !finished:
		if finished {
			diagnostic.Mark(InferenceReadInterrupted)
		} else {
			diagnostic.EndStream()
		}
		return openAIChoice{}, errGeminiStream
	}
	if requiresSignature && len(calls) > 0 && !firstSigned {
		rejectCall(calls[0].Function.Name, calls[0].Function.Arguments)
		return openAIChoice{}, errInvalidOpenAIToolCall
	}
	var choice openAIChoice
	choice.publicSummary = summary.String()
	choice.gemini = round
	choice.Message.Role, choice.Message.Content = "assistant", text.String()
	choice.FinishReason = json.RawMessage(`"stop"`)
	if len(calls) != 0 {
		choice.Message.ToolCalls, _ = json.Marshal(calls)
	}
	return choice, nil
}
