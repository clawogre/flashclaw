package telegram

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
)

type menuTestModel struct {
	modelFunc
	catalogs []string
}

func (*menuTestModel) DefaultModelRef() string  { return "chat/shared" }
func (*menuTestModel) ModelProviders() []string { return []string{"chat", "summary"} }
func (m *menuTestModel) ResolveTopicModel(ref string) (conversation.Model, error) {
	if ref == m.DefaultModelRef() || ref == "summary/"+menuTestLongModel {
		return m, nil
	}
	return nil, conversation.ErrTopicModelUnavailable
}

const menuTestLongModel = "org/extremely-long-model-id-that-does-not-fit-in-telegram-callback-data-at-all"

func (m *menuTestModel) ModelCatalog(_ context.Context, provider string) ([]model.CatalogEntry, bool, error) {
	m.catalogs = append(m.catalogs, provider)
	if provider == "summary" {
		return []model.CatalogEntry{{ID: menuTestLongModel, Stale: true}}, true, errors.New("offline")
	}
	return []model.CatalogEntry{{ID: "shared", Chat: model.ChatSupported}}, false, nil
}

func TestTelegramTopicModelMenu(t *testing.T) {
	store := openContextTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		inference := 0
		backend := &menuTestModel{modelFunc: func(context.Context, []conversation.Message) (string, error) {
			inference++
			return "", errors.New("unexpected inference")
		}}
		f := startQuestionBotTestWithModel(t, store, backend)
		defer f.stop()
		key := conversation.Key{ChatID: questionTestChat, ThreadID: questionTestTopic}
		selection := func(want string) {
			t.Helper()
			got, err := store.TopicModel(t.Context(), key)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		}
		f.updateID++
		f.push(commandUpdate(f.updateID, key.ThreadID, key.ChatID, questionTestUser, "/model"))
		providers := f.expect("sendMessage")
		assert.Contains(t, providers.Text, "跟随全局默认")
		assert.Contains(t, providers.Text, "chat/shared")
		require.Len(t, providers.ReplyMarkup.InlineKeyboard, 3)
		assert.Equal(t, "summary", providers.ReplyMarkup.InlineKeyboard[2][0].Text)
		openChat := f.click(providers, 1)
		f.push(openChat)
		f.ack(openChat)
		catalog := f.expect("sendMessage")
		selection("")
		require.Len(t, catalog.ReplyMarkup.InlineKeyboard, 2)

		forbidden := f.click(catalog, 1)
		forbidden.CallbackQuery.From.ID++
		wrongMessage := f.click(catalog, 1)
		wrongMessage.CallbackQuery.Message.Message.ID++
		wrongTopic := f.click(catalog, 1)
		wrongTopic.CallbackQuery.Message.Message.MessageThreadID++
		stale := f.click(providers, 0)
		wrongChat := f.click(catalog, 1)
		wrongChat.CallbackQuery.Message.Message.Chat.ID--
		f.push(forbidden, wrongMessage, wrongTopic, stale, wrongChat)
		f.ack(forbidden, wrongMessage, wrongTopic, stale, wrongChat)
		synctest.Wait()
		selection("")

		f.push(f.click(catalog, 1))
		fixed := f.expect("sendMessage")
		assert.Contains(t, fixed.Text, "固定选择")
		selection("chat/shared")
		f.updateID++
		f.push(commandUpdate(f.updateID, key.ThreadID, key.ChatID, questionTestUser, "/new"))
		assert.Contains(t, f.expect("sendMessage").Text, "已开启新对话")
		selection("chat/shared")

		f.push(f.click(fixed, 2))
		catalog = f.expect("sendMessage")
		selection("chat/shared")
		assert.Contains(t, catalog.Text, "自动发现失败")
		require.Len(t, catalog.ReplyMarkup.InlineKeyboard, 2)
		button := catalog.ReplyMarkup.InlineKeyboard[1][0]
		assert.Contains(t, button.Text, "对话能力未知")
		assert.Contains(t, button.Text, "非最新")
		assert.LessOrEqual(t, len(button.CallbackData), 64)
		assert.False(t, strings.Contains(button.CallbackData, menuTestLongModel))
		f.push(f.click(catalog, 1))
		fixed = f.expect("sendMessage")
		selection("summary/" + menuTestLongModel)
		f.push(f.click(fixed, 0))
		assert.Contains(t, f.expect("sendMessage").Text, "跟随全局默认")
		selection("")
		f.stop()
		assert.Zero(t, inference)
		assert.Equal(t, []string{"chat", "summary"}, backend.catalogs)
	})
}
