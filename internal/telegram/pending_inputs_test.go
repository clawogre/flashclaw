package telegram

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestAlbumMembersJournaledBeforeHandoff(t *testing.T) {
	_, channels := storetest.Open(t, t.TempDir())
	key := conversation.Key{ChatID: -3, ThreadID: 7}
	identity := topicIdentity(100, 42, key)
	journal := channels.PendingInbox(identity, authorizeTopics(100, 42, map[int64]bool{-3: true}))
	q := newTopicInbox()
	q.lifetime = t.Context()
	q.journal = &journal
	for _, id := range []int{17, 18} {
		in := incoming{albumGroup: "group", albumKind: "photo", mediaSenderID: 42, messageID: id, pendingNative: strconv.Itoa(id)}
		require.True(t, q.enqueue(in))
	}
	item := q.next()
	require.NotNil(t, item.album)
	require.Len(t, item.album.members, 2)
	rows, err := journal.Load(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 2)
	ids := []int64{item.album.members[0].pendingID, item.album.members[1].pendingID}
	assert.Equal(t, []int64{rows[0].ID, rows[1].ID}, ids)
	require.NoError(t, journal.Acknowledge(t.Context(), ids))
	rows, err = journal.Load(t.Context())
	require.NoError(t, err)
	assert.Empty(t, rows)
}
