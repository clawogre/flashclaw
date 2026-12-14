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
	assert.Nil(t, album.authoredInput())
	m.Text, m.Entities = "```\nCreate report\n```", nil
	_, item, ok = route(m, -3, 1, 4, "", nil)
	require.True(t, ok)
	assert.Nil(t, item.authoredInput())
}
