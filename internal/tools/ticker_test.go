package tools

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"flashclaw/internal/conversation"
)

func TestTickerCommandToolJSON(t *testing.T) {
	for _, tc := range []struct {
		name, value string
	}{
		{name: "null", value: "null"},
		{name: "invalid UTF-8", value: "\"fixture\xff\""},
		{name: "unpaired surrogate", value: `"fixture\ud800"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			ctx := WithTickerManager(t.Context(), func(context.Context, conversation.TickerCommand) (conversation.TickerResult, error) {
				called = true
				return conversation.TickerResult{}, nil
			})
			result := ForTurn(ctx, nil).Execute(ctx, "manage_ticker", `{"action":"set","command":`+tc.value+`}`)
			assert.Contains(t, result.Output, "invalid timer tool arguments")
			assert.False(t, called)
		})
	}
}
