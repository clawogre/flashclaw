package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/storage/sqlite/single/storetest"
	"flashclaw/internal/tracing"
)

func traceNameTestContext(t *testing.T) context.Context {
	t.Helper()
	client := &http.Client{Transport: reasoningSummaryTestTransport(func(req *http.Request) (*http.Response, error) {
		_ = req.Body.Close()
		return httptest.NewRecorder().Result(), nil
	})}
	r, err := tracing.New(config.Tracing{CaptureContent: true, PublicKey: "fixture-public", SecretKey: "fixture-secret"}, t.TempDir(), zap.NewNop(), client)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	return r.Context(t.Context())
}

func bindTraceNameTestStore(t *testing.T, channels *single.Channels, chat int64) scopedTraceNames {
	t.Helper()
	bindTestTopic(t, channels, 42, conversation.Key{ChatID: chat})
	return scopedTraceNames{storage: channels, botID: contextTestBotID, userID: 42,
		authorize: authorizeTopics(contextTestBotID, 42, map[int64]bool{chat: true})}
}

func openTraceNameTestStore(t *testing.T, chat int64) scopedTraceNames {
	t.Helper()
	_, channels := storetest.Open(t, t.TempDir())
	return bindTraceNameTestStore(t, channels, chat)
}

func TestChatTraceNamePersistsOnlyGroupNames(t *testing.T) {
	ctx := traceNameTestContext(t)
	dir := t.TempDir()
	db, channels := storetest.Open(t, dir)
	store := bindTraceNameTestStore(t, channels, -123)
	writer := new(chatTraceNameWriter)
	group := writer.add(-123, store)
	for _, title := range []string{"旧名字", "  项目\n讨论\u202e fixture-secret  ", ""} {
		group.observeMessage(ctx, &models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeSupergroup, Title: title}})
	}
	private := writer.add(21, store)
	private.observeMessage(ctx, &models.Message{From: &models.User{ID: 21, FirstName: "林", LastName: "小明", Username: "ignore_username"}})
	if got := private.resolve(ctx, nil); got != "林 小明" {
		t.Fatalf("private display name = %q", got)
	}
	writer.flush(ctx, false)
	require.NoError(t, db.Close())
	_, reopened := storetest.Open(t, dir)
	store.storage = reopened
	// A newly recreated worker with no Telegram message or bot reference can
	// resolve the persisted name (the startup ticker/completion path).
	if got := (&chatTraceName{chatID: -123, store: store}).resolve(ctx, nil); got != "项目 讨论 fixture-secret" {
		t.Fatalf("restarted group display name = %q", got)
	}
	if got, err := store.TelegramGroupTraceName(ctx, 21); !errors.Is(err, single.ErrNotFound) || got != "" {
		t.Fatalf("private name persisted: %q, %v", got, err)
	}
	if got, err := store.TelegramGroupTraceName(ctx, -124); !errors.Is(err, single.ErrNotFound) || got != "" {
		t.Fatalf("another chat got the name: %q, %v", got, err)
	}
}

