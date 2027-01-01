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
	"strconv"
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
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/vision"
)

func TestScopedPollingBindsAuthorizedNativeTopic(t *testing.T) {
	const chat, actor, botID int64 = -100123, 42, 101
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	store, err := storetest.OpenDatabase(ctx, filepath.Join(dir, sqlite.Filename))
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
		done <- runScopedFixture(ctx, "101:test", []int64{chat}, actor, model, sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root}), zap.NewNop(), dir, "", bot.WithServerURL(server.URL))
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
	assert.JSONEq(t, `{"native_reply_id":"10","telegram_reply":{"Text":"first"},"authored":{"message_id":"12","text":"second"}}`, string(history[1].Steps[0].Metadata))
	key.ThreadID = 8
	_, err = store.Lookup(ctx, topicIdentity(botID, actor, key), authorize)
	assert.ErrorIs(t, err, sqlite.ErrNotFound)
}

func TestScopedTelegramRestoresOrderedMediaFromAnyMember(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := storetest.OpenDatabase(ctx, filepath.Join(dir, sqlite.Filename))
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
	defer scoped.Close()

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
	defer foreign.Close()
	media = &mediaTransport{images: foreign.Images, groups: scopedMediaGroups{session: foreign, userID: owner}}
	_, err = media.restoreGroup(ctx, other, mediaGroupReply{group.ID, "photo", members[0].MessageID, owner})
	assert.ErrorIs(t, err, errMediaGroupUnavailable)
	_, err = foreign.Images.Get(ctx, members[0].Reference)
	assert.ErrorIs(t, err, vision.ErrImageNotFound)
}

func TestScopedVoiceRegistersOnlyInOriginalTopic(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := storetest.OpenDatabase(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	side := filepath.Join(dir, sqlite.Filename+".media")
	require.NoError(t, os.Mkdir(side, 0700))
	legacyRoot, err := os.OpenRoot(side)
	require.NoError(t, err)
	defer legacyRoot.Close()
	channels := sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: legacyRoot})
	key := conversation.Key{ChatID: -123, ThreadID: 7}
	allowed := map[int64]bool{key.ChatID: true}
	identity := topicIdentity(101, 42, key)
	scope, err := store.Resolve(ctx, identity, nil, authorizeTopics(101, 42, allowed))
	require.NoError(t, err)
	legacyDir := strconv.FormatInt(scope.ID(), 10)
	const ref = "media/inbound/LEGACY_RANDOM_DIRECTORY/voice.ogg"
	path := filepath.Join(side, legacyDir, filepath.FromSlash(ref))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte("synthetic voice bytes"), 0600))
	session, err := bindTopic(ctx, channels, 101, 42, allowed, key, nil, nil)
	require.NoError(t, err)
	defer session.Close()
	require.NoError(t, session.SaveMedia(ctx, nil, []sqlite.MediaPart{
		{MessageKey: "10", Kind: "voice", FileRef: new(ref)},
	}))
	groups := scopedMediaGroups{session: session, userID: 42}
	got, err := groups.receiveAttachment(ctx, nil, &mediaTransport{dataDir: session.DataDirectory()}, key,
		incoming{messageID: 10, mediaSenderID: 42, attachment: &attachment{kind: "voice"}})
	require.NoError(t, err)
	assert.Contains(t, got, `"type":"voice"`)
	assert.Contains(t, got, path)

	key.ThreadID++
	other, err := bindTopic(ctx, channels, 101, 42, allowed, key, nil, nil)
	require.NoError(t, err)
	defer other.Close()
	_, parts, err := other.MediaBundle(ctx, "10", "")
	require.NoError(t, err)
	assert.Empty(t, parts)
	assert.ErrorIs(t, other.CheckAttachment(ctx, "10", 0), sqlite.ErrNotFound)
	entries, err := os.ReadDir(side)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestScopedPollingResumesSameBotAndTopic(t *testing.T) {
	t.Run("private", func(t *testing.T) {
		checkScopedPollingRestart(t, conversation.Key{ChatID: 42})
	})
	t.Run("group topic", func(t *testing.T) {
		checkScopedPollingRestart(t, conversation.Key{ChatID: -123, ThreadID: 7})
	})
}

