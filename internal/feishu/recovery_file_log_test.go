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

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
)

type restartFileLogRow struct {
	Message     string `json:"msg"`
	Stage       string `json:"stage"`
	Outcome     string `json:"outcome"`
	Reason      string `json:"reason"`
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

func TestRestartFileLogDistinguishesNoMarkerFromLostAuthorization(t *testing.T) {
	ctx, read := restartFileLogFixture(t, t.Context())
	store, channels := storetest.Open(t, t.TempDir())
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private", privateAuthorized: true})
	resolveFixtureScope(t, store, scope)
	b := bot{cfg: fixtureConfig}
	identity := feishuIdentity(scope)
	logger := zap.NewNop()
	announce := func(context.Context, conversation.RecoveryProgress) (conversation.RecoveryProgress, error) {
		t.Fatal("notice should not run without a marker or after authorization is lost")
		return conversation.RecoveryProgress{}, nil
	}
	turn := func(context.Context) { t.Fatal("restart turn should not run") }
	channels.RestartRecovery(identity, b.authorizeIdentity).Resume(ctx, logger, func(context.Context) bool { return true }, announce, turn)
	require.NoError(t, channels.RestartRecovery(identity, b.authorizeIdentity).Save(ctx, conversation.RecoveryProgress{}))
	checks := 0
	channels.RestartRecovery(identity, b.authorizeIdentity).Resume(ctx, logger, func(context.Context) bool {
		checks++
		return checks == 1
	}, announce, turn)

	rows := read()
	require.Len(t, rows, 3)
	assert.Equal(t, "claim:no_marker", rows[0].event())
	assert.Equal(t, "claim:claimed", rows[1].event())
	assert.Equal(t, "restart_notice:skipped", rows[2].event())
	assert.Equal(t, "not_authorized_or_not_owner", rows[2].Reason)
	for _, row := range rows {
		assert.Equal(t, identity.Chat, row.Chat)
		assert.Equal(t, identity.Thread, row.Thread)
		assert.Empty(t, row.MessageID)
	}
}
