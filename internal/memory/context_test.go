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

		require.Empty(t, ReadContext(t.Context(), workspace, "", zap.New(core)))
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
		require.NoError(t, json.Unmarshal([]byte(ReadContext(t.Context(), workspace, "", zap.New(core))), &got))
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
		require.Empty(t, ReadContext(t.Context(), workspace, "", zap.New(core)))
		entries := logs.All()
		require.Len(t, entries, 1)
		require.Equal(t, "Invalid memory directory", entries[0].Message)
	})
}

func TestReadContextPreservesCompleteCurrentFiles(t *testing.T) {
	day := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()

	want := []note{
		{"MEMORY.md", "  long-term beginning\n" + strings.Repeat("长期<>&", 3000) + "\nlong-term end\n\n"},
	}
	for _, name := range []string{"2026-12-02.md", "2026-11-w49.md", "2026-12.md"} {
		text := "\n  beginning of " + name + "\n" + strings.Repeat("period text 雪\n", 4000) +
			markerLine("first append") + "\n\nlast complete entry\n" +
			markerLine("second append") + "\n\ntrailing entry without a marker  \n"
		want = append(want, note{name, text})
	}
	for _, n := range want {
		require.NoError(t, root.WriteFile(n.File, []byte(n.Text), 0600))
	}
	for _, name := range []string{"2026-12-01.md", "2026-11-w48.md", "2026-11.md"} {
		require.NoError(t, root.WriteFile(name, []byte("older period"), 0600))
	}

	wire := readContext(t.Context(), root, root, day, zap.NewNop())
	var got []note
	if err := json.Unmarshal([]byte(wire), &got); err != nil {
		t.Fatalf("decode snapshot (%d bytes): %v", len(wire), err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d notes, want %d", len(got), len(want))
	}
	for i, n := range got {
		if n != want[i] {
			t.Errorf("note %d = %s (%d bytes), want %s (%d bytes) with exact file content", i, n.File, len(n.Text), want[i].File, len(want[i].Text))
		}
	}
}
