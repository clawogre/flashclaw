package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestMemoryDirectoryOpening(t *testing.T) {
	t.Run("read-only leaves missing directory absent", func(t *testing.T) {
		workspace := t.TempDir()
		core, logs := observer.New(zap.ErrorLevel)

		require.Empty(t, ReadContext(t.Context(), workspace, nil, zap.New(core)))
		_, err := os.Lstat(filepath.Join(workspace, "memory"))
		require.ErrorIs(t, err, os.ErrNotExist)
		require.Zero(t, logs.Len())
	})

	t.Run("creating path opens a missing directory", func(t *testing.T) {
		workspace := t.TempDir()
		root, err := os.OpenRoot(workspace)
		require.NoError(t, err)
		defer root.Close()

		child, err := openDir(root, "memory", 0700)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, child.Close()) })
		require.NoError(t, child.WriteFile("MEMORY.md", []byte("workspace note"), 0600))
		core, logs := observer.New(zap.ErrorLevel)
		var got []note
		require.NoError(t, json.Unmarshal([]byte(ReadContext(t.Context(), workspace, nil, zap.New(core))), &got))
		require.Equal(t, []note{{File: "MEMORY.md", Text: "workspace note"}}, got)
		require.Zero(t, logs.Len())
	})

	t.Run("both paths reject a directory symlink", func(t *testing.T) {
		workspace := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(workspace, "notes"), 0700))
		require.NoError(t, os.Symlink("notes", filepath.Join(workspace, "memory")))
		root, err := os.OpenRoot(workspace)
		require.NoError(t, err)
		defer root.Close()

		child, err := openDir(root, "memory", 0700)
		require.Nil(t, child)
		require.EqualError(t, err, "memory path must be a real directory")

		core, logs := observer.New(zap.ErrorLevel)
		require.Empty(t, ReadContext(t.Context(), workspace, nil, zap.New(core)))
		entries := logs.All()
		require.Len(t, entries, 1)
		require.Equal(t, "Invalid memory directory", entries[0].Message)
	})
}

func TestReadContextIgnoresRetiredLocalFiles(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	day := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	noteText := strings.Repeat("长期", 3000)
	require.NoError(t, root.WriteFile("MEMORY.md", []byte(noteText), 0600))
	require.NoError(t, root.WriteFile("2026-12-16.md", []byte("obsolete local copy"), 0600))
	wire := readContext(t.Context(), root, nil, day, zap.NewNop())
	var notes []note
	require.NoError(t, json.Unmarshal([]byte(wire), &notes))
	require.Equal(t, []note{{"MEMORY.md", noteText}}, notes)
}
