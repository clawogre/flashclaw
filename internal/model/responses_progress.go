package model

import (
	"encoding/json"
	"strconv"
	"strings"

	"flashclaw/internal/conversation"
)

// ResponsesPreview retains only the first non-blank text part. A complete
// copy of that part may replace its deltas, but a different part may not.
type ResponsesPreview struct {
	line            conversation.ReasoningLine
	item            string
	output, content int
	complete        bool
}

func (p *ResponsesPreview) Text() string { return p.line.String() }

func (p *ResponsesPreview) TextPart(item string, output, content int, text string, delta bool) {
	if p.Text() == "" {
		if strings.TrimSpace(text) == "" {
			return
		}
		p.item, p.output, p.content = item, output, content
	} else {
		sameItem := p.output == output
		if p.item != "" && item != "" {
			sameItem = p.item == item
		}
		if !sameItem || p.content != content || p.complete {
			return
		}
	}
	if !delta {
		if strings.TrimSpace(text) == "" {
			return
		}
		p.line = conversation.ReasoningLine{}
		p.complete = true
	}
	p.line.Append(text)
}

// A terminal output array and output_item.done both identify the item by its
// output index when the endpoint omits IDs. Keep summary indices per item.
func ResponsesItemKey(id string, output int) string {
	if id != "" {
		return id
	}
	return "output[" + strconv.Itoa(output) + "]"
}

func (p *ResponsesPreview) Event(kind string, data []byte, summary func(string, int, string)) {
	type part struct{ Type, Text string }
	switch kind {
	case "response.reasoning_text.delta", "response.reasoning_text.done", "response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.content_part.done", "response.output_item.done":
	default:
		return
	}
	var ev struct {
		Delta, Text, Status string
		ItemID              string `json:"item_id"`
		Output              int    `json:"output_index"`
		Content             int    `json:"content_index"`
		Index               int    `json:"summary_index"`
		Part                part
		Item                struct {
			ID, Type, Status string
			Summary, Content []part
		}
	}
	if json.Unmarshal(data, &ev) != nil || ev.Status != "" && ev.Status != "completed" {
		return
	}
	switch kind {
	case "response.reasoning_text.delta":
		p.TextPart(ev.ItemID, ev.Output, ev.Content, ev.Delta, true)
	case "response.reasoning_text.done":
		p.TextPart(ev.ItemID, ev.Output, ev.Content, ev.Text, false)
	case "response.content_part.done":
		if ev.Part.Type == "reasoning_text" {
			p.TextPart(ev.ItemID, ev.Output, ev.Content, ev.Part.Text, false)
		}
	case "response.reasoning_summary_text.done":
		summary(ResponsesItemKey(ev.ItemID, ev.Output), ev.Index, ev.Text)
	case "response.reasoning_summary_part.done":
		if ev.Part.Type == "summary_text" {
			summary(ResponsesItemKey(ev.ItemID, ev.Output), ev.Index, ev.Part.Text)
		}
	case "response.output_item.done":
		if ev.Item.Type != "reasoning" || ev.Item.Status != "" && ev.Item.Status != "completed" {
			return
		}
		for i, v := range ev.Item.Summary {
			if v.Type == "summary_text" {
				summary(ResponsesItemKey(ev.Item.ID, ev.Output), i, v.Text)
			}
		}
		for i, v := range ev.Item.Content {
			if v.Type == "reasoning_text" {
				p.TextPart(ev.Item.ID, ev.Output, i, v.Text, false)
			}
		}
	}
}
