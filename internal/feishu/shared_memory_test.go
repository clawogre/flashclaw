package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/memory"
	"flashclaw/internal/storage/sqlite"
)

func TestSharedWorkspaceMemoryFromFeishuTurns(t *testing.T) {
	for _, mode := range []string{"feishu-only", "coexistence"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testSharedWorkspaceMemory(t, mode == "coexistence")
			})
		})
	}
}

func testSharedWorkspaceMemory(t *testing.T, coexist bool) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	logger := zap.NewNop()
	cfg := fixtureConfig
	cfg.GroupChatIDs = []string{"oc_group", "oc_observer"}

	const (
		privateRaw   = "fixture_private_raw"
		groupRaw     = "fixture_group_raw"
		telegramRaw  = "fixture_telegram_raw"
		privateNote  = "fixture private preference"
		groupNote    = "fixture group decision"
		telegramNote = "fixture Telegram note"
	)
	var extracted []string
	summary := func(_ context.Context, kind, input string) (string, error) {
		var payload struct {
			Turns []struct {
				User string
				New  bool
			}
		}
		if kind != "day" {
			return "", errors.New("unexpected rollup in synthetic hourly pass")
		}
		if err := json.Unmarshal([]byte(input), &payload); err != nil {
			return "", err
		}
		if len(payload.Turns) != 1 || !payload.Turns[0].New {
			return "", errors.New("expected a single new turn from one source")
		}
		raw := payload.Turns[0].User
		extracted = append(extracted, raw)
		switch raw {
		case privateRaw:
			return "- " + privateNote, nil
		case groupRaw:
			return "- " + groupNote, nil
		case telegramRaw:
			return "- " + telegramNote, nil
		default:
			return "", errors.New("unexpected synthetic source turn")
		}
	}

	pathDB := filepath.Join(dir, "database", "history.sqlite3")
	telegram, err := sqlite.Open(ctx, pathDB)
	require.NoError(t, err)
	defer telegram.Close()
	telegram.EnableFeishuEpochs()
	history := NewHistory(telegram, cfg, logger)
	r, err := sqlite.OpenEpochReader(ctx, pathDB)
	require.NoError(t, err)
	defer r.Close()
	var reader memory.Source
	var advance func(context.Context, int64, int64) error
	options := []memory.Option{memory.WithAdditionalEpochs(history.Pending(r))}
	if coexist {
		reader, advance = r, telegram.AdvanceEpochMemory
	} else {
		options = append(options, memory.WithoutTelegramQueue())
	}
	worker, err := memory.Open(dir, "", reader, advance, summary, logger, options...)
	require.NoError(t, err)
	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(workerCtx)
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		<-done
		require.NoError(t, worker.Close())
	})
	defer stop()

	var feishuRequest []conversation.Message
	replies := 0
	b := bot{cfg: cfg, history: history, imageRoot: filepath.Join(t.TempDir(), "images"), logger: logger, loadMemory: worker.Context,
		model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			feishuRequest = messages
			return "feishu fixture reply", nil
		}),
		reply: func(context.Context, incoming, string) error {
			replies++
			return nil
		},
	}
	send := func(chat, id, raw string, group bool) {
		t.Helper()
		event := fixtureEvent(t)
		if group {
			fixtureGroup(event.Event.Message)
			raw = "@_user_1 " + raw
		}
		event.Event.Message.ChatId = new(chat)
		event.Event.Message.MessageId = new(id)
		body, err := json.Marshal(map[string]string{"text": raw})
		require.NoError(t, err)
		event.Event.Message.Content = new(string(body))
		in, ok := accept(cfg, event)
		require.True(t, ok)
		b.turn(ctx, in)
	}

	var telegramRequest []conversation.Message
	telegramSession := func() *conversation.Session {
		return conversation.New(modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			telegramRequest = messages
			return "telegram fixture reply", nil
		}), telegram, conversation.Key{ChatID: 123})
	}
	var telegramEpoch int64
	if coexist {
		require.NoError(t, telegram.EnableEpochs(ctx, func(id int64) {
			telegramEpoch = id
			worker.Notify(id)
		}))
		_, err := telegramSession().Reply(conversation.WithWorkspaceMemory(ctx, worker.Context), telegramRaw)
		require.NoError(t, err)
	}
	send("oc_private", "om_private", privateRaw, false)
	send("oc_group", "om_group", groupRaw, true)
	require.Equal(t, 2, replies)

	var epochs []conversation.Epoch
	if coexist {
		epoch, err := r.Epoch(ctx, telegramEpoch)
		require.NoError(t, err)
		epochs = append(epochs, epoch)
	}
	for _, in := range []incoming{{chat: "oc_private"}, {chat: "oc_group", group: true}} {
		scope := scopeFor(cfg, in)
		key, err := telegram.ResolveFeishuKey(ctx, scope)
		require.NoError(t, err)
		source, err := r.BindFeishuEpochs(ctx, key, scope, history.authorize)
		require.NoError(t, err)
		id, err := source.NextPendingEpoch(ctx, 0)
		require.NoError(t, err)
		epoch, err := source.Epoch(ctx, id)
		require.NoError(t, err)
		epochs = append(epochs, epoch)
	}

	synctest.Wait()
	time.Sleep(time.Hour)
	synctest.Wait()
	wantExtracted := []string{privateRaw, groupRaw}
	if coexist {
		wantExtracted = append(wantExtracted, telegramRaw)
	}
	require.ElementsMatch(t, wantExtracted, extracted)
	path := filepath.Join(dir, "memory", time.Now().Format(time.DateOnly)+".md")
	daily, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(daily), privateNote)
	assert.Contains(t, string(daily), groupNote)
	if coexist {
		assert.Contains(t, string(daily), telegramNote)
	}
	seen := make(map[int64]bool, len(epochs))
	for _, e := range epochs {
		assert.False(t, seen[e.ID], "epoch %d must be unique across chats and channels", e.ID)
		seen[e.ID] = true
		assert.Contains(t, string(daily), fmt.Sprintf("<!-- flashclaw-memory: epoch %d %d -->", e.ID, e.CurrentVersion))
	}
	assert.NotContains(t, string(daily), "feishu-epoch-v1")
	assert.NotContains(t, string(daily), privateRaw)
	assert.NotContains(t, string(daily), groupRaw)
	assert.NotContains(t, string(daily), telegramRaw)

	send("oc_observer", "om_observer", "read shared workspace notes", true)
	require.Equal(t, 3, replies)
	require.Len(t, feishuRequest, 2)
	assert.Contains(t, feishuRequest[0].Content, privateNote)
	assert.Contains(t, feishuRequest[0].Content, groupNote)
	for _, msg := range feishuRequest {
		assert.NotContains(t, msg.Content, privateRaw)
		assert.NotContains(t, msg.Content, groupRaw)
		assert.NotContains(t, msg.Content, telegramRaw)
	}

	load := worker.Context
	if !coexist {
		stop()
		require.NoDirExists(t, filepath.Join(dir, "data", "queue"))
		require.FileExists(t, pathDB)
		_, err := telegramSession().Reply(ctx, telegramRaw)
		require.NoError(t, err)
		load = func(ctx context.Context) string { return memory.ReadContext(ctx, dir, "", logger) }
	}
	_, err = telegramSession().Reply(conversation.WithWorkspaceMemory(ctx, load), "read shared workspace notes")
	require.NoError(t, err)
	require.Len(t, telegramRequest, 4)
	assert.Equal(t, feishuRequest[0].Content, telegramRequest[0].Content)
	assert.Equal(t, telegramRaw, telegramRequest[1].Content)
	for _, msg := range telegramRequest {
		assert.NotContains(t, msg.Content, privateRaw)
		assert.NotContains(t, msg.Content, groupRaw)
	}
}
