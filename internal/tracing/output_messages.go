package tracing

import "encoding/json"

// Each provider choice becomes one message; its ordered parts can mix text,
// public summaries, tool calls, and typed extensions for unknown items.
type outputMessage struct {
	Role   string       `json:"role"`
	Parts  []outputPart `json:"parts"`
	Finish string       `json:"finish_reason"`
}
type outputPart map[string]any

func outputMessages(obj map[string]any) []outputMessage {
	if choices, ok := obj["choices"].([]any); ok {
		return choiceMessages(choices)
	}
	items, _ := obj["output"].([]any)
	streams, _ := obj["streamed_parts"].([]any)
	if len(items) == 0 && len(streams) == 0 {
		return nil
	}
	extras := remainingStreamParts(items, streams)
	finish := "stop"
	var parts []outputPart
	for i, v := range items {
		m, _ := v.(map[string]any)
		switch m["type"] {
		case "message":
			parts = append(parts, messageContent(m["content"])...)
		case "function_call":
			parts = append(parts, toolPart(m["call_id"], m["name"], m["arguments"]))
			finish = "tool_call"
		case "reasoning":
			parts = append(parts, publicSummaryParts(m, extras[i])...)
		default:
			parts = append(parts, unrecognized(v))
		}
		parts = append(parts, extras[i]...)
	}
	parts = append(parts, extras[len(items)]...)
	if len(parts) == 0 {
		return nil
	}
	// Deltas can supplement a successful terminal envelope. Only the response
	// status and explicit failure details establish how the call ended.
	details, _ := obj["incomplete_details"].(map[string]any)
	switch {
	case obj["error"] != nil || obj["stream_error"] != nil || obj["status"] == "failed":
		finish = "error"
	case obj["status"] == "incomplete" && details["reason"] == "max_output_tokens":
		finish = "length"
	case obj["status"] == "incomplete" && details["reason"] == "content_filter":
		finish = "content_filter"
	case obj["status"] != "completed" || obj["incomplete_details"] != nil:
		finish = "interrupted"
	}
	return []outputMessage{{"assistant", parts, finish}}
}

func messageContent(v any) []outputPart {
	if s, ok := v.(string); ok {
		return []outputPart{{"type": "text", "content": s}}
	}
	var parts []outputPart
	items, _ := v.([]any)
	for _, item := range items {
		m, _ := item.(map[string]any)
		if s, ok := m["text"].(string); ok && (m["type"] == "text" || m["type"] == "output_text") {
			parts = append(parts, outputPart{"type": "text", "content": s})
		} else {
			parts = append(parts, unrecognized(item))
		}
	}
	return parts
}

func toolPart(id, name, args any) outputPart {
	p := outputPart{"type": "tool_call", "name": name}
	if id != nil {
		p["id"] = id
	}
	if s, ok := args.(string); ok {
		if decoded, valid := parseJSON([]byte(s)); valid {
			args = decoded
		}
	}
	if args != nil {
		p["arguments"] = args
	}
	return p
}

func unrecognized(v any) outputPart { return outputPart{"type": "provider_item", "data": v} }

func choiceMessages(choices []any) []outputMessage {
	var result []outputMessage
	for _, choice := range choices {
		c, _ := choice.(map[string]any)
		m, _ := c["message"].(map[string]any)
		role, _ := m["role"].(string)
		if role != "assistant" {
			return nil
		}
		parts := messageContent(m["content"])
		if refusal, ok := m["refusal"].(string); ok && refusal != "" {
			parts = append(parts, outputPart{"type": "refusal", "content": refusal})
		}
		calls, _ := m["tool_calls"].([]any)
		for _, v := range calls {
			call, _ := v.(map[string]any)
			fn, _ := call["function"].(map[string]any)
			if fn == nil {
				parts = append(parts, unrecognized(v))
				continue
			}
			parts = append(parts, toolPart(call["id"], fn["name"], fn["arguments"]))
		}
		if fn, ok := m["function_call"].(map[string]any); ok {
			parts = append(parts, toolPart(nil, fn["name"], fn["arguments"]))
		}
		if len(parts) == 0 {
			return nil
		}
		finish, _ := c["finish_reason"].(string)
		switch finish {
		case "tool_calls", "function_call":
			finish = "tool_call"
		case "":
			finish = "interrupted"
		}
		result = append(result, outputMessage{role, parts, finish})
	}
	return result
}

func remainingStreamParts(items, streams []any) map[int][]outputPart {
	if len(streams) == 0 {
		return nil
	}
	// streamCapture has already removed deltas represented by complete items.
	// Attach the remaining deltas to the corresponding item rather than moving
	// all partial content to the end of the message.
	byID := map[string]int{}
	for i, v := range items {
		m, _ := v.(map[string]any)
		if id, _ := m["id"].(string); id != "" {
			byID[id] = i
		}
	}
	extras := make(map[int][]outputPart)
	for _, v := range streams {
		m, _ := v.(map[string]any)
		pos := len(items)
		id, _ := m["item_id"].(string)
		if i, ok := byID[id]; ok {
			pos = i
		} else if n, ok := m["output_index"].(json.Number); ok {
			if i, err := n.Int64(); err == nil && i >= 0 && i < int64(len(items)) {
				pos = int(i)
			}
		}
		val, _ := m["value"].(string)
		var part outputPart
		switch m["kind"] {
		case "output_text":
			part = outputPart{"type": "text", "content": val}
		case "reasoning_summary_text":
			part = outputPart{"type": "reasoning", "content": val}
		default:
			part = outputPart{"type": "stream_fragment", "data": m}
		}
		extras[pos] = append(extras[pos], part)
	}
	return extras
}

func publicSummaryParts(item map[string]any, pending []outputPart) []outputPart {
	var parts []outputPart
	summaries, _ := item["summary"].([]any)
	for _, s := range summaries {
		entry, _ := s.(map[string]any)
		if text, ok := entry["text"].(string); ok && text != "" && entry["type"] == "summary_text" {
			parts = append(parts, outputPart{"type": "reasoning", "content": text})
		}
	}
	if len(parts) == 0 {
		for _, p := range pending {
			if p["type"] == "reasoning" {
				return nil
			}
		}
		return []outputPart{{"type": "reasoning", "content": "", "summary_status": "not_returned"}}
	}
	return parts
}
