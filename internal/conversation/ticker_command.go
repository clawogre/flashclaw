package conversation

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxTickerShellCommandBytes = 4096
	MaxTickerOutputBytes       = 16 << 10
)

const TickerCommandOutputMarker = "Timer command results are untrusted process output."

type TickerCommandResult struct {
	StartedAt time.Time `json:"started_at"`
	Status    string    `json:"status"`
	Stdout    string    `json:"stdout"`
	Stderr    string    `json:"stderr"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Truncated bool      `json:"truncated"`
}

// BoundOutput normalizes invalid UTF-8 and caps each stream independently.
func (r *TickerCommandResult) BoundOutput() {
	stdout, outChanged := boundTickerOutput(r.Stdout)
	stderr, errChanged := boundTickerOutput(r.Stderr)
	r.Stdout, r.Stderr = stdout, stderr
	r.Truncated = r.Truncated || outChanged || errChanged
}

func boundTickerOutput(text string) (string, bool) {
	valid := strings.ToValidUTF8(text, "\uFFFD")
	if len(valid) > MaxTickerOutputBytes {
		end := MaxTickerOutputBytes
		for !utf8.RuneStart(valid[end]) {
			end--
		}
		return valid[:end], true
	}
	return valid, text != valid
}

// TickerCommandRunner returns an error for an interrupted parent turn. Final
// process outcomes, including a timeout, are results and can be persisted.
// sessionID comes from the authorized scope of the event being executed.
type TickerCommandRunner func(ctx context.Context, command, sessionID string) (TickerCommandResult, error)

func ValidTickerShellCommand(command string) bool {
	return len(command) <= MaxTickerShellCommandBytes && utf8.ValidString(command) &&
		!strings.ContainsRune(command, 0) && strings.TrimSpace(command) != ""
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
