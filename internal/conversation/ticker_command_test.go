package conversation

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTickerShellCommandValidation(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		valid         bool
	}{
		{name: "simple", command: "printf fixture", valid: true},
		{name: "UTF-8", command: strings.Repeat("é", MaxTickerShellCommandBytes/2), valid: true},
		{name: "too long in bytes", command: strings.Repeat("é", MaxTickerShellCommandBytes/2+1)},
		{name: "invalid UTF-8", command: "fixture\xff"},
		{name: "NUL", command: "fixture\x00"},
		{name: "blank", command: "\n "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.valid, ValidTickerShellCommand(tc.command))
		})
	}
}

func TestTickerShellCommandNeedsCurrentAuthority(t *testing.T) {
	command := "printf fixture"
	cmd := TickerCommand{Action: "set", Command: &command}
	_, err := cmd.Execute(t.Context(), nil, Key{}, time.Now())
	require.ErrorContains(t, err, "direct request from the current user")
	for _, action := range []string{"list", "remove"} {
		cmd.Action = action
		_, err := cmd.Execute(WithTickerCommandAuthority(t.Context()), nil, Key{}, time.Now())
		require.ErrorContains(t, err, "only supported by set")
	}
}

func TestTickerCommandHistoryOmitsExecutableArgument(t *testing.T) {
	regular := ToolCall{Name: "manage_ticker", Arguments: `{ "action": "list" }`}
	command := ToolCall{Name: "manage_ticker", Arguments: `{"action":"set","name":"demo","command":"printf fixture"}`}
	calls := []ToolCall{regular, command}
	saved := toolCallsForHistory(calls)
	require.Len(t, saved, 2)
	assert.Equal(t, regular, saved[0])
	assert.JSONEq(t, `{"action":"set","name":"demo"}`, saved[1].Arguments)
	assert.Equal(t, command, calls[1])
}
