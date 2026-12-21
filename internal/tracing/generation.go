package tracing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type Generation struct {
	streamCounts    map[string]int64
	messagesUsage   bool
	span            trace.Span
	now             func() time.Time
	queue           *exportQueue
	turn            *Turn
	local           localEvent
	dispatched      bool
	ended           bool
	previewMissing  bool
	requestModel    string
	request         []byte
	response        *responseCapture
	streamOutput    []byte
	responsePreview []byte
	responseModel   string
	usage           map[string]any
	interruption    string
	start, first    time.Time
	completion      time.Time

	genericOTLP      bool
	captureRawBodies bool
}

const dropGeneration = attribute.Key("flashclaw.internal.drop_generation")

// StartGeneration opens an inference attempt after acquiring credentials.
// No transport options are used to construct span attributes.
func StartGeneration(ctx context.Context, backend, operation, model string, body []byte) *Generation {
	recorder, _ := ctx.Value(recorderKey{}).(*Recorder)
	turn, _ := ctx.Value(turnKey{}).(*Turn)
	if recorder == nil || turn == nil {
		return nil
	}
	start := turn.now()
	attempt := turn.attempts.Add(1)
	var attrs []attribute.KeyValue
	if recorder.genericOTLP {
		attrs = []attribute.KeyValue{attribute.String("gen_ai.operation.name", "chat"), attribute.String("gen_ai.provider.name", backend), attribute.String("flashclaw.turn_id", turn.id), attribute.Int64("flashclaw.attempt", attempt)}
		if model != "" && len(model) <= 256 {
			attrs = append(attrs, attribute.String("gen_ai.request.model", model))
		}
	} else {
		attrs = []attribute.KeyValue{attribute.String("langfuse.observation.type", "generation"), attribute.String(traceName, turn.name), attribute.String(metadata+"turn_id", turn.id), attribute.String(metadata+"backend", backend), attribute.String(metadata+"attempt", strconv.FormatInt(attempt, 10))}
	}
	_, span := recorder.tracer.Start(trace.ContextWithSpan(ctx, turn.span), operation, trace.WithTimestamp(start), trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(recorder.deployment...), trace.WithAttributes(sessionAttributes(ctx, attrs)...))
	g := &Generation{genericOTLP: recorder.genericOTLP, span: span, now: turn.now, queue: recorder.queue, start: start,
		captureRawBodies: recorder.captureRawBodies, requestModel: model, request: body, turn: turn, dispatched: true}
	if turn.local != nil {
		g.local = localEvent{"backend": backend, "attempt": attempt, "parent_span_id": turn.span.SpanContext().SpanID().String()}
	}
	return g
}

// NotDispatched preserves the legacy span for preflight failures while excluding
// them from the local record of dispatched model requests.
func (g *Generation) NotDispatched() {
	if g != nil {
		g.dispatched = false
	}
}

// CaptureRequest supplies a request body after provider-specific privacy checks.
func (g *Generation) CaptureRequest(body []byte) {
	if g != nil {
		g.request = body
	}
}

// OmitRequest records a fixed reason for withholding request content.
func (g *Generation) OmitRequest(reason string) {
	if g != nil {
		g.request = nil
		g.setContent(metadata+"input_loss", "input_loss", reason, reason)
	}
}

func (g *Generation) HTTPStatus(code int) {
	if g != nil {
		g.setContent(metadata+"http_status", "http_status", strconv.Itoa(code), code)
	}
}

func (g *Generation) FirstEvent() {
	if g != nil && g.first.IsZero() {
		g.first = g.now()
	}
}

func (g *Generation) CompletionStarted() {
	if g != nil && g.completion.IsZero() {
		g.completion = g.now()
	}
}

// CaptureResponse observes the bytes consumed by the provider parser without
// changing its reads, limits or ownership of the original body.
func (g *Generation) CaptureResponse(resp *http.Response) {
	if g == nil {
		return
	}
	capture := &responseCapture{ReadCloser: resp.Body, length: resp.ContentLength}
	g.response = capture
	resp.Body = capture
}

type responseCapture struct {
	io.ReadCloser
	length, bytesRead         int64
	body                      []byte
	eof, readError, oversized bool
}

