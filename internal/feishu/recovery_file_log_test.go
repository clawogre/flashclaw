package feishu

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
)

type restartFileLogRow struct {
	Message     string `json:"msg"`
	Stage       string `json:"stage"`
	Outcome     string `json:"outcome"`
	Channel     string `json:"channel"`
	Connector   string `json:"connector_id"`
	Principal   string `json:"principal_id"`
	Chat        string `json:"chat_id"`
	Thread      string `json:"thread_id"`
	Interrupted bool   `json:"interrupted"`
	OldTurn     string `json:"interrupted_turn_id"`
	NewTurn     string `json:"resume_turn_id"`
	MessageID   string `json:"message_id"`
	Previous    string `json:"previous_notice_message_id"`
}

func (r restartFileLogRow) event() string { return r.Stage + ":" + r.Outcome }

func restartFileLogFixture(t *testing.T, ctx context.Context) (context.Context, func() []restartFileLogRow) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	read := func() []restartFileLogRow {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
		require.NoError(t, err)
		var rows []restartFileLogRow
		for _, path := range paths {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
				if line == "" {
					continue
				}
				var row restartFileLogRow
				require.NoError(t, json.Unmarshal([]byte(line), &row))
				if row.Message == "restart recovery" {
					rows = append(rows, row)
					assert.NotContains(t, line, "fresh detail")
					assert.NotContains(t, line, "drop this text")
				}
			}
		}
		return rows
	}
	return servicelog.WithLogger(ctx, daily.Logger()), read
}

func assertRestartFileLog(t *testing.T, rows []restartFileLogRow, identity sqlite.Identity, interrupted bool, notice string) {
	t.Helper()
	steps := []string{"save_marker:saved", "shutdown_notice:" + notice, "claim:claimed", "restart_notice:" + notice, "resume_dispatch:dispatched", "resume_turn:started"}
	require.Len(t, rows, len(steps))
	for i, row := range rows {
		assert.Equal(t, steps[i], row.event())
		assert.Equal(t, identity.Channel, row.Channel)
		assert.Equal(t, identity.Connector, row.Connector)
		assert.Equal(t, identity.Principal, row.Principal)
		assert.Equal(t, identity.Chat, row.Chat)
		assert.Equal(t, identity.Thread, row.Thread)
	}
	assert.Equal(t, interrupted, rows[0].Interrupted)
	if interrupted {
		assert.NotEmpty(t, rows[0].OldTurn)
	} else {
		assert.Empty(t, rows[0].OldTurn)
	}
	assert.NotEmpty(t, rows[5].NewTurn)
	assert.NotEqual(t, rows[0].OldTurn, rows[5].NewTurn)
	if notice == "acknowledged" {
		assert.Equal(t, "om_receipt", rows[1].MessageID)
		assert.Equal(t, "om_receipt", rows[2].Previous)
		assert.Equal(t, "om_receipt", rows[3].MessageID)
	} else {
		assert.Empty(t, rows[1].MessageID)
		assert.Empty(t, rows[2].Previous)
		assert.Empty(t, rows[3].MessageID)
	}
}
