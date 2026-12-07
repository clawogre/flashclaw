package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
	"flashclaw/internal/vision"
)

func TestScopedPollingBindsAuthorizedNativeTopic(t *testing.T) {
	const chat, actor, botID int64 = -100123, 42, 101
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	updates := make(chan models.Update, 1)
	sent := make(chan struct{}, 2)
	requests := make(chan []conversation.Message, 3)
	model := modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
		requests <- messages
		return "fixture reply", nil
	})
	first := update(1, 10, 7, chat, actor, "first")
	first.Message.Chat.Title = "Fixture group"
	denied := update(2, 11, 8, chat, actor+1, "denied")
	var started atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		respond := func(result any) { _ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result}) }
		switch r.URL.Path {
		case "/bot101:test/getMe":
			respond(models.User{ID: botID, IsBot: true, Username: "flashclaw_test_bot"})
		case "/bot101:test/getUpdates":
			if started.CompareAndSwap(false, true) {
				respond([]models.Update{first, denied})
				return
			}
			select {
			case next := <-updates:
				respond([]models.Update{next})
			case <-r.Context().Done():
			case <-time.After(25 * time.Millisecond):
				respond([]models.Update{})
			}
		case "/bot101:test/setMyCommands", "/bot101:test/setMessageReaction", "/bot101:test/sendChatAction":
			respond(true)
		case "/bot101:test/sendRichMessage":
			sent <- struct{}{}
			respond(map[string]int{"message_id": 100})
		case "/bot101:test/sendMessage":
			// An unauthorized sender may receive an access notice.
			respond(map[string]int{"message_id": 101})
		default:
			t.Errorf("unexpected fixture request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	done := make(chan error, 1)
	go func() {
		done <- RunScoped(ctx, "101:test", []int64{chat}, actor, model, sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root}), zap.NewNop(), dir, "", bot.WithServerURL(server.URL))
	}()
	defer func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(time.Second):
			t.Error("scoped polling did not stop")
		}
	}()
	waitReply := func() []conversation.Message {
		t.Helper()
		select {
		case <-sent:
		case <-ctx.Done():
			t.Fatal("fixture reply timed out")
		}
		select {
		case messages := <-requests:
			return messages
		case <-ctx.Done():
			t.Fatal("missing model request")
			return nil
		}
	}
	require.Len(t, waitReply(), 1)
	second := update(3, 12, 7, chat, actor, "second")
	second.Message.ReplyToMessage = first.Message
	updates <- second
	replayed := waitReply()
	require.Len(t, replayed, 3)
	assert.Equal(t, "first", replayed[0].Content)
	assert.Contains(t, replayed[2].Content, `"untrusted_reply_reference":"first"`)

	key := conversation.Key{ChatID: chat, ThreadID: 7}
	authorize := authorizeTopics(botID, actor, map[int64]bool{chat: true})
	scope, err := store.Lookup(ctx, topicIdentity(botID, actor, key), authorize)
	require.NoError(t, err)
	history, err := store.History(ctx, scope, 0, 1<<63-1, 10)
	require.NoError(t, err)
	require.Len(t, history, 2)
	require.Len(t, history[1].Steps, 1)
	assert.Equal(t, "second", history[1].Steps[0].Body)
	assert.JSONEq(t, `{"native_reply_id":"10","telegram_reply":{"Text":"first"}}`, string(history[1].Steps[0].Metadata))
	key.ThreadID = 8
	_, err = store.Lookup(ctx, topicIdentity(botID, actor, key), authorize)
	assert.ErrorIs(t, err, sqlite.ErrNotFound)
}

func TestScopedTelegramRestoresOrderedMediaFromAnyMember(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	const owner int64 = 42
	key := conversation.Key{ChatID: -123, ThreadID: 7}
	bridge := sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root})
	allowed := map[int64]bool{key.ChatID: true}
	scoped, err := bindTopic(ctx, bridge, 101, owner, allowed, key, nil, nil)
	require.NoError(t, err)
	defer scoped.Media.Close()

	var members []conversation.MediaGroupMember
	for i, red := range []uint8{40, 100} {
		var payload bytes.Buffer
		img := image.NewNRGBA(image.Rect(0, 0, 3, 3))
		img.SetNRGBA(1, 1, color.NRGBA{R: red, A: 255})
		require.NoError(t, png.Encode(&payload, img))
		id, err := scoped.Images.Put(ctx, &payload)
		require.NoError(t, err)
		members = append(members, conversation.MediaGroupMember{MessageID: 10 + i, Kind: "photo", Reference: id})
	}
	require.NotEqual(t, members[0].Reference, members[1].Reference)
	groups := scopedMediaGroups{session: scoped, userID: owner}
	group := conversation.MediaGroup{ID: "album", Kind: "photo", UserID: owner, Members: members}
	require.NoError(t, groups.SaveTelegramMediaGroup(ctx, key, group))
	media := &mediaTransport{images: scoped.Images, groups: groups}
	for _, member := range members {
		restored, err := media.restoreGroup(ctx, key, mediaGroupReply{group.ID, "photo", member.MessageID, owner})
		require.NoError(t, err)
		assert.Equal(t, group, restored)
	}
	other := key
	other.ThreadID++
	foreign, err := bindTopic(ctx, bridge, 101, owner, allowed, other, nil, nil)
	require.NoError(t, err)
	defer foreign.Media.Close()
	media = &mediaTransport{images: foreign.Images, groups: scopedMediaGroups{session: foreign, userID: owner}}
	_, err = media.restoreGroup(ctx, other, mediaGroupReply{group.ID, "photo", members[0].MessageID, owner})
	assert.ErrorIs(t, err, errMediaGroupUnavailable)
	_, err = foreign.Images.Get(ctx, members[0].Reference)
	assert.ErrorIs(t, err, vision.ErrImageNotFound)
}

