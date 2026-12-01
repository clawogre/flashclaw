package codex

import (
	"encoding/json"
	"slices"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

// A terminal response is the canonical output. Retain finished items and
// assemble deltas only to supplement data absent from that response. Scrubbing
// assembled values also catches credentials split across SSE frames.
type streamCapture struct {
	generation *tracing.Generation
	response   map[string]json.RawMessage
	inBand     json.RawMessage
	items      map[outputSlot]capturedItem
	parts      map[partKey]*capturedPart
	partBytes  int
	doneBytes  int
	itemBytes  int
	loss       bool
}

type outputSlot struct {
	id    string
	index int
}

func slot(id string, index *int) outputSlot {
	if id != "" {
		return outputSlot{id: id, index: -1}
	}
	if index != nil {
		return outputSlot{index: *index}
	}
	return outputSlot{index: -1}
}

type capturedItem struct {
	raw   json.RawMessage
	index *int
	order int
}

type partKey struct {
	slot  outputSlot
	kind  string
	index int
}

type capturedPart struct {
	deltas   strings.Builder
	done     *string
	order    int
	dropped  bool
	outIndex *int
}

func newStreamCapture(generation *tracing.Generation) *streamCapture {
	if !generation.CapturesOutput() {
		return nil
	}
	return &streamCapture{generation: generation, items: make(map[outputSlot]capturedItem), parts: make(map[partKey]*capturedPart)}
}

func (c *streamCapture) event(typ, data string) {
	if c == nil {
		return
	}
	base, form, _ := strings.Cut(strings.TrimPrefix(typ, "response."), ".")
	switch typ {
	case "response.created", "response.in_progress", "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "error":
		var envelope struct {
			Response map[string]json.RawMessage
		}
		if json.Unmarshal([]byte(data), &envelope) != nil {
			return
		}
		if len(envelope.Response) != 0 {
			for _, key := range []string{"model", "usage"} {
				if previous := c.response[key]; len(previous) != 0 &&
					(len(envelope.Response[key]) == 0 || string(envelope.Response[key]) == "null") {
					envelope.Response[key] = previous
				}
			}
			c.response = envelope.Response
		}
		if typ == "error" {
			c.inBand = json.RawMessage(data)
		}
		if typ == "response.completed" || typ == "response.done" {
			c.generation.CompletionStarted()
		}
		return
	case "response.output_item.added", "response.output_item.done", "response.output_text.delta", "response.output_text.done",
		"response.function_call_arguments.delta", "response.function_call_arguments.done", "response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.refusal.delta", "response.refusal.done",
		"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.content_part.done":
	default:
		return
	}
	var ev struct {
		ItemID       string `json:"item_id"`
		OutputIndex  *int   `json:"output_index"`
		ContentIndex int    `json:"content_index"`
		SummaryIndex int    `json:"summary_index"`
		Item         json.RawMessage
		Part         struct{ Type, Text, Refusal string }
		Delta        string
		Text         string
		Arguments    string
		Input        string
		Refusal      string
	}
	if json.Unmarshal([]byte(data), &ev) != nil {
		return
	}
	if base == "output_item" {
		if form == "done" {
			c.generation.CompletionStarted()
		}
		c.captureItem(ev.Item, ev.OutputIndex, form)
		return
	}
	index, value := ev.ContentIndex, ev.Text
	switch base {
	case "function_call_arguments":
		value = ev.Arguments
	case "custom_tool_call_input":
		value = ev.Input
	case "refusal":
		value = ev.Refusal
	case "reasoning_summary_text":
		index = ev.SummaryIndex
	case "reasoning_summary_part":
		if ev.Part.Type != "summary_text" {
			return
		}
		base, index, value = "reasoning_summary_text", ev.SummaryIndex, ev.Part.Text
	case "content_part":
		switch ev.Part.Type {
		case "output_text":
			base, value = "output_text", ev.Part.Text
		case "refusal":
			base, value = "refusal", ev.Part.Refusal
		default:
			return
		}
	}
	if form == "delta" {
		value = ev.Delta
	}
	if value == "" {
		return
	}
	c.generation.CompletionStarted()
	c.capturePart(partKey{slot(ev.ItemID, ev.OutputIndex), base, index}, ev.OutputIndex, value, form == "done")
}

func (c *streamCapture) reserve(n int) bool {
	if n > c.generation.CaptureLimit()-c.partBytes {
		c.loss = true
		return false
	}
	c.partBytes += n
	return true
}

func (c *streamCapture) captureItem(raw json.RawMessage, index *int, form string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return
	}
	var id string
	_ = json.Unmarshal(fields["id"], &id)
	key := slot(id, index)
	if form == "added" {
		// Contents arrive through the delta/done events. An added item can
		// contain an unfinished credential fragment in those same fields.
		delete(fields, "content")
		delete(fields, "arguments")
		delete(fields, "input")
		delete(fields, "summary")
		raw, _ = json.Marshal(fields)
	}
	old, exists := c.items[key]
	extra := len(raw) - len(old.raw)
	if !exists {
		old.order = len(c.items)
		extra += len(id) + 128
	}
	// Keep parsed items even if earlier, often redundant deltas used their budget.
	if extra > c.generation.CaptureLimit()-c.itemBytes {
		c.loss = true
		return
	}
	c.itemBytes += extra
	c.items[key] = capturedItem{raw, index, old.order}
}

