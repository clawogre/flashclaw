package tracing

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type Generation struct {
	span            trace.Span
	now             func() time.Time
	queue           *exportQueue
	secrets         scrubber
	requestModel    string
	request, output []byte
	inputLoss       string
	outputOmitted   bool
	outputLoss      string
	interruption    string
	start, first    time.Time
	completion      time.Time
}

type omitInputKey struct{}
type omitVisionKey struct{}

// OmitWorkspaceMemoryInput prevents a chat request that includes shared memory
// from being stored or exported by the tracing pipeline.
func OmitWorkspaceMemoryInput(ctx context.Context) context.Context {
	return context.WithValue(ctx, omitInputKey{}, true)
}

// OmitVisionContent excludes both request bodies with images and potentially
// image-bearing responses (including errors) from diagnostic capture.
func OmitVisionContent(ctx context.Context) context.Context {
	return context.WithValue(ctx, omitVisionKey{}, true)
}

// StartGeneration is called once per inference POST, after acquiring credentials.
// No transport options are used to construct span attributes.
func StartGeneration(ctx context.Context, backend, operation, model string, body []byte, secrets ...string) *Generation {
	recorder, _ := ctx.Value(recorderKey{}).(*Recorder)
	turn, _ := ctx.Value(turnKey{}).(*Turn)
	if recorder == nil || turn == nil {
		return nil
	}
	start := turn.now()
	_, span := recorder.tracer.Start(trace.ContextWithSpan(ctx, turn.span), operation,
		trace.WithTimestamp(start), trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("langfuse.observation.type", "generation"),
			attribute.String(traceName, turn.name),
			attribute.String(metadata+"turn_id", turn.id),
			attribute.String(metadata+"backend", backend),
			attribute.String(metadata+"attempt", strconv.FormatInt(turn.attempts.Add(1), 10)),
		))
	var inputLoss string
	if omitted, _ := ctx.Value(omitInputKey{}).(bool); omitted {
		body = nil
		inputLoss = "workspace_memory"
	}
	omitVision, _ := ctx.Value(omitVisionKey{}).(bool)
	if omitVision {
		body = nil
		inputLoss = "vision_input"
	}
	allSecrets := append(append([]string(nil), recorder.secrets...), secrets...)
	return &Generation{span: span, now: turn.now, queue: recorder.queue, start: start, requestModel: model, request: body, inputLoss: inputLoss, outputOmitted: omitVision, secrets: newScrubber(allSecrets)}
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

// CapturesOutput reports whether the caller should collect response content.
func (g *Generation) CapturesOutput() bool { return g != nil && !g.outputOmitted }

func (g *Generation) Output(body []byte) {
	if g.CapturesOutput() {
		g.output = body
	}
}

func (g *Generation) LoseOutput(reason string) {
	if g.CapturesOutput() {
		g.outputLoss = reason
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

// CaptureLimit bounds one payload before and after sanitization.
func (g *Generation) CaptureLimit() int {
	if g.queue.archive != nil {
		return archivePayloadLimit
	}
	return PayloadLimit
}

// End records fixed failure labels and sanitizes the payloads before the SDK
// sees them. The measured interval ends when model parsing and validation end.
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
	input := g.recordPayload("input", g.request, "")
	if g.inputLoss != "" {
		g.span.SetAttributes(attribute.String(metadata+"input_omitted", g.inputLoss))
	}
	output := g.recordPayload("output", g.output, g.outputLoss)
	if g.outputOmitted {
		g.span.SetAttributes(attribute.String(metadata+"output_omitted", "vision_input"))
	}
	model, _ := output["model"].(string)
	if model == "" {
		model = g.secrets.text(g.requestModel)
	}
	if model != "" && len(model) <= 256 {
		g.span.SetAttributes(attribute.String("langfuse.observation.model.name", model))
	}
	if settings := modelParameters(input); len(settings) != 0 {
		g.setJSONObject("langfuse.observation.model.parameters", settings)
	}
	if usage := tokenUsage(output); len(usage) != 0 {
		g.setJSONObject("langfuse.observation.usage_details", usage)
	}
	g.span.End(trace.WithTimestamp(finished))
}

func (g *Generation) recordPayload(side string, body []byte, loss string) map[string]any {
	var object map[string]any
	if len(body) != 0 {
		var clean []byte
		var payloadLoss string
		clean, object, payloadLoss = g.secrets.payload(body, g.CaptureLimit())
		switch {
		case payloadLoss == "size_limit":
			loss = "archive_payload_limit"
			if g.queue.archive == nil {
				loss = g.queue.archiveUnavailable
			}
		case payloadLoss != "":
			loss = payloadLoss
		case len(clean) > PayloadLimit:
			if !g.queue.reserveArchive(g.span.SpanContext().SpanID(), side, clean) {
				loss = "archive_queue_limit"
			}
		default:
			g.span.SetAttributes(attribute.String("langfuse.observation."+side, string(clean)))
		}
	}
	if loss != "" {
		g.queue.notePayloadLoss(loss)
		g.span.SetAttributes(attribute.String(metadata+side+"_loss", loss))
	}
	return object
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
