package tracing

import (
	"encoding/json"
	"math"

	"go.opentelemetry.io/otel/attribute"
)

// GenAIEnabled reports whether this request collects standard OTLP attributes.
func (g *Generation) GenAIEnabled() bool { return g != nil && g.genericOTLP }

// GenAIStreamUsage retains only numeric counters across split protocol frames.
func (g *Generation) GenAIStreamUsage(raw json.RawMessage, messages bool) {
	if !g.GenAIEnabled() || len(raw) == 0 {
		return
	}
	obj, _ := parseJSON(raw)
	fields, _ := obj.(map[string]any)
	for _, key := range []string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens", "prompt_token_count", "candidates_token_count", "thoughts_token_count", "tool_use_prompt_token_count"} {
		if n, ok := tokenCount(fields[key]); ok {
			if g.streamCounts == nil {
				g.streamCounts = map[string]int64{}
			}
			g.streamCounts[key] = n
		}
	}
	g.messagesUsage = messages
}

// Record inclusive protocol counts, not the mutually exclusive usage buckets
// used for Langfuse billing. Missing counters must not look like zeroes.
func (g *Generation) recordGenAIUsage(body map[string]any) {
	usage, _ := body["usage"].(map[string]any)
	lookup := func(key string) (int64, bool) {
		if n, ok := tokenCount(usage[key]); ok {
			return n, true
		}
		n, ok := g.streamCounts[key]
		return n, ok
	}
	count := func(attr, base string, required bool, extras ...string) bool {
		n, ok := lookup(base)
		if !ok {
			return false
		}
		for _, key := range extras {
			v, ok := lookup(key)
			if !ok && required || v > math.MaxInt64-n {
				return true
			}
			n += v
		}
		g.span.SetAttributes(attribute.Int64(attr, n))
		return true
	}
	const input = "gen_ai.usage.input_tokens"
	const output = "gen_ai.usage.output_tokens"
	if g.messagesUsage {
		count(input, "input_tokens", true, "cache_read_input_tokens", "cache_creation_input_tokens")
	} else if !count(input, "input_tokens", false) && !count(input, "prompt_tokens", false) {
		count(input, "prompt_token_count", false, "tool_use_prompt_token_count")
	}
	if !count(output, "output_tokens", false) && !count(output, "completion_tokens", false) {
		count(output, "candidates_token_count", false, "thoughts_token_count")
	}
}

type genAITextPart struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}
type genAIMessage struct {
	Role   string          `json:"role"`
	Parts  []genAITextPart `json:"parts"`
	Finish string          `json:"finish_reason,omitempty"`
}

// Preserve non-message envelopes (tool calls, multimodal input, error bodies,
// partial SSE previews) as application attributes rather than mislabeling them
// as standard GenAI messages. Use only one copy of each bounded payload.
func genAIContent(output bool, value string) (string, string) {
	fallback, key := "flashclaw.input", "gen_ai.input.messages"
	if output {
		fallback, key = "flashclaw.output", "gen_ai.output.messages"
	}
	decoded, _ := parseJSON([]byte(value))
	if output {
		if text, ok := decoded.(string); ok {
			decoded, _ = parseJSON([]byte(text))
		}
	}
	obj, _ := decoded.(map[string]any)
	// Message attributes alone cannot represent the available tool schemas.
	if !output && (obj["tools"] != nil || obj["functions"] != nil) {
		return fallback, value
	}
	items, _ := obj["messages"].([]any)
	if output {
		items, _ = obj["choices"].([]any)
		// A completed message item does not prove that the response completed.
		if items == nil && obj["status"] == "completed" && obj["incomplete_details"] == nil && obj["error"] == nil && obj["streamed_parts"] == nil && obj["stream_error"] == nil {
			items, _ = obj["output"].([]any)
		}
	} else if items == nil {
		items, _ = obj["input"].([]any)
	}
	if len(items) == 0 || obj["system"] != nil {
		return fallback, value
	}
	var messages []genAIMessage
	if !output {
		if instructions, ok := obj["instructions"].(string); ok && instructions != "" {
			messages = append(messages, genAIMessage{Role: "system", Parts: []genAITextPart{{"text", instructions}}})
		}
	}
	for _, item := range items {
		msg, _ := item.(map[string]any)
		var finish string
		if output && obj["choices"] != nil {
			finish, _ = msg["finish_reason"].(string)
			msg, _ = msg["message"].(map[string]any)
			if finish == "" {
				return fallback, value
			}
		}
		if output && obj["choices"] == nil {
			if len(items) != 1 || msg["status"] != "completed" || msg["type"] != "message" {
				return fallback, value
			}
			finish = "stop"
		}
		role, _ := msg["role"].(string)
		parts := textParts(msg["content"])
		if len(parts) == 0 || role == "" || role == "tool" || msg["tool_calls"] != nil || msg["function_call"] != nil || msg["reasoning_content"] != nil {
			return fallback, value
		}
		messages = append(messages, genAIMessage{Role: role, Parts: parts, Finish: finish})
	}
	data, err := json.Marshal(messages)
	if err != nil || len(data) > PayloadLimit {
		return fallback, value
	}
	return key, string(data)
}

func textParts(content any) []genAITextPart {
	if text, ok := content.(string); ok {
		return []genAITextPart{{"text", text}}
	}
	list, _ := content.([]any)
	var parts []genAITextPart
	for _, item := range list {
		obj, _ := item.(map[string]any)
		text, ok := obj["text"].(string)
		switch obj["type"] {
		case "text", "input_text", "output_text":
		default:
			return nil
		}
		if !ok {
			return nil
		}
		parts = append(parts, genAITextPart{"text", text})
	}
	return parts
}