func (c *streamCapture) capturePart(key partKey, outputIndex *int, value string, done bool) {
	part := c.parts[key]
	extra := len(value)
	if part == nil {
		extra += len(key.slot.id) + 128
	}
	if done {
		if part != nil && part.done != nil {
			extra -= len(*part.done)
		}
		if extra > c.generation.CaptureLimit()-c.doneBytes {
			c.loss = true
			return
		}
		c.doneBytes += extra
	} else {
		if part != nil && (part.dropped || part.done != nil) {
			return
		}
		if !c.reserve(extra) {
			if part != nil {
				part.deltas.Reset()
				part.dropped = true
			}
			return
		}
	}
	if part == nil {
		part = &capturedPart{order: len(c.parts), outIndex: outputIndex}
		c.parts[key] = part
	}
	if done {
		part.deltas.Reset()
		part.done, part.dropped = &value, false
	} else {
		part.deltas.WriteString(value)
	}
}

type outputFields struct {
	ID        string
	Arguments string
	Input     string
	Content   []struct{ Type, Text, Refusal string }
	Summary   []summaryPart
}

func (f outputFields) includes(key partKey) bool {
	i := key.index
	switch key.kind {
	case "function_call_arguments":
		return f.Arguments != ""
	case "custom_tool_call_input":
		return f.Input != ""
	case "reasoning_summary_text":
		return i >= 0 && i < len(f.Summary) && f.Summary[i].Text != ""
	case "refusal":
		return i >= 0 && i < len(f.Content) && f.Content[i].Refusal != ""
	default:
		return i >= 0 && i < len(f.Content) && f.Content[i].Text != ""
	}
}

func (c *streamCapture) finish() {
	if c == nil {
		return
	}
	if c.loss {
		c.generation.LoseOutput("stream_capture_limit")
	}
	var output []json.RawMessage
	_ = json.Unmarshal(c.response["output"], &output)
	listed := make(map[outputSlot]outputFields)
	add := func(raw json.RawMessage, index *int) {
		var fields outputFields
		if json.Unmarshal(raw, &fields) == nil {
			listed[slot(fields.ID, index)] = fields
			if index != nil {
				listed[slot("", index)] = fields
			}
		}
	}
	for i, raw := range output {
		add(raw, &i)
	}
	items := make([]capturedItem, len(c.items))
	for key, item := range c.items {
		if _, present := listed[key]; !present {
			items[item.order] = item
		}
	}
	added := false
	for _, item := range items {
		if len(item.raw) != 0 {
			output = append(output, item.raw)
			add(item.raw, item.index)
			added = true
		}
	}
	type streamedPart struct {
		Kind        string `json:"kind"`
		ItemID      string `json:"item_id,omitempty"`
		OutputIndex *int   `json:"output_index,omitempty"`
		PartIndex   int    `json:"part_index"`
		Value       string `json:"value"`
		order       int
	}
	var parts []streamedPart
	for key, part := range c.parts {
		fields, found := listed[key.slot]
		if !found && part.outIndex != nil {
			fields = listed[slot("", part.outIndex)]
		}
		if part.dropped || fields.includes(key) {
			continue
		}
		value := part.deltas.String()
		if part.done != nil {
			value = *part.done
		}
		parts = append(parts, streamedPart{key.kind, key.slot.id, part.outIndex, key.index, value, part.order})
	}
	slices.SortFunc(parts, func(a, b streamedPart) int { return a.order - b.order })

	result := make(map[string]any, len(c.response)+3)
	for key, value := range c.response {
		result[key] = value
	}
	if added {
		result["output"] = output
	}
	if len(parts) != 0 {
		result["streamed_parts"] = parts
	}
	if len(c.inBand) != 0 {
		result["stream_error"] = c.inBand
	}
	if len(result) != 0 {
		body, err := json.Marshal(result)
		if err != nil {
			c.generation.LoseOutput("invalid_json")
			return
		}
		if len(body) > c.generation.CaptureLimit() && len(parts) != 0 && len(output) != 0 {
			// Keep the finished items if combining them with partial data is too large.
			delete(result, "streamed_parts")
			body, _ = json.Marshal(result)
			c.generation.LoseOutput("stream_capture_limit")
		}
		c.generation.Output(body)
	}
}
