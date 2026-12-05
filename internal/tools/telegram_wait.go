package tools

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"strconv"
	"strings"
	"time"
)

var telegramWait = Definition{
	Name:        "wait_for",
	Description: "Pause the current Telegram turn for 1 to 60 seconds (default 15). Resume on an eligible follow-up, a queued command or a pending timer event in this topic. Returns a reason of follow_up, command, ticker or timeout.",
	Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"seconds":{"type":"integer","minimum":1,"maximum":60,"default":15}}}`),
}

// WaitReason identifies what interrupted a wait in the current chat or topic.
type WaitReason string

const (
	WaitFollowUp WaitReason = "follow_up"
	WaitCommand  WaitReason = "command"
	WaitTicker   WaitReason = "ticker"
)

// WithTelegramWait binds an observer of the topic's input for the current turn.
// The observer returns when it finds an interruption or its context expires.
func WithTelegramWait(ctx context.Context, wait func(context.Context) WaitReason) context.Context {
	return withWait(ctx, telegramWait, wait, nil)
}

// WithFeishuWait binds a same-chat queue observer. Resume exposes input
// to the provider only after a successful wait.
func WithFeishuWait(ctx context.Context, timerWake bool, wait func(context.Context) WaitReason, resume func(WaitReason)) context.Context {
	description := "Pause the current Feishu turn for 1 to 60 seconds (default 15). Resume on an eligible text follow-up at the head of this chat's queue. Returns a reason of follow_up or timeout."
	if timerWake {
		description = "Pause the current Feishu turn for 1 to 60 seconds (default 15). Resume on an eligible text follow-up or pending timer at the head of this chat's queue. Returns a reason of follow_up, ticker or timeout."
	}
	definition := Definition{
		Name:        telegramWait.Name,
		Description: description + " A follow_up adds one user message to this turn, up to eight per turn.",
		Parameters:  telegramWait.Parameters,
	}
	return withWait(ctx, definition, wait, resume)
}

func withWait(ctx context.Context, def Definition, wait func(context.Context) WaitReason, resume func(WaitReason)) context.Context {
	return withTurnTool(ctx, turnTool{def: def, execute: func(ctx context.Context, args string) TurnResult {
		var input struct {
			Seconds int `json:"seconds"`
		}
		input.Seconds = 15
		if len(args) > 1<<20 || !strings.HasPrefix(strings.TrimSpace(args), "{") ||
			jsonv2.Unmarshal([]byte(args), &input, jsonv2.RejectUnknownMembers(true)) != nil {
			return TurnResult{Output: resultJSON(nil, errors.New("wait_for arguments must be one JSON object matching the tool schema"))}
		}
		if input.Seconds < 1 || input.Seconds > 60 {
			return TurnResult{Output: resultJSON(nil, errors.New("seconds must be an integer from 1 to 60"))}
		}
		reportActivity(ctx, def.Name, strconv.Itoa(input.Seconds))
		waitCtx, cancel := context.WithTimeout(ctx, time.Duration(input.Seconds)*time.Second)
		defer cancel()
		reason := wait(waitCtx)
		if ctx.Err() != nil {
			return TurnResult{Output: resultJSON(nil, errors.New("tool call canceled"))}
		}
		if waitCtx.Err() != nil {
			reason = "timeout"
		}
		if (reason == WaitFollowUp || reason == WaitTicker) && resume != nil {
			resume(reason)
		}
		return TurnResult{Output: resultJSON(map[string]WaitReason{"reason": reason}, nil)}
	}})
}
