package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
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
				drop bool
			}{
				{text: "/new", want: chatcommands.New}, {text: "/compact", want: chatcommands.Compact}, {text: "/tickers", want: chatcommands.Tickers},
				{text: "/models", want: chatcommands.Models}, {text: "/model", want: chatcommands.Models}, {text: "/providers", want: chatcommands.Providers}, {text: "/debug", want: chatcommands.Debug},
				{text: "please /new"}, {text: "> /new"}, {text: "“/new”"}, {text: "`/new`"}, {text: "/new now", want: chatcommands.New}, {text: "/models\u3000ignored", want: chatcommands.Models},
				{text: "/unknown"}, {text: "/tmp/report.png"}, {text: "/models/foo"}, {text: "/n@_user_1ew"},
				{text: "/debug synthetic secret", want: chatcommands.Debug},
				{text: "/debug@some_bot synthetic secret", drop: true},
				{text: "/debug.txt"}, {text: "/debug/foo"},
			} {
				t.Run(tc.text, func(t *testing.T) {
					evt := questionTextEvent(t, group, chat, "om_command", "om_question", tc.text)
					in, ok := accept(fixtureConfig, evt)
					if tc.drop {
						assert.False(t, ok)
						assert.Empty(t, in.text)
						return
					}
					require.True(t, ok)
					assert.Equal(t, tc.want, in.command)
					if tc.want != "" {
						assert.False(t, in.followUpText())
						assert.Empty(t, in.text)
						assert.Empty(t, in.fileParent)
					}
					evt.Event.Sender.SenderId.OpenId = new("ou_other")
					_, ok = accept(fixtureConfig, evt)
					assert.False(t, ok)
				})
			}
		})
	}
	t.Run("private structured mention", func(t *testing.T) {
		evt := questionTextEvent(t, true, "oc_group", "om_command", "", "/new ignored")
		msg := evt.Event.Message
		msg.ChatType, msg.ChatId = new("p2p"), new("oc_private")
		in, ok := accept(fixtureConfig, evt)
		require.True(t, ok)
		assert.Equal(t, chatcommands.New, in.command)
		assert.Empty(t, in.text)
		msg.Mentions = nil
		in, ok = accept(fixtureConfig, evt)
		require.True(t, ok)
		assert.Empty(t, in.command)
		assert.Contains(t, in.text, "@_user_1")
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

func TestFeishuResetCancelsWaitAndDropsOldImage(t *testing.T) {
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
				batch, err := conversationtest.TakeFollowUpTexts(ctx)
				assert.ErrorIs(t, err, context.Canceled)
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
		assert.JSONEq(t, `{"error":"tool call canceled"}`, <-result)
		require.Len(t, order, 2)
		close(release)
		q.workers.Wait()
		assert.Equal(t, first.id, <-order)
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
	return []model.CatalogEntry{{ID: "fixed", Efforts: []string{"high"}}}, false, nil
}
func (m *commandModelSource) ResolveTopicModel(ref, effort string) (conversation.Model, error) {
	if ref == "fixture/fixed" && effort == "high" {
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
			dir := t.TempDir()
			writer, channels := storetest.Open(t, dir)
			telegramKey := conversation.Key{ChatID: 247}
			telegramIdentity := storetest.TelegramIdentity(telegramKey)
			telegram := storetest.Bind(t, channels, telegramIdentity, telegramKey).History
			require.NoError(t, telegram.SetTopicModel(ctx, telegramKey, "fixture/telegram", "default"))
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
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), model: backend("default"),
				telemetry: Telemetry{ModelMenus: source}, menus: menus,
				reply: func(_ context.Context, _ incoming, content string) error { posts <- content; return nil },
			}
			questions := newQuestions(fixtureConfig, nil, nil, zap.NewNop())
			b.questions = questions
			q, stop := b.startInbox(ctx)
			defer func() { stop() }()
			send := func(chat, id, body string, group bool) {
				require.NoError(t, b.receiver(q)(ctx, questionTextEvent(t, group, chat, id, "", body)))
				q.workers.Wait()
			}
			click := func(card testQuestionCard, index string) *callback.CardActionTriggerEvent {
				return actionEvent(card, menuCardChoices(t, card.content, nil)[index])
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
			effortMenu := next()
			assert.Contains(t, effortMenu.content, "请选择思考档位")
			require.True(t, menus.accept(ctx, q, click(effortMenu, "2")))
			q.workers.Wait()
			confirmed := next().content
			assert.Contains(t, confirmed, "fixture/fixed")
			assert.Contains(t, confirmed, "思考档位：high")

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
			_, channels = storetest.Open(t, dir)
			b.storage = channels
			telegram = storetest.Bind(t, channels, telegramIdentity, telegramKey).History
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
			telegramRef, _, err := telegram.TopicModel(ctx, telegramKey)
			require.NoError(t, err)
			assert.Equal(t, "fixture/telegram", telegramRef)
		})
	}
}

