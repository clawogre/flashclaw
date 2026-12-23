package workspace

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveLayout(t *testing.T) {
	root := t.TempDir()
	work, data := filepath.Join(root, "workspace"), filepath.Join(root, "data")
	for _, dir := range []string{work, data, filepath.Join(work, "nested"), filepath.Join(data, "nested")} {
		require.NoError(t, os.Mkdir(dir, 0700))
	}
	link := filepath.Join(root, "data-link")
	require.NoError(t, os.Symlink(data, link))
	if layout, err := ResolveLayout(work, data); err != nil || layout.ConfigPath("flashclaw.yaml") != filepath.Join(data, "flashclaw.yaml") {
		t.Fatalf("split layout = %+v, %v", layout, err)
	}
	if layout, err := ResolveLayout(work, ""); err != nil || layout.ConfigPath("flashclaw.yaml") != filepath.Join(work, "flashclaw.yaml") {
		t.Fatalf("legacy layout = %+v, %v", layout, err)
	}
	for _, tc := range [][2]string{{work, work}, {work, filepath.Join(work, "nested")}, {filepath.Join(data, "nested"), data}, {work, link}, {work, filepath.Join(root, "missing")}} {
		if _, err := ResolveLayout(tc[0], tc[1]); err == nil {
			t.Fatalf("accepted invalid layout %q", tc)
		}
	}
	require.NoError(t, os.Chmod(data, 0755))
	if _, err := ResolveLayout(work, data); err == nil {
		t.Fatal("accepted non-private runtime state")
	}
}

func TestResolveLayoutPreservesAliases(t *testing.T) {
	root := t.TempDir()
	physical := filepath.Join(root, "disk")
	alias := filepath.Join(root, "install")
	require.NoError(t, os.MkdirAll(filepath.Join(physical, "workspace", "nested"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(physical, "data", "nested"), 0700))
	require.NoError(t, os.Symlink(physical, alias))
	work, data := filepath.Join(alias, "workspace"), filepath.Join(alias, "data")
	want := Layout{WorkDir: work, DataDir: data}

	layout, err := ResolveLayout(work, data)
	require.NoError(t, err)
	require.Equal(t, want, layout)
	require.Equal(t, filepath.Join(data, "flashclaw.yaml"), layout.ConfigPath("flashclaw.yaml"))
	prompt, err := WithSharedPrompt("fixture", layout, "")
	require.NoError(t, err)
	require.Contains(t, prompt, "The private data directory is "+strconv.Quote(data))
	require.Contains(t, prompt, strconv.Quote(filepath.Join(data, "skills")))
	require.NotContains(t, prompt, physical)

	t.Chdir(root)
	layout, err = ResolveLayout(filepath.Join("install", "workspace"), filepath.Join("install", "data"))
	require.NoError(t, err)
	require.Equal(t, want, layout)

	// Mixed spellings must still be checked for both directions of overlap.
	for _, tc := range [][2]string{
		{work, filepath.Join(physical, "workspace")},
		{work, filepath.Join(physical, "workspace", "nested")},
		{filepath.Join(physical, "data", "nested"), data},
	} {
		_, err := ResolveLayout(tc[0], tc[1])
		require.ErrorContains(t, err, "must be separate directories")
	}
	dataLink := filepath.Join(alias, "data-link")
	require.NoError(t, os.Symlink(data, dataLink))
	_, err = ResolveLayout(work, dataLink)
	require.ErrorContains(t, err, "not a symlink")
}
