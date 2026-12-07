package feishu

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/storage/sqlite/single/storetest"
)

type modelFunc func(context.Context, []conversation.Message) (string, error)

func (f modelFunc) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	return f(ctx, messages)
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case item := <-ch:
		return item
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for synthetic turn")
		var zero T
		return zero
	}
}

func TestInboxFIFOConcurrencyAndDedup(t *testing.T) {
	ctx := t.Context()
	entered := make(chan incoming, 8)
	finished := make(chan incoming, 8)
	unblock := make(chan struct{})
	q := newInbox(ctx, fixtureConfig, func(ctx context.Context, in incoming) {
		entered <- in
		if in.id == "first" {
			select {
			case <-unblock:
			case <-ctx.Done():
				return
			}
		}
		finished <- in
	})
	defer q.close()

	first := incoming{chat: "a", id: "first"}
	second := incoming{chat: "a", id: "second"}
	other := incoming{chat: "b", id: "other"}
	require.NoError(t, q.submit(t.Context(), first))
	require.Equal(t, first, receive(t, entered))
	require.NoError(t, q.submit(t.Context(), second))
	require.NoError(t, q.submit(t.Context(), first))
	require.NoError(t, q.submit(t.Context(), other))
	require.Equal(t, other, receive(t, entered))
	require.Equal(t, other, receive(t, finished))

	close(unblock)
	require.Equal(t, first, receive(t, finished))
	require.Equal(t, second, receive(t, entered))
	require.Equal(t, second, receive(t, finished))
	require.NoError(t, q.submit(t.Context(), second))
	probe := incoming{chat: "a", id: "probe"}
	require.NoError(t, q.submit(t.Context(), probe))
	require.Equal(t, probe, receive(t, entered))
	require.Equal(t, probe, receive(t, finished))
	q.close()
	assert.Empty(t, entered)
	require.ErrorIs(t, q.submit(t.Context(), incoming{chat: "a", id: "late"}), context.Canceled)
}

func TestInboxBoundedAdmission(t *testing.T) {
	q := newInbox(t.Context(), fixtureConfig, func(ctx context.Context, _ incoming) { <-ctx.Done() })
	defer q.close()
	for i := range maxPerChat {
		require.NoError(t, q.submit(t.Context(), incoming{chat: "a", id: string(rune('a' + i))}))
	}
	require.ErrorIs(t, q.submit(t.Context(), incoming{chat: "a", id: "too many"}), errBusy)
	require.NoError(t, q.submit(t.Context(), incoming{chat: "b", id: "too many"}))
}

func TestInboxShutdownDropsQueuedWork(t *testing.T) {
	started := make(chan string, 2)
	stopped := make(chan struct{})
	q := newInbox(t.Context(), fixtureConfig, func(ctx context.Context, in incoming) {
		started <- in.id
		<-ctx.Done()
		close(stopped)
	})
	defer q.close()
	require.NoError(t, q.submit(t.Context(), incoming{chat: "a", id: "active"}))
	require.Equal(t, "active", receive(t, started))
	require.NoError(t, q.submit(t.Context(), incoming{chat: "a", id: "queued"}))
	q.close()
	receive(t, stopped)
	assert.Empty(t, started)
}

func TestFeishuHistoryRestartAndReplyRouting(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writer, channels, closeStore := openTestStore(t, dir)
	topic := conversation.Key{ChatID: -123, ThreadID: 42}
	telegramHistory := storetest.Bind(t, channels, storetest.TelegramIdentity(topic), topic).History
	id, err := telegramHistory.BeginTurn(ctx, topic, "Telegram input")
	require.NoError(t, err)
	require.NoError(t, telegramHistory.FinishTurn(ctx, topic, id, "Telegram answer"))
	var calls [][]conversation.Message
	var replies []incoming
	newBot := func(cfg config.Feishu, channels *single.Channels) bot {
		return bot{cfg: cfg, storage: channels, logger: zap.NewNop(),
			model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
				calls = append(calls, messages)
				return "fixture reply", nil
			}),
			reply: func(_ context.Context, in incoming, content string) error {
				replies = append(replies, in)
				assert.JSONEq(t, richText("fixture reply"), content)
				return nil
			},
		}
	}

	b := newBot(fixtureConfig, channels)
	q := newInbox(ctx, b.cfg, b.turn)
	denied := fixtureEvent(t)
	denied.Event.Sender.SenderId.OpenId = new("ou_intruder")
	require.NoError(t, b.receiver(q)(ctx, denied))
	require.Empty(t, storedFeishuScopes(t, writer, b.cfg))
	event := fixtureEvent(t)
	require.NoError(t, b.receiver(q)(ctx, event))
	event.EventV2Base.Header.EventID = "redelivery"
	require.NoError(t, b.receiver(q)(ctx, event))
	q.workers.Wait()
	q.close()
	require.Len(t, calls, 1)
	closeStore()

	_, channels, closeStore = openTestStore(t, dir)
	defer closeStore()
	b = newBot(fixtureConfig, channels)
	q = newInbox(ctx, b.cfg, b.turn)
	// A synthetic redelivery after restart is a new admission.
	require.NoError(t, b.receiver(q)(ctx, event))
	event.Event.Message.MessageId = new("om_second")
	event.Event.Message.Content = new(`{"text":"again"}`)
	require.NoError(t, b.receiver(q)(ctx, event))
	q.workers.Wait()
	q.close()
	require.Len(t, calls, 3)
	require.Len(t, calls[1], 3)
	require.Len(t, calls[2], 5)
	require.Equal(t, "again", calls[2][4].Content)
	require.Len(t, replies, 3)
	for _, in := range replies {
		require.Equal(t, "oc_private", in.chat)
	}
	for _, change := range []func(*config.Feishu){
		func(cfg *config.Feishu) { cfg.AppID = "cli_other" },
		func(cfg *config.Feishu) { cfg.UserOpenID = "ou_other" },
	} {
		cfg := fixtureConfig
		change(&cfg)
		other := newBot(cfg, channels)
		other.turn(ctx, incoming{chat: "oc_private", id: "om_first", text: "other scope", privateAuthorized: true})
		require.Len(t, calls[len(calls)-1], 1)
	}
	cfg := fixtureConfig
	cfg.GroupChatIDs = []string{"oc_private"}
	group := newBot(cfg, channels)
	group.turn(ctx, incoming{chat: "oc_private", id: "om_first", text: "group scope", group: true})
	require.Len(t, calls[len(calls)-1], 1)
	telegramHistory = storetest.Bind(t, channels, storetest.TelegramIdentity(topic), topic).History
	turns, err := telegramHistory.OldestTurns(ctx, topic, 0, id, 10)
	require.NoError(t, err)
	require.Len(t, turns, 1)
	require.Equal(t, "Telegram answer", turns[0].Assistant)

}

func TestInboxCompletedWindowDoesNotBlockAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls []incoming
		live := make(chan struct{})
		q := newInbox(t.Context(), fixtureConfig, func(ctx context.Context, in incoming) {
			if in.id == "live" {
				select {
				case <-live:
				case <-ctx.Done():
				}
			}
			calls = append(calls, in)
		})
		defer q.close()
		held := incoming{chat: "oc_live", id: "live"}
		require.NoError(t, q.submit(t.Context(), held))
		for i := range maxPerChat - 1 {
			require.NoError(t, q.submit(t.Context(), incoming{chat: held.chat, id: fmt.Sprint("queued", i)}))
		}
		rejected := incoming{chat: held.chat, id: "rejected"}
		require.ErrorIs(t, q.submit(t.Context(), rejected), errBusy)
		other := incoming{chat: "oc_other", id: "first"}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, q.submit(canceled, other), context.Canceled)
		require.NoError(t, q.submit(t.Context(), other))
		synctest.Wait()
		for i := range maxCompleted {
			require.NoError(t, q.submit(t.Context(), incoming{chat: other.chat, id: fmt.Sprint("completed", i)}))
			synctest.Wait()
		}
		require.Equal(t, maxCompleted, q.completed.Len())
		require.NoError(t, q.submit(t.Context(), held))
		require.ErrorIs(t, q.submit(t.Context(), rejected), errBusy)
		require.NoError(t, q.submit(t.Context(), other))
		synctest.Wait()
		require.Equal(t, other, calls[len(calls)-1])
		require.NoError(t, q.submit(t.Context(), other))
		synctest.Wait()
		other.group = true
		before := len(calls)
		require.NoError(t, q.submit(t.Context(), other))
		synctest.Wait()
		require.Len(t, calls, before+1)
		close(live)
		synctest.Wait()
		require.NoError(t, q.submit(t.Context(), rejected))
		synctest.Wait()
		require.Equal(t, rejected, calls[len(calls)-1])
		before = len(calls)
		time.Sleep(redeliveryTTL)
		require.NoError(t, q.submit(t.Context(), other))
		synctest.Wait()
		require.Len(t, calls, before+1)
	})
}

