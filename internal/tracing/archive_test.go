package tracing

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(public, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(private, path("link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(private, "child"), 0700); err != nil {
		t.Fatal(err)
	}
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
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	archive := openArchive(dir, t.TempDir())
	if archive == nil {
		t.Fatal("archive did not open")
	}
	defer archive.root.Close()
	name := func(i int) string { return fmt.Sprintf("%032x-%016x-input.json", 1, i) }
	body := []byte(`{"fixture":"sanitized content"}`)
	existing := filepath.Join(dir, name(1))
	if err := os.WriteFile(existing, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(existing, archiveDiskLimit); err != nil {
		t.Fatal(err)
	}
	if _, reason := archive.store(t.Context(), name(2), body); reason != "archive_capacity" {
		t.Fatalf("disk quota failure = %q", reason)
	}
	expired := time.Now().Add(-archiveRetention - time.Hour)
	if err := os.Chtimes(existing, expired, expired); err != nil {
		t.Fatal(err)
	}
	if _, reason := archive.store(t.Context(), name(2), body); reason != "" {
		t.Fatalf("store after expiration = %q", reason)
	}
	if _, err := os.Stat(existing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expired payload was not pruned")
	}
	for i := range archiveFileLimit - 1 {
		if err := os.WriteFile(filepath.Join(dir, name(i+3)), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, reason := archive.store(t.Context(), name(archiveFileLimit+4), body); reason != "archive_capacity" {
		t.Fatalf("file quota failure = %q", reason)
	}
}
