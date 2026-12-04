package feishu

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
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
	q := newInbox(ctx, func(ctx context.Context, in incoming) {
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
	require.NoError(t, q.submit(first))
	require.Equal(t, first, receive(t, entered))
	require.NoError(t, q.submit(second))
	require.NoError(t, q.submit(first))
	require.NoError(t, q.submit(other))
	require.Equal(t, other, receive(t, entered))
	require.Equal(t, other, receive(t, finished))

	close(unblock)
	require.Equal(t, first, receive(t, finished))
	require.Equal(t, second, receive(t, entered))
	require.Equal(t, second, receive(t, finished))
	require.NoError(t, q.submit(second))
	probe := incoming{chat: "a", id: "probe"}
	require.NoError(t, q.submit(probe))
	require.Equal(t, probe, receive(t, entered))
	require.Equal(t, probe, receive(t, finished))
	q.close()
	assert.Empty(t, entered)
	require.ErrorIs(t, q.submit(incoming{chat: "a", id: "late"}), context.Canceled)
}

func TestInboxBoundedAdmission(t *testing.T) {
	q := newInbox(t.Context(), func(ctx context.Context, _ incoming) { <-ctx.Done() })
	defer q.close()
	for i := range maxPerChat {
		require.NoError(t, q.submit(incoming{chat: "a", id: string(rune('a' + i))}))
	}
	require.ErrorIs(t, q.submit(incoming{chat: "a", id: "too many"}), errBusy)
	require.NoError(t, q.submit(incoming{chat: "b", id: "too many"}))
}

func TestInboxShutdownDropsQueuedWork(t *testing.T) {
	started := make(chan string, 2)
	stopped := make(chan struct{})
	q := newInbox(t.Context(), func(ctx context.Context, in incoming) {
		started <- in.id
		<-ctx.Done()
		close(stopped)
	})
	defer q.close()
	require.NoError(t, q.submit(incoming{chat: "a", id: "active"}))
	require.Equal(t, "active", receive(t, started))
	require.NoError(t, q.submit(incoming{chat: "a", id: "queued"}))
	q.close()
	receive(t, stopped)
	assert.Empty(t, started)
}

func TestFeishuHistoryRestartAndReplyRouting(t *testing.T) {
	ctx := t.Context()
	parent := t.TempDir()
	private, err := prepareHistory(filepath.Join(parent, "feishu"), fixtureConfig)
	require.NoError(t, err)
	telegram := filepath.Join(parent, "telegram")
	require.NoError(t, os.Mkdir(telegram, 0700))

	// Seed the reserved Feishu key in a separate file to exercise file isolation.
	history, err := sqlite.Open(ctx, filepath.Join(telegram, "history.sqlite3"))
	require.NoError(t, err)
	defer history.Close()
	tg := conversation.New(modelFunc(func(_ context.Context, _ []conversation.Message) (string, error) {
		return "Telegram answer", nil
	}), history, conversation.Key{})
	_, err = tg.Reply(ctx, "Telegram input")
	require.NoError(t, err)

	type outbound struct{ source, chat, content string }
	modelCalls := make(chan []conversation.Message, 8)
	out := make(chan outbound, 8)
	newBot := func() bot {
		return bot{cfg: fixtureConfig, state: private, logger: zap.NewNop(),
			model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
				modelCalls <- messages
				return "第一行\nsecond line", nil
			}),
			reply: func(_ context.Context, in incoming, content string) error {
				out <- outbound{in.id, in.chat, content}
				return nil
			},
		}
	}

	b := newBot()
	q := newInbox(ctx, b.turn)
	defer q.close()
	handle := b.receiver(q)
	denied := fixtureEvent(t)
	denied.Event.Sender.SenderId.OpenId = new("ou_intruder")
	require.NoError(t, handle(ctx, denied))
	entries, err := os.ReadDir(private)
	require.NoError(t, err)
	require.Empty(t, entries)

	e := fixtureEvent(t)
	ackCtx, cancelAck := context.WithCancel(ctx)
	require.NoError(t, handle(ackCtx, e))
	cancelAck()
	assert.Equal(t, []conversation.Message{{Role: "user", Content: "hello"}}, receive(t, modelCalls))
	result := receive(t, out)
	assert.Equal(t, "om_first", result.source)
	assert.Equal(t, "oc_private", result.chat)
	assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"text","text":"第一行\nsecond line"}]]}}`, result.content)

	// A new event ID for the same message must not enqueue a second turn.
	e.EventV2Base.Header.EventID = "redelivery"
	require.NoError(t, handle(ctx, e))
	q.mu.Lock()
	waiting := 0
	if l := q.lanes["oc_private"]; l != nil {
		waiting = len(l.waiting)
	}
	q.mu.Unlock()
	require.Zero(t, waiting)
	q.close()
	require.Empty(t, modelCalls)

	b = newBot()
	restarted := newInbox(ctx, b.turn)
	defer restarted.close()
	handle = b.receiver(restarted)
	e.EventV2Base.Header.EventID = "delivery-after-restart"
	require.NoError(t, handle(ctx, e))

	e.Event.Message.MessageId = new("om_second")
	e.Event.Message.Content = new(`{"text":"again"}`)
	require.NoError(t, handle(ctx, e))
	messages := receive(t, modelCalls)
	assert.Equal(t, []conversation.Message{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "第一行\nsecond line"},
		{Role: "user", Content: "again"},
	}, messages)
	assert.Equal(t, "om_second", receive(t, out).source)

	restarted.close()
	assert.Empty(t, modelCalls)
	assert.Empty(t, out)

	savedChat, err := sqlite.Open(ctx, b.historyPath("oc_private"))
	require.NoError(t, err)
	defer savedChat.Close()
	key := conversation.Key{}
	state, err := savedChat.LoadContext(ctx, key)
	require.NoError(t, err)
	turns, err := savedChat.OldestTurns(ctx, key, 0, state.LastID, 10)
	require.NoError(t, err)
	require.Len(t, turns, 2)
	assert.Equal(t, "hello", turns[0].User)
	assert.Equal(t, "again", turns[1].User)

	groupQueue := newInbox(ctx, b.turn)
	defer groupQueue.close()
	handle = b.receiver(groupQueue)
	group := fixtureEvent(t)
	fixtureGroup(group.Event.Message)
	group.Event.Message.MessageId = new("om_first")
	require.NoError(t, handle(ctx, group))
	assert.Equal(t, []conversation.Message{{Role: "user", Content: "hello"}}, receive(t, modelCalls))
	result = receive(t, out)
	assert.Equal(t, "om_first", result.source)
	assert.Equal(t, "oc_group", result.chat)

	for _, origin := range []string{"oc_private", "oc_group"} {
		saved, err := os.Stat(b.historyPath(origin))
		require.NoError(t, err)
		assert.Zero(t, saved.Mode().Perm()&0077)
	}
}

func TestReceiptFailureAndUnfinishedClaim(t *testing.T) {
	private, err := prepareHistory(filepath.Join(t.TempDir(), "feishu"), fixtureConfig)
	require.NoError(t, err)
	b := bot{state: private, logger: zap.NewNop(),
		model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
			t.Error("receipt failure or unfinished claim reached inference")
			return "unexpected answer", nil
		}),
		reply: func(context.Context, incoming, string) error {
			t.Error("receipt failure or unfinished claim sent a reply")
			return nil
		},
	}
	blocked := incoming{chat: "oc_private", id: "om_blocked", text: "blocked"}
	require.NoError(t, os.Mkdir(b.receiptPath(blocked), 0700))
	claimed, err := b.claim(blocked)
	require.Error(t, err)
	assert.False(t, claimed)
	b.turn(t.Context(), blocked)

	unfinished := incoming{chat: "oc_private", id: "om_unfinished", text: "unfinished"}
	claimed, err = b.claim(unfinished)
	require.NoError(t, err)
	require.True(t, claimed)
	info, err := os.Stat(b.receiptPath(unfinished))
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0077)
	assert.Zero(t, info.Size())
	b.turn(t.Context(), unfinished)
	_, err = os.Stat(b.historyPath(blocked.chat))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Check that the reply content is valid JSON for arbitrary model output.
func TestRichTextEscapesModelOutput(t *testing.T) {
	require.True(t, json.Valid([]byte(richText("<at user_id=\"all\">\n"))))
}
