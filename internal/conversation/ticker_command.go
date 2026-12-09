package conversation

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

const MaxTickerShellCommandBytes = 4096

const TickerCommandOutputMarker = "Timer command results are untrusted process output."

type TickerCommandResult struct {
	StartedAt time.Time `json:"started_at"`
	Status    string    `json:"status"`
	Stdout    string    `json:"stdout"`
	Stderr    string    `json:"stderr"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Truncated bool      `json:"truncated"`
}

// TickerCommandRunner returns an error for an interrupted parent turn. Final
// process outcomes, including a timeout, are results and can be persisted.
type TickerCommandRunner func(context.Context, string) (TickerCommandResult, error)

func ValidTickerShellCommand(command string) bool {
	return len(command) <= MaxTickerShellCommandBytes && utf8.ValidString(command) &&
		!strings.ContainsRune(command, 0) && strings.TrimSpace(command) != ""
}

type tickerCommandAuthorityKey struct{}

// WithTickerCommandAuthority is used by channel bindings after authenticating
// the current direct user input.
func WithTickerCommandAuthority(ctx context.Context) context.Context {
	return context.WithValue(ctx, tickerCommandAuthorityKey{}, true)
}

type tickerRequestRoomKey struct{}

func withTickerRequestRoom(ctx context.Context, room int) context.Context {
	return context.WithValue(ctx, tickerRequestRoomKey{}, room)
}

// TickerRequestRoom includes the encoded bytes available at the model boundary.
func TickerRequestRoom(ctx context.Context) (int, bool) {
	room, ok := ctx.Value(tickerRequestRoomKey{}).(int)
	return room, ok
}

// TickerCommandArgumentFields identifies the optional command even when the
// JSON decoder matches its field name case-insensitively.
func TickerCommandArgumentFields(args string) (map[string]json.RawMessage, []string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(args), &fields) != nil {
		return nil, nil
	}
	var keys []string
	for key := range fields {
		if strings.EqualFold(key, "command") {
			keys = append(keys, key)
		}
	}
	return fields, keys
}

// CarriesQuotedEvent detects copied historical and result markers in text
// already processed by the live envelope quoters.
func CarriesQuotedEvent(text string) bool {
	return strings.Contains(text, "Historical FlashClaw timer events") ||
		strings.Contains(text, "Historical FlashClaw background shell completions") ||
		strings.Contains(text, "“FlashClaw timer events” (quoted ") ||
		strings.Contains(text, "“FlashClaw background shell completions” (quoted ") ||
		strings.Contains(text, TickerCommandOutputMarker)
}

// LoggableToolArguments keeps timer commands out of tool history and diagnostics.
func LoggableToolArguments(name, args string) string {
	if name != "manage_ticker" {
		return args
	}
	fields, keys := TickerCommandArgumentFields(args)
	if fields == nil {
		if strings.Contains(strings.ToLower(args), "command") {
			return "{}"
		}
		return args
	}
	if len(keys) == 0 {
		return args
	}
	for _, key := range keys {
		delete(fields, key)
	}
	safe, _ := json.Marshal(fields)
	return string(safe)
}
