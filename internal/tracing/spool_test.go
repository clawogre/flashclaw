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

	"flashclaw/internal/config"
)

func TestTraceSpoolResumesPriorityRowsInDataDir(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	legacy := filepath.Join(data, "queue", "langfuse-observations")
	require.NoError(t, os.MkdirAll(legacy, 0700))
	oldFile := filepath.Join(legacy, "observations.diskqueue.meta.dat")
	require.NoError(t, os.WriteFile(oldFile, []byte("legacy fixture"), 0600))
	fifo, closeSpool, err := openTraceSpool(work, data, zap.NewNop())
	require.NoError(t, err)
	regular, priority := []byte("queued OTLP envelope"), []byte("retry OTLP envelope")
	errRegular, errPriority := fifo.Put(regular), fifo.PutBack(priority)
	closeSpool()
	require.NoError(t, errRegular)
	require.NoError(t, errPriority)
	dir := filepath.Join(data, "queue", "trace-export")
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm())
	for _, name := range []string{"trace-export", "trace-export-retry"} {
		for _, suffix := range []string{".diskqueue.000000.dat", ".diskqueue.meta.dat"} {
			info, err := os.Stat(filepath.Join(dir, name+suffix))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
		}
	}
	assert.NoDirExists(t, filepath.Join(data, "queue", "trace-export-retry"))
	assert.NoDirExists(t, filepath.Join(work, "data", "queue"))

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
	// A newly selected remote drains the same rows without re-encoding them.
	recorder, err := NewWithData(config.Tracing{CaptureContent: true, Outputs: []string{"otlp"}, Endpoint: "https://collector.example.invalid/v1/traces"},
		work, data, "dev", zap.NewNop(), client)
	require.NoError(t, err)
	recorder.Close()
	assert.Equal(t, [][]byte{priority, regular}, rows)
	body, err := os.ReadFile(oldFile)
	require.NoError(t, err)
	assert.Equal(t, "legacy fixture", string(body))
}

func TestTraceSpoolRejectsUnsafePaths(t *testing.T) {
	for _, mode := range []string{"directory symlink", "file symlink", "public file", "hard link"} {
		t.Run(mode, func(t *testing.T) {
			work := t.TempDir()
			parent := filepath.Join(work, "data", "queue")
			require.NoError(t, os.MkdirAll(parent, 0700))
			target := filepath.Join(parent, "trace-export")
			outside := t.TempDir()
			if mode == "directory symlink" {
				require.NoError(t, os.Symlink(outside, target))
			} else {
				require.NoError(t, os.Mkdir(target, 0700))
				spoolFile := filepath.Join(target, "trace-export.diskqueue.000000.dat")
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
	assert.NoDirExists(t, filepath.Join(work, "data", "queue"))
}
