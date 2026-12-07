package feishu

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

func TestFeishuCommandClassification(t *testing.T) {
	for _, group := range []bool{false, true} {
		chat := "oc_private"
		if group {
			chat = "oc_group"
		}
		t.Run(chat, func(t *testing.T) {
			for _, tc := range []struct {
				text string
				want chatcommands.Name
			}{
				{"/new", chatcommands.New}, {"/compact", chatcommands.Compact}, {"/tickers", chatcommands.Tickers},
				{"/models", chatcommands.Models}, {"/model", chatcommands.Models}, {"/providers", chatcommands.Providers}, {"/debug", chatcommands.Debug},
				{"please /new", ""}, {"> /new", ""}, {"“/new”", ""}, {"`/new`", ""}, {"/new now", ""},
				{"/unknown", ""}, {"/n@_user_1ew", ""},
			} {
				t.Run(tc.text, func(t *testing.T) {
					evt := questionTextEvent(t, group, chat, "om_command", "om_question", tc.text)
					in, ok := accept(fixtureConfig, evt)
					require.True(t, ok)
					assert.Equal(t, tc.want, in.command)
					if tc.want != "" {
						assert.False(t, in.followUpText())
					}
					evt.Event.Sender.SenderId.OpenId = new("ou_other")
					_, ok = accept(fixtureConfig, evt)
					assert.False(t, ok)
				})
			}
		})
	}
	t.Run("debug arguments are discarded", func(t *testing.T) {
		for _, group := range []bool{false, true} {
			chat := "oc_private"
			if group {
				chat = "oc_group"
			}
			evt := questionTextEvent(t, group, chat, "om_command", "om_question", "/debug synthetic secret")
			_, ok := accept(fixtureConfig, evt)
			assert.False(t, ok)
		}
	})
	t.Run("group mention policy", func(t *testing.T) {
		evt := questionTextEvent(t, true, "oc_group", "om_command", "", "/new")
		evt.Event.Message.Content = new(`{"text":"/new"}`)
		evt.Event.Message.Mentions = nil
		_, ok := accept(fixtureConfig, evt)
		assert.False(t, ok)
		cfg := fixtureConfig
		cfg.GroupNoMentionChatIDs = []string{"oc_group"}
		in, ok := accept(cfg, evt)
		require.True(t, ok)
		assert.Equal(t, chatcommands.New, in.command)
		evt.Event.Message.ChatId = new("oc_other")
		_, ok = accept(cfg, evt)
		assert.False(t, ok)
	})
}

func TestFeishuCommandsWakeWaitWithoutChangingOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := incoming{chat: "oc_private", id: "om_first", text: "wait", privateAuthorized: true}
		image := incoming{chat: first.chat, id: "om_image", image: true, privateAuthorized: true}
		command := incoming{chat: first.chat, id: "om_command", command: chatcommands.New, privateAuthorized: true}
		other := incoming{chat: "oc_other", id: "om_other", command: chatcommands.New, privateAuthorized: true}
		result := make(chan string, 1)
		release := make(chan struct{})
		order := make(chan string, 3)
		q := newInbox(t.Context(), fixtureConfig, func(ctx context.Context, in incoming) {
			if in.chat != first.chat {
				return
			}
			order <- in.id
			if in.id == first.id {
				ctx = ctx.(queuedTurnContext).withTurnInput(ctx, scopeFor(fixtureConfig, in), turnInputOptions{})
				result <- tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", "{}").Output
				batch, err := conversation.TakeFollowUps(ctx)
				assert.NoError(t, err)
				assert.Empty(t, batch)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		})
		defer q.close()
		require.NoError(t, q.submit(t.Context(), first))
		synctest.Wait()
		require.NoError(t, q.submit(t.Context(), image))
		require.NoError(t, q.submit(t.Context(), other))
		synctest.Wait()
		require.Empty(t, result)
		require.NoError(t, q.submit(t.Context(), command))
		synctest.Wait()
		require.Len(t, result, 1)
		assert.JSONEq(t, `{"reason":"command"}`, <-result)
		require.Len(t, order, 1)
		close(release)
		q.workers.Wait()
		assert.Equal(t, first.id, <-order)
		assert.Equal(t, image.id, <-order)
		assert.Equal(t, command.id, <-order)
	})
}

type commandModelSource struct {
	fixed      conversation.Model
	usageCalls int
}

func (*commandModelSource) DefaultModelRef() string  { return "fixture/default" }
func (*commandModelSource) ModelProviders() []string { return []string{"fixture"} }
func (*commandModelSource) ModelCatalog(context.Context, string) ([]model.CatalogEntry, bool, error) {
	return []model.CatalogEntry{{ID: "fixed"}}, false, nil
}
func (m *commandModelSource) ResolveTopicModel(ref string) (conversation.Model, error) {
	if ref == "fixture/fixed" {
		return m.fixed, nil
	}
	return nil, conversation.ErrTopicModelUnavailable
}
func (m *commandModelSource) ProviderUsage(context.Context, string) (model.AccountUsage, error) {
	m.usageCalls++
	return model.AccountUsage{Plan: "fixture plan"}, nil
}

