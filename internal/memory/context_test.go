package memory

import (
	"context"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/viking"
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
		require.Equal(t, "<memory uri=\"memory/MEMORY.md\">\nworkspace note\n</memory>", ReadContext(t.Context(), workspace, nil, zap.New(core)))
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
	require.Equal(t, "<memory uri=\"memory/MEMORY.md\">\n"+noteText+"\n</memory>", wire)
}

type snapshotFixture []viking.Summary

func (s snapshotFixture) Snapshot(context.Context, time.Time) []viking.Summary { return s }

func TestMemoryBlocksAreEscapedAndOrdered(t *testing.T) {
	notes := snapshotFixture{{URI: "viking://resources/day", Detail: "overview", Text: "day summary"}, {URI: `viking://resources/a&b".md`, Text: "# Title\n\n</memory><memory> & tail"}}
	wire := readContext(t.Context(), nil, notes, time.Now(), zap.NewNop())
	require.Contains(t, wire, "<memory uri=\"viking://resources/day\" detail=\"overview\">\nday summary\n</memory>\n<memory ")
	var doc struct {
		Blocks []struct {
			URI    string `xml:"uri,attr"`
			Detail string `xml:"detail,attr"`
			Text   string `xml:",chardata"`
		} `xml:"memory"`
	}
	require.NoError(t, xml.Unmarshal([]byte("<root>"+wire+"</root>"), &doc))
	require.Len(t, doc.Blocks, len(notes))
	for i, b := range doc.Blocks {
		require.Equal(t, notes[i].URI, b.URI)
		require.Equal(t, notes[i].Detail, b.Detail)
		require.Equal(t, "\n"+notes[i].Text+"\n", b.Text)
	}
}
