package tracing

import (
	"encoding/json"

	"go.opentelemetry.io/otel/attribute"
)

type inputMessage struct {
	Role  string       `json:"role"`
	Parts []outputPart `json:"parts"`
}

// Build independent attributes from the already capture-approved request. A tool
// schema is not a message, and one tool result must not hide the rest of the history.
func genAIInput(value string) []attribute.KeyValue {
	decoded, _ := parseJSON([]byte(value))
	obj, _ := decoded.(map[string]any)
	items, ok := obj["messages"].([]any)
	if !ok {
		items, ok = obj["input"].([]any)
	}
	if !ok {
		return []attribute.KeyValue{attribute.String("flashclaw.input", value)}
	}
	var attrs []attribute.KeyValue
	add := func(k string, v any) {
		b, err := json.Marshal(v)
		if err == nil && len(b) <= PayloadLimit {
			attrs = append(attrs, attribute.String(k, string(b)))
		} else {
			attrs = append(attrs, attribute.String("flashclaw.input_loss", "size_limit"))
		}
	}
	var messages []inputMessage
	push := func(role string, parts ...outputPart) {
		if len(parts) > 0 {
			messages = append(messages, inputMessage{role, parts})
		}
	}
	system := obj["instructions"]
	if system == nil {
		system = obj["system"]
	}
	if parts := inputParts(system); len(parts) > 0 {
		add("gen_ai.system_instructions", parts)
		// Also expose the leading system message to message-only readers.
		push("system", parts...)
	}
	for _, v := range items {
		m, _ := v.(map[string]any)
		role, _ := m["role"].(string)
		switch m["type"] {
		case "function_call":
			push("assistant", toolPart(m["call_id"], m["name"], m["arguments"]))
			continue
		case "function_call_output":
			push("tool", responsePart(m["call_id"], m["output"]))
			continue
		case "reasoning":
			push("assistant", publicSummaryParts(m, nil)...)
			continue
		}
		if role == "" {
			continue
		}
		if role == "tool" || role == "function" {
			push("tool", responsePart(m["tool_call_id"], m["content"]))
			continue
		}
		parts := inputParts(m["content"])
		calls, _ := m["tool_calls"].([]any)
		for _, v := range calls {
			c, _ := v.(map[string]any)
			if fn, ok := c["function"].(map[string]any); ok {
				parts = append(parts, toolPart(c["id"], fn["name"], fn["arguments"]))
			}
		}
		if fn, ok := m["function_call"].(map[string]any); ok {
			parts = append(parts, toolPart(nil, fn["name"], fn["arguments"]))
		}
		// Messages API puts tool results in user content blocks. Keep their
		// position, without attributing the tool output to the human.
		for i := 0; i < len(parts); {
			if parts[i]["type"] == "tool_call_response" {
				push("tool", parts[i])
				i++
				continue
			}
			j := i + 1
			for j < len(parts) && parts[j]["type"] != "tool_call_response" {
				j++
			}
			push(role, parts[i:j]...)
			i = j
		}
	}
	if len(messages) > 0 {
		add("gen_ai.input.messages", messages)
	}
	var defs []map[string]any
	for _, key := range []string{"tools", "functions"} {
		items, _ := obj[key].([]any)
		for _, v := range items {
			d, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if inner, ok := d["function"].(map[string]any); ok {
				d = inner
			}
			name, hasName := d["name"].(string)
			if !hasName {
				continue
			}
			def := map[string]any{"type": "function", "name": name}
			for _, k := range []string{"description", "parameters", "strict"} {
				if v, ok := d[k]; ok {
					def[k] = v
				}
			}
			if schema, ok := d["input_schema"]; ok {
				def["parameters"] = schema
			}
			defs = append(defs, def)
		}
	}
	if len(defs) > 0 {
		add("gen_ai.tool.definitions", defs)
	}
	if len(attrs) == 0 {
		return []attribute.KeyValue{attribute.String("flashclaw.input", value)}
	}
	return attrs
}

func responsePart(id, value any) outputPart {
	p := outputPart{"type": "tool_call_response", "response": value}
	if id != nil {
		p["id"] = id
	}
	return p
}
func inputParts(v any) []outputPart {
	if text, ok := v.(string); ok {
		if text == "" {
			return nil
		}
		return []outputPart{{"type": "text", "content": text}}
	}
	items, _ := v.([]any)
	var parts []outputPart
	for _, item := range items {
		m, _ := item.(map[string]any)
		switch m["type"] {
		case "input_text", "output_text", "text":
			parts = append(parts, outputPart{"type": "text", "content": m["text"]})
		case "tool_use":
			parts = append(parts, toolPart(m["id"], m["name"], m["input"]))
		case "tool_result":
			parts = append(parts, responsePart(m["tool_use_id"], m["content"]))
		case "thinking", "redacted_thinking": // Do not surface private provider state as message text.
		case "image":
			source, _ := m["source"].(map[string]any)
			if mime, ok := source["media_type"].(string); ok && source["type"] == "base64" {
				if data, ok := source["data"].(string); ok {
					parts = append(parts, outputPart{"type": "blob", "modality": "image", "mime_type": mime, "content": data})
					continue
				}
			}
			parts = append(parts, outputPart{"type": "_OTHER", "type_original": "image"})
		case "input_image", "image_url":
			url := m["image_url"]
			if u, ok := url.(map[string]any); ok {
				url = u["url"]
			}
			if link, ok := url.(string); ok {
				parts = append(parts, outputPart{"type": "uri", "modality": "image", "uri": link})
			}
		default:
			if typ, ok := m["type"].(string); ok {
				parts = append(parts, outputPart{"type": "_OTHER", "type_original": typ})
			}
		}
	}
	return parts
}
