package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestRecoveryToolDispatchRechecksTransportOwner(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "fixture.txt"), []byte("safe fixture"), 0600))
	base := New(root)
	allowed := true
	calls := 0
	ctx := WithTelegramTurn(t.Context())
	// Exercise the same dispatcher as a recovery turn, without running Shell.
	bound := withTurnTool(ctx, turnTool{def: execShellDefinition, execute: func(context.Context, string) TurnResult {
		calls++
		return TurnResult{Output: "synthetic executor"}
	}})
	bindings, _ := bound.Value(turnToolKey{}).([]turnTool)
	set := &TurnTools{ctx: ctx, base: base, bound: bindings, telegram: true, recoveryOwner: func(context.Context) bool { return allowed }}
	assert.True(t, hasDefinition(set.Definitions(), execShellDefinition.Name))
	assert.Contains(t, set.Execute(ctx, readFileDefinition.Name, `{"path":"fixture.txt"}`).Output, "safe fixture")
	assert.Equal(t, "synthetic executor", set.Execute(ctx, execShellDefinition.Name, `{}`).Output)
	assert.Equal(t, 1, calls)
	allowed = false
	assert.Contains(t, set.Execute(ctx, readFileDefinition.Name, `{"path":"fixture.txt"}`).Output, "scope is no longer available")
	assert.Contains(t, set.Execute(ctx, execShellDefinition.Name, `{}`).Output, "scope is no longer available")
	assert.Equal(t, 1, calls)
	allowed = true
	set.bound = nil
	assert.False(t, hasDefinition(set.Definitions(), execShellDefinition.Name))
	assert.Contains(t, set.Execute(ctx, execShellDefinition.Name, `{}`).Output, "unavailable")
	assert.Equal(t, 1, calls)
}

func TestRestartMarkerTextDoesNotEnableRecoveryOwner(t *testing.T) {
	ctx := WithRecoveryTools(WithTelegramTurn(t.Context()), func(context.Context) bool {
		t.Error("a normal turn was treated as a trusted restart")
		return false
	})
	require.False(t, conversation.IsRestartTurn(ctx))
	assert.Nil(t, ForTurn(ctx, nil).recoveryOwner)
}

func TestTelegramCompletionNeedsLiveScopeAndCannotUseBareShell(t *testing.T) {
	valid := true
	base := New(t.TempDir())
	ctx := WithScopedShellCompletion(t.Context(), func(context.Context) bool { return valid })
	set := ForTurn(ctx, base)
	require.NotNil(t, set)
	assert.True(t, hasDefinition(set.Definitions(), readFileDefinition.Name))
	assert.False(t, hasDefinition(set.Definitions(), execShellDefinition.Name))
	assert.False(t, hasDefinition(set.Definitions(), "ask_question"))
	assert.Contains(t, set.Execute(ctx, "ask_question", `{}`).Output, "unavailable")
	assert.Contains(t, set.Execute(ctx, execShellDefinition.Name, `{}`).Output, "unavailable")
	valid = false
	assert.Nil(t, ForTurn(ctx, base))
	assert.Contains(t, set.Execute(ctx, readFileDefinition.Name, `{"path":"fixture.txt"}`).Output, "scope is no longer available")
}
