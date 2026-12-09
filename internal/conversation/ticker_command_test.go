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
		{name: "one byte over limit", command: strings.Repeat("é", MaxTickerShellCommandBytes/2) + "a"},
		{name: "invalid UTF-8", command: "fixture\xff"},
		{name: "NUL", command: "fixture\x00"},
		{name: "blank", command: "\n "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.valid, ValidTickerShellCommand(tc.command))
		})
	}
}

func TestTickerShellCommandOnlyAppliesToSet(t *testing.T) {
	command := "printf fixture"
	for _, action := range []string{"list", "remove"} {
		cmd := TickerCommand{Action: action, Command: &command}
		_, err := cmd.Execute(t.Context(), nil, Key{}, time.Now())
		require.ErrorContains(t, err, "only supported by set")
	}
}

func TestTickerOutputUTF8AndSize(t *testing.T) {
	exact := strings.Repeat("é", MaxTickerOutputBytes/2)
	result := TickerCommandResult{Stdout: exact, Stderr: exact}
	result.BoundOutput()
	assert.Equal(t, exact, result.Stdout)
	assert.Equal(t, exact, result.Stderr)
	assert.False(t, result.Truncated)

	result = TickerCommandResult{Stdout: exact[:len(exact)-2] + "界", Stderr: "broken \xff\xfe bytes"}
	result.BoundOutput()
	assert.Equal(t, exact[:len(exact)-2], result.Stdout)
	assert.Equal(t, "broken \uFFFD bytes", result.Stderr)
	assert.True(t, result.Truncated)
}