func TestFeishuGroupMentionOptionalRouting(t *testing.T) {
	ctx := t.Context()
	cfg := fixtureConfig
	cfg.GroupChatIDs = []string{"oc_group", "oc_required"}
	cfg.GroupNoMentionChatIDs = []string{"oc_group"}

	store, channels := storetest.Open(t, t.TempDir())
	telegram := conversation.Key{ChatID: -123, ThreadID: 42}
	telegramHistory := storetest.Bind(t, channels, storetest.TelegramIdentity(telegram), telegram).History
	telegramTurn, err := telegramHistory.BeginTurn(ctx, telegram, "Telegram input")
	require.NoError(t, err)
	require.NoError(t, telegramHistory.FinishTurn(ctx, telegram, telegramTurn, "Telegram answer"))

	recorder, finishTraces := traceFixture(t, true, false)
	var calls []string
	var messageCounts []int
	var replies []messageKey
	var reactions []string
	notices := &accessNotices{ctx: ctx, pending: make(chan messageKey, 8), seen: make(map[messageKey]time.Time)}
	b := bot{
		cfg: cfg, storage: channels, logger: zap.NewNop(), notices: notices,
		telemetry: Telemetry{Recorder: recorder},
		model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			calls = append(calls, messages[len(messages)-1].Content)
			messageCounts = append(messageCounts, len(messages))
			return "<at user_id=all>everyone</at>", nil
		}),
		reply: func(_ context.Context, in incoming, content string) error {
			replies = append(replies, messageKey{chat: in.chat, id: in.id})
			assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"text","text":"<at user_id=all>everyone</at>"}]]}}`, content)
			return nil
		},
		react: func(_ context.Context, id string) { reactions = append(reactions, id) },
	}
	q := newInbox(ctx, cfg, b.turn)
	defer q.close()
	handle := b.receiver(q)

	for i, tc := range []struct {
		name, chat, sender, kind string
		mention                  bool
	}{
		{name: "required group", chat: "oc_required"},
		{name: "unlisted group", chat: "oc_unlisted"},
		{name: "other user", chat: "oc_group", sender: "ou_other"},
		{name: "other user mentioning bot", chat: "oc_group", sender: "ou_other", mention: true},
		{name: "other user mentioning bot in unlisted group", chat: "oc_unlisted", sender: "ou_other", mention: true},
		{name: "bot with matching ID", chat: "oc_group", kind: "bot", mention: true},
		{name: "app with matching ID", chat: "oc_group", kind: "app", mention: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := fixtureEvent(t)
			m := e.Event.Message
			fixtureGroup(m)
			m.ChatId, m.MessageId = new(tc.chat), new(fmt.Sprintf("om_denied%d", i))
			if !tc.mention {
				m.Mentions = nil
				m.Content = new(`{"text":"denied text"}`)
			}
			if tc.sender != "" {
				e.Event.Sender.SenderId.OpenId = new(tc.sender)
			}
			if tc.kind != "" {
				e.Event.Sender.SenderType = new(tc.kind)
			}
			require.NoError(t, handle(ctx, e))
			q.workers.Wait()
			assert.Empty(t, q.seen)
			assert.Empty(t, notices.pending)
			assert.Empty(t, reactions)
			assert.Empty(t, calls)
			assert.Empty(t, replies)
			assert.Empty(t, storedFeishuScopes(t, store, cfg))
		})
	}

	for i, tc := range []struct {
		name, chat, body, want string
		mention, quoted        bool
	}{
		{name: "plain text", chat: "oc_group", body: "plain", want: "plain"},
		{name: "mention another user", chat: "oc_group", body: "@_user_1 other", want: "@_user_1 other", mention: true},
		{name: "quote an ordinary message", chat: "oc_group", body: "quoted", want: "quoted", quoted: true},
		{name: "explicit bot mention", chat: "oc_group", body: "@_user_1 explicit", want: "explicit", mention: true},
		{name: "explicit bot mention in required group", chat: "oc_required", body: "@_user_1 required", want: "required", mention: true},
		{name: "private text", chat: "oc_private", body: "private", want: "private"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := fixtureEvent(t)
			m := e.Event.Message
			if tc.chat != "oc_private" {
				fixtureGroup(m)
			}
			id := fmt.Sprintf("om_allowed%d", i)
			m.ChatId, m.MessageId = new(tc.chat), new(id)
			m.Content = new(fmt.Sprintf(`{"text":%q}`, tc.body))
			if !tc.mention {
				m.Mentions = nil
			}
			if tc.name == "mention another user" {
				m.Mentions[0].Id.OpenId = new("ou_other")
				m.Mentions[0].MentionedType = new("user")
			}
			if tc.quoted {
				m.ParentId = new("om_original")
			}
			require.NoError(t, handle(ctx, e))
			q.workers.Wait()
			require.Len(t, calls, i+1)
			require.Len(t, reactions, i+1)
			require.Len(t, replies, i+1)
			assert.Equal(t, tc.want, calls[i])
			assert.Equal(t, id, reactions[i])
			assert.Equal(t, messageKey{chat: tc.chat, id: id}, replies[i])
			assert.Empty(t, notices.pending)
		})
	}

	notice := noticeEvent(t)
	require.NoError(t, handle(ctx, notice))
	require.Len(t, notices.pending, 1)
	assert.Equal(t, messageKey{chat: "oc_unlisted", id: "om_first"}, <-notices.pending)
	assert.Len(t, q.seen, 6)
	assert.Len(t, calls, 6)
	assert.Equal(t, []int{1, 3, 5, 7, 1, 1}, messageCounts)
	assert.Len(t, reactions, 6)
	assert.Len(t, replies, 6)
	var turns int
	for _, span := range finishTraces() {
		if span.Name == "feishu.turn" {
			turns++
		}
	}
	assert.Equal(t, 6, turns)
	telegramTurns, err := telegramHistory.OldestTurns(ctx, telegram, 0, telegramTurn, 10)
	require.NoError(t, err)
	require.Len(t, telegramTurns, 1)
	assert.Equal(t, "Telegram answer", telegramTurns[0].Assistant)
}
