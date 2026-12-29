package telegram

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite/storetest"
)

type menuTestModel struct {
	modelFunc
	catalogs []string
}

func (*menuTestModel) DefaultModelRef() string  { return "chat/shared" }
func (*menuTestModel) ModelProviders() []string { return []string{"chat", "summary"} }
func (m *menuTestModel) ResolveTopicModel(ref, _ string) (conversation.Model, error) {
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
	return []model.CatalogEntry{{ID: "shared", Efforts: []string{"high"}}}, false, nil
}

func TestTelegramTopicModelMenu(t *testing.T) {
	_, channels := storetest.Open(t, t.TempDir())
	store := bindTestTopic(t, channels, questionTestUser, questionTestKey).History
	synctest.Test(t, func(t *testing.T) {
		inference := 0
		backend := &menuTestModel{modelFunc: func(context.Context, []conversation.Message) (string, error) {
			inference++
			return "", errors.New("unexpected inference")
		}}
		f := startQuestionBotTestWithModel(t, channels, backend)
		defer f.stop()
		key := conversation.Key{ChatID: questionTestChat, ThreadID: questionTestTopic}
		selection := func(want string) {
			t.Helper()
			got, _, err := store.TopicModel(t.Context(), key)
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
		f.updateID++
		f.push(commandUpdate(f.updateID, key.ThreadID, key.ChatID, questionTestUser, "/models"))
		primary := f.expect("sendMessage")
		assert.Equal(t, providers.Text, primary.Text)
		require.Len(t, primary.ReplyMarkup.InlineKeyboard, 3)
		providers = primary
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
		effortMenu := f.expect("sendMessage")
		assert.Contains(t, effortMenu.Text, "请选择思考档位")
		selection("")
		f.push(f.click(effortMenu, 2))
		fixed := f.expect("sendMessage")
		assert.Contains(t, fixed.Text, "固定选择")
		selection("chat/shared")
		f.updateID++
		f.push(commandUpdate(f.updateID, key.ThreadID, key.ChatID, questionTestUser, "/new"))
		assert.Equal(t, "本会话已重置。\n\n当前模型（固定选择）：chat/shared\n思考档位：high", f.expect("sendMessage").Text)
		selection("chat/shared")
		_, savedEffort, err := store.TopicModel(t.Context(), key)
		require.NoError(t, err)
		assert.Equal(t, "high", savedEffort)

		f.push(f.click(fixed, 2))
		catalog = f.expect("sendMessage")
		selection("chat/shared")
		assert.Contains(t, catalog.Text, "自动发现失败")
		require.Len(t, catalog.ReplyMarkup.InlineKeyboard, 2)
		button := catalog.ReplyMarkup.InlineKeyboard[1][0]
		assert.NotContains(t, button.Text, "对话能力未知")
		assert.Contains(t, button.Text, "非最新")
		assert.LessOrEqual(t, len(button.CallbackData), 64)
		assert.False(t, strings.Contains(button.CallbackData, menuTestLongModel))
		f.push(f.click(catalog, 1))
		effortMenu = f.expect("sendMessage")
		assert.Contains(t, effortMenu.Text, "请选择思考档位")
		f.push(f.click(effortMenu, 1))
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

type usageMenuTestModel struct {
	menuTestModel
	queries []string
}

func (m *usageMenuTestModel) ProviderUsage(_ context.Context, id string) (model.AccountUsage, error) {
	m.queries = append(m.queries, id)
	if id == "summary" {
		return model.AccountUsage{}, model.ErrUsageUnsupported
	}
	return model.AccountUsage{Plan: "plus", Groups: []model.UsageGroup{
		{Name: "Codex", Windows: []model.UsageWindow{{Name: "主要窗口", UsedPercent: new(float64)}}},
		{Name: "AFP", Windows: []model.UsageWindow{{Name: "日", Used: "0", Left: "0.4"}, {Name: "周"}}},
	}}, errors.New("unpublished fixture error")
}

func TestTelegramProviderUsageMenu(t *testing.T) {
	_, channels := storetest.Open(t, t.TempDir())
	store := bindTestTopic(t, channels, questionTestUser, questionTestKey).History
	key := conversation.Key{ChatID: questionTestChat, ThreadID: questionTestTopic}
	require.NoError(t, store.SetTopicModel(t.Context(), key, "chat/shared", "default"))
	synctest.Test(t, func(t *testing.T) {
		backend := &usageMenuTestModel{}
		backend.modelFunc = func(context.Context, []conversation.Message) (string, error) {
			t.Error("unexpected inference")
			return "", errors.New("unexpected inference")
		}
		f := startQuestionBotTestWithModel(t, channels, backend)
		defer f.stop()
		open := func() models.Message {
			f.updateID++
			f.push(commandUpdate(f.updateID, key.ThreadID, key.ChatID, questionTestUser, "/providers"))
			menu := f.expect("sendMessage")
			require.Len(t, menu.ReplyMarkup.InlineKeyboard, 2)
			return menu
		}
		old := open()
		menu := open()
		unauthorized := f.click(menu, 0)
		unauthorized.CallbackQuery.From.ID++
		wrongTopic := f.click(menu, 0)
		wrongTopic.CallbackQuery.Message.Message.MessageThreadID++
		wrongMessage := f.click(menu, 0)
		wrongMessage.CallbackQuery.Message.Message.ID++
		stale := f.click(old, 0)
		f.push(unauthorized, wrongTopic, wrongMessage, stale)
		f.ack(unauthorized, wrongTopic, wrongMessage, stale)
		synctest.Wait()
		assert.Empty(t, backend.queries)

		click := f.click(menu, 0)
		f.push(click)
		f.ack(click)
		result := f.expect("sendMessage")
		assert.Equal(t, key, messageKey(&result))
		for _, text := range []string{"套餐档位：plus", "已用 0%", "剩余 100%", "已用 0 AFP", "剩余 0.4 AFP", "周：无数据", "部分数据"} {
			assert.Contains(t, result.Text, text)
		}
		assert.NotContains(t, result.Text, "unpublished fixture error")

		menu = open()
		click = f.click(menu, 1)
		f.push(click)
		f.ack(click)
		assert.Contains(t, f.expect("sendMessage").Text, "此供应商暂不支持查询用量")
		f.stop()
		assert.Equal(t, []string{"chat", "summary"}, backend.queries)
		fixed, _, err := store.TopicModel(t.Context(), key)
		require.NoError(t, err)
		assert.Equal(t, "chat/shared", fixed)
		assert.Empty(t, backend.catalogs)
	})
}

func TestProviderMenuRejectsExpiredBinding(t *testing.T) {
	menu := topicModelMenu{
		id: "fixture", messageID: 1, expires: time.Now().Add(-time.Second),
		actions: []modelMenuAction{{kind: "usage", value: "ark"}},
	}
	_, ok := menu.action(questionCallback{id: "fixture", messageID: 1, action: "0"})
	assert.False(t, ok)
}

type copilotUsageMenuFixture struct {
	modelFunc
	queries []string
}

func (*copilotUsageMenuFixture) ModelProviders() []string    { return []string{"copilot"} }
func (*copilotUsageMenuFixture) ProviderLabel(string) string { return "GitHub Copilot" }

func (m *copilotUsageMenuFixture) ProviderUsage(_ context.Context, id string) (model.AccountUsage, error) {
	m.queries = append(m.queries, id)
	return model.AccountUsage{Plan: "fixture", Groups: []model.UsageGroup{
		{Name: "GitHub Copilot", Windows: []model.UsageWindow{
			{Name: "Premium", RemainingPercent: new(float64)}, {Name: "Chat"},
		}},
	}}, nil
}

func TestTelegramCopilotUsageMenu(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  conversation.Key
	}{
		{"private", conversation.Key{ChatID: questionTestUser}},
		{"authorized group topic", conversation.Key{ChatID: questionTestChat, ThreadID: questionTestTopic}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, channels := storetest.Open(t, t.TempDir())
			store := bindTestTopic(t, channels, questionTestUser, tc.key).History
			require.NoError(t, store.SetTopicModel(t.Context(), tc.key, "chat/shared", "default"))
			synctest.Test(t, func(t *testing.T) {
				backend := &copilotUsageMenuFixture{modelFunc: func(context.Context, []conversation.Message) (string, error) {
					t.Error("unexpected inference")
					return "", errors.New("unexpected inference")
				}}
				f := startQuestionBotTestForKey(t, channels, backend, tc.key)
				defer f.stop()
				f.updateID++
				command := commandUpdate(f.updateID, tc.key.ThreadID, tc.key.ChatID, questionTestUser, "/providers")
				if tc.key.ChatID > 0 {
					command.Message.Chat.Type = models.ChatTypePrivate
				}
				f.push(command)
				menu := f.expect("sendMessage")
				require.Len(t, menu.ReplyMarkup.InlineKeyboard, 1)
				assert.Equal(t, "GitHub Copilot", menu.ReplyMarkup.InlineKeyboard[0][0].Text)

				forbidden := f.click(menu, 0)
				forbidden.CallbackQuery.From.ID++
				f.push(forbidden)
				f.ack(forbidden)
				synctest.Wait()
				assert.Empty(t, backend.queries)

				click := f.click(menu, 0)
				f.push(click)
				f.ack(click)
				result := f.expect("sendMessage")
				assert.Equal(t, tc.key, messageKey(&result))
				assert.Contains(t, result.Text, "Premium：剩余 0%")
				assert.Contains(t, result.Text, "Chat：无数据")
				assert.NotContains(t, result.Text, "下次重置")
				f.stop()
				assert.Equal(t, []string{"copilot"}, backend.queries)
				fixed, _, err := store.TopicModel(t.Context(), tc.key)
				require.NoError(t, err)
				assert.Equal(t, "chat/shared", fixed)
			})
		})
	}
}

type geminiMenuFixture struct {
	modelFunc
	catalogs   int
	usageCalls int
}

func (*geminiMenuFixture) DefaultModelRef() string             { return "chat/default" }
func (*geminiMenuFixture) ModelProviders() []string            { return []string{"studio"} }
func (*geminiMenuFixture) ProviderUsesAIStudio(id string) bool { return id == "studio" }
func (*geminiMenuFixture) ProviderLabel(string) string         { return "Google Gemini (studio)" }

func (m *geminiMenuFixture) ResolveTopicModel(ref, _ string) (conversation.Model, error) {
	if ref == "studio/gemini-3-flash" {
		return m, nil
	}
	return nil, conversation.ErrTopicModelUnavailable
}

func (m *geminiMenuFixture) ModelCatalog(context.Context, string) ([]model.CatalogEntry, bool, error) {
	m.catalogs++
	return []model.CatalogEntry{{ID: "gemini-3-flash"}}, false, errors.New("fixture catalog unavailable")
}

func (m *geminiMenuFixture) ProviderUsage(context.Context, string) (model.AccountUsage, error) {
	m.usageCalls++
	return model.AccountUsage{}, errors.New("unexpected provider usage query")
}

func TestTelegramGeminiMenus(t *testing.T) {
	_, channels := storetest.Open(t, t.TempDir())
	store := bindTestTopic(t, channels, questionTestUser, questionTestKey).History
	synctest.Test(t, func(t *testing.T) {
		backend := &geminiMenuFixture{modelFunc: func(context.Context, []conversation.Message) (string, error) {
			t.Error("unexpected inference")
			return "", errors.New("unexpected inference")
		}}
		f := startQuestionBotTestWithModel(t, channels, backend)
		defer f.stop()
		open := func(command string) models.Message {
			f.updateID++
			f.push(commandUpdate(f.updateID, f.key.ThreadID, f.key.ChatID, questionTestUser, command))
			return f.expect("sendMessage")
		}

		providers := open("/providers")
		require.Len(t, providers.ReplyMarkup.InlineKeyboard, 1)
		assert.Equal(t, "Google Gemini (studio)", providers.ReplyMarkup.InlineKeyboard[0][0].Text)
		forbidden := f.click(providers, 0)
		forbidden.CallbackQuery.From.ID++
		f.push(forbidden)
		f.ack(forbidden)
		synctest.Wait()
		select {
		case output := <-f.output:
			t.Fatalf("unexpected denied callback output: %v", output.method)
		default:
		}
		click := f.click(providers, 0)
		f.push(click)
		f.ack(click)
		link := f.expect("sendMessage")
		const label = "查看 AI Studio 用量和月度支出上限"
		assert.Equal(t, label, link.Text)
		assert.Equal(t, f.key, messageKey(&link))
		assert.Empty(t, link.ReplyMarkup)
		assert.Equal(t, []models.MessageEntity{{
			Type: models.MessageEntityTypeTextLink, Length: len([]rune(label)), URL: "https://aistudio.google.com/spend",
		}}, link.Entities)
		require.Zero(t, backend.catalogs)
		require.Zero(t, backend.usageCalls)
		ref, _, err := store.TopicModel(t.Context(), f.key)
		require.NoError(t, err)
		assert.Empty(t, ref)

		menu := open("/models")
		assert.Contains(t, menu.Text, "chat/default")
		f.push(f.click(menu, 1))
		catalog := f.expect("sendMessage")
		assert.Contains(t, catalog.Text, "自动发现失败")
		require.Len(t, catalog.ReplyMarkup.InlineKeyboard, 2)
		assert.Contains(t, catalog.ReplyMarkup.InlineKeyboard[1][0].Text, "gemini-3-flash")
		f.push(f.click(catalog, 1))
		effortMenu := f.expect("sendMessage")
		assert.Contains(t, effortMenu.Text, "请选择思考档位")
		f.push(f.click(effortMenu, 1))
		assert.Contains(t, f.expect("sendMessage").Text, "固定选择")
		ref, _, err = store.TopicModel(t.Context(), f.key)
		require.NoError(t, err)
		assert.Equal(t, "studio/gemini-3-flash", ref)
		f.stop()
		assert.Equal(t, 1, backend.catalogs)
		assert.Zero(t, backend.usageCalls)
	})
}
