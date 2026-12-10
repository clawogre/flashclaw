package servicelog

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestDailyLog(t *testing.T) {
	lastMinute := time.Date(2026, 12, 10, 23, 59, 0, 0, time.FixedZone("fixture", 8*60*60))
	nextDay := lastMinute.Add(time.Minute)

	t.Run("levels, midnight and restart append", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "log")
		var current atomic.Pointer[time.Time]
		current.Store(&lastMinute)
		stderr, messages := observer.New(zap.InfoLevel)
		ctx, fatal := context.WithCancelCause(t.Context())
		defer fatal(nil)
		start := func() *Daily {
			d, err := open(ctx, dir, zap.New(stderr), fatal, func() time.Time { return *current.Load() })
			require.NoError(t, err)
			return d
		}
		first := start()
		first.Logger().Debug("debug-only")
		first.Logger().Info("first-info")
		require.NoError(t, first.Close())

		second := start()
		second.Logger().Info("after-restart")
		current.Store(&nextDay)
		second.Logger().Warn("next-day")
		require.NoError(t, second.Close())

		assert.Equal(t, time.Minute, nextWake(lastMinute))
		require.Len(t, messages.All(), 3)
		assert.Zero(t, messages.FilterMessage("debug-only").Len())
		check := func(name string, messages ...string) {
			path := filepath.Join(dir, name)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
			for _, message := range messages {
				assert.Contains(t, string(data), message)
			}
		}
		check("261210.log", "debug-only", "first-info", "after-restart")
		check("261211.log", "next-day")
		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0700), info.Mode().Perm())
	})

	t.Run("archive dates, gzip integrity and retry", func(t *testing.T) {
		dir := t.TempDir()
		stderr, messages := observer.New(zap.InfoLevel)
		ctx, fatal := context.WithCancelCause(t.Context())
		defer fatal(nil)
		d := &Daily{dir: dir, stderr: zap.New(stderr), fatal: fatal, now: func() time.Time { return lastMinute }}
		require.Nil(t, d.switchDay(lastMinute))
		t.Cleanup(func() { assert.NoError(t, d.file.Close()) })
		for _, name := range []string{"261204.log", "261203.log", "261111.log", "261110.log.gz", "261109.log", "unrelated.txt", "261131.log"} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("fixture:"+name), 0600))
		}
		blocked := filepath.Join(dir, "261203.log.gz")
		require.NoError(t, os.Mkdir(blocked, 0700))
		d.maintain(ctx, lastMinute)
		assert.NoError(t, ctx.Err(), "archive errors must not stop the service")
		failure := messages.FilterMessage("Service log maintenance failed; will retry").All()
		require.Len(t, failure, 1)
		assert.Equal(t, "compress", failure[0].ContextMap()["operation"])
		assert.Equal(t, filepath.Join(dir, "261203.log"), failure[0].ContextMap()["path"])
		assert.FileExists(t, filepath.Join(dir, "261203.log"))
		assert.FileExists(t, filepath.Join(dir, "261204.log"))
		assert.NoFileExists(t, filepath.Join(dir, "261204.log.gz"))
		assert.NoFileExists(t, filepath.Join(dir, "261110.log.gz"))
		assert.NoFileExists(t, filepath.Join(dir, "261109.log"))
		assert.FileExists(t, filepath.Join(dir, "unrelated.txt"))
		assert.FileExists(t, filepath.Join(dir, "261131.log"))
		assert.FileExists(t, filepath.Join(dir, "261111.log.gz"))

		require.NoError(t, os.Remove(blocked))
		d.maintain(ctx, lastMinute)
		assert.NoFileExists(t, filepath.Join(dir, "261203.log"))
		gzFile, err := os.Open(blocked)
		require.NoError(t, err)
		defer gzFile.Close()
		gzipReader, err := gzip.NewReader(gzFile)
		require.NoError(t, err)
		defer gzipReader.Close()
		contents, err := io.ReadAll(gzipReader)
		require.NoError(t, err)
		assert.Equal(t, "fixture:261203.log", string(contents))
		info, err := gzFile.Stat()
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
		assert.Equal(t, 1, messages.FilterMessage("Service log maintenance failed; will retry").Len())
	})

	for _, openNextDay := range []bool{false, true} {
		t.Run(fmt.Sprintf("fatal active log failure, midnight=%t", openNextDay), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			var current atomic.Pointer[time.Time]
			current.Store(&lastMinute)
			stderr, messages := observer.New(zap.InfoLevel)
			ctx, fatal := context.WithCancelCause(t.Context())
			defer fatal(nil)
			d, err := open(ctx, dir, zap.New(stderr), fatal, func() time.Time { return *current.Load() })
			require.NoError(t, err)
			path := filepath.Join(dir, "261210.log")
			if openNextDay {
				path = filepath.Join(dir, "261211.log")
				require.NoError(t, os.Mkdir(path, 0700))
				current.Store(&nextDay)
			} else {
				d.mu.Lock()
				err = d.file.Close()
				d.mu.Unlock()
				require.NoError(t, err)
			}
			_, err = d.Write([]byte("fictional log\n"))
			var failure *ActiveError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, path, failure.Path)
			assert.ErrorIs(t, d.Close(), failure)
			assert.ErrorIs(t, context.Cause(ctx), failure)
			logs := messages.FilterMessage("Active service log unavailable; stopping FlashClaw").All()
			require.Len(t, logs, 1)
			assert.Contains(t, logs[0].ContextMap()["error"], path)
		})
	}

	t.Run("startup does not ignore blocked current file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "log")
		path := filepath.Join(dir, "261210.log")
		require.NoError(t, os.MkdirAll(path, 0700))
		ctx, fatal := context.WithCancelCause(t.Context())
		defer fatal(nil)
		d, err := open(ctx, dir, zap.NewNop(), fatal, func() time.Time { return lastMinute })
		assert.Nil(t, d)
		var failure *ActiveError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, path, failure.Path)
	})
}
