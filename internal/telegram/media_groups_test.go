package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestDocumentGroupRestoreAcrossStoreReopen(t *testing.T) {
	for _, separate := range []bool{false, true} {
		name := "workspace"
		if separate {
			name = "separate data"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			media := newMediaTransport(t.TempDir(), nil)
			if separate {
				media.dataDir = t.TempDir()
			}
			dir := media.mediaRoot()
			key := conversation.Key{ChatID: -34, ThreadID: 56}
			group := conversation.MediaGroup{ID: "documents", Kind: "document", UserID: 11}
			database, err := storetest.OpenDatabase(ctx, filepath.Join(dir, sqlite.Filename))
			require.NoError(t, err)
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, root.Close()) })
			previous := bindTestTopic(t, sqlite.NewChannels(database, sqlite.MediaRoots{Images: root, Attachments: root}), group.UserID, key)
			for i, name := range []string{"a.pdf", "b.png"} {
				ref, err := tools.SaveTelegramInbound(previous.DataDirectory(), time.Now(), "document", name, "", strings.NewReader("fixture"), 100, 7, nil, nil)
				require.NoError(t, err)
				ref = filepath.Join(previous.DataDirectory(), filepath.FromSlash(ref))
				group.Members = append(group.Members, conversation.MediaGroupMember{MessageID: 20 + i, Reference: ref})
			}
			groups := scopedMediaGroups{session: previous, userID: group.UserID}
			require.NoError(t, groups.SaveTelegramMediaGroup(ctx, key, group))
			require.NoError(t, database.Close())

			_, channels := storetest.Open(t, dir)
			current := bindTestTopic(t, channels, group.UserID, key)
			media.dataDir = current.DataDirectory()
			media.groups = scopedMediaGroups{session: current, userID: group.UserID}
			reply := mediaGroupReply{kind: "document", userID: 11, messageID: 21}
			got, err := media.restoreGroup(ctx, key, reply)
			body := documentGroupText(got, nil, "Compare these")
			if err != nil || got.ID != group.ID || len(got.Members) != 2 || !strings.Contains(body, "Compare these") ||
				!strings.Contains(body, "a.pdf") || strings.Index(body, "a.pdf") >= strings.Index(body, "b.png") {
				t.Fatalf("wrong restored document group: %q, %v", body, err)
			}
			reply.groupID = group.ID
			if _, err := media.restoreGroup(ctx, conversation.Key{ChatID: key.ChatID, ThreadID: key.ThreadID + 1}, reply); !errors.Is(err, errMediaGroupUnavailable) {
				t.Fatalf("cross-topic restoration: %v", err)
			}
			require.NoError(t, os.Remove(group.Members[0].Reference))
			if _, err := media.restoreGroup(ctx, key, reply); !errors.Is(err, errMediaGroupUnavailable) {
				t.Fatalf("missing staged member did not fail the whole group: %v", err)
			}
		})
	}
}

