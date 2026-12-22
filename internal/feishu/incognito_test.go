package feishu

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/promptmenu"
	"flashclaw/internal/storage/sqlite"
)

func TestFeishuIncognitoCommandAndCallback(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "prompts"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "prompts", "DEFAULT.md"), []byte("ordinary default"), 0600))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	db, err := sqlite.Open(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer db.Close()
	channels := sqlite.NewChannels(db, sqlite.MediaRoots{Images: root}, sqlite.WithIncognitoPrompts(dir, func(string) string { return "Feishu fixed rules" }))
	in, ok := accept(fixtureConfig, questionTextEvent(t, false, "oc_private", "om_incognito", "", "/new 无痕"))
	require.True(t, ok)
	require.True(t, in.incognito)
	require.Equal(t, chatcommands.New, in.command)
	var card string
	b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), menus: newCommandMenus(fixtureConfig, func(_ context.Context, _ incoming, _, content string) (string, error) {
		card = content
		return "om_selection", nil
	})}
	session, key, closeSession, err := b.bindSession(ctx, scopeFor(fixtureConfig, in), false)
	require.NoError(t, err)
	defer closeSession()
	require.NoError(t, b.serveCommand(ctx, in, key, session))
	require.Contains(t, card, "☐ DEFAULT.md")
	menu, err := b.scoped.History.IncognitoMenu(ctx, key)
	require.NoError(t, err)
	_, _, err = b.scoped.History.SessionPrompt(ctx, key)
	require.ErrorIs(t, err, conversation.ErrPromptSelectionPending)
	buttons := promptmenu.Buttons(menu, 0)
	require.Len(t, buttons, 2)
	data := map[string]any{"incognito": buttons[1].Data}
	other := actionEvent(testQuestionCard{chat: "oc_other", id: "om_selection"}, data)
	require.Nil(t, b.handleIncognitoCallback(ctx, other).Card)
	click := actionEvent(testQuestionCard{chat: in.chat, id: "om_selection"}, data)
	require.NotNil(t, b.handleIncognitoCallback(ctx, click).Card)
	prompt, overridden, err := b.scoped.History.SessionPrompt(ctx, key)
	require.NoError(t, err)
	assert.True(t, overridden)
	assert.Equal(t, "Feishu fixed rules", prompt)
	assert.NotNil(t, b.handleIncognitoCallback(ctx, click).Toast)
}
