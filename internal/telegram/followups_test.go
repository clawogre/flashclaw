package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
)

func TestServeFollowUpsRotateProgressAndSaveOneReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type display struct {
		method, text, topic string
	}
	displays := make(chan display, 8)
	reactions := make(chan string, 8)
	var nextMessageID atomic.Int32
	afterCheckpoint := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var result any = true
		switch method {
		case "setMessageReaction":
			reactions <- r.FormValue("message_id")
		case "sendChatAction":
		case "sendMessage", "editMessageText", "sendRichMessage":
			if err := r.ParseMultipartForm(1 << 16); err != nil {
				t.Errorf("Invalid display request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer r.MultipartForm.RemoveAll()
			d := display{method: method, text: testDisplayText(t, r.MultipartForm.Value), topic: r.FormValue("message_thread_id")}
			assert.Nil(t, r.MultipartForm.Value["reply_parameters"], "%s unexpectedly quoted the user", method)
			displays <- d
			if strings.HasSuffix(d.text, " 🧠 before") {
				// Hold up the old progress response until the model has accepted the
				// supplement. The display transport must not gate model work.
				select {
				case <-afterCheckpoint:
				case <-r.Context().Done():
					t.Error("follow-up processing waited for the old progress request")
					return
				}
			}
			result = map[string]int{"message_id": 100 + int(nextMessageID.Add(1))}
		default:
			t.Errorf("unexpected API method %q", method)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	}))
	defer srv.Close()
	b, err := bot.New("100:followups", bot.WithSkipGetMe(), bot.WithServerURL(srv.URL), bot.WithHTTPClient(time.Second, mediaAPIClient{srv.Client()}))
	require.NoError(t, err)
	release := make(chan struct{})
	original := strings.Repeat("原文😀\n", 2300) + "original tail"
	firstFollowUp := strings.Repeat("补充😀\n", 2300) + "update one tail"
	provider := modelFunc(func(ctx context.Context, req []conversation.Message) (string, error) {
		if len(req) != 1 || req[0].Content != original {
			t.Errorf("unexpected turn: %v", req)
			return "unexpected", nil
		}
		conversation.ReportReasoningSummary(ctx, "before")
		select {
		case <-release:
		case <-ctx.Done():
			t.Errorf("generation was interrupted: %v", ctx.Err())
			return "", ctx.Err()
		}
		more, err := conversation.TakeFollowUps(ctx)
		if err != nil {
			return "", err
		}
		if !slices.Equal(more, []string{firstFollowUp, "update two"}) {
			t.Errorf("follow-ups: %v", more)
		}
		conversation.ReportReasoningSummary(ctx, "after")
		close(afterCheckpoint)
		return "single final", nil
	})
	history := &summaryTurnHistory{saved: make(chan conversation.Turn, 2)}
	queue := newTopicInbox()
	queue.enqueue(incoming{messageID: 19, text: original})
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(ctx, b, conversation.Key{ChatID: -1001234567890, ThreadID: 42}, queue, provider, history, zap.NewNop(), nil, nil)
	}()
	defer func() { cancel(); <-done }()
	next := func() display {
		t.Helper()
		select {
		case d := <-displays:
			return d
		case <-ctx.Done():
			t.Fatal("timed out waiting for Telegram display")
			return display{}
		}
	}
	if got := next(); got.method != "sendRichMessage" || progressTextWithoutTimestamps(t, got.text) != "🧠 before" || got.topic != "42" {
		t.Fatalf("first progress: %+v", got)
	}
	require.Len(t, reactions, 1)
	assert.Equal(t, "19", <-reactions)
	queue.enqueue(incoming{messageID: 20, text: firstFollowUp})
	queue.enqueue(incoming{messageID: 21, text: "update two"})
	assert.Empty(t, reactions)
	close(release)
	got := next()
	require.Len(t, reactions, 2)
	assert.Equal(t, "20", <-reactions)
	assert.Equal(t, "21", <-reactions)
	const header = "↪️ 已接入补充"
	const continued = header + "\n🧠 after"
	body := progressTextWithoutTimestamps(t, got.text)
	if got.method != "sendRichMessage" || got.topic != "42" || (body != header && body != continued) {
		t.Fatalf("separate progress in the same topic: %+v", got)
	}
	if body == header {
		if edit := next(); edit.method != "editMessageText" || !strings.HasPrefix(edit.text, got.text+"\n") || progressTextWithoutTimestamps(t, edit.text) != continued {
			t.Fatalf("continued progress: %+v", edit)
		}
	}
	if got, want := next(), (display{"sendRichMessage", "single final", "42"}); got != want {
		t.Fatalf("final: %+v, want %+v", got, want)
	}
	select {
	case got := <-history.saved:
		if want := (conversation.Turn{User: original + "\n\n" + firstFollowUp + "\n\nupdate two", Assistant: "single final"}); got != want {
			t.Fatalf("saved: %+v, want %+v", got, want)
		}
	case <-ctx.Done():
		t.Fatal("turn not saved")
	}
	cancel()
	<-done
	assert.Empty(t, reactions)
	if queue.next() != (incoming{}) || len(displays) != 0 || len(history.saved) != 0 {
		t.Fatal("follow-ups left a separate turn or extra reply")
	}
}

