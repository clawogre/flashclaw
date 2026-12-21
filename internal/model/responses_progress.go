package model

import (
	"encoding/json"
	"strings"

	"flashclaw/internal/conversation"
)

// ResponsesPreview is local to a single request. A completed text part is
// authoritative over its repeated deltas. The caller waits for completion
// before emitting the fallback, in case a summary arrives later.
type ResponsesPreview struct {
	delta, whole conversation.ReasoningLine
	Summary      string
}

func (p *ResponsesPreview) Text() string {
	if s := p.whole.String(); s != "" {
		return s
	}
	return p.delta.String()
}
func (p *ResponsesPreview) Part(kind, text string) {
	switch kind {
	case "reasoning_text":
		if p.whole.String() == "" {
			p.whole.Append(text)
		}
	case "summary_text":
		if p.Summary == "" && strings.TrimSpace(text) != "" {
			p.Summary = text
		}
	}
}
func (p *ResponsesPreview) Event(kind string, data []byte) {
	type part struct{ Type, Text string }
	switch kind {
	case "response.reasoning_text.delta", "response.reasoning_text.done", "response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.content_part.done", "response.output_item.done":
	default:
		return
	}
	var ev struct {
		Delta, Text, Status string
		Part                part
		Item                struct {
			Type, Status     string
			Summary, Content []part
		}
	}
	if json.Unmarshal(data, &ev) != nil || (ev.Status != "" && ev.Status != "completed") {
		return
	}
	switch kind {
	case "response.reasoning_text.delta":
		p.delta.Append(ev.Delta)
	case "response.reasoning_text.done":
		p.Part("reasoning_text", ev.Text)
	case "response.reasoning_summary_text.done":
		p.Part("summary_text", ev.Text)
	case "response.reasoning_summary_part.done":
		if ev.Part.Type == "summary_text" {
			p.Part(ev.Part.Type, ev.Part.Text)
		}
	case "response.content_part.done":
		if ev.Part.Type == "reasoning_text" {
			p.Part(ev.Part.Type, ev.Part.Text)
		}
	case "response.output_item.done":
		if ev.Item.Type != "reasoning" || (ev.Item.Status != "" && ev.Item.Status != "completed") {
			return
		}
		for _, v := range ev.Item.Summary {
			if v.Type == "summary_text" {
				p.Part(v.Type, v.Text)
			}
		}
		for _, v := range ev.Item.Content {
			if v.Type == "reasoning_text" {
				p.Part(v.Type, v.Text)
			}
		}
	}
}
