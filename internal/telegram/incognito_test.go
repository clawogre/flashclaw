package telegram

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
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

func TestTelegramIncognitoAdmissionFailureNotifiesAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, "prompts"), 0700))
		store, channels := storetest.Open(t, dir, sqlite.WithIncognitoPrompts(dir))
		restoreWrites := storetest.RejectIncognitoResetWrites(t, dir)
		f := startQuestionBotTest(t, channels)
		defer f.stop()
		f.push(f.msg("/new 无痕", nil))
		require.Equal(t, promptmenu.AdmissionRejected, f.expect("sendMessage").Text)
		restoreWrites()
		for _, text := range []string{"unsaved A", "unsaved B"} {
			f.push(f.msg(text, nil))
			require.Equal(t, promptmenu.AdmissionRejected, f.expect("sendMessage").Text)
		}
		require.Empty(t, f.requests, "rejected messages must not enter the old conversation")
		key := f.key
		identity := topicIdentity(contextTestBotID, questionTestUser, key)
		authorize := authorizeTopics(contextTestBotID, questionTestUser, map[int64]bool{key.ChatID: true})
		journal := channels.PendingInbox(identity, authorize)
		rows, err := journal.Load(t.Context())
		require.NoError(t, err)
		require.Empty(t, rows)

		f.push(f.msg("/new 无痕", nil))
		menu := f.expect("sendMessage")
		require.Equal(t, promptmenu.Heading, menu.Text)
		require.NotNil(t, menu.ReplyMarkup)
		require.Len(t, menu.ReplyMarkup.InlineKeyboard, 1)
		token, revision, _, action, ok := promptmenu.Parse(menu.ReplyMarkup.InlineKeyboard[0][0].CallbackData)
		require.True(t, ok)
		confirmed, err := channels.ChangeIncognito(t.Context(), identity, authorize, token, revision, action)
		require.NoError(t, err)
		require.True(t, confirmed.Confirmed)
		history, err := store.BindTextHistory(t.Context(), identity, nil, key, authorize, false)
		require.NoError(t, err)
		prompt, overridden, err := history.SessionPrompt(t.Context(), key)
		require.NoError(t, err)
		assert.True(t, overridden)
		assert.Empty(t, prompt, "zero selections must not inherit any built-in prompt")
		f.push(f.msg("resent A", nil))
		f.request("resent A")
	})
}