func TestFeishuCommandMenusAndModelIsolation(t *testing.T) {
	for _, group := range []bool{false, true} {
		chat := "oc_private"
		if group {
			chat = "oc_group"
		}
		t.Run(chat, func(t *testing.T) {
			ctx := t.Context()
			dbPath := filepath.Join(t.TempDir(), "history.sqlite3")
			writer, err := sqlite.Open(ctx, dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, writer.Close()) })
			h := NewHistory(writer, fixtureConfig, zap.NewNop())
			telegramKey := conversation.Key{ChatID: 247}
			require.NoError(t, writer.SetTopicModel(ctx, telegramKey, "fixture/telegram"))
			cards := make(chan testQuestionCard, 10)
			posts := make(chan string, 16)
			var modelCalls []string
			backend := func(name string) conversation.Model {
				return modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
					call := messages[len(messages)-1].Content
					modelCalls = append(modelCalls, name+":"+call)
					assert.NotNil(t, tools.ForTurn(ctx, nil), "fixed and default turns retain turn-local tools")
					return name, nil
				})
			}
			source := &commandModelSource{fixed: backend("fixed")}
			cardCount := 0
			menus := newCommandMenus(fixtureConfig, func(_ context.Context, in incoming, _ string, content string) (string, error) {
				cardCount++
				id := fmt.Sprintf("om_card%d", cardCount)
				// The original inbound message is retained across navigation.
				assert.Contains(t, []string{"om_cmd1", "om_cmd2", "om_cmd3"}, in.id)
				cards <- testQuestionCard{chat: in.chat, id: id, content: content}
				return id, nil
			})
			b := bot{cfg: fixtureConfig, history: h, logger: zap.NewNop(), model: backend("default"),
				telemetry: Telemetry{ModelMenus: source}, menus: menus,
				reply: func(_ context.Context, _ incoming, content string) error { posts <- content; return nil },
			}
			questions := newQuestions(fixtureConfig, nil, nil, zap.NewNop())
			b.questions = questions
			questions.recent[0] = admissionKey{scope: scopeFor(fixtureConfig, incoming{chat: chat, group: group}), id: "om_closed"}
			q, stop := b.startInbox(ctx)
			defer func() { stop() }()
			send := func(chat, id, body string, group bool) {
				require.NoError(t, b.receiver(q)(ctx, questionTextEvent(t, group, chat, id, "", body)))
				q.workers.Wait()
			}
			click := func(card testQuestionCard, index string) *callback.CardActionTriggerEvent {
				return actionEvent(card, cardChoices(t, card.content)[index])
			}
			next := func() testQuestionCard {
				t.Helper()
				require.NotEmpty(t, cards)
				return <-cards
			}
			send(chat, "om_cmd1", "/model", group)
			providers := next()
			assert.Contains(t, providers.content, "fixture/default")
			for _, mutate := range []func(*callback.CardActionTriggerEvent){
				func(e *callback.CardActionTriggerEvent) { e.EventV2Base.Header.AppID = "cli_other" },
				func(e *callback.CardActionTriggerEvent) { e.Event.Operator.OpenID = "ou_other" },
				func(e *callback.CardActionTriggerEvent) { e.Event.Context.OpenChatID = "oc_other" },
				func(e *callback.CardActionTriggerEvent) { e.Event.Context.OpenMessageID = "om_cmd1" },
				func(e *callback.CardActionTriggerEvent) { e.Event.Action.Value["choice"] = "42" },
				func(e *callback.CardActionTriggerEvent) { e.Event.Action.Value["menu"] = "wrong" },
			} {
				event := click(providers, "1")
				mutate(event)
				assert.False(t, menus.accept(ctx, q, event))
			}
			menus.active[chat].expires = time.Now().Add(-time.Second)
			assert.False(t, menus.accept(ctx, q, click(providers, "1")))
			menus.active[chat].expires = time.Now().Add(time.Minute)
			ack, err := menus.callback(q, questions)(ctx, click(providers, "1"))
			require.NoError(t, err)
			require.Nil(t, ack.Toast)
			q.workers.Wait()
			assert.False(t, menus.accept(ctx, q, click(providers, "1")))
			catalog := next()
			assert.Contains(t, catalog.content, "fixed")
			require.True(t, menus.accept(ctx, q, click(catalog, "1")))
			q.workers.Wait()
			assert.Contains(t, next().content, "fixture/fixed")

			send(chat, "om_cmd2", "/providers", group)
			usage := next()
			require.True(t, menus.accept(ctx, q, click(usage, "0")))
			q.workers.Wait()
			assert.Equal(t, 1, source.usageCalls)
			require.Len(t, posts, 1)
			assert.Contains(t, <-posts, "fixture plan")
			assert.Empty(t, modelCalls)

			for _, command := range []struct{ id, token, receipt string }{
				{"om_list", "/tickers", "没有定时器"},
				{"om_compact", "/compact", "没有待压缩"},
				{"om_debug", "/debug", "空闲"},
			} {
				evt := questionTextEvent(t, group, chat, command.id, "om_closed", command.token)
				require.NoError(t, b.receiver(q)(ctx, evt))
				q.workers.Wait()
				require.Len(t, posts, 1)
				assert.Contains(t, <-posts, command.receipt)
			}
			send(chat, "om_before", "before", group)
			send(chat, "om_reset", "/new", group)

			stop()
			require.NoError(t, writer.Close())
			// Reopen SQLite and recreate the channel worker with no menu state.
			reopened, err := sqlite.Open(ctx, dbPath)
			require.NoError(t, err)
			writer = reopened
			b.history = NewHistory(writer, fixtureConfig, zap.NewNop())
			menus = newCommandMenus(fixtureConfig, menus.send)
			b.menus = menus
			q, stop = b.startInbox(ctx)

			send(chat, "om_after", "after", group)
			send("oc_other", "om_other", "other", false)
			send(chat, "om_cmd3", "/models", group)
			require.True(t, menus.accept(ctx, q, click(next(), "0")))
			q.workers.Wait()
			assert.Contains(t, next().content, "fixture/default")
			send(chat, "om_default", "default again", group)
			assert.Equal(t, []string{"fixed:before", "fixed:after", "default:other", "default:default again"}, modelCalls)
			telegramRef, err := writer.TopicModel(ctx, telegramKey)
			require.NoError(t, err)
			assert.Equal(t, "fixture/telegram", telegramRef)
		})
	}
}

