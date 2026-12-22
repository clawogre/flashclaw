package telegram

import (
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/generatedid"
	"flashclaw/internal/promptmenu"
	"flashclaw/internal/storage/sqlite"
)

func TestTelegramIncognitoCommandAndKeyboard(t *testing.T) {
	me := &models.BotFullInfo{Username: "fixture_bot"}
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"/new 无痕", true}, {"/new@fixture_bot 无痕", true}, {"@fixture_bot /new\n无痕", true},
		{"/new", false}, {"/new 无痕 额外内容", false}, {"/new@other_bot 无痕", false},
	} {
		command, args, ignored := telegramCommandArgs(&models.Message{Text: tc.text}, me)
		assert.Equal(t, tc.want, !ignored && promptmenu.Requested(command, args), tc.text)
	}
	menu := sqlite.IncognitoMenu{Token: generatedid.New(generatedid.Menu), Choices: []sqlite.PromptChoice{{Name: "DEFAULT.md"}, {Name: "角色.md"}}}
	rows := incognitoMarkup(menu, 0).InlineKeyboard
	require.Len(t, rows, 3)
	assert.Equal(t, "☐ DEFAULT.md", rows[0][0].Text)
	assert.Equal(t, "☐ 角色.md", rows[1][0].Text)
	assert.Equal(t, "确认不加载提示词", rows[2][0].Text)
	token, _, _, action, ok := promptmenu.Parse(rows[2][0].CallbackData)
	require.True(t, ok)
	assert.Equal(t, menu.Token, token)
	assert.Equal(t, promptmenu.Confirm, action)
}
