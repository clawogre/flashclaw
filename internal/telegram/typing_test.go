package telegram

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestKeepTypingRefreshesUntilCanceled(t *testing.T) {
	var calls atomic.Int32
	secondCall := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot100:test/sendChatAction" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		if calls.Add(1) == 2 {
			close(secondCall)
		}
		_, _ = io.WriteString(w, "{\"ok\":true,\"result\":true}")
	}))
	t.Cleanup(srv.Close)
	b, err := bot.New("100:test", bot.WithServerURL(srv.URL), bot.WithSkipGetMe(), bot.WithHTTPClient(time.Second, srv.Client()))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		keepTyping(ctx, b, conversation.Key{ChatID: 123}, 20*time.Millisecond)
	}()
	select {
	case <-secondCall:
	case <-ctx.Done():
		t.Fatal("typing did not refresh")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("typing did not stop after cancellation")
	}
}

func TestMarkReceivedSkipsTypingOnRateLimit(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot100:test/setMessageReaction" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "{\"ok\":false,\"error_code\":429,\"description\":\"Too Many Requests\",\"parameters\":{\"retry_after\":10}}")
	}))
	t.Cleanup(srv.Close)
	b, err := bot.New("100:test", bot.WithServerURL(srv.URL), bot.WithSkipGetMe(), bot.WithHTTPClient(time.Second, srv.Client()))
	require.NoError(t, err)
	if markReceived(t.Context(), b, conversation.Key{ChatID: 123}, 456) {
		t.Error("typing should be skipped when Telegram rate-limits the reaction")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("reaction requests = %d, want 1", got)
	}
}