type followUpWriteErrorStore struct{ conversation.ContextStore }

func (followUpWriteErrorStore) AddTurnInputs(context.Context, conversation.Key, int64, string) error {
	return errors.New("simulated storage write failure")
}

func TestServeTurnReportsUnsavedFollowUpAsHistoryError(t *testing.T) {
	var messages []string
	var reactions []string
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		switch method {
		case "sendMessage", "editMessageText", "sendRichMessage":
			messages = append(messages, testDisplayText(t, r.MultipartForm.Value))
			telegramOK(w, map[string]int{"message_id": 10})
		case "setMessageReaction":
			reactions = append(reactions, r.FormValue("message_id"))
			telegramOK(w, true)
		case "sendChatAction":
			telegramOK(w, true)
		default:
			t.Errorf("unexpected method %q", method)
		}
	})
	b, err := bot.New(contextTestToken, opts...)
	require.NoError(t, err)
	key := conversation.Key{ChatID: -40, ThreadID: 5}
	store := openTestTopic(t, key).History
	queue := newTopicInbox()
	queue.enqueue(incoming{messageID: 2, text: "supplement"})
	model := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
		batch, err := conversation.TakeFollowUps(ctx)
		if len(batch) != 0 || !errors.Is(err, conversation.ErrHistory) {
			t.Errorf("checkpoint returned %v, %v", batch, err)
		}
		return "", err
	})
	core, logs := observer.New(zap.WarnLevel)
	serveTurn(t.Context(), b, key, conversation.New(model, followUpWriteErrorStore{store}, key), queue,
		incoming{messageID: 1, text: "original"}, zap.New(core), nil, nil)
	assert.Equal(t, []string{"1"}, reactions)
	if want := []string{loggedTurnErrorNotice(t, logs, "暂时无法读写对话记录。", "history_unavailable")}; !slices.Equal(messages, want) {
		t.Fatalf("displayed %q, want only a history error notice", messages)
	}
	_, archive := loadContextTestTurns(t, store, key)
	checkContextTestArchive(t, archive, []conversation.Turn{{User: "original"}})
}

func TestTopicInboxWaitingCapacity(t *testing.T) {
	queue := newTopicInbox()
	require.True(t, queue.enqueue(incoming{messageID: 1, text: "active"}))
	require.Equal(t, 1, queue.next().messageID)

	for position := 1; position <= 64; position++ {
		require.True(t, queue.enqueue(incoming{messageID: position + 1, text: strconv.Itoa(position)}),
			"waiting item %d should be admitted", position)
	}
	assert.False(t, queue.enqueue(incoming{messageID: 66, text: "overflow"}), "65th waiting item should be rejected")
	for position := 1; position <= 64; position++ {
		require.Equal(t, incoming{messageID: position + 1, text: strconv.Itoa(position)}, queue.next())
	}
	assert.Equal(t, incoming{}, queue.next())
}

func TestDrainFollowUpsLeavesOverflowForNextTurn(t *testing.T) {
	queue := newTopicInbox()
	queue.enqueue(incoming{messageID: 19, text: "one"})
	queue.enqueue(incoming{messageID: 20, text: "two"})
	queue.enqueue(incoming{messageID: 21, text: "later"})
	if got := drainFollowUpTexts(queue.drainFollowUps(2, nil)); !slices.Equal(got, []string{"one", "two"}) {
		t.Fatalf("batch=%v", got)
	}
	if got := drainFollowUpTexts(queue.drainFollowUps(0, nil)); len(got) != 0 {
		t.Fatalf("cap exhausted: batch=%v", got)
	}
	if got := queue.next(); got != (incoming{messageID: 21, text: "later"}) {
		t.Fatalf("next turn message: %+v", got)
	}
}

func drainFollowUpTexts(items []incoming) []string {
	var texts []string
	for _, item := range items {
		texts = append(texts, item.text)
	}
	return texts
}