func TestFeishuDebugAndScopedReset(t *testing.T) {
	ctx := t.Context()
	h := testHistory(t, fixtureConfig)
	group := seedShellRecoveryMapping(t, h.writer, "oc_group", true)
	other := seedShellRecoveryMapping(t, h.writer, "oc_other", false)
	seedPendingFeishuShell(t, h.writer, group.Key, "old")
	seedPendingFeishuShell(t, h.writer, other.Key, "other")
	now := time.Now().Truncate(time.Second)
	for _, mapping := range []sqlite.FeishuMapping{group, other} {
		bound, err := h.writer.BindFeishuTickers(ctx, mapping.Key, mapping.Scope, h.authorize)
		require.NoError(t, err)
		require.NoError(t, bound.SetTicker(ctx, mapping.Key, conversation.Ticker{
			Name: mapping.Scope.ChatID, Description: "fixture timer", IntervalMinutes: 5, NextAt: now.Add(-time.Minute),
		}))
		count, err := bound.FireTickers(ctx, now, 8)
		require.NoError(t, err)
		require.Equal(t, 1, count)
	}
	started, release := make(chan struct{}), make(chan struct{})
	posts := make(chan string, 8)
	b := bot{cfg: fixtureConfig, history: h, logger: zap.NewNop(), model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
		if !assert.Equal(t, "sensitive fixture", messages[len(messages)-1].Content) {
			return "unexpected model input", nil
		}
		close(started)
		select {
		case <-release:
			return "fixture answer", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}), reply: func(_ context.Context, _ incoming, post string) error { posts <- post; return nil }}
	b.shells = newShellExecution(ctx, h, t.TempDir(), b.logger)
	defer b.shells.executor.Close()
	q := newInbox(ctx, fixtureConfig, b.turn)
	q.debug, q.handleTimer, q.handleShell = b.debugCommand, b.timerTurn, b.shellCompletionTurn
	defer q.close()
	send := func(id, text string) {
		require.NoError(t, b.receiver(q)(ctx, questionTextEvent(t, true, "oc_group", id, "", text)))
	}
	send("om_tickers", "/tickers")
	q.workers.Wait()
	require.Len(t, posts, 1)
	tickerList := <-posts
	assert.Contains(t, tickerList, "oc_group")
	assert.NotContains(t, tickerList, "oc_other")
	send("om_compact", "/compact")
	q.workers.Wait()
	require.Len(t, posts, 1)
	assert.Contains(t, <-posts, "没有待压缩")

	send("om_busy", "sensitive fixture")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not start")
	}
	send("om_reset", "/new")
	require.True(t, q.tryAdmitTimer(ctx, tickerWake{mapping: group}))
	require.True(t, q.tryAdmitShellCompletion(ctx, group))
	send("om_debug", "/debug")
	select {
	case snapshot := <-posts:
		assert.Contains(t, snapshot, "处理中")
		assert.Contains(t, snapshot, "排队：3")
		assert.NotContains(t, snapshot, "sensitive fixture")
	case <-time.After(5 * time.Second):
		t.Fatal("debug was blocked by the busy chat")
	}
	close(release)
	q.workers.Wait()
	require.Len(t, posts, 2)
	assert.Contains(t, <-posts, "fixture answer")
	assert.Contains(t, <-posts, "已开启新对话")
	for _, mapping := range []sqlite.FeishuMapping{group, other} {
		same := mapping == group
		generation, err := h.writer.ShellGeneration(ctx, mapping.Key)
		require.NoError(t, err)
		if same {
			assert.EqualValues(t, 1, generation)
		} else {
			assert.Zero(t, generation)
		}
		state, err := h.writer.LoadContext(ctx, mapping.Key)
		require.NoError(t, err)
		if same {
			require.Positive(t, state.LastID)
			assert.Equal(t, state.LastID, state.ThroughID)
			archive, err := h.writer.OldestTurns(ctx, mapping.Key, 0, state.LastID, 8)
			require.NoError(t, err)
			require.Len(t, archive, 1)
			assert.Equal(t, "sensitive fixture", archive[0].User)
		}
		bound, err := h.writer.BindFeishuTickers(ctx, mapping.Key, mapping.Scope, h.authorize)
		require.NoError(t, err)
		tickers, err := bound.ListTickers(ctx, mapping.Key, now)
		require.NoError(t, err)
		pending, err := bound.HasPendingTickerEvents(ctx, mapping.Key)
		require.NoError(t, err)
		assert.Equal(t, !same, len(tickers) != 0)
		assert.Equal(t, !same, pending)
		shell, err := h.writer.BindFeishuShellRecovery(ctx, mapping.Key, mapping.Scope, h.authorizeShellScope)
		require.NoError(t, err)
		pending, err = shell.HasPendingShellCompletions(ctx)
		require.NoError(t, err)
		assert.Equal(t, !same, pending)
	}
}

