package telegram

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

func traceNameTestContext(t *testing.T) context.Context {
	t.Helper()
	r, err := tracing.New(config.Tracing{CaptureContent: true, PublicKey: "fixture-public", SecretKey: "fixture-secret"}, "", zap.NewNop(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r.Context(t.Context())
}

func TestChatTraceNamePersistsOnlyGroupNames(t *testing.T) {
	ctx := traceNameTestContext(t)
	path := filepath.Join(t.TempDir(), "private", "trace.sqlite")
	open := func() *sqlite.Store {
		t.Helper()
		store, err := sqlite.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	store := open()
	group := &chatTraceName{chatID: -123, store: store}
	for _, title := range []string{"旧名字", "  项目\n讨论\u202e fixture-secret  ", ""} {
		group.observeMessage(ctx, &models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeSupergroup, Title: title}})
	}
	private := &chatTraceName{chatID: 21, store: store}
	private.observeMessage(ctx, &models.Message{From: &models.User{ID: 21, FirstName: "林", LastName: "小明", Username: "ignore_username"}})
	if got := private.resolve(ctx, nil); got != "林 小明" {
		t.Fatalf("private display name = %q", got)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = open()
	defer store.Close()
	// A newly recreated worker with no Telegram message or bot reference can
	// resolve the persisted name (the startup ticker/completion path).
	if got := (&chatTraceName{chatID: -123, store: store}).resolve(ctx, nil); got != "项目 讨论 [REDACTED]" {
		t.Fatalf("restarted group display name = %q", got)
	}
	if got, err := store.TelegramGroupTraceName(ctx, 21); err != nil || got != "" {
		t.Fatalf("private name persisted: %q, %v", got, err)
	}
	if got, err := store.TelegramGroupTraceName(ctx, -124); err != nil || got != "" {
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
			store := openContextTestStore(t)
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
			if err != nil {
				t.Fatal(err)
			}
			label := &chatTraceName{chatID: -123, store: store}
			answers := make(chan string, 5)
			for range cap(answers) {
				go func() { answers <- label.resolve(ctx, b) }()
			}
			for range cap(answers) {
				if got := <-answers; got != tc.want {
					t.Errorf("resolved %q, want %q", got, tc.want)
				}
			}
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
	store := openContextTestStore(t)
	entered, release := make(chan struct{}), make(chan struct{})
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		close(entered)
		select {
		case <-release:
			telegramOK(w, models.ChatFullInfo{ID: -123, Type: models.ChatTypeGroup, Title: "stale API name"})
		case <-r.Context().Done():
		}
	})
	b, err := bot.New(contextTestToken, opts...)
	if err != nil {
		t.Fatal(err)
	}
	label := &chatTraceName{chatID: -123, store: store}
	answer := make(chan string, 1)
	go func() { answer <- label.resolve(ctx, b) }()
	<-entered
	label.observeMessage(ctx, &models.Message{Chat: models.Chat{ID: -123, Type: models.ChatTypeGroup, Title: "new Telegram name"}})
	close(release)
	if got := <-answer; got != "new Telegram name" {
		t.Fatalf("lookup replaced newer title: %q", got)
	}
	if got, err := store.TelegramGroupTraceName(ctx, -123); err != nil || got != "new Telegram name" {
		t.Fatalf("saved name = %q, %v", got, err)
	}
}
