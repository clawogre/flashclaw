package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveFeishuInbound(t *testing.T) {
	at := time.Date(2026, 12, 7, 17, 24, 50, 0, time.UTC)
	const ref = "media/inbound/261207_172450/report.pdf"
	t.Run("concurrent collision", func(t *testing.T) {
		root, err := os.OpenRoot(t.TempDir())
		require.NoError(t, err)
		defer root.Close()
		type result struct {
			path, payload string
			err           error
		}
		start := make(chan struct{})
		done := make(chan result, 2)
		for _, payload := range []string{"first", "second"} {
			go func() {
				<-start
				path, err := SaveFeishuInbound(root, at, "report.pdf", strings.NewReader(payload), 32, nil, func(got string) error {
					assert.Equal(t, ref, got)
					return nil
				})
				done <- result{path, payload, err}
			}()
		}
		close(start)
		first, second := <-done, <-done
		if first.err != nil {
			first, second = second, first
		}
		require.NoError(t, first.err)
		require.ErrorIs(t, second.err, os.ErrExist)
		assert.Empty(t, second.path)
		assert.Equal(t, filepath.Join(root.Name(), filepath.FromSlash(ref)), first.path)
		content, err := os.ReadFile(first.path)
		require.NoError(t, err)
		assert.Equal(t, first.payload, string(content))
		entries, err := os.ReadDir(filepath.Dir(first.path))
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "report.pdf", entries[0].Name())
	})
	t.Run("failed registration", func(t *testing.T) {
		root, err := os.OpenRoot(t.TempDir())
		require.NoError(t, err)
		defer root.Close()
		failure := errors.New("synthetic catalog failure")
		path, err := SaveFeishuInbound(root, at, "report.pdf", strings.NewReader("fixture"), 32, nil, func(string) error {
			return failure
		})
		require.ErrorIs(t, err, failure)
		assert.Empty(t, path)
		entries, err := os.ReadDir(filepath.Join(root.Name(), filepath.Dir(ref)))
		require.NoError(t, err)
		assert.Empty(t, entries)
	})
	t.Run("reject unsafe filename", func(t *testing.T) {
		for _, name := range []string{"", ".", "..", "../report.pdf", `folder\report.pdf`, "bad\nname.pdf", "bad:name.pdf"} {
			assert.False(t, ValidFeishuInboundName(name), "%q", name)
		}
		for _, name := range []string{"report.pdf", "document.bin", "项目 报告.pdf"} {
			assert.True(t, ValidFeishuInboundName(name), "%q", name)
		}
	})
}
