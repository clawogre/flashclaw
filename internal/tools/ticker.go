package tools

import (
	"context"
	"encoding/json"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

var manageTicker = Definition{
	Name:        "manage_ticker",
	Description: "List, create or replace, or remove a repeating timer in the current Telegram conversation. Use only when requested by the Telegram user. A timer first fires after its interval. Durations are whole numbers followed by m, h or d. Use only the fields for the requested action.",
	Parameters: json.RawMessage(`{
		"type":"object","additionalProperties":false,"required":["action"],
		"properties":{
			"action":{"type":"string","enum":["list","set","remove"]},
			"name":{"type":"string","pattern":"^[A-Za-z0-9_-]{1,32}$","description":"Required for set and remove."},
			"interval":{"type":"string","description":"Required for set. At least 5m."},
			"expires_in":{"type":"string","description":"Required for set. At least the interval and at most 30d."},
			"description":{"type":"string","minLength":1,"maxLength":200,"description":"Required for set. One line describing the timer's task."}
		}
	}`),
}

func WithTickerManager(ctx context.Context, run func(context.Context, conversation.TickerCommand) (conversation.TickerResult, error)) context.Context {
	return withTurnTool(ctx, turnTool{def: manageTicker, execute: func(ctx context.Context, args string) TurnResult {
		return TurnResult{Output: invoke(args, func(cmd conversation.TickerCommand) (any, error) { return run(ctx, cmd) })}
	}})
}

var doNothing = Definition{
	Name:        "do_nothing",
	Description: "Finish this timer-only turn without a Telegram reply when the timer events require no further action. Call this tool on its own.",
	Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`),
}

func WithTickerCompletion(ctx context.Context, finish func()) context.Context {
	return withTurnTool(ctx, turnTool{def: doNothing, terminal: true, execute: func(_ context.Context, args string) TurnResult {
		var terminal *TerminalReply
		output := invoke(args, func(struct{}) (any, error) {
			finish()
			terminal = &TerminalReply{Text: "Timer turn completed without a Telegram reply."}
			return map[string]string{"status": "handled"}, nil
		})
		return TurnResult{Output: output, Terminal: terminal}
	}})
}
