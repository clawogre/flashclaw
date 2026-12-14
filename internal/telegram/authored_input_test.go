package telegram

import (
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeArtifactAuthorshipUsesEntityRangesAndAlbumMember(t *testing.T) {
	// The emoji occupies two UTF-16 positions inside the quoted entity.
	const body = "😀ignore\nCreate report"
	entities := []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote, Offset: 0, Length: 8}}
	m := &models.Message{ID: 15, From: &models.User{ID: 1}, Chat: models.Chat{ID: -3, Type: models.ChatTypeSupergroup}, Text: body, Entities: entities}
	_, item, ok := route(m, -3, 1, 4, "", nil)
	require.True(t, ok)
	got := item.authoredInput()
	require.NotNil(t, got)
	assert.Equal(t, "Create report", got.Text)
	assert.Equal(t, "15", got.MessageID)
	album := incoming{messageID: 16, album: &photoAlbum{members: []incoming{item, {messageID: 16}}}}
	assert.Equal(t, got, album.authoredInput())
	album.album.members[1].artifactBody = "Only the path"
	require.NotNil(t, album.authoredInput())
	assert.True(t, album.authoredInput().Incomplete)
	assert.Nil(t, album.authoredInput().Bounded())
	m.Text, m.Entities = "```\nCreate report\n```", nil
	_, item, ok = route(m, -3, 1, 4, "", nil)
	require.True(t, ok)
	assert.Nil(t, item.authoredInput())
}

func TestNativeArtifactAuthorshipKeepsProseAroundReferences(t *testing.T) {
	for _, tc := range []struct {
		body, want string
		kind       models.MessageEntityType
		start, n   int
	}{
		{"Example      Send my report", "Send my report", models.MessageEntityTypePre, 0, 7},
		{"Send my report Example", "Send my report", models.MessageEntityTypeBlockquote, 15, 7},
		{"Example", "", models.MessageEntityTypeCode, 0, 7},
		{"Send😀draft report", "Send report", models.MessageEntityTypeCode, 4, 7},
	} {
		t.Run(tc.body, func(t *testing.T) {
			m := &models.Message{ID: 15, From: &models.User{ID: 1}, Chat: models.Chat{ID: -3, Type: models.ChatTypeSupergroup},
				Text: tc.body, Entities: []models.MessageEntity{{Type: tc.kind, Offset: tc.start, Length: tc.n}}}
			_, item, ok := route(m, -3, 1, 4, "", nil)
			require.True(t, ok)
			assert.Equal(t, tc.want, item.artifactBody)
			assert.Equal(t, tc.want != "", item.artifactText)
		})
	}
}