func TestDocumentGroupStagesAndRestoresThroughTelegramTurn(t *testing.T) {
	ctx := t.Context()
	downloads, lookups, replies, failures, calls := 0, 0, 0, 0, 0
	var failureText string
	b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch method {
		case "getFile":
			lookups++
			telegramOK(w, models.File{FilePath: "documents/fixture", FileSize: 7})
		case "setMessageReaction", "sendChatAction":
			telegramOK(w, true)
		case "sendRichMessage":
			replies++
			telegramOK(w, models.Message{ID: 70})
		case "sendMessage":
			failures++
			failureText = r.FormValue("text")
			telegramOK(w, models.Message{ID: 71})
		default:
			return nil, fmt.Errorf("unexpected method %s", method)
		}
		return w.Result(), nil
	})
	client := &http.Client{Transport: finalReplyTransport(func(*http.Request) (*http.Response, error) {
		downloads++
		w := httptest.NewRecorder()
		if downloads == 4 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.WriteString("private upstream fixture")
		} else {
			_, _ = w.WriteString("fixture")
		}
		return w.Result(), nil
	})}
	media := newMediaTransport(t.TempDir(), client)
	const user, chat, topic = 11, -34, 56
	key := conversation.Key{ChatID: chat, ThreadID: topic}
	_, channels := storetest.Open(t, media.workspace)
	scoped := bindTestTopic(t, channels, user, key)
	history := scoped.History
	media.dataDir = scoped.DataDirectory()
	media.groups = scopedMediaGroups{session: scoped, userID: user}
	queue := newTopicInbox()
	now := time.Now()
	var target *models.Message
	for _, i := range []int{1, 0} {
		msg := update(int64(i+1), 20+i, topic, chat, user, "").Message
		msg.MediaGroupID = "document-fixture"
		msg.Document = &models.Document{FileID: fmt.Sprint(i), FileName: []string{"a.pdf", "b.png"}[i]}
		msg.Caption = []string{"First caption", "Forwarded caption"}[i]
		if i == 1 {
			msg.ForwardOrigin = &models.MessageOrigin{}
			target = msg
		}
		k, item, ok := route(msg, chat, user, 100, "", nil)
		if !ok || k != key || queue.admit(item, now.Add(-time.Second)) != inboxAccepted {
			t.Fatal("document rejected")
		}
	}
	provider := modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
		calls++
		images, err := conversation.TakeModelImages(ctx, messages)
		last := messages[len(messages)-1].Content
		if err != nil || len(images) != 0 || !strings.Contains(last, "a.pdf") || strings.Index(last, "a.pdf") >= strings.Index(last, "b.png") {
			t.Error("model didn't receive ordered document metadata only")
		}
		if calls == 1 && (!strings.Contains(last, "First caption") || !strings.Contains(last, "Forwarded document caption (reference data)")) {
			t.Error("document caption provenance lost")
		}
		return "Document answer", nil
	})
	session := conversation.New(provider, history, key)
	serveTurn(ctx, b, key, session, queue, queue.pop(), zap.NewNop(), media, nil)
	_, rows := loadContextTestTurns(t, history, key)
	if len(rows) != 1 || len(rows[0].ImageIDs) != 0 || !strings.Contains(rows[0].User, "a.pdf") {
		t.Fatal("document group did not persist as one metadata turn")
	}
	msg := update(3, 30, topic, chat, user, "Compare these").Message
	msg.ReplyToMessage = target
	_, item, ok := route(msg, chat, user, 100, "", nil)
	if !ok || item.groupReply == nil {
		t.Fatal("reply to authorized forwarded document did not resolve")
	}
	serveTurn(ctx, b, key, session, queue, item, zap.NewNop(), media, nil)
	msg.ForwardOrigin = &models.MessageOrigin{}
	if _, forwarded, _ := route(msg, chat, user, 100, "", nil); forwarded.groupReply != nil {
		t.Fatal("forwarded reply triggered group restoration")
	}
	group, err := media.restoreGroup(ctx, key, *item.groupReply)
	if err != nil || len(group.Members) != 2 {
		t.Fatalf("could not get staged group: %v", err)
	}
	require.NoError(t, os.Remove(group.Members[0].Reference))
	serveTurn(ctx, b, key, session, queue, item, zap.NewNop(), media, nil)
	if calls != 2 || replies != 2 || failures != 1 || downloads != 2 || lookups != 2 {
		t.Fatalf("unexpected calls=%d replies=%d failures=%d downloads=%d lookups=%d", calls, replies, failures, downloads, lookups)
	}
	const failedGroup = "second-document-fails"
	for i := range 2 {
		msg := update(int64(10+i), 40+i, topic, chat, user, "").Message
		msg.MediaGroupID = failedGroup
		msg.Document = &models.Document{FileID: fmt.Sprint(i), FileName: "failure.pdf"}
		_, member, ok := route(msg, chat, user, 100, "", nil)
		if !ok || queue.admit(member, now.Add(-time.Second)) != inboxAccepted {
			t.Fatal("failure fixture did not group")
		}
	}
	serveTurn(ctx, b, key, session, queue, queue.pop(), zap.NewNop(), media, nil)
	saved, err := media.groups.LoadTelegramMediaGroup(ctx, key, user, failedGroup, 0)
	_, rows = loadContextTestTurns(t, history, key)
	if err != nil || saved.ID != "" || len(rows) != 2 || calls != 2 || replies != 2 ||
		failures != 2 || downloads != 4 || lookups != 4 ||
		!strings.Contains(failureText, "telegram_media_group_unavailable") ||
		strings.Contains(failureText, "private upstream fixture") {
		t.Fatalf("partial group admission: saved=%t turns=%d calls=%d replies=%d errors=%d downloads=%d lookups=%d response=%q err=%v",
			saved.ID != "", len(rows), calls, replies, failures, downloads, lookups, failureText, err)
	}

}

