package codex

import (
	"context"
	"encoding/json"
	"errors"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

// Summarize makes one text-only inference request using the normal OAuth transport.
func (m *Model) Summarize(ctx context.Context, transcript string) (summary string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ctx, turn := tracing.StartTurn(ctx, "codex.summarize", "")
	defer func() { turn.End(err) }()
	req := map[string]any{
		"model": m.name, "store": false, "stream": true,
		"instructions": conversation.CompactionPrompt,
		"input":        []inputItem{userInput(transcript)},
	}
	body, err := encodeRequest(req)
	if errors.Is(err, errCodexRequestTooLarge) {
		return "", conversation.ErrCompactionInputTooLarge
	}
	if err != nil {
		return "", err
	}
	_, err = m.completeRound(ctx, body, responseOptions{compaction: true}, func(completed completion) error {
		summary, err = conversation.ValidateCompactionSummary(completed.text)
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
