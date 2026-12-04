package diskfifo

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/diskqueue"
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

func TestRetryOpenFailureClosesMainFIFO(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	const name = "messages"
	dir := filepath.Join("queue", name)
	require.NoError(t, root.MkdirAll(dir, 0700))
	retryMeta := filepath.Join(dir, name+"-retry.diskqueue.meta.dat")
	invalid := []byte("synthetic-private-checkpoint")
	require.NoError(t, root.WriteFile(retryMeta, invalid, 0600))

	cfg := Config{MaxBytesPerFile: 256, MinMessage: 1, MaxMessage: 50, SyncEvery: 1, SyncTimeout: time.Second}
	q, err := Open(root, name, cfg, nil)
	require.EqualError(t, err, `open retry FIFO "messages" failed`)
	require.Nil(t, q)
	got, err := root.ReadFile(retryMeta)
	require.NoError(t, err)
	require.Equal(t, invalid, got)
	// Closing the successfully opened main FIFO writes its empty checkpoint.
	got, err = root.ReadFile(filepath.Join(dir, name+".diskqueue.meta.dat"))
	require.NoError(t, err)
	require.Equal(t, "0\n0,0\n0,0\n", string(got))

	require.NoError(t, root.Remove(retryMeta))
	q, err = Open(root, name, cfg, nil)
	require.NoError(t, err)
	require.NoError(t, q.Close())
}

func TestSharedDirectoryUpgrade(t *testing.T) {
	for _, name := range []string{"memory-epochs", "langfuse-observations"} {
		t.Run(name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)
			defer root.Close()
			dir := filepath.Join("queue", name)
			legacyDir := dir + "-retry"
			require.NoError(t, root.MkdirAll(dir, 0700))
			require.NoError(t, root.Mkdir(legacyDir, 0700))

			frame := func(value string) []byte {
				return append(binary.BigEndian.AppendUint32(nil, uint32(len(value))), value...)
			}
			mainRows := append(frame("consumed"), frame("old-main")...)
			require.NoError(t, root.WriteFile(filepath.Join(dir, name+".diskqueue.000000.dat"), mainRows, 0600))
			require.NoError(t, root.WriteFile(filepath.Join(dir, name+".diskqueue.meta.dat"), []byte("1\n0,12\n0,24\n"), 0600))
			legacyFiles := map[string][]byte{
				name + "-retry.diskqueue.000000.dat": frame("oldretry"),
				name + "-retry.diskqueue.meta.dat":   []byte("1\n0,0\n0,12\n"),
			}
			for file, body := range legacyFiles {
				require.NoError(t, root.WriteFile(filepath.Join(legacyDir, file), body, 0600))
			}
			// The old directory would fail the private-directory check if opened.
			require.NoError(t, os.Chmod(filepath.Join(root.Name(), legacyDir), 0755))

			cfg := Config{MaxBytesPerFile: 64 << 20, MinMessage: 8, MaxMessage: 8, SyncEvery: 1, SyncTimeout: time.Second}
			if name == "langfuse-observations" {
				cfg.MaxBytesPerFile = 1 << 30
			}
			open := func() *Queue {
				q, err := Open(root, name, cfg, func(diskqueue.LogLevel, string, ...any) {})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, q.Close()) })
				return q
			}
			q := open()
			require.Zero(t, q.priority.Depth())
			require.EqualValues(t, 1, q.regular.Depth())
			require.NoError(t, q.Put([]byte("new-main")))
			require.NoError(t, q.PutBack([]byte("retry-01")))
			require.NoError(t, q.PutBack([]byte("retry-02")))
			require.NoError(t, q.Close())

			q = open()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for _, want := range []string{"retry-01", "retry-02", "old-main", "new-main"} {
				got, err := q.Take(ctx)
				require.NoError(t, err)
				require.Equal(t, want, string(got))
			}
			require.Zero(t, q.Depth())
			require.NoError(t, q.Close())
			info, err := root.Stat(legacyDir)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0755), info.Mode().Perm())
			entries, err := os.ReadDir(filepath.Join(root.Name(), legacyDir))
			require.NoError(t, err)
			require.Len(t, entries, len(legacyFiles))
			for file, want := range legacyFiles {
				got, err := root.ReadFile(filepath.Join(legacyDir, file))
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		})
	}
}

func TestSegmentRotation(t *testing.T) {
	for _, tc := range []struct {
		name string
		main int64
	}{{"memory-epochs", 64 << 20}, {"langfuse-observations", 1 << 30}} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)
			defer root.Close()
			dir := filepath.Join("queue", tc.name)
			require.NoError(t, root.MkdirAll(dir, 0700))
			const headerSize = 4
			const oneByteFrameSize = headerSize + 1
			for _, part := range []struct {
				name string
				size int64
			}{{tc.name, tc.main}, {tc.name + "-retry", tc.main / 64}} {
				// A single consumed frame leaves room for exactly one one-byte frame.
				pos := part.size - oneByteFrameSize
				segment := filepath.Join(dir, part.name+".diskqueue.000000.dat")
				header := binary.BigEndian.AppendUint32(nil, uint32(pos-headerSize))
				require.NoError(t, root.WriteFile(segment, header, 0600))
				f, err := root.OpenFile(segment, os.O_WRONLY, 0)
				require.NoError(t, err)
				truncateErr := f.Truncate(pos)
				closeErr := f.Close()
				require.NoError(t, truncateErr)
				require.NoError(t, closeErr)
				require.NoError(t, root.WriteFile(filepath.Join(dir, part.name+".diskqueue.meta.dat"),
					fmt.Appendf(nil, "0\n0,%d\n0,%d\n", pos, pos), 0600))
			}
			cfg := Config{
				MaxBytesPerFile: tc.main, MinMessage: 1,
				MaxMessage: int32(tc.main - oneByteFrameSize - headerSize),
				SyncEvery:  1, SyncTimeout: time.Second,
			}
			logf := func(diskqueue.LogLevel, string, ...any) {}
			q, err := Open(root, tc.name, cfg, logf)
			require.NoError(t, err)
			defer q.Close()
			require.NoError(t, q.Put([]byte("a")))
			require.NoError(t, q.PutBack([]byte("b")))
			mainPath := filepath.Join(root.Name(), dir, tc.name+".diskqueue.")
			retryPath := filepath.Join(root.Name(), dir, tc.name+"-retry.diskqueue.")
			for _, path := range []string{mainPath, retryPath} {
				next := path + "000001.dat"
				require.NoFileExists(t, next)
			}
			require.NoError(t, q.Put([]byte("c")))
			require.NoError(t, q.PutBack([]byte("d")))
			for _, path := range []string{mainPath, retryPath} {
				require.FileExists(t, path+"000001.dat")
			}
			require.NoError(t, q.Close())

			q, err = Open(root, tc.name, cfg, logf)
			require.NoError(t, err)
			defer q.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for _, want := range []string{"b", "d"} {
				got, err := q.Take(ctx)
				require.NoError(t, err)
				require.Equal(t, want, string(got))
			}
			require.EqualValues(t, 2, q.Depth())
			require.NoFileExists(t, retryPath+"000000.dat")
			require.FileExists(t, mainPath+"000000.dat")
			for _, want := range []string{"a", "c"} {
				got, err := q.Take(ctx)
				require.NoError(t, err)
				require.Equal(t, want, string(got))
			}
			require.Zero(t, q.Depth())
			require.NoFileExists(t, mainPath+"000000.dat")
			require.FileExists(t, mainPath+"000001.dat")
			require.FileExists(t, retryPath+"000001.dat")
		})
	}
}
