package inboundfiles

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScopedDownloadLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := New(ctx)
	defer func() { s.Stop(); s.Wait() }()
	reading, finish := make(chan struct{}), make(chan struct{})
	f := s.Start(func(ctx context.Context) (string, error) {
		_, err := io.Copy(io.Discard, Count(ctx, strings.NewReader("abc"), 6))
		close(reading)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-finish:
			return "/staged/file", err
		}
	})
	<-reading
	id := f.Reference().ID
	require.NotEmpty(t, id)
	st, err := s.Query(id)
	require.NoError(t, err)
	assert.Equal(t, "downloading", st.State)
	assert.EqualValues(t, 3, st.Bytes)
	assert.EqualValues(t, 6, st.Total)
	other := New(ctx)
	defer other.Stop()
	_, err = other.Query(id)
	assert.Error(t, err)
	bad := s.Start(func(context.Context) (string, error) { return "", errors.New("private upstream response") })
	badID := bad.Reference().ID
	st, err = s.Query(badID)
	require.NoError(t, err)
	assert.Equal(t, "queued", st.State)
	close(finish)
	s.Wait()
	assert.Equal(t, Reference{Path: "/staged/file"}, f.Reference())
	assert.Equal(t, Reference{ID: badID}, bad.Reference())
	st, err = s.Query(badID)
	require.NoError(t, err)
	assert.Equal(t, "failed", st.State)
	assert.NotContains(t, st.Error, "private upstream response")
	s.Stop()
	_, err = s.Query(id)
	assert.Error(t, err)
}
