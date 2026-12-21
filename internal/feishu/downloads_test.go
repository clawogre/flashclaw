package feishu

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/inboundfiles"
)

func TestFileReferenceOutlivesFeishuLane(t *testing.T) {
	done := make(chan struct{})
	seen := make(chan incoming, 1)
	q := newInbox(t.Context(), fixtureConfig, func(_ context.Context, in incoming) { seen <- in })
	defer q.close()
	q.downloads = make(map[feishuScope]*inboundfiles.Scope)
	q.fetchFile = func(ctx context.Context, _ feishuScope, _ incoming, _ int) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-done:
			return "/staged/file", nil
		}
	}
	in := incoming{id: "om_1", chat: "oc_test", privateAuthorized: true, fileBody: new(`{"file_name":"doc.pdf"}`)}
	require.NoError(t, q.submit(t.Context(), in))
	got := <-seen
	q.workers.Wait()
	require.NotNil(t, got.download)
	id := got.download.parts[0].Reference().ID
	require.NotEmpty(t, id)
	assert.Contains(t, got.modelText(), id)
	assert.Empty(t, q.lanes)
	scope := scopeFor(q.cfg, in)
	files := q.filesFor(scope)
	close(done)
	files.Wait()
	st, err := files.Query(id)
	require.NoError(t, err)
	assert.Equal(t, "/staged/file", st.Path)
	assert.NotContains(t, got.modelText(), st.Path)
	assert.Empty(t, seen)
}
