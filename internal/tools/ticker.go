package tools

import (
	"context"
	"encoding/json"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

var manageTicker = Definition{
	Name:        "manage_ticker",
	Description: "List, create or replace, or remove a repeating timer in the current Telegram conversation. Use for a direct Telegram request or for already authorized work in a live timer-only or shell completion-only turn. A timer first fires after its interval. Durations are whole numbers followed by m, h or d. Use only the fields for the requested action.",
	Parameters: json.RawMessage(`{
		"type":"object","additionalProperties":false,"required":["action"],
		"properties":{
			"action":{"type":"string","enum":["list","set","remove"]},
			"name":{"type":"string","pattern":"^[A-Za-z0-9_-]{1,32}$","description":"Required for set and remove."},
			"interval":{"type":"string","description":"Required for set. From 3m through 30d, inclusive."},
			"expires_in":{"type":"string","description":"Required for set. Use forever for no expiry (returned as expires_at: null), or a supported duration at least as long as the interval."},
			"description":{"type":"string","minLength":1,"maxLength":200,"description":"Required for set. One line describing the timer's task."}
		}
	}`),
}

func WithTickerManager(ctx context.Context, run func(context.Context, conversation.TickerCommand) (conversation.TickerResult, error)) context.Context {
	return withTurnTool(ctx, turnTool{def: manageTicker, execute: func(ctx context.Context, args string) TurnResult {
		return TurnResult{Output: invoke(args, func(cmd conversation.TickerCommand) (any, error) {
			switch cmd.Action {
			case "list":
				reportActivity(ctx, manageTicker.Name, "list")
			case "set", "remove":
				if conversation.ValidTickerName(cmd.Name) {
					reportActivity(ctx, manageTicker.Name, cmd.Action+" "+cmd.Name)
				}
			}
			return run(ctx, cmd)
		})}
	}})
}
