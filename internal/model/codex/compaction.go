package codex

import (
	"context"
	"encoding/json"
	"errors"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

// Summarize makes one text-only inference request using the normal OAuth transport.
func (m *Model) Summarize(ctx context.Context, transcript string) (summary string, err error) {
	return m.summarize(ctx, "model.compaction", conversation.CompactionPrompt, transcript, nil)
}

// SummarizeWithImages compacts a transcript and its typed attachments.
func (m *Model) SummarizeWithImages(ctx context.Context, transcript string, imageIDs []string) (string, error) {
	if len(imageIDs) == 0 {
		return m.Summarize(ctx, transcript)
	}
	return m.summarize(ctx, "model.compaction", conversation.CompactionPrompt+conversation.CompactionImagePrompt, transcript, imageIDs)
}

func (m *Model) WithCompactionEffort() *Model {
	copy := *m
	copy.compactionEffort = true
	return &copy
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
	ctx, turn := tracing.StartTurn(ctx, "codex.summarize", "")
	defer func() { turn.End(err) }()
	req := map[string]any{
		"model": m.name, "store": false, "stream": true,
		"instructions": prompt,
		"input":        []inputItem{userInput(transcript)},
	}
	var imageParts map[int][]vision.ModelImage
	var input []any
	if len(imageIDs) != 0 {
		var messages []conversation.Message
		ctx, messages, imageParts, err = conversation.TakeSummaryImages(ctx, transcript, imageIDs)
		if err != nil {
			return "", err
		}
		ctx = tracing.OmitVisionContent(ctx)
		var ids conversation.ToolCallIDs
		input, imageParts, _, err = encodeInput(messages, &ids, imageParts, len(messages))
		if err != nil {
			return "", err
		}
	}
	if len(input) != 0 {
		req["input"] = input
	}
	if m.reasoningEffort != "" && (operation != "model.compaction" || m.compactionEffort) {
		req["reasoning"] = map[string]string{"effort": m.reasoningEffort}
	}
	imageCount := model.ImagePartCount(imageParts)
	body, err := m.encodeInference(req, operation, input, imageParts)
	if errors.Is(err, errCodexRequestTooLarge) {
		return "", conversation.ErrCompactionInputTooLarge
	}
	if err != nil {
		if model.IsLocalImageOverflow(err) {
			err = errors.Join(conversation.ErrCompactionInputTooLarge, err)
		}
		return "", err
	}
	_, err = m.completeRound(ctx, body, responseOptions{compaction: true, operation: operation, imageCount: imageCount, rejectEcho: func(body string) error {
		return vision.RejectModelImageEcho(imageParts, true, body)
	}}, func(completed completion) error {
		for _, urls := range imageParts {
			for _, url := range urls {
				if err := completed.rejectImageEcho(url.DataURL()); err != nil {
					return err
				}
			}
		}
		if operation == "model.compaction" {
			summary, err = conversation.ValidateCompactionResponse(ctx, completed.text, nil)
		} else {
			summary, err = conversation.ValidateCompactionSummary(completed.text)
		}
		return err
	})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return summary, err
}

func hasNonTextOutput(typ, data string) bool {
	switch typ {
	case "response.refusal.delta", "response.refusal.done",
		"response.function_call_arguments.delta", "response.function_call_arguments.done",
		"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done":
		return true
	case "response.output_item.added", "response.output_item.done":
		var ev struct{ Item responseItem }
		if json.Unmarshal([]byte(data), &ev) != nil || (ev.Item.Type != "message" && ev.Item.Type != "reasoning") {
			return true
		}
		if typ == "response.output_item.done" {
			_, err := completedText([]responseItem{ev.Item}, true)
			return err != nil
		}
		return false
	case "response.content_part.added", "response.content_part.done":
		var ev struct{ Part struct{ Type string } }
		return json.Unmarshal([]byte(data), &ev) != nil || ev.Part.Type != "output_text"
	default:
		return false
	}
}
