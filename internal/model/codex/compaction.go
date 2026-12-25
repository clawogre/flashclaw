package codex

import (
	"context"
	"encoding/json"
	"errors"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/tracing"
	"flashclaw/internal/vision"
)

// Summarize makes one text-only inference request using the configured Responses transport.
func (m *Model) Summarize(ctx context.Context, transcript string) (summary string, err error) {
	return m.summarize(ctx, "model.compaction", conversation.CompactionPrompt, transcript, nil)
}

// SummarizeWithImages compacts a transcript and its typed attachments.
func (m *Model) SummarizeWithImages(ctx context.Context, transcript string, imageIDs []string) (string, error) {
	if len(imageIDs) == 0 {
		return m.Summarize(ctx, transcript)
	}
	return m.summarize(ctx, "model.compaction", conversation.CompactionPrompt+conversation.ImageCompactionPrompt(ctx), transcript, imageIDs)
}

// SummarizeMemory runs a text-only memory consolidation request.
func (m *Model) SummarizeMemory(ctx context.Context, kind, input string) (string, error) {
	return m.summarize(ctx, "model.memory."+kind, conversation.MemorySummaryPrompt, input, nil)
}

// SummarizeDailyMemoryWithImages extracts daily memory from a typed epoch transcript.
func (m *Model) SummarizeDailyMemoryWithImages(ctx context.Context, input string, imageIDs []string) (string, error) {
	if len(imageIDs) == 0 {
		return m.SummarizeMemory(ctx, "day", input)
	}
	return m.summarize(ctx, "model.memory.day", conversation.MemorySummaryPrompt+conversation.DailyMemoryImagePrompt, input, imageIDs)
}

func (m *Model) summarize(ctx context.Context, operation, prompt, transcript string, imageIDs []string) (summary string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ctx, turn := tracing.StartTurn(ctx, m.traceTurn("summarize"), "")
	defer func() { turn.End(err) }()
	req := map[string]any{
		"model": m.name, "stream": true,
		"instructions": prompt,
		"input":        []inputItem{userInput(transcript)},
	}
	if m.endpoint == nil || m.endpoint.backend == arkPlanBackend {
		req["store"] = false
	}
	var imageParts map[int][]vision.ModelImage
	var input []any
	if len(imageIDs) != 0 {
		var messages []conversation.Message
		ctx, messages, imageParts, err = conversation.TakeSummaryImages(ctx, transcript, imageIDs)
		if err != nil {
			return "", err
		}
		var ids conversation.ToolCallIDs
		input, imageParts, _, err = encodeInput(messages, &ids, imageParts, len(messages), "")
		if err != nil {
			return "", err
		}
	}
	if len(input) != 0 {
		req["input"] = input
	}
	if m.reasoningEffort != "" {
		req["reasoning"] = map[string]string{"effort": m.reasoningEffort}
	}
	imageCount := model.ImagePartCount(imageParts)
	var body []byte
	if model.IsUnboundedSummaryInput(operation) {
		body, err = marshalRequest(req)
	} else {
		body, err = m.encodeRequest(req, len(imageParts) != 0)
	}
	if errors.Is(err, errCodexRequestTooLarge) {
		return "", conversation.ErrCompactionInputTooLarge
	}
	if err != nil {
		if model.IsLocalImageOverflow(err) {
			err = errors.Join(conversation.ErrCompactionInputTooLarge, err)
		}
		return "", err
	}
	_, err = m.completeRound(ctx, body, responseOptions{compaction: true, operation: operation, imageCount: imageCount}, func(completed completion) error {
		summary, err = conversation.ValidateCompactionSummary(completed.text)
		return err
	})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return summary, err
}

// Track only open reasoning items, never their text. A reasoning part in a
// message (or with an unknown owner) is not valid assistant output.
type compactionItems struct {
	ids     map[string]bool
	indexes map[int]string
}

func (items *compactionItems) hasNonTextOutput(typ, data string) bool {
	switch typ {
	case "response.refusal.delta", "response.refusal.done",
		"response.function_call_arguments.delta", "response.function_call_arguments.done",
		"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done":
		return true
	case "response.output_item.added", "response.output_item.done":
		var ev struct {
			Item  responseItem
			Index *int `json:"output_index"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil || (ev.Item.Type != "message" && ev.Item.Type != "reasoning") {
			return true
		}
		if typ == "response.output_item.added" && ev.Item.Type == "reasoning" {
			if items.ids == nil {
				items.ids = make(map[string]bool)
				items.indexes = make(map[int]string)
			}
			if ev.Item.ID != "" {
				items.ids[ev.Item.ID] = true
			}
			if ev.Index != nil {
				items.indexes[*ev.Index] = ev.Item.ID
			}
		} else {
			delete(items.ids, ev.Item.ID)
			if ev.Index != nil {
				delete(items.indexes, *ev.Index)
			}
		}
		if typ == "response.output_item.done" {
			_, err := completedText([]responseItem{ev.Item}, validatedText)
			return err != nil
		}
		return false
	case "response.content_part.added", "response.content_part.done":
		var ev struct {
			Part   struct{ Type string }
			ItemID string `json:"item_id"`
			Index  *int   `json:"output_index"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			return true
		}
		if ev.Part.Type == "output_text" {
			return false
		}
		if ev.Part.Type != "reasoning_text" {
			return true
		}
		if ev.Index != nil {
			owner, ok := items.indexes[*ev.Index]
			if ok {
				return ev.ItemID != "" && owner != "" && ev.ItemID != owner
			}
		}
		return !items.ids[ev.ItemID]
	default:
		return false
	}
}
