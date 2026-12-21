package telegram

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLeadingCompactFreezesOriginalSuffix(t *testing.T) {
	q := newTopicInbox()
	for _, in := range []incoming{{command: commandCompact}, {text: "first"}, {command: commandCompact}, {text: "second"}} {
		require.True(t, q.enqueue(in))
	}
	primary := q.foldCompact(q.next(), nil)
	require.Equal(t, "first", primary.text)
	require.NotNil(t, primary.compactBatch)
	require.True(t, q.enqueue(incoming{text: "late"}))
	tail := *primary.compactBatch
	require.Len(t, tail, 2)
	assert.Equal(t, "second", tail[1].text)
	assert.Equal(t, "late", q.next().text)
}