func TestChatTraceNameQueriesOnlyOnceOnColdCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		chat models.ChatFullInfo
		want string
	}{
		{name: "success", chat: models.ChatFullInfo{ID: -123, Type: models.ChatTypeSupergroup, Title: "From Telegram"}, want: "From Telegram"},
		{name: "unexpected chat", chat: models.ChatFullInfo{ID: -124, Type: models.ChatTypeSupergroup, Title: "Wrong chat"}},
		{name: "unexpected type", chat: models.ChatFullInfo{ID: -123, Type: models.ChatTypeChannel, Title: "Not a group"}},
		{name: "API failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := traceNameTestContext(t)
			store := openTraceNameTestStore(t, -123)
			var calls atomic.Int32
			opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				if method != "getChat" || r.FormValue("chat_id") != "-123" {
					t.Errorf("unexpected API request: %s %s", method, r.FormValue("chat_id"))
				}
				calls.Add(1)
				if tc.chat.ID == 0 {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				telegramOK(w, tc.chat)
			})
			b, err := bot.New(contextTestToken, opts...)
			require.NoError(t, err)
			writer := new(chatTraceNameWriter)
			label := writer.add(-123, store)
			answers := make(chan string, 5)
			for range cap(answers) {
				go func() { answers <- label.resolve(ctx, b) }()
			}
			for range cap(answers) {
				if got := <-answers; got != tc.want {
					t.Errorf("resolved %q, want %q", got, tc.want)
				}
			}
			writer.flush(ctx, false)
			if got, err := store.TelegramGroupTraceName(ctx, -123); err != nil || got != tc.want || calls.Load() != 1 {
				t.Errorf("persisted %q, error %v, calls %d", got, err, calls.Load())
			}
			label.observeMessage(ctx, &models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeSupergroup, Title: strings.Repeat("雨", 170)}})
			if got := label.resolve(ctx, b); got != strings.Repeat("雨", 160) || calls.Load() != 1 {
				t.Error("message title did not take precedence or was not bounded")
			}
		})
	}
}

func TestChatTraceNameMessageWinsInFlightLookup(t *testing.T) {
	ctx, cancel := context.WithCancel(traceNameTestContext(t))
	defer cancel()
	store := openTraceNameTestStore(t, -123)
	entered, release := make(chan struct{}), make(chan struct{})
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		close(entered)
		select {
		case <-release:
			telegramOK(w, models.ChatFullInfo{ID: -123, Type: models.ChatTypeSupergroup, IsForum: true, Title: "stale API name"})
		case <-r.Context().Done():
		}
	})
	b, err := bot.New(contextTestToken, opts...)
	require.NoError(t, err)
	writer := new(chatTraceNameWriter)
	label := writer.add(-123, store)
	answer := make(chan string, 1)
	go func() { answer <- label.resolve(ctx, b) }()
	<-entered
	label.observeMessage(ctx, &models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeGroup, Title: "new Telegram name"}})
	close(release)
	if got := <-answer; got != "new Telegram name" {
		t.Fatalf("lookup replaced newer title: %q", got)
	}
	_, suffix := label.turnName(ctx, b, 0)
	assert.Empty(t, suffix)
	writer.flush(ctx, false)
	if got, err := store.TelegramGroupTraceName(ctx, -123); err != nil || got != "new Telegram name" {
		t.Fatalf("saved name = %q, %v", got, err)
	}
}

type traceNameDispatchStore struct {
	slowChat         int64
	entered, release chan struct{}
}

func (*traceNameDispatchStore) TelegramGroupTraceName(context.Context, int64) (string, error) {
	return "", nil
}

