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
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type Generation struct {
	span            trace.Span
	now             func() time.Time
	queue           *exportQueue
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

	captureRawBodies bool
}

const dropGeneration = attribute.Key("flashclaw.internal.drop_generation")

// StartGeneration is called once per inference POST, after acquiring credentials.
// No transport options are used to construct span attributes.
func StartGeneration(ctx context.Context, backend, operation, model string, body []byte) *Generation {
	recorder, _ := ctx.Value(recorderKey{}).(*Recorder)
	turn, _ := ctx.Value(turnKey{}).(*Turn)
	if recorder == nil || turn == nil {
		return nil
	}
	start := turn.now()
	_, span := recorder.tracer.Start(trace.ContextWithSpan(ctx, turn.span), operation,
		trace.WithTimestamp(start), trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(recorder.deployment...),
		trace.WithAttributes(
			attribute.String("langfuse.observation.type", "generation"),
			attribute.String(traceName, turn.name),
			attribute.String(metadata+"turn_id", turn.id),
			attribute.String(metadata+"backend", backend),
			attribute.String(metadata+"attempt", strconv.FormatInt(turn.attempts.Add(1), 10)),
		))
	return &Generation{span: span, now: turn.now, queue: recorder.queue, start: start, captureRawBodies: recorder.captureRawBodies, requestModel: model, request: body}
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
		g.span.SetAttributes(attribute.String(metadata+"input_loss", reason))
	}
}

func (g *Generation) HTTPStatus(code int) {
	if g != nil {
		g.span.SetAttributes(attribute.String(metadata+"http_status", strconv.Itoa(code)))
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
	g.span.SetAttributes(attribute.String(metadata+"output_loss", reason))
	if len(preview) <= PayloadLimit {
		g.responsePreview = preview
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
	if g == nil {
		return
	}
	finished := g.now()
	if phase != "" {
		if g.interruption != "" {
			reason = g.interruption
		}
		g.span.SetStatus(codes.Error, phase)
		g.span.SetAttributes(attribute.String(metadata+"failure_phase", phase))
		if reason != "" {
			g.span.SetAttributes(attribute.String(metadata+"failure_reason", reason))
		}
	}
	if !g.first.IsZero() {
		g.span.SetAttributes(attribute.String(metadata+"first_event_ms", strconv.FormatInt(g.first.Sub(g.start).Milliseconds(), 10)))
	}
	if !g.completion.IsZero() {
		g.span.SetAttributes(attribute.String("langfuse.observation.completion_start_time", g.completion.UTC().Format(time.RFC3339Nano)))
	}
	if !g.recordContent() {
		g.queue.logger.Error("Langfuse generation exceeds size limit")
		g.span.SetAttributes(dropGeneration.Bool(true))
		g.span.End(trace.WithTimestamp(finished))
		return
	}
	inputValue, _ := parseJSON(g.request)
	input, _ := inputValue.(map[string]any)
	model := g.responseModel
	output := map[string]any{"usage": g.usage}
	if g.response != nil {
		value, _ := parseJSON(g.response.body)
		if object, ok := value.(map[string]any); ok {
			output = object
			model, _ = object["model"].(string)
		}
	}
	if model == "" {
		model = g.requestModel
	}
	if model != "" && len(model) <= 256 {
		g.span.SetAttributes(attribute.String("langfuse.observation.model.name", model))
	}
	if settings := modelParameters(input); len(settings) != 0 && withinPreviewDepth(settings, 0) {
		g.setJSONObject("langfuse.observation.model.parameters", settings)
	}
	if usage := tokenUsage(output); len(usage) != 0 {
		g.setJSONObject("langfuse.observation.usage_details", usage)
	}
	g.span.End(trace.WithTimestamp(finished))
}

func (g *Generation) recordContent() bool {
	if len(g.request) > PayloadLimit {
		return false
	}
	r := g.response
	var wrapped []byte
	var rawResponse string
	if r != nil {
		// For SSE, the separate wire limit applies only when exporting the raw field.
		if (g.streamOutput == nil || g.captureRawBodies) && (r.oversized || r.length > PayloadLimit) {
			return false
		}
		if g.streamOutput != nil {
			if g.captureRawBodies {
				var fits bool
				rawResponse, fits = encodeWireBody(r.body)
				if !fits {
					return false
				}
			}
			if len(g.streamOutput) > PayloadLimit {
				return false
			}
			wrapped = streamPreview(g.streamOutput)
		} else {
			validText := utf8.Valid(r.body)
			var output string
			// An image URL may also be rewritten in Output during ingestion.
			if g.captureRawBodies && (!validText || bytes.Contains(r.body, []byte("data:image/"))) {
				var fits bool
				rawResponse, fits = encodeWireBody(r.body)
				if !fits {
					return false
				}
			}
			if validText {
				output = string(r.body)
			} else {
				output = "[Response bytes are not UTF-8. Raw body capture is disabled.]"
				if rawResponse != "" {
					output = "[Response bytes are not UTF-8. See raw_response_gzip_base64.]"
				}
			}
			// Langfuse interprets JSON-valued attributes. A JSON string wrapper
			// keeps the response as text, including JSON whitespace and emptiness.
			wrapped, _ = json.Marshal(output)
			if len(wrapped) > PayloadLimit {
				return false
			}
		}
	}
	if g.request != nil {
		if g.captureRawBodies {
			rawRequest, fits := encodeWireBody(g.request)
			if !fits {
				return false
			}
			g.span.SetAttributes(attribute.String(metadata+"raw_request_gzip_base64", rawRequest))
		}
		g.span.SetAttributes(attribute.String("langfuse.observation.input", string(g.request)))
	}
	if r == nil {
		if g.responsePreview != nil {
			g.span.SetAttributes(attribute.String("langfuse.observation.output", string(g.responsePreview)))
		}
		return true
	}
	if rawResponse != "" {
		g.span.SetAttributes(attribute.String(metadata+"raw_response_gzip_base64", rawResponse))
	}
	g.span.SetAttributes(attribute.String("langfuse.observation.output", string(wrapped)))
	switch {
	case r.readError || (r.eof && r.length > r.bytesRead):
		g.span.SetAttributes(attribute.String(metadata+"output_loss", "read_error"))
	case !r.eof && (r.length < 0 || r.length != r.bytesRead):
		g.span.SetAttributes(attribute.String(metadata+"output_loss", "body_not_fully_read"))
	}
	return true
}

func (g *Generation) setJSONObject(key string, object any) {
	if raw, err := json.Marshal(object); err == nil {
		g.span.SetAttributes(attribute.String(key, string(raw)))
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
