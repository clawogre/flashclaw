package telegram

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