func (r *responseCapture) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.bytesRead += int64(n)
	if !r.oversized {
		if n > PayloadLimit-len(r.body) {
			r.oversized = true
			r.body = nil
		} else {
			r.body = append(r.body, p[:n]...)
		}
	}
	if err == io.EOF {
		r.eof = true
	} else if err != nil {
		r.readError = true
	}
	return n, err
}

// StreamOutput supplies a structured SSE preview independently of raw wire export.
func (g *Generation) StreamOutput(body []byte) {
	// Even if the preview cannot be encoded, retain the SSE capture mode.
	if body == nil {
		g.previewMissing = true
		body = []byte("{}")
	}
	g.streamOutput = body
}

// OmitWireResponse records a fixed loss reason and an optional preview that
// the provider has checked for sensitive content. No response bytes are read.
func (g *Generation) OmitWireResponse(reason string, preview []byte) {
	if g == nil {
		return
	}
	g.setContent(metadata+"output_loss", "output_loss", reason, reason)
	if len(preview) <= PayloadLimit {
		g.responsePreview = preview
	} else if g.local != nil {
		g.local["output_loss"] = "size_limit"
	}
}

// ResponseDetails keeps only the model and usage from streamed responses.
func (g *Generation) ResponseDetails(model string, rawUsage json.RawMessage) {
	if g == nil {
		return
	}
	if model != "" {
		g.responseModel = model
	}
	g.GenAIStreamUsage(rawUsage, false)
	if value, ok := parseJSON(rawUsage); ok {
		if usage, ok := value.(map[string]any); ok {
			g.usage = usage
		}
	}
}

// Interrupted records a fixed reason even when the caller maps a transport
// error to a public error that omits its cause.
func (g *Generation) Interrupted(err error) {
	if g == nil || err == nil {
		return
	}
	var networkErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkErr) && networkErr.Timeout():
		g.interruption = "timeout"
	case errors.Is(err, context.Canceled):
		g.interruption = "canceled"
	}
}

// End records fixed failure labels and the measured provider interval.
func (g *Generation) End(phase, reason string) {
	if g == nil || g.ended {
		return
	}
	g.ended = true
	finished := g.now()
	if phase != "" {
		if g.interruption != "" {
			reason = g.interruption
		}
		g.span.SetStatus(codes.Error, phase)
		g.setContent(metadata+"failure_phase", "failure_phase", phase, phase)
		if reason != "" {
			g.setContent(metadata+"failure_reason", "failure_reason", reason, reason)
		}
	}
	if !g.first.IsZero() {
		g.setAttr(metadata+"first_event_ms", strconv.FormatInt(g.first.Sub(g.start).Milliseconds(), 10))
	}
	if !g.completion.IsZero() {
		g.setAttr("langfuse.observation.completion_start_time", g.completion.UTC().Format(time.RFC3339Nano))
	}
	fits := g.recordContent()
	if !fits {
		if g.queue != nil {
			g.queue.logger.Error("Trace export generation exceeds size limit")
		}
		g.span.SetAttributes(dropGeneration.Bool(true))
		if g.local == nil {
			g.span.End(trace.WithTimestamp(finished))
			return
		}
	}
	if fits {
		inputValue, _ := parseJSON(g.request)
		input, _ := inputValue.(map[string]any)
		if settings := modelParameters(input); len(settings) != 0 && withinPreviewDepth(settings, 0) {
			g.setJSONObject("langfuse.observation.model.parameters", settings)
		}
	}
	model := g.responseModel
	output := map[string]any{"usage": g.usage}
	if g.response != nil {
		value, _ := parseJSON(g.response.body)
		if object, ok := value.(map[string]any); ok {
			output = object
			model, _ = object["model"].(string)
		}
	}
	if g.genericOTLP {
		if model != "" && len(model) <= 256 {
			g.span.SetAttributes(attribute.String("gen_ai.response.model", model))
		}
		g.recordGenAIUsage(output)
	}
	if model == "" {
		model = g.requestModel
	}
	if model != "" && len(model) <= 256 {
		g.setContent("langfuse.observation.model.name", "model", model, model)
	}
	if usage := tokenUsage(output); len(usage) != 0 {
		if fits && !g.genericOTLP {
			g.setJSONObject("langfuse.observation.usage_details", usage)
		}
		if g.local != nil {
			g.local["usage"] = usage
		}
	}
	if g.local != nil && g.dispatched {
		if g.local["output"] == nil && g.local["output_loss"] == nil && g.local["http_status"] == nil {
			g.local["output_loss"] = "no_response"
		}
		g.local["duration_ms"] = finished.Sub(g.start).Milliseconds()
		g.turn.mu.Lock()
		if !g.turn.ended {
			g.turn.local.emit("generation.end", finished, g.span.SpanContext(), g.local)
		}
		g.turn.mu.Unlock()
	}
	g.span.End(trace.WithTimestamp(finished))
}

