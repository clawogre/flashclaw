package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"flashclaw/internal/viking/vikingtest"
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
	"flashclaw/internal/storage/sqlite/storetest"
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
	summary := func(_ context.Context, _ sqlite.Scope, input string, ids []string) (string, error) {
		var payload struct {
			Turns []struct {
				User string
				New  bool
			}
		}
		if len(ids) != 0 {
			return "", errors.New("unexpected image in synthetic text-only pass")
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
			return `[{"type":"偏好","title":"` + privateNote + `","body":"","refs":[]}]`, nil
		case groupRaw:
			return `[{"type":"决定","title":"` + groupNote + `","body":"","refs":[]}]`, nil
		case telegramRaw:
			return `[{"type":"事实","title":"` + telegramNote + `","body":"","refs":[]}]`, nil
		default:
			return "", errors.New("unexpected synthetic source turn")
		}
	}

	store, channels := storetest.Open(t, dir)
	entries := new(vikingtest.Entries)
	worker, err := memory.Open(dir, entries, entries, summary, logger)
	require.NoError(t, err)
	telegramKey := conversation.Key{ChatID: 123}
	telegramIdentity := storetest.TelegramIdentity(telegramKey)
	platforms := 1
	if coexist {
		platforms++
	}
	channels.SetWorkspaceMemory(platforms)
	authorize := bot{cfg: cfg}
	channels.RegisterConnection("feishu", cfg.AppID, cfg.UserOpenID, authorize.authorizeIdentity)
	if coexist {
		channels.RegisterConnection(telegramIdentity.Channel, telegramIdentity.Connector, telegramIdentity.Principal,
			func(_ context.Context, identity sqlite.Identity) error {
				if identity != telegramIdentity {
					return sqlite.ErrNotFound
				}
				return nil
			})
	}
	require.NoError(t, channels.WaitForConnections(ctx))
	require.NoError(t, worker.ActivateWorkspaceMemory(ctx, store, "UTC", time.Now(), channels.WorkspaceScopes))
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
	b := bot{cfg: cfg, storage: channels, logger: logger, loadMemory: worker.Context,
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
	telegram := storetest.Bind(t, channels, telegramIdentity, telegramKey)
	telegramSession := func() *conversation.Session {
		return conversation.New(modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			telegramRequest = messages
			return "telegram fixture reply", nil
		}), telegram.History, telegramKey)
	}
	if coexist {
		_, err := telegramSession().Reply(conversation.WithWorkspaceMemory(ctx, worker.Context), telegramRaw)
		require.NoError(t, err)
	}
	send("oc_private", "om_private", privateRaw, false)
	send("oc_group", "om_group", groupRaw, true)
	require.Equal(t, 2, replies)

	synctest.Wait()
	time.Sleep(time.Hour)
	synctest.Wait()
	wantExtracted := []string{privateRaw, groupRaw}
	if coexist {
		wantExtracted = append(wantExtracted, telegramRaw)
	}
	require.ElementsMatch(t, wantExtracted, extracted)
	daily, err := entries.Existing(ctx, time.Now())
	require.NoError(t, err)
	assert.Contains(t, string(daily), privateNote)
	assert.Contains(t, string(daily), groupNote)
	if coexist {
		assert.Contains(t, string(daily), telegramNote)
	}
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
		_, err := telegramSession().Reply(ctx, telegramRaw)
		require.NoError(t, err)
		load = func(ctx context.Context) string { return memory.ReadContext(ctx, dir, entries, logger) }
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
