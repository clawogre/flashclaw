package storetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"flashclaw/internal/storage/sqlite"
)

// OpenDatabase gives integration tests independent, on-disk workspaces without
// replaying the schema migrations for every fixture. Existing databases are
// opened as-is, including in restart tests. Use sqlite.Open directly when the
// creation or migration path itself is under test.
func OpenDatabase(ctx context.Context, path string) (*sqlite.Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return sqlite.Open(ctx, path)
	}
	if err := sqlite.CheckFreshDestination(path); err != nil {
		return nil, err
	}
	image, err := workspaceTemplate()
	if err != nil {
		return nil, fmt.Errorf("prepare empty test workspace: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create test workspace copy: %w", err)
	}
	_, err = file.Write(image)
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, fmt.Errorf("write test workspace copy: %w", err)
	}
	return sqlite.OpenExisting(ctx, path)
}

// Build from this binary's embedded migrations, never from a checked-in image
// or from any test's populated database. Only the read-only bytes are shared.
var workspaceTemplate = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "flashclaw-empty-workspace-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, sqlite.Filename)
	store, err := sqlite.Open(context.Background(), path)
	if err != nil {
		return nil, err
	}
	if err := store.Close(); err != nil {
		return nil, err
	}
	// Closing the last connection checkpoints the database. Do not copy an
	// image if a sidecar could still contain pages needed for its schema.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("test workspace sidecar %s still present or inaccessible: %v", suffix, err)
		}
	}
	return os.ReadFile(path)
})