// Map only verified content from the provider boundary; the local sink and
// Langfuse keep their original representation. Never re-read an omitted body.
func (g *Generation) setAttr(key, value string) {
	if g.genericOTLP {
		switch key {
		case "langfuse.observation.model.name", "langfuse.observation.usage_details":
			return // typed fields recorded separately
		case "langfuse.observation.input":
			g.span.SetAttributes(genAIInput(value)...)
			return
		case "langfuse.observation.output":
			key, value = genAIOutput(value)
		default:
			key = "flashclaw." + strings.TrimPrefix(strings.TrimPrefix(key, metadata), "langfuse.observation.")
		}
	}
	g.span.SetAttributes(attribute.String(key, value))
}

func (g *Generation) setContent(attributeKey, localKey, value string, localValue any) {
	g.setAttr(attributeKey, value)
	if g.local != nil {
		g.local[localKey] = localValue
	}
}

func (g *Generation) contentTooLarge(field string) bool {
	if g.local != nil {
		g.local[field+"_loss"] = "size_limit"
		if g.request != nil && g.local["input_loss"] == nil {
			g.local["input_loss"] = "generation_size_limit"
		}
		if (g.response != nil || g.responsePreview != nil) && g.local["output_loss"] == nil {
			g.local["output_loss"] = "generation_size_limit"
		}
	}
	return false
}

func (g *Generation) recordContent() bool {
	if len(g.request) > PayloadLimit {
		return g.contentTooLarge("input")
	}
	r := g.response
	var wrapped []byte
	var rawResponse string
	var localOutput any
	var localLoss string
	if r != nil {
		// For SSE, the separate wire limit applies only when exporting the raw field.
		if (g.streamOutput == nil || g.captureRawBodies) && (r.oversized || r.length > PayloadLimit) {
			return g.contentTooLarge("output")
		}
		if g.streamOutput != nil {
			if g.captureRawBodies {
				var fits bool
				rawResponse, fits = encodeWireBody(r.body)
				if !fits {
					return g.contentTooLarge("output")
				}
			}
			if len(g.streamOutput) > PayloadLimit {
				return g.contentTooLarge("output")
			}
			wrapped = streamPreview(g.streamOutput)
			if g.local != nil {
				if !g.previewMissing && bytes.Equal(wrapped, g.streamOutput) {
					localOutput = localBody(wrapped)
				} else {
					localLoss = "invalid_preview"
				}
			}
		} else {
			validText := utf8.Valid(r.body)
			var output string
			// An image URL may also be rewritten in Output during ingestion.
			if g.captureRawBodies && (!validText || bytes.Contains(r.body, []byte("data:image/"))) {
				var fits bool
				rawResponse, fits = encodeWireBody(r.body)
				if !fits {
					return g.contentTooLarge("output")
				}
			}
			if validText {
				output = string(r.body)
				localOutput = localBody(output)
			} else {
				localLoss = "invalid_utf8"
				output = "[Response bytes are not UTF-8. Raw body capture is disabled.]"
				if rawResponse != "" {
					output = "[Response bytes are not UTF-8. See raw_response_gzip_base64.]"
				}
			}
			// Langfuse interprets JSON-valued attributes. A JSON string wrapper
			// keeps the response as text, including JSON whitespace and emptiness.
			wrapped, _ = json.Marshal(output)
			if len(wrapped) > PayloadLimit {
				return g.contentTooLarge("output")
			}
		}
	}
	if g.request != nil {
		if g.captureRawBodies {
			rawRequest, fits := encodeWireBody(g.request)
			if !fits {
				return g.contentTooLarge("input")
			}
			g.setContent(metadata+"raw_request_gzip_base64", "raw_request_gzip_base64", rawRequest, rawRequest)
		}
		input := string(g.request)
		g.setAttr("langfuse.observation.input", input)
		if g.local != nil {
			if utf8.ValidString(input) {
				g.local["input"] = localBody(input)
			} else {
				g.local["input_loss"] = "invalid_utf8"
			}
		}
	}
	if r == nil {
		if g.responsePreview != nil {
			preview := string(g.responsePreview)
			g.setContent("langfuse.observation.output", "output", preview, localBody(preview))
		}
		return true
	}
	if rawResponse != "" {
		g.setContent(metadata+"raw_response_gzip_base64", "raw_response_gzip_base64", rawResponse, rawResponse)
	}
	g.setAttr("langfuse.observation.output", string(wrapped))
	if g.local != nil {
		if localOutput != nil {
			g.local["output"] = localOutput
		}
		if localLoss != "" {
			g.local["output_loss"] = localLoss
		}
	}
	switch {
	case r.readError || (r.eof && r.length > r.bytesRead):
		g.setContent(metadata+"output_loss", "output_loss", "read_error", "read_error")
	case !r.eof && (r.length < 0 || r.length != r.bytesRead):
		g.setContent(metadata+"output_loss", "output_loss", "body_not_fully_read", "body_not_fully_read")
	}
	return true
}