func TestDocumentAlbumDeliveryUsesOnlyAuthoredStagedCaptions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		quoted bool
	}{
		{name: "request on later member"},
		{name: "reference only on later member", quoted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const user, chat, topic = 11, -34, 56
			const caption = "Create and send my report here"
			key := conversation.Key{ChatID: chat, ThreadID: topic}
			media := newMediaTransport(t.TempDir(), nil)
			// A generated workspace file is not under the legacy media/outbound
			// path, which resolves in the separate channel data directory.
			require.NoError(t, os.WriteFile(filepath.Join(media.workspace, "report.txt"), []byte("made for this task"), 0600))
			media.http = &http.Client{Transport: finalReplyTransport(func(*http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				_, _ = w.WriteString("fixture")
				return w.Result(), nil
			})}
			_, channels := storetest.Open(t, t.TempDir())
			scoped := bindTestTopic(t, channels, user, key)
			media.dataDir = scoped.DataDirectory()
			media.groups = scopedMediaGroups{session: scoped, userID: user}
			queue := newTopicInbox()
			now := time.Now().Add(-time.Second)
			for i := range 2 {
				msg := update(int64(i+1), 20+i, topic, chat, user, "").Message
				msg.MediaGroupID = "caption-fixture"
				msg.Document = &models.Document{FileID: fmt.Sprint(i), FileName: fmt.Sprintf("fixture%d.txt", i)}
				if i == 1 {
					msg.Caption = caption
					if tc.quoted {
						msg.CaptionEntities = []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote, Length: utf16Units(caption)}}
					}
				}
				_, item, ok := route(msg, chat, user, 100, "", nil)
				require.True(t, ok)
				require.Equal(t, inboxAccepted, queue.admit(item, now))
			}
			uploads := 0
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch method {
				case "getFile":
					telegramOK(w, models.File{FilePath: "documents/fixture", FileSize: 7})
					return w.Result(), nil
				case "setMessageReaction", "sendChatAction":
					telegramOK(w, true)
					return w.Result(), nil
				case "sendDocument":
					uploads++
					checkAttachmentTopic(t, method, r, key)
					require.Equal(t, attachmentTestFile{"report.txt", "made for this task"}, testMultipartFile(t, r, "document"))
				}
				telegramOK(w, models.Message{ID: 70})
				return w.Result(), nil
			})
			calls := 0
			provider := modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				calls++
				body := messages[len(messages)-1].Content
				require.Contains(t, body, caption)
				if tc.quoted {
					require.Contains(t, body, `"caption_source":"reference_only"`)
					require.NotContains(t, body, `"caption_source":"current_user"`)
				} else {
					require.Contains(t, body, `"caption_source":"current_user"`)
				}
				return conversation.FilterFinalReply(ctx, "Done\n\n"+testAttachmentMarker("document", "report.txt", "")), nil
			})
			serveTurn(t.Context(), b, key, conversation.New(provider, scoped.History, key), queue, queue.pop(), zap.NewNop(), media, nil)
			require.Equal(t, 1, calls)
			if tc.quoted {
				require.Zero(t, uploads)
			} else {
				require.Equal(t, 1, uploads)
			}
		})
	}
}
