package sqlite

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func TestMigrationFileLogDistinguishesPartialFailureFromRetry(t *testing.T) {
	const base = "migrations/00001_workspace.sql"
	const second = "migrations/00002_fixture.sql"
	const third = "migrations/00003_fixture.sql"
	baseSQL, err := workspaceMigrations.ReadFile(base)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), Filename)
	writer, _, err := openWriter(path, true)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, writer.Close()) })
	require.NoError(t, prepareSchema(t.Context(), writer, fstest.MapFS{base: {Data: baseSQL}}, path, true))
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	migrations := fstest.MapFS{
		base:   {Data: baseSQL},
		second: {Data: []byte("-- +goose Up\nCREATE TABLE startup_fixture (id INTEGER);\n")},
		third:  {Data: []byte("-- +goose Up\nINSERT INTO missing_fixture VALUES (1);\n")},
	}
	require.ErrorContains(t, prepareSchema(ctx, writer, migrations, path, false), "missing_fixture")
	migrations[third] = &fstest.MapFile{Data: []byte("-- +goose Up\nINSERT INTO startup_fixture VALUES (1);\n")}
	require.NoError(t, prepareSchema(ctx, writer, migrations, path, false))
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	file, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	type record struct {
		Message  string  `json:"msg"`
		Path     string  `json:"db_path"`
		Stage    string  `json:"stage"`
		Outcome  string  `json:"outcome"`
		Previous int64   `json:"previous_version"`
		Target   int64   `json:"target_version"`
		Failed   int64   `json:"failed_migration_version"`
		Applied  []int64 `json:"applied_versions"`
		Error    string  `json:"error"`
	}
	var decisions, results []record
	for line := range strings.SplitSeq(strings.TrimSpace(string(file)), "\n") {
		var row record
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		assert.Equal(t, path, row.Path)
		switch row.Message {
		case "workspace schema migration check":
			decisions = append(decisions, row)
		case "workspace schema preparation finished":
			results = append(results, row)
		}
	}
	require.Len(t, decisions, 2)
	require.Len(t, results, 2)
	for i, result := range results {
		assert.Equal(t, int64(i+1), decisions[i].Previous)
		assert.Equal(t, int64(3), decisions[i].Target)
		assert.Equal(t, decisions[i].Previous, result.Previous)
		assert.Equal(t, decisions[i].Target, result.Target)
		assert.Equal(t, "apply_migrations", result.Stage)
	}
	assert.Equal(t, "failed", results[0].Outcome)
	assert.Equal(t, []int64{2}, results[0].Applied)
	assert.EqualValues(t, 3, results[0].Failed)
	assert.Contains(t, results[0].Error, "missing_fixture")
	assert.Equal(t, "migrated", results[1].Outcome)
	assert.Equal(t, []int64{3}, results[1].Applied)
	assert.Zero(t, results[1].Failed)
	assert.Empty(t, results[1].Error)
}