func (s *traceNameDispatchStore) SaveTelegramGroupTraceName(ctx context.Context, chat int64, _ string) error {
	if chat == s.slowChat {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestSlowTraceNameSaveDoesNotBlockAnotherGroupsUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slowGroup, otherGroup, owner int64 = -101, -102, 42
		ctx, cancel := context.WithTimeout(traceNameTestContext(t), 5*time.Second)
		store := &traceNameDispatchStore{slowChat: slowGroup, entered: make(chan struct{}), release: make(chan struct{})}
		updates := make(chan []models.Update, 1)
		opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
			switch method {
			case "getUpdates":
				select {
				case batch := <-updates:
					telegramOK(w, batch)
				case <-r.Context().Done():
					telegramOK(w, []models.Update{})
				}
			case "setMyCommands", "setMessageReaction", "sendChatAction":
				telegramOK(w, true)
			case "sendRichMessage", "sendMessage":
				telegramOK(w, models.Message{ID: 50})
			default:
				t.Errorf("unexpected API request %s", method)
			}
		})
		seen := make(chan string, 2)
		m := modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			seen <- messages[len(messages)-1].Content
			return "answer", nil
		})
		workspace := t.TempDir()
		_, channels := storetest.Open(t, workspace)
		writer := new(chatTraceNameWriter)
		slowLabel := writer.add(slowGroup, store)
		otherLabel := writer.add(otherGroup, store)
		stopWriter := writer.start(ctx)
		done := make(chan error, 1)
		go func() {
			done <- RunScoped(ctx, contextTestToken, []int64{slowGroup, otherGroup}, owner, m, channels, zap.NewNop(), workspace, "", opts...)
		}()
		defer func() {
			close(store.release)
			cancel()
			stopWriter()
			assert.NoError(t, <-done)
		}()
		slow := update(1, 1, 20, slowGroup, owner, "")
		slow.Message.Chat.Title = "Slow cache"
		slowLabel.observeMessage(ctx, slow.Message)
		waitTicker(t, ctx, store.entered)
		other := update(2, 2, 20, otherGroup, owner, "other group's message")
		other.Message.Chat.Title = "Unrelated group"
		otherLabel.observeMessage(ctx, other.Message)
		updates <- []models.Update{slow, other}
		synctest.Wait() // Do not advance time to the write's deadline.
		select {
		case got := <-seen:
			if got != other.Message.Text {
				t.Fatalf("model received %q, want %q", got, other.Message.Text)
			}
		default:
			t.Fatal("another group's update is waiting for the trace-name write")
		}
	})
}

type traceNameWriteFunc func(context.Context, int64, string) error

func (traceNameWriteFunc) TelegramGroupTraceName(context.Context, int64) (string, error) {
	return "", nil
}

func (f traceNameWriteFunc) SaveTelegramGroupTraceName(ctx context.Context, chat int64, name string) error {
	return f(ctx, chat, name)
}

func TestTraceNameWriterCoalescesAndPreservesLatestObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := traceNameTestContext(t)
		writer := new(chatTraceNameWriter)
		entered, release := make(chan struct{}), make(chan struct{})
		var saved []string
		label := writer.add(-123, traceNameWriteFunc(func(ctx context.Context, _ int64, name string) error {
			if name == "in-flight rename" {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			saved = append(saved, name)
			return nil
		}))
		stop := writer.start(ctx)
		defer stop()
		label.observe(ctx, "original")
		synctest.Wait()
		label.observe(ctx, "in-flight rename")
		<-entered
		label.observe(ctx, "intermediate")
		// Restore the last saved value while a different one is in flight.
		label.observe(ctx, "original")
		if got := label.resolve(ctx, nil); got != "original" {
			t.Fatalf("memory label = %q while storage is blocked", got)
		}
		close(release)
		synctest.Wait()
		label.observe(ctx, "original")
		synctest.Wait()
		stop()
		if want := []string{"original", "in-flight rename", "original"}; !slices.Equal(saved, want) {
			t.Fatalf("writes = %v, want %v", saved, want)
		}
	})
}

func TestTraceNameWriterShutdownUsesOneDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := traceNameTestContext(t)
		writer := new(chatTraceNameWriter)
		started := make(chan struct{})
		var calls []int64
		store := traceNameWriteFunc(func(ctx context.Context, chat int64, _ string) error {
			calls = append(calls, chat)
			if len(calls) == 1 {
				close(started)
				<-ctx.Done()
				// Simulate cancellation that takes time to reach the caller.
				time.Sleep(200 * time.Millisecond)
			} else {
				<-ctx.Done()
			}
			return ctx.Err()
		})
		first, second := writer.add(-1, store), writer.add(-2, store)
		stop := writer.start(ctx)
		defer stop()
		first.observe(ctx, "One")
		<-started
		second.observe(ctx, "Two")
		now := time.Now()
		stop()
		if elapsed := time.Since(now); elapsed != traceNameStoreTimeout || !slices.Equal(calls, []int64{-1, -1}) {
			t.Fatalf("shutdown took %s, wrote %v; want one shared timeout", elapsed, calls)
		}
	})
}

