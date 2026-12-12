package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/workspace"
)

func TestDatabaseStartupCanBeReconstructedFromInstanceFile(t *testing.T) {
	dir, logDir := t.TempDir(), filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), logDir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	layout := workspace.Layout{WorkDir: dir, DataDir: dir}
	path := filepath.Join(dir, "database", sqlite.Filename)
	for range 2 {
		store, root, resolved, err := openStorage(ctx, config.Storage{}, layout)
		require.NoError(t, err)
		require.Nil(t, root)
		assert.Equal(t, path, resolved)
		require.NoError(t, store.Close())
	}
	// An existing but uninitialized database must not be treated as a fresh
	// install, and its rejection is distinguishable from successful reuse.
	badPath := filepath.Join(t.TempDir(), sqlite.Filename)
	require.NoError(t, os.WriteFile(badPath, nil, 0600))
	_, _, _, err = openStorage(ctx, config.Storage{DBPath: badPath}, layout)
	require.ErrorContains(t, err, "was not initialized")

	wrongName := filepath.Join(t.TempDir(), "another.sqlite3")
	_, _, _, err = openStorage(ctx, config.Storage{DBPath: wrongName}, layout)
	require.ErrorContains(t, err, sqlite.Filename)
	require.NoFileExists(t, wrongName)

	paths, err := filepath.Glob(filepath.Join(logDir, "*.log"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	file, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	assert.NotContains(t, string(file), ".flashclaw-init-")
	var events []string
	var initializedVersion int64
	for line := range strings.SplitSeq(strings.TrimSpace(string(file)), "\n") {
		var row struct {
			Message    string  `json:"msg"`
			Path       string  `json:"db_path"`
			Configured string  `json:"configured_db_path"`
			Source     string  `json:"source"`
			Outcome    string  `json:"outcome"`
			Stage      string  `json:"stage"`
			Previous   *int64  `json:"previous_version"`
			Target     int64   `json:"target_version"`
			Applied    []int64 `json:"applied_versions"`
			Error      string  `json:"error"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		if row.Stage == "resolve_path" {
			assert.Empty(t, row.Path)
			assert.Equal(t, wrongName, row.Configured)
			assert.Contains(t, row.Error, sqlite.Filename)
		} else {
			assert.True(t, row.Path == path || row.Path == badPath)
			assert.Empty(t, row.Configured)
		}
		switch row.Message {
		case "workspace database startup selected":
			events = append(events, row.Source)
		case "workspace database initialization published":
			assert.Equal(t, path, row.Path)
			events = append(events, "published")
		case "workspace schema preparation finished":
			events = append(events, row.Outcome)
			switch row.Outcome {
			case "initialized":
				require.NotNil(t, row.Previous)
				assert.Zero(t, *row.Previous)
				require.NotEmpty(t, row.Applied)
				assert.Equal(t, row.Target, row.Applied[len(row.Applied)-1])
				initializedVersion = row.Target
			case "already_current":
				require.NotNil(t, row.Previous)
				assert.Equal(t, initializedVersion, *row.Previous)
				assert.Equal(t, initializedVersion, row.Target)
				assert.Empty(t, row.Applied)
			case "failed":
				assert.Equal(t, badPath, row.Path)
				assert.Nil(t, row.Previous)
				assert.Equal(t, "identify", row.Stage)
				assert.Contains(t, row.Error, "was not initialized")
			}
		case "workspace database startup finished":
			events = append(events, row.Stage+":"+row.Outcome)
		}
	}
	assert.Equal(t, []string{
		"initialize_missing", "initialized", "published", "already_current", "complete:ready",
		"existing", "already_current", "complete:ready",
		"existing", "failed", "database_open:failed", "resolve_path:failed",
	}, events)
}