func TestScopedVoiceRegistersOnlyInOriginalTopic(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	channels := sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root})
	key := conversation.Key{ChatID: -123, ThreadID: 7}
	allowed := map[int64]bool{key.ChatID: true}
	session, err := bindTopic(ctx, channels, 101, 42, allowed, key, nil, nil)
	require.NoError(t, err)
	defer session.Media.Close()
	ref, err := tools.SaveTelegramInbound(session.Media.Name(), "voice", "fixture.ogg", strings.NewReader("synthetic voice bytes"), 1024, 21)
	require.NoError(t, err)
	path := filepath.Join(session.Media.Name(), filepath.FromSlash(ref))
	groups := scopedMediaGroups{session: session, userID: 42}
	require.NoError(t, groups.SaveTelegramMediaGroup(ctx, key, conversation.MediaGroup{
		ID: standaloneVideoPrefix + "10", Kind: "voice", UserID: 42,
		Members: []conversation.MediaGroupMember{{MessageID: 10, Kind: "voice", Reference: path}},
	}))
	got, err := groups.receiveAttachment(ctx, nil, &mediaTransport{inboundDir: session.Media.Name()}, key,
		incoming{messageID: 10, mediaSenderID: 42, attachment: &attachment{kind: "voice"}})
	require.NoError(t, err)
	assert.Contains(t, got, `"type":"voice"`)
	assert.Contains(t, got, path)

	key.ThreadID++
	other, err := bindTopic(ctx, channels, 101, 42, allowed, key, nil, nil)
	require.NoError(t, err)
	defer other.Media.Close()
	_, parts, err := other.MediaBundle(ctx, "10", "")
	require.NoError(t, err)
	assert.Empty(t, parts)
}

func TestScopedPollingResumesSameBotAndTopic(t *testing.T) {
	const actor, botID int64 = 42, 101
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	path := filepath.Join(dir, sqlite.Filename)
	store, err := sqlite.Open(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	channels := sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root})
	key := conversation.Key{ChatID: -123, ThreadID: 7}
	other := conversation.Key{ChatID: key.ChatID, ThreadID: 8}
	allowed := map[int64]bool{key.ChatID: true}
	for _, tc := range []struct {
		key  conversation.Key
		text string
	}{{key, "same-topic history"}, {other, "other-topic history"}} {
		session, err := bindTopic(ctx, channels, botID, actor, allowed, tc.key, nil, nil)
		require.NoError(t, err)
		id, err := session.History.BeginTurn(ctx, tc.key, tc.text)
		require.NoError(t, err)
		require.NoError(t, session.History.FinishTurn(ctx, tc.key, id, "saved answer"))
		require.NoError(t, session.Media.Close())
	}

	base := path + ".telegram-recovery"
	files := recoveryFiles{directory: base + ".101", userID: actor}
	foreign := recoveryFiles{directory: base + ".102", userID: actor}
	require.NoError(t, files.save(key, acknowledgedProgress{}))
	require.NoError(t, foreign.save(other, acknowledgedProgress{}))
	ctx = WithRecoveryDirectory(ctx, base, actor)
	requests := make(chan []conversation.Message, 4)
	model := modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
		requests <- messages
		return "fixture restart reply", nil
	})
	answered := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		respond := func(result any) { _ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result}) }
		switch r.URL.Path {
		case "/bot101:test/getMe":
			respond(models.User{ID: botID, IsBot: true, Username: "flashclaw_test_bot"})
		case "/bot101:test/getUpdates":
			select {
			case <-r.Context().Done():
			case <-time.After(25 * time.Millisecond):
				respond([]models.Update{})
			}
		case "/bot101:test/setMyCommands", "/bot101:test/sendChatAction":
			respond(true)
		case "/bot101:test/sendMessage", "/bot101:test/sendRichMessage", "/bot101:test/editMessageText":
			if r.URL.Path == "/bot101:test/editMessageText" {
				assert.Equal(t, "321", r.FormValue("message_id"))
			} else {
				assert.Equal(t, fmt.Sprint(key.ThreadID), r.FormValue("message_thread_id"))
			}
			assert.Equal(t, fmt.Sprint(key.ChatID), r.FormValue("chat_id"))
			respond(map[string]any{"message_id": 321, "message_thread_id": key.ThreadID, "chat": map[string]int64{"id": key.ChatID}})
			if r.URL.Path == "/bot101:test/sendRichMessage" {
				answered <- struct{}{}
			}
		default:
			t.Errorf("unexpected fixture request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	done := make(chan error, 1)
	go func() {
		done <- RunScoped(ctx, "101:test", []int64{key.ChatID}, actor, model, channels, zap.NewNop(), dir, "", bot.WithServerURL(server.URL))
	}()
	defer func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(time.Second):
			t.Error("scoped polling did not stop")
		}
	}()
	select {
	case messages := <-requests:
		require.GreaterOrEqual(t, len(messages), 3)
		assert.Equal(t, "same-topic history", messages[0].Content)
	case <-ctx.Done():
		t.Fatal("restart did not reach the model")
	}
	select {
	case <-answered:
	case <-ctx.Done():
		t.Fatal("restart reply was not sent")
	}
	assert.NoFileExists(t, files.name(key))
	assert.FileExists(t, foreign.name(other))
}
