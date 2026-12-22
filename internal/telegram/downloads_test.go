package telegram

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestAttachmentSnapshotAtDequeue(t *testing.T) {
	q := newTopicInbox()
	finish := make(chan struct{})
	unbind := q.bindDownloads(t.Context(), func(ctx context.Context, _ incoming) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-finish:
			return "/staged/report", nil
		}
	})
	defer unbind()
	file := incoming{messageID: 1, attachment: &attachment{kind: "document", caption: "看附件"}}
	require.True(t, q.enqueue(file))
	require.True(t, q.enqueue(incoming{messageID: 2, text: "以及附注"}))
	batch := q.drainFollowUps(nil)
	require.Len(t, batch, 2)
	ref := batch[0].download.Reference()
	require.NotEmpty(t, ref.ID)
	assert.Contains(t, batch[0].text, ref.ID)
	assert.Contains(t, batch[0].text, "看附件")
	assert.Equal(t, "以及附注", batch[1].text)
	<-q.arrived
	old := q.downloadScope(0)
	close(finish)
	old.Wait()
	assert.NotContains(t, batch[0].text, "/staged/report")
	s, err := old.Query(ref.ID)
	require.NoError(t, err)
	assert.Equal(t, "/staged/report", s.Path)
	select {
	case <-q.arrived:
		t.Fatal("attachment completion woke the model")
	default:
	}
	require.True(t, q.enqueue(incoming{command: commandNew}))
	_, err = old.Query(ref.ID)
	assert.Error(t, err)
}

func TestDocumentAlbumSnapshotsMembersWithoutWaitingForLastDownload(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const user = 42
	key := conversation.Key{ChatID: -3, ThreadID: 7}
	_, channels := storetest.Open(t, t.TempDir())
	lane := bindTestTopic(t, channels, user, key)
	b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
		if method != "getFile" {
			return nil, fmt.Errorf("unexpected method %s", method)
		}
		w := httptest.NewRecorder()
		telegramOK(w, models.File{FilePath: "documents/" + r.FormValue("file_id"), FileSize: 7})
		return w.Result(), nil
	})
	started, release := make(chan struct{}), make(chan struct{})
	media := newMediaTransport(t.TempDir(), &http.Client{Transport: finalReplyTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/slow") {
			close(started)
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-release:
			}
		}
		w := httptest.NewRecorder()
		_, _ = w.WriteString("fixture")
		return w.Result(), nil
	})})
	media.dataDir = lane.DataDirectory()
	groups := scopedMediaGroups{session: lane, userID: user}
	media.groups = groups
	q := newTopicInbox()
	q.lifetime = ctx
	journal := channels.PendingInbox(topicIdentity(contextTestBotID, user, key), authorizeTopics(contextTestBotID, user, map[int64]bool{key.ChatID: true}))
	q.journal = &journal
	// One member arrived while the topic was still binding; another while its
	// downloader was live. Their native order is not their completion order.
	member := func(id int, file string) incoming {
		return incoming{messageID: id, mediaSenderID: user, albumKind: "document", albumGroup: "docs", pendingNative: file, attachment: &attachment{kind: "document", id: file, fileName: file + ".pdf", caption: file}}
	}
	require.True(t, q.enqueue(member(23, "ready")))
	unbind := q.bindDownloads(ctx, func(ctx context.Context, in incoming) (string, error) {
		return groups.receiveAttachmentPath(ctx, b, media, key, in)
	})
	defer unbind()
	require.True(t, q.enqueue(member(21, "slow")))
	select {
	case <-ctx.Done():
		t.Fatal("last file did not start")
	case <-started:
	}
	require.True(t, q.enqueue(incoming{text: "following text"}))
	batch := q.drainFollowUps(nil)
	require.Len(t, batch, 2)
	assert.Equal(t, "following text", batch[1].text)
	album := batch[0]
	require.Len(t, album.album.members, 2)
	require.Equal(t, 21, album.album.members[0].messageID)
	slow, ready := album.album.members[0].fileRef, album.album.members[1].fileRef
	require.NotEmpty(t, slow.ID)
	require.NotEmpty(t, ready.Path)
	assert.Contains(t, album.text, slow.ID)
	assert.Contains(t, album.text, ready.Path)
	acked, receipts := conversation.WithPendingInputReceipts(ctx, journal.Acknowledge)
	album.includeReceipts(receipts)
	_, finish, err := conversation.DispatchModelRequest(conversation.InputTransport(acked))
	require.NoError(t, err)
	finish()
	rows, err := journal.Load(ctx)
	require.NoError(t, err)
	assert.Empty(t, rows)
	close(release)
	q.downloadScope(q.epoch()).Wait()
	status, err := q.downloadScope(q.epoch()).Query(slow.ID)
	require.NoError(t, err)
	require.Equal(t, "ready", status.State)
	assert.NotContains(t, album.text, status.Path, "the detached message must stay immutable")
	group, err := groups.LoadTelegramMediaGroup(ctx, key, user, "docs", 23)
	require.NoError(t, err)
	require.Len(t, group.Members, 2)
	assert.Equal(t, 21, group.Members[0].MessageID)
	assert.Equal(t, status.Path, group.Members[0].Reference)
	assert.Equal(t, ready.Path, group.Members[1].Reference)
}
