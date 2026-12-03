package tracing

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
)

func TestTraceSpoolResumesPriorityRowsInDataDir(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	fifo, closeSpool, err := openTraceSpool(work, data, zap.NewNop())
	require.NoError(t, err)
	_, _, lockErr := openTraceSpool(work, data, zap.NewNop())
	regular, priority := []byte("queued OTLP envelope"), []byte("retry OTLP envelope")
	errRegular, errPriority := fifo.Put(regular), fifo.PutBack(priority)
	closeSpool()
	require.ErrorContains(t, lockErr, "lock Langfuse spool")
	require.NoError(t, errRegular)
	require.NoError(t, errPriority)
	dir := filepath.Join(data, ".flashclaw-langfuse")
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	for _, entry := range entries {
		info, err := entry.Info()
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
	assert.NoDirExists(t, filepath.Join(work, ".flashclaw-langfuse"))

	var rows [][]byte
	client := &http.Client{Transport: exportTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		z, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		row, err := io.ReadAll(z)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
		return httptest.NewRecorder().Result(), nil
	})}
	recorder, err := NewWithData(config.Tracing{CaptureContent: true, PublicKey: "fixture-public", SecretKey: "fixture-secret"},
		work, data, "dev", zap.NewNop(), client)
	require.NoError(t, err)
	recorder.Close()
	assert.Equal(t, [][]byte{priority, regular}, rows)
}

func TestTraceSpoolRejectsUnsafePaths(t *testing.T) {
	for _, mode := range []string{"directory symlink", "file symlink", "public file", "hard link"} {
		t.Run(mode, func(t *testing.T) {
			work := t.TempDir()
			target := filepath.Join(work, ".flashclaw-langfuse")
			outside := t.TempDir()
			if mode == "directory symlink" {
				require.NoError(t, os.Symlink(outside, target))
			} else {
				require.NoError(t, os.Mkdir(target, 0700))
				spoolFile := filepath.Join(target, "observations.diskqueue.000000.dat")
				switch mode {
				case "file symlink":
					require.NoError(t, os.Symlink(filepath.Join(outside, "missing"), spoolFile))
				case "hard link":
					original := filepath.Join(outside, "fixture")
					require.NoError(t, os.WriteFile(original, nil, 0600))
					require.NoError(t, os.Link(original, spoolFile))
				default:
					require.NoError(t, os.WriteFile(spoolFile, nil, 0644))
					require.NoError(t, os.Chmod(spoolFile, 0644))
				}
			}
			_, _, err := openTraceSpool(work, "", zap.NewNop())
			require.Error(t, err)
		})
	}
}

func TestDisabledTraceDoesNotOpenSpool(t *testing.T) {
	work := t.TempDir()
	recorder, err := New(config.Tracing{}, work, nil, nil)
	require.NoError(t, err)
	assert.Nil(t, recorder)
	assert.NoDirExists(t, filepath.Join(work, ".flashclaw-langfuse"))
}
