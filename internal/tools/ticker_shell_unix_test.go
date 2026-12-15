//go:build unix

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestTickerCommandShell(t *testing.T) {
	workspace := shellTestWorkspace(t)
	const sessionID = "ses_ticker_fixture"
	t.Run("login shell and bounded output", func(t *testing.T) {
		t.Setenv("FLASHCLAW_SESSION_ID", "synthetic")
		result, err := TickerCommandRunner(workspace)(t.Context(),
			`shopt -q login_shell || exit 99
printf '%s\n' "$PWD" "$FLASHCLAW_SESSION_ID"
printf '%020000d' 0
printf '%020000d' 1 >&2
exit 17`, sessionID)
		require.NoError(t, err)
		require.NotNil(t, result.ExitCode)
		assert.Equal(t, 17, *result.ExitCode)
		assert.Equal(t, string(conversation.ShellExited), result.Status)
		assert.True(t, strings.HasPrefix(result.Stdout, workspace+"\n"+sessionID+"\n"))
		assert.Len(t, result.Stdout, maxShellOutputBytes)
		assert.Equal(t, strings.Repeat("0", maxShellOutputBytes), result.Stderr)
		assert.True(t, result.Truncated)
	})
	t.Run("timeout kills descendants", func(t *testing.T) {
		result, err := runTickerCommand(t.Context(), workspace,
			`(sleep 1.2; printf late > late-marker) &
printf 'fixture ready'
wait`, sessionID, 650*time.Millisecond)
		require.NoError(t, err)
		assert.Equal(t, "timeout", result.Status)
		assert.Nil(t, result.ExitCode)
		assert.Contains(t, result.Stdout, "fixture ready")
		time.Sleep(750 * time.Millisecond)
		_, err = os.Stat(filepath.Join(workspace, "late-marker"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("failed start", func(t *testing.T) {
		result, err := TickerCommandRunner(filepath.Join(workspace, "absent"))(t.Context(), "exit 0", sessionID)
		require.NoError(t, err)
		assert.Equal(t, string(conversation.ShellLaunchFailed), result.Status)
		assert.Nil(t, result.ExitCode)
	})
	t.Run("parent cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := TickerCommandRunner(workspace)(ctx, "exit 0", sessionID)
		require.ErrorIs(t, err, context.Canceled)
	})
}