func TestFeishuDebugAndScopedReset(t *testing.T) {
	ctx := t.Context()
	store, channels := storetest.Open(t, t.TempDir())
	type seededScope struct {
		mapping feishuMapping
		session *sqlite.ChannelSession
		scope   sqlite.Scope
	}
	now := time.Now().Truncate(time.Second)
	seed := func(chat string, group bool, jobName string) seededScope {
		t.Helper()
		feishu := scopeFor(fixtureConfig, incoming{chat: chat, group: group})
		identity := feishuIdentity(feishu)
		session := storetest.Bind(t, channels, identity, conversation.Key{})
		scope, err := store.Lookup(ctx, identity, func(context.Context, sqlite.Identity) error { return nil })
		require.NoError(t, err)
		jobID := generatedid.New(generatedid.Job)
		require.NoError(t, store.StartJob(ctx, scope, 0, jobID, jobName))
		code := 0
		require.NoError(t, store.FinishJob(ctx, scope, 0, conversation.ShellJob{
			ID: jobID, Name: jobName, State: conversation.ShellExited, ExitCode: &code,
		}))
		require.NoError(t, session.History.SetTicker(ctx, session.Key, conversation.Ticker{
			Name: chat, Description: "fixture timer", IntervalMinutes: 5, NextAt: now.Add(-time.Minute),
			Command: new("  # *fixture* " + chat + "\nprintf status  "),
		}))
		count, err := store.FireTickers(ctx, scope, now, 8)
		require.NoError(t, err)
		require.Equal(t, 1, count)
		return seededScope{feishuMapping{Key: session.Key, Scope: feishu}, session, scope}
	}
	group := seed("oc_group", true, "old")
	other := seed("oc_other", false, "other")
	started, release := make(chan struct{}), make(chan struct{})
	posts := make(chan string, 8)
	b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), scopedJobs: new(sqlite.ChannelJobs), model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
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
	b.scopedShells = tools.NewScopedBackgroundShells(ctx, b.scopedJobs, nil, true, t.TempDir(), b.logger, nil)
	defer b.scopedShells.Close()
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
	var literal struct {
		ZhCN struct {
			Content [][]struct{ Tag, Text string }
		} `json:"zh_cn"`
	}
	require.NoError(t, json.Unmarshal([]byte(tickerList), &literal))
	require.Len(t, literal.ZhCN.Content, 1)
	require.Len(t, literal.ZhCN.Content[0], 1)
	assert.Equal(t, "text", literal.ZhCN.Content[0][0].Tag)
	_, shown, ok := strings.Cut(literal.ZhCN.Content[0][0].Text, "\n命令：\n")
	require.True(t, ok)
	assert.Equal(t, "  # *fixture* oc_group\nprintf status  ", shown)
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
	require.True(t, q.tryAdmitTimer(ctx, tickerWake{mapping: group.mapping}))
	require.True(t, q.tryAdmitShellCompletion(ctx, group.mapping))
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
	require.Len(t, posts, 1)
	assert.Contains(t, <-posts, "本会话已重置。")
	for _, candidate := range []seededScope{group, other} {
		same := candidate.scope == group.scope
		key, bound := candidate.session.Key, candidate.session.History
		generation, err := bound.ShellGeneration(ctx, key)
		require.NoError(t, err)
		if same {
			assert.EqualValues(t, 1, generation)
		} else {
			assert.Zero(t, generation)
		}
		state, err := bound.LoadContext(ctx, key)
		require.NoError(t, err)
		if same {
			require.Positive(t, state.LastID)
			assert.Equal(t, state.LastID, state.ThroughID)
			archive, err := bound.OldestTurns(ctx, key, 0, state.LastID, 8)
			require.NoError(t, err)
			require.Len(t, archive, 1)
			assert.Equal(t, "sensitive fixture", archive[0].User)
		}
		tickers, err := bound.ListTickers(ctx, key, now)
		require.NoError(t, err)
		pending, err := bound.HasPendingTickerEvents(ctx, key)
		require.NoError(t, err)
		assert.Equal(t, !same, len(tickers) != 0)
		assert.Equal(t, !same, pending)
		events, err := store.PendingJobExits(ctx, candidate.scope, generation, 1)
		require.NoError(t, err)
		assert.Equal(t, !same, len(events) != 0)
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
	_, channels := storetest.Open(t, t.TempDir())
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	session := storetest.Bind(t, channels, feishuIdentity(scope), conversation.Key{})
	bound, key := session.History, session.Key
	ticker := conversation.Ticker{Name: "keep", Description: "keep the timer", IntervalMinutes: 5, NextAt: time.Now().Add(time.Minute)}
	require.NoError(t, bound.SetTicker(ctx, key, ticker))
	const archive = "This archived turn contains enough words to make the compact summary shorter."
	id, err := bound.BeginTurn(ctx, key, archive)
	require.NoError(t, err)
	require.NoError(t, bound.FinishTurn(ctx, key, id, "fixture answer"))
	var progress []string
	b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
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
			create: func(_ context.Context, _, _ string, _ int, content string) (string, error) {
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
	state, err := bound.LoadContext(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, id, state.ThroughID)
	assert.Equal(t, "短摘要", state.Summary)
	tickers, err := bound.ListTickers(ctx, key, time.Now())
	require.NoError(t, err)
	require.Len(t, tickers, 1)
	assert.Equal(t, ticker.Name, tickers[0].Name)
}

func TestFeishuCompactReportsStreamTimeout(t *testing.T) {
	ctx := t.Context()
	_, channels := storetest.Open(t, t.TempDir())
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	bound := bindFeishuFixture(t, channels, scope)
	const archive = "Fixture history that remains available after a failed compaction."
	id, err := bound.History.BeginTurn(ctx, bound.Key, archive)
	require.NoError(t, err)
	require.NoError(t, bound.History.FinishTurn(ctx, bound.Key, id, "fixture answer"))
	before, err := bound.History.LoadContext(ctx, bound.Key)
	require.NoError(t, err)

	const partial = "fixture-uncertain-summary"
	const private = "fixture-private-transport-credential"
	var requests int
	gemini, err := model.NewGemini("fixture-api-key", &http.Client{Transport: traceTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		requests++
		assert.NoError(t, req.Context().Err())
		assert.Equal(t, "/v1beta/models/gemini-3-flash:streamGenerateContent", req.URL.Path)
		frame := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"" + partial + "\"}]}}]}\n\n"
		body := io.MultiReader(strings.NewReader(frame), iotest.ErrReader(fmt.Errorf("%s: %w", private, context.DeadlineExceeded)))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body)}, nil
	})})
	require.NoError(t, err)
	provider, err := gemini.NewModel("gemini-3-flash", "Fixture")
	require.NoError(t, err)
	var replies []string
	b := bot{cfg: fixtureConfig, storage: channels, model: provider, logger: zap.NewNop(),
		reply: func(_ context.Context, in incoming, content string) error {
			assert.Equal(t, scope.ChatID, in.chat)
			assert.Equal(t, chatcommands.Compact, in.command)
			replies = append(replies, content)
			return nil
		},
		notice: func(context.Context, incoming, string) error {
			t.Error("/compact dispatched a separate error notice")
			return nil
		},
	}
	q, stop := b.startInbox(ctx)
	defer stop()
	require.NoError(t, b.receiver(q)(ctx, questionTextEvent(t, false, scope.ChatID, "om_compact", "", "/compact")))
	q.workers.Wait()
	assert.Equal(t, 1, requests)
	require.Len(t, replies, 1)
	text := debugPostText(t, replies[0])
	assert.Contains(t, text, "上下文压缩失败，原历史已保留。")
	assert.Contains(t, text, "已收到 HTTP 200")
	assert.Contains(t, text, "已收到流式数据，但未收到结束标记")
	assert.Contains(t, text, "读取模型流时超时")
	assert.NotContains(t, text, private)
	assert.NotContains(t, text, partial)
	after, err := bound.History.LoadContext(ctx, bound.Key)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
