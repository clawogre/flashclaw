package telegram

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/promptmenu"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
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

func TestTelegramIncognitoAdmissionReplaysBeforeFollowingInput(t *testing.T) {
	ctx := t.Context()
	_, channels := storetest.Open(t, t.TempDir())
	key := conversation.Key{ChatID: 42}
	id := topicIdentity(contextTestBotID, 42, key)
	journal := channels.PendingInbox(id, authorizeTopics(contextTestBotID, 42, map[int64]bool{42: true}))
	q := newTopicInbox() // No worker: model work can still be occupying the old lane.
	q.lifetime, q.journal = ctx, &journal
	for i, text := range []string{"/new 无痕", "A"} {
		m := &models.Message{ID: i + 10, From: &models.User{ID: 42}, Chat: models.Chat{ID: 42, Type: models.ChatTypePrivate}, Text: text}
		command, args, ignored := telegramCommandArgs(m, nil)
		require.False(t, ignored)
		_, in, ok := route(m, key.ChatID, 42, contextTestBotID, command, nil)
		require.True(t, ok)
		in.incognito = promptmenu.Requested(command, args)
		require.True(t, journaledInput(in))
		payload, err := json.Marshal(m)
		require.NoError(t, err)
		in.pendingNative = string(payload)
		require.Equal(t, inboxAccepted, q.admit(in, time.Now()))
	}
	rows, err := journal.Load(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	restored := newTopicInbox()
	restored.lifetime, restored.journal = ctx, &journal
	for _, row := range rows {
		in, ok := restorePendingInput(row, key, 42, contextTestBotID, nil, nil)
		require.True(t, ok)
		require.Equal(t, inboxAccepted, restored.admit(in, time.Now()))
	}
	first, second := restored.next(), restored.next()
	require.True(t, first.incognito)
	require.Equal(t, rows[0].ID, first.pendingID)
	require.Equal(t, "A", second.text)
	stillPending, err := journal.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, rows, stillPending, "replaying a reset does not clear its own journal or A")
}
