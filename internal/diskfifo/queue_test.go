package diskfifo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nsqio/go-diskqueue"
	"github.com/stretchr/testify/require"
)

func testQueue(t *testing.T, path string) *Queue {
	t.Helper()
	root, err := os.OpenRoot(path)
	require.NoError(t, err)
	defer root.Close()
	q, err := Open(root, "messages", Config{MaxBytesPerFile: 256, MinMessage: 1, MaxMessage: 50, SyncEvery: 1, SyncTimeout: time.Second}, func(diskqueue.LogLevel, string, ...any) {})
	require.NoError(t, err)
	return q
}

func TestRetryIsReadFirstAfterReopen(t *testing.T) {
	path := t.TempDir()
	q := testQueue(t, path)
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

	q = testQueue(t, path)
	defer q.Close()
	for _, want := range []string{"first", "retry peer", "second"} {
		got, err := q.Take(ctx)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
	require.Zero(t, q.Depth())
}

func TestWaitForPutAndCancellation(t *testing.T) {
	q := testQueue(t, t.TempDir())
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

func TestSegmentRotation(t *testing.T) {
	for _, main := range []int64{64 << 20, 1 << 30} {
		t.Run(fmt.Sprint(main>>20)+"MiB", func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)
			defer root.Close()
			require.NoError(t, root.Mkdir("queue", 0700))
			for _, part := range []struct {
				name string
				size int64
			}{{"fixture", main}, {"fixture-retry", main / 64}} {
				dir := filepath.Join("queue", part.name)
				require.NoError(t, root.Mkdir(dir, 0700))
				// Position an empty FIFO exactly one one-byte frame before rotation.
				pos := part.size - 5
				segment := filepath.Join(dir, part.name+".diskqueue.000000.dat")
				require.NoError(t, root.WriteFile(segment, nil, 0600))
				require.NoError(t, os.Truncate(filepath.Join(root.Name(), segment), pos))
				require.NoError(t, root.WriteFile(filepath.Join(dir, part.name+".diskqueue.meta.dat"),
					fmt.Appendf(nil, "0\n0,%d\n0,%d\n", pos, pos), 0600))
			}
			q, err := Open(root, "fixture", Config{MaxBytesPerFile: main, MinMessage: 1, MaxMessage: 50, SyncEvery: 1, SyncTimeout: time.Second}, func(diskqueue.LogLevel, string, ...any) {})
			require.NoError(t, err)
			defer q.Close()
			require.NoError(t, q.Put([]byte("a")))
			require.NoError(t, q.PutBack([]byte("b")))
			for _, name := range []string{"fixture", "fixture-retry"} {
				next := filepath.Join(root.Name(), "queue", name, name+".diskqueue.000001.dat")
				require.NoFileExists(t, next)
			}
			require.NoError(t, q.Put([]byte("c")))
			require.NoError(t, q.PutBack([]byte("d")))
			for _, name := range []string{"fixture", "fixture-retry"} {
				require.FileExists(t, filepath.Join(root.Name(), "queue", name, name+".diskqueue.000001.dat"))
			}
		})
	}
}