func (g *Generation) setJSONObject(key string, object any) {
	if raw, err := json.Marshal(object); err == nil {
		g.setAttr(key, string(raw))
	}
}

func modelParameters(body map[string]any) map[string]any {
	settings := make(map[string]any)
	add := func(key string, value any) {
		switch v := value.(type) {
		case string:
			if len(v) <= 256 {
				settings[key] = v
			}
		case bool, json.Number:
			settings[key] = value
		}
	}
	for _, key := range []string{"stream", "store", "temperature", "top_p", "max_tokens", "max_completion_tokens", "max_output_tokens",
		"seed", "parallel_tool_calls", "tool_choice", "reasoning_effort", "frequency_penalty", "presence_penalty"} {
		add(key, body[key])
	}
	reasoning, _ := body["reasoning"].(map[string]any)
	add("reasoning.effort", reasoning["effort"])
	add("reasoning.summary", reasoning["summary"])
	text, _ := body["text"].(map[string]any)
	add("text.verbosity", text["verbosity"])
	return settings
}

func tokenUsage(body map[string]any) map[string]int64 {
	usage, _ := body["usage"].(map[string]any)
	if len(usage) == 0 {
		return nil
	}
	result := make(map[string]int64)
	for _, key := range []string{"prompt_token_count", "candidates_token_count", "cached_content_token_count", "thoughts_token_count", "tool_use_prompt_token_count"} {
		if count, ok := tokenCount(usage[key]); ok {
			result[key] = count
		}
	}
	for _, pair := range []struct{ key, openAI, responses, detail, bucket string }{
		{"input", "prompt_tokens", "input_tokens", "cached_tokens", "input_cached_tokens"},
		{"output", "completion_tokens", "output_tokens", "reasoning_tokens", "output_reasoning_tokens"},
	} {
		count, ok := tokenCount(usage[pair.responses])
		detailsKey := pair.responses + "_details"
		if !ok {
			count, ok = tokenCount(usage[pair.openAI])
			detailsKey = pair.openAI + "_details"
		}
		if !ok {
			continue
		}
		details, _ := usage[detailsKey].(map[string]any)
		if subset, ok := tokenCount(details[pair.detail]); ok && subset <= count {
			count -= subset
			result[pair.bucket] = subset
		}
		result[pair.key] = count
	}
	if total, ok := tokenCount(usage["total_tokens"]); ok {
		result["total"] = total
	}
	return result
}

func tokenCount(value any) (int64, bool) {
	n, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	count, err := n.Int64()
	return count, err == nil && count >= 0
}
