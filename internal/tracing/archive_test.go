package tracing

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestArchiveRequiresDedicatedPrivateDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := func(name string) string { return filepath.Join(root, name) }
	workspace, private, public := path("workspace"), path("private"), path("public")
	for _, dir := range []string{workspace, private, public, filepath.Join(workspace, "inside")} {
		require.NoError(t, os.Mkdir(dir, 0700))
	}
	require.NoError(t, os.Chmod(public, 0755))
	require.NoError(t, os.Symlink(private, path("link")))
	require.NoError(t, os.Mkdir(filepath.Join(private, "child"), 0700))
	for _, dir := range []string{"relative", path("missing"), public, path("link"), filepath.Join(path("link"), "child"), workspace, filepath.Join(workspace, "inside"), root} {
		if archive := openArchive(dir, workspace); archive != nil {
			_ = archive.root.Close()
			t.Errorf("accepted unsafe archive directory %q", dir)
		}
	}
	if archive := openArchive(private, workspace); archive == nil {
		t.Fatal("rejected separate private directory")
	} else {
		_ = archive.root.Close()
	}
}

func TestArchiveCapacityAndRetention(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0700))
	archive := openArchive(dir, t.TempDir())
	require.NotNil(t, archive, "archive did not open")
	defer archive.root.Close()
	name := func(i int) string { return fmt.Sprintf("%032x-%016x-input.json", 1, i) }
	body := []byte(`{"fixture":"sanitized content"}`)
	existing := filepath.Join(dir, name(1))
	require.NoError(t, os.WriteFile(existing, body, 0600))
	require.NoError(t, os.Truncate(existing, archiveDiskLimit))
	kept := filepath.Join(dir, name(2))
	require.NoError(t, os.WriteFile(kept, body, 0600))
	require.Equal(t, "archive_capacity", archive.sweep())
	expired := time.Now().Add(-archiveRetention - time.Hour)
	require.NoError(t, os.Chtimes(existing, expired, expired))
	tmp := filepath.Join(dir, name(3)+".tmp")
	require.NoError(t, os.WriteFile(tmp, body, 0600))

	// A stale advisory lock held by another handle does not block cleanup.
	handle, err := os.Open(dir)
	require.NoError(t, err)
	defer handle.Close()
	require.NoError(t, syscall.Flock(int(handle.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	require.Empty(t, archive.sweep())
	require.Empty(t, archive.sweep())
	require.NoFileExists(t, existing)
	require.NoFileExists(t, tmp)
	got, err := os.ReadFile(kept)
	require.NoError(t, err)
	require.Equal(t, body, got)
	for i := range archiveFileLimit + 1 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name(i+4)), body, 0600))
	}
	require.Equal(t, "archive_capacity", archive.sweep())
}
