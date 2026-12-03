package diskfifo

import (
	"context"
	"testing"
	"time"

	"github.com/nsqio/go-diskqueue"
	"github.com/stretchr/testify/require"
)

func testQueue(path string) *Queue {
	return Open(path, "messages", Config{MaxBytesPerFile: 256, MinMessage: 1, MaxMessage: 50, SyncEvery: 1, SyncTimeout: time.Second}, func(diskqueue.LogLevel, string, ...any) {})
}

func TestRetryIsReadFirstAfterReopen(t *testing.T) {
	path := t.TempDir()
	q := testQueue(path)
	require.NoError(t, q.Put([]byte("first")))
	require.NoError(t, q.Put([]byte("second")))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first, err := q.Take(ctx)
	require.NoError(t, err)
	require.Equal(t, "first", string(first))
	require.NoError(t, q.PutBack(first))
	require.NoError(t, q.PutBack([]byte("retry peer")))
	require.NoError(t, q.Close())

	q = testQueue(path)
	defer q.Close()
	for _, want := range []string{"first", "retry peer", "second"} {
		got, err := q.Take(ctx)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
	require.Zero(t, q.Depth())
}

func TestWaitForPutAndCancellation(t *testing.T) {
	q := testQueue(t.TempDir())
	defer q.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	put := make(chan error, 1)
	go func() { put <- q.Put([]byte("ready")) }()
	body, err := q.Take(ctx)
	require.NoError(t, err)
	require.NoError(t, <-put)
	require.Equal(t, "ready", string(body))
	short, stop := context.WithTimeout(t.Context(), time.Millisecond)
	defer stop()
	_, err = q.Take(short)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, q.Close())
	_, err = q.Take(ctx)
	require.ErrorIs(t, err, ErrClosed)
	require.ErrorIs(t, q.PutBack([]byte("closed")), ErrClosed)
}
