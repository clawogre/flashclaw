package feishu

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/chatcommands"
)

func TestLeadingCompactFreezesOriginalSuffix(t *testing.T) {
	l := &lane{waiting: []laneWork{{message: incoming{id: "a", text: "first", privateAuthorized: true}}, {message: incoming{id: "b", text: "second", privateAuthorized: true}}}}
	q := &inbox{pending: 3}
	work, batch := q.foldCompact(feishuScope{}, l, laneWork{message: incoming{id: "compact", command: chatcommands.Compact}})
	require.Equal(t, "a", work.message.id)
	require.NotNil(t, batch)
	l.waiting = append(l.waiting, laneWork{message: incoming{id: "late"}})
	require.Len(t, *batch, 1)
	assert.Equal(t, "b", (*batch)[0].id)
	assert.Equal(t, []string{"compact", "b"}, l.consumed)
	assert.Equal(t, 1, q.pending)
	assert.Equal(t, "late", l.pop().message.id)
}