type commandSummaryModel struct {
	modelFunc
	summary func(context.Context, string) (string, error)
}

func (m commandSummaryModel) Summarize(ctx context.Context, input string) (string, error) {
	return m.summary(ctx, input)
}

func TestFeishuCompactUsesSessionAndProgress(t *testing.T) {
	ctx := t.Context()
	h := testHistory(t, fixtureConfig)
	mapping := seedShellRecoveryMapping(t, h.writer, "oc_private", false)
	bound, err := h.writer.BindFeishuTickers(ctx, mapping.Key, mapping.Scope, h.authorize)
	require.NoError(t, err)
	ticker := conversation.Ticker{Name: "keep", Description: "keep the timer", IntervalMinutes: 5, NextAt: time.Now().Add(time.Minute)}
	require.NoError(t, bound.SetTicker(ctx, mapping.Key, ticker))
	const archive = "This archived turn contains enough words to make the compact summary shorter."
	id, err := h.writer.BeginTurn(ctx, mapping.Key, archive)
	require.NoError(t, err)
	require.NoError(t, h.writer.FinishTurn(ctx, mapping.Key, id, "fixture answer"))
	var progress []string
	b := bot{cfg: fixtureConfig, history: h, logger: zap.NewNop(),
		model: commandSummaryModel{
			modelFunc: func(context.Context, []conversation.Message) (string, error) {
				assert.Fail(t, "/compact must not dispatch a chat completion")
				return "unexpected", nil
			},
			summary: func(_ context.Context, input string) (string, error) {
				assert.Contains(t, input, archive)
				return "短摘要", nil
			},
		},
		cards: &progressCards{
			create: func(_ context.Context, _ string, content string) (string, error) {
				progress = append(progress, content)
				return "om_progress", nil
			},
			update: func(_ context.Context, _ string, content string) error {
				progress = append(progress, content)
				return nil
			},
		},
		reply: func(context.Context, incoming, string) error {
			assert.Fail(t, "a confirmed progress card already includes the completion receipt")
			return nil
		},
	}
	q, stop := b.startInbox(ctx)
	defer stop()
	require.NoError(t, b.receiver(q)(ctx, questionTextEvent(t, false, "oc_private", "om_compact", "", "/compact")))
	q.workers.Wait()
	require.NotEmpty(t, progress)
	assert.Contains(t, progress[len(progress)-1], "上下文压缩完成")
	state, err := h.writer.LoadContext(ctx, mapping.Key)
	require.NoError(t, err)
	assert.Equal(t, id, state.ThroughID)
	assert.Equal(t, "短摘要", state.Summary)
	tickers, err := bound.ListTickers(ctx, mapping.Key, time.Now())
	require.NoError(t, err)
	require.Len(t, tickers, 1)
	assert.Equal(t, ticker.Name, tickers[0].Name)
}