func checkScopedPollingRestart(t *testing.T, key conversation.Key) {
	const actor, botID int64 = 42, 101
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	logDir := filepath.Join(dir, "log")
	daily, err := servicelog.Open(ctx, logDir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer daily.Close()
	ctx = servicelog.WithLogger(ctx, daily.Logger())
	path := filepath.Join(dir, sqlite.Filename)
	store, err := storetest.OpenDatabase(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	channels := sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root})
	other := conversation.Key{ChatID: -124, ThreadID: 8}
	allowed := map[int64]bool{key.ChatID: true, other.ChatID: true}
	for _, tc := range []struct {
		key  conversation.Key
		text string
	}{{key, "same-topic history"}, {other, "other-topic history"}} {
		session, err := bindTopic(ctx, channels, botID, actor, allowed, tc.key, nil, nil)
		require.NoError(t, err)
		id, err := session.History.BeginTurn(ctx, tc.key, tc.text)
		require.NoError(t, err)
		require.NoError(t, session.History.FinishTurn(ctx, tc.key, id, "saved answer"))
		require.NoError(t, session.Close())
	}

	identity := topicIdentity(botID, actor, key)
	foreign := topicIdentity(botID+1, actor, other)
	authorize := authorizeTopics(botID, actor, allowed)
	progress := conversation.RecoveryProgress{}
	if key.ThreadID != 0 {
		progress = conversation.RecoveryProgress{MessageID: "321", Text: "existing shutdown notice"}
	}
	require.NoError(t, channels.RestartRecovery(identity, authorize).Save(ctx, progress))
	require.NoError(t, channels.RestartRecovery(foreign, authorizeTopics(botID+1, actor, allowed)).Save(ctx, conversation.RecoveryProgress{}))
	legacy := path + ".telegram-recovery.101"
	require.NoError(t, os.Mkdir(legacy, 0700))
	legacyMarker := filepath.Join(legacy, "42_-124_8.json")
	require.NoError(t, os.WriteFile(legacyMarker, []byte(`{"MessageID":321,"Text":"legacy marker"}`), 0600))
	requests := make(chan []conversation.Message, 4)
	model := modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
		requests <- messages
		return "fixture restart reply", nil
	})
	answered := make(chan struct{}, 4)
	noticeMethods := make(chan string, 4)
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
			} else if key.ThreadID != 0 {
				assert.Equal(t, fmt.Sprint(key.ThreadID), r.FormValue("message_thread_id"))
			} else {
				assert.Empty(t, r.FormValue("message_thread_id"))
			}
			assert.Equal(t, fmt.Sprint(key.ChatID), r.FormValue("chat_id"))
			respond(map[string]any{"message_id": 321, "message_thread_id": key.ThreadID, "chat": map[string]int64{"id": key.ChatID}})
			if r.URL.Path == "/bot101:test/sendRichMessage" && !isProgressRich(r.FormValue("rich_message")) {
				answered <- struct{}{}
			} else {
				markdown := testProgressMarkdown(t, r.MultipartForm.Value)
				if key.ThreadID != 0 {
					assert.Contains(t, markdown, "> existing shutdown notice  \n")
				}
				assert.Regexp(t, "> `[0-9:]{8}` "+restartProgressLine+"$", markdown)
				noticeMethods <- filepath.Base(r.URL.Path)
			}
		default:
			t.Errorf("unexpected fixture request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	done := make(chan error, 1)
	go func() {
		done <- runScopedFixture(ctx, "101:test", []int64{key.ChatID, other.ChatID}, actor, model, channels, zap.NewNop(), dir, "", bot.WithServerURL(server.URL))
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
	require.Len(t, noticeMethods, 1)
	if key.ThreadID == 0 {
		assert.Equal(t, "sendRichMessage", <-noticeMethods)
	} else {
		assert.Equal(t, "editMessageText", <-noticeMethods)
	}
	remaining, err := channels.RestartCandidates(ctx, identity, authorize)
	require.NoError(t, err)
	assert.Empty(t, remaining)
	remaining, err = channels.RestartCandidates(ctx, foreign, authorizeTopics(botID+1, actor, allowed))
	require.NoError(t, err)
	assert.Equal(t, []sqlite.Identity{foreign}, remaining)
	assert.FileExists(t, legacyMarker)
	assert.NoDirExists(t, path+".telegram-recovery")
	paths, err := filepath.Glob(filepath.Join(logDir, "*.log"))
	require.NoError(t, err)
	var steps []string
	for _, logPath := range paths {
		data, err := os.ReadFile(logPath)
		require.NoError(t, err)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] != "restart recovery" {
				continue
			}
			assert.Equal(t, "telegram", row["channel"])
			assert.Equal(t, identity.Chat, row["chat_id"])
			assert.Equal(t, identity.Thread, row["thread_id"])
			steps = append(steps, fmt.Sprintf("%s:%s", row["stage"], row["outcome"]))
			if row["stage"] == "restart_notice" {
				assert.Equal(t, "321", row["message_id"])
			}
			if row["stage"] == "resume_turn" {
				assert.NotEmpty(t, row["resume_turn_id"])
			}
		}
	}
	assert.Equal(t, []string{"claim:claimed", "restart_notice:acknowledged", "resume_dispatch:dispatched", "resume_turn:started"}, steps)
}
