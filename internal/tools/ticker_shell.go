package tools

import (
	"context"
	"time"

	"flashclaw/internal/conversation"
)

const tickerShellTimeout = 8 * time.Second

// TickerCommandRunner binds the service's workspace to the synchronous
// scheduled command path. No shell job is created.
func TickerCommandRunner(workspace string) conversation.TickerCommandRunner {
	return func(ctx context.Context, command, sessionID string) (conversation.TickerCommandResult, error) {
		return runTickerCommand(ctx, workspace, command, sessionID, tickerShellTimeout)
	}
}