func TestTraceNameWriterRetriesFailedLatestNameAtShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := traceNameTestContext(t)
		writer := new(chatTraceNameWriter)
		var writes []string
		group := writer.add(-1, traceNameWriteFunc(func(_ context.Context, _ int64, name string) error {
			writes = append(writes, name)
			if len(writes) == 1 {
				return errors.New("synthetic write failure")
			}
			return nil
		}))
		stop := writer.start(ctx)
		defer stop()
		group.observe(ctx, "latest")
		synctest.Wait()
		if len(writes) != 1 {
			t.Fatalf("expected no immediate retry, got %v", writes)
		}
		stop()
		if !slices.Equal(writes, []string{"latest", "latest"}) || group.persisted != "latest" {
			t.Fatalf("shutdown did not persist latest name: %v (persisted %q)", writes, group.persisted)
		}
	})
}

func TestChatTraceNameUsesRoutedTopic(t *testing.T) {
	ctx := traceNameTestContext(t)
	for _, tc := range []struct {
		name   string
		msg    models.Message
		thread int
		title  string
		suffix string
	}{
		{name: "General without topic fields", msg: models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeSupergroup, IsForum: true, Title: "Forum"}}, title: "Forum", suffix: "/#1"},
		{name: "General with explicit topic ID", msg: models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeSupergroup, IsForum: true, Title: "Forum"}, IsTopicMessage: true, MessageThreadID: 1}, title: "Forum", suffix: "/#1"},
		{name: "topic 2", msg: models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeSupergroup, IsForum: true, Title: "Forum"}, IsTopicMessage: true, MessageThreadID: 2}, thread: 2, title: "Forum", suffix: "/#2"},
		{name: "topic 34567", msg: models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeSupergroup, IsForum: true, Title: "Forum"}, IsTopicMessage: true, MessageThreadID: 34567}, thread: 34567, title: "Forum", suffix: "/#34567"},
		{name: "ordinary group", msg: models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeGroup, Title: "Group"}}, title: "Group"},
		{name: "ordinary supergroup", msg: models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeSupergroup, Title: "Supergroup"}}, title: "Supergroup"},
		{name: "private", msg: models.Message{Chat: models.Chat{ID: 21, Type: models.ChatTypePrivate}, From: &models.User{FirstName: "Private", LastName: "Person"}}, title: "Private Person"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := messageKey(&tc.msg)
			assert.Equal(t, tc.thread, k.ThreadID)
			label := &chatTraceName{chatID: k.ChatID}
			label.observeMessage(ctx, &tc.msg)
			name, suffix := label.turnName(ctx, nil, k.ThreadID)
			assert.Equal(t, tc.title, name)
			assert.Equal(t, tc.suffix, suffix)
		})
	}
}

func TestChatTraceNameForRestoredAutomaticTurns(t *testing.T) {
	ctx := traceNameTestContext(t)
	store := openTraceNameTestStore(t, -123)
	const chatID = -123
	require.NoError(t, store.SaveTelegramGroupTraceName(ctx, chatID, "Cached forum"))
	var calls atomic.Int32
	opts := contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
		assert.Equal(t, "getChat", method)
		calls.Add(1)
		telegramOK(w, models.ChatFullInfo{ID: chatID, Type: models.ChatTypeSupergroup, IsForum: true, Title: "Live forum"})
	})
	b, err := bot.New(contextTestToken, opts...)
	require.NoError(t, err)
	label := &chatTraceName{chatID: chatID, store: store}
	for _, tc := range []struct {
		kind   string
		thread int
		suffix string
	}{
		{kind: "restored General timer", suffix: "/#1"},
		{kind: "restored General shell completion", suffix: "/#1"},
		{kind: "restored topic timer", thread: 509, suffix: "/#509"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			name, suffix := label.turnName(ctx, b, tc.thread)
			assert.Equal(t, "Cached forum", name)
			assert.Equal(t, tc.suffix, suffix)
		})
	}
	assert.EqualValues(t, 1, calls.Load())
}
