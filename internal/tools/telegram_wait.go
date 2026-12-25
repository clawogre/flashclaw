package tools

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

const (
	waitMinSeconds     = 1
	waitMaxSeconds     = 3600
	waitDefaultSeconds = 60
)

var waitParameters = json.RawMessage(fmt.Sprintf(`{"type":"object","additionalProperties":false,"properties":{"seconds":{"type":"integer","minimum":%d,"maximum":%d,"default":%d}}}`,
	waitMinSeconds, waitMaxSeconds, waitDefaultSeconds))

func waitDefinition(channel, description string) Definition {
	return Definition{
		Name: "wait_for",
		Description: fmt.Sprintf("Pause the current %s turn for %d to %d seconds (default %d). %s",
			channel, waitMinSeconds, waitMaxSeconds, waitDefaultSeconds, description),
		Parameters: waitParameters,
	}
}

var telegramWait = waitDefinition("Telegram", "Resume on an eligible follow-up, a queued command or a pending timer event in this topic. Returns a reason of follow_up, command, ticker or timeout.")

// WaitReason identifies what interrupted a wait in the current chat or topic.
type WaitReason string

const (
	WaitFollowUp   WaitReason = "follow_up"
	WaitCommand    WaitReason = "command"
	WaitTicker     WaitReason = "ticker"
	WaitQueuedTurn WaitReason = "queued_turn"
)

// WithTelegramWait binds an observer of the topic's input for the current turn.
// The observer returns when it finds an interruption or its context expires.
func WithTelegramWait(ctx context.Context, wait func(context.Context) WaitReason) context.Context {
	return withWait(ctx, "telegram", telegramWait, wait, turnInputObserver{wait: wait})
}

// WithFeishuWait binds explicit waiting and a separate queue observer for shell queries.
func WithFeishuWait(ctx context.Context, timerWake bool, wait, observeQuery func(context.Context) WaitReason, resume func(WaitReason)) context.Context {
	description := "Resume on an eligible text follow-up at the head of this chat's queue. A same-chat queued command can also resume the wait without being consumed. Returns a reason of follow_up, command or timeout."
	if timerWake {
		description = "Resume on an eligible text follow-up or pending timer at the head of this chat's queue. A same-chat queued command can also resume the wait without being consumed. Returns a reason of follow_up, command, ticker or timeout."
	}
	description += " A message reserved for a new turn returns queued_turn and stays queued. Eligible text is added at the next checkpoint, up to eight messages per turn. Cancellation or an earlier parent deadline can end the wait."
	return withWait(ctx, "feishu", waitDefinition("Feishu", description), wait, turnInputObserver{wait: observeQuery, resume: resume})
}

type turnInputObserverKey struct{}

type turnInputObserver struct {
	wait   func(context.Context) WaitReason
	resume func(WaitReason)
}

// WithTurnInputObserver binds a queue observer without registering wait_for.
func WithTurnInputObserver(ctx context.Context, wait func(context.Context) WaitReason) context.Context {
	return context.WithValue(ctx, turnInputObserverKey{}, turnInputObserver{wait: wait})
}

func withWait(ctx context.Context, channel string, def Definition, wait func(context.Context) WaitReason, observer turnInputObserver) context.Context {
	ctx = context.WithValue(ctx, turnInputObserverKey{}, observer)
	return withTurnTool(ctx, turnTool{def: def, execute: func(ctx context.Context, args string) TurnResult {
		var input struct {
			Seconds int `json:"seconds"`
		}
		input.Seconds = waitDefaultSeconds
		if len(args) > 1<<20 || !strings.HasPrefix(strings.TrimSpace(args), "{") ||
			jsonv2.Unmarshal([]byte(args), &input, jsonv2.RejectUnknownMembers(true)) != nil {
			reportInvalidArguments(ctx)
			return TurnResult{Output: resultJSON(nil, errors.New("wait_for arguments must be one JSON object matching the tool schema"))}
		}
		if input.Seconds < waitMinSeconds || input.Seconds > waitMaxSeconds {
			reportInvalidArguments(ctx)
			return TurnResult{Output: resultJSON(nil, fmt.Errorf("seconds must be an integer from %d to %d", waitMinSeconds, waitMaxSeconds))}
		}
		started := time.Now()
		fields := []zap.Field{zap.String("channel", channel), zap.Int("seconds", input.Seconds)}
		servicelog.Debug(ctx, "wait_for", append(fields, zap.String("stage", "started"))...)
		finish := func(reason WaitReason) {
			servicelog.Debug(ctx, "wait_for", append(fields, zap.String("stage", "finished"), zap.String("reason", string(reason)),
				zap.Int64("elapsed_ms", time.Since(started).Milliseconds()))...)
		}
		reportActivity(ctx, def.Name, strconv.Itoa(input.Seconds))
		waitCtx, cancel := context.WithTimeout(ctx, time.Duration(input.Seconds)*time.Second)
		defer cancel()
		reason := wait(waitCtx)
		waitErr := waitCtx.Err()
		// A channel observer can see its turn stop before cancellation
		// reaches this tool context. An empty reason is not a wake event.
		if ctx.Err() != nil || (reason == "" && waitErr == nil) {
			finish("canceled")
			return TurnResult{Output: resultJSON(nil, errors.New("tool call canceled"))}
		}
		if waitErr != nil {
			reason = "timeout"
		}
		if (reason == WaitFollowUp || reason == WaitTicker) && observer.resume != nil {
			observer.resume(reason)
		}
		finish(reason)
		return TurnResult{Output: resultJSON(map[string]WaitReason{"reason": reason}, nil)}
	}})
}
