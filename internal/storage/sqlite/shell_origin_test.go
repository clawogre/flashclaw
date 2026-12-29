package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
)

func TestShellCompletionOriginUsesPersistedToolTurn(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), Filename))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	key := conversation.Key{ChatID: -3, ThreadID: 4}
	otherKey := conversation.Key{ChatID: key.ChatID, ThreadID: 5}
	identity := Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", ChatKind: "group", Chat: "-3", Thread: "topic:4"}
	other := identity
	other.Thread = "topic:5"
	allowed := true
	authorize := func(context.Context, Identity) error {
		if !allowed {
			return ErrNotFound
		}
		return nil
	}
	history, err := store.BindTextHistory(ctx, identity, nil, key, authorize, false)
	require.NoError(t, err)
	otherHistory, err := store.BindTextHistory(ctx, other, nil, otherKey, authorize, false)
	require.NoError(t, err)
	jobs := new(ChannelJobs)
	jobs.Bind(&ChannelSession{Key: key, History: history})
	generation, err := jobs.ShellGeneration(ctx, key)
	require.NoError(t, err)
	scope := conversation.ShellJobScope{Key: key, Generation: generation}
	linked, standalone := generatedid.New(generatedid.Job), generatedid.New(generatedid.Job)
	var rowID int64
	model := sessionHistoryModel{complete: func(ctx context.Context, _ []conversation.Message) (string, error) {
		round, err := conversation.RecordToolRound(ctx, "", []conversation.ToolCall{{ID: "fixture", Name: "exec_command", Arguments: "{}"}})
		require.NoError(t, err)
		rowID = conversation.PersistedToolTurn(ctx, key)
		require.Positive(t, rowID)
		assert.Zero(t, conversation.PersistedToolTurn(ctx, otherKey))
		// Use the same protected context lifetime as native managed job handoff.
		created, err := jobs.CreateShellJob(context.WithoutCancel(ctx), scope, linked, "fixture")
		require.NoError(t, err)
		require.True(t, created)
		err = store.startJob(ctx, otherHistory.scope, generation, generatedid.New(generatedid.Job), "foreign", rowID)
		require.ErrorIs(t, err, ErrConflict)
		require.NoError(t, round(0, "background fixture started"))
		return "fixture stored", nil
	}}
	_, err = conversation.New(model, history, key).ReplyWithInput(ctx, conversation.UserInput{Text: "Create the fixture."})
	require.NoError(t, err)
	created, err := jobs.CreateShellJob(ctx, scope, standalone, "standalone fixture")
	require.NoError(t, err)
	require.True(t, created)
	for _, id := range []string{linked, standalone} {
		job := conversation.ShellJob{ID: id, State: conversation.ShellExited, ExitCode: new(0)}
		require.NoError(t, jobs.SaveShellJob(ctx, scope, job))
		_, err := history.ClaimedShellOrigin(ctx, scope, id)
		require.ErrorIs(t, err, conversation.ErrShellJobNotFound)
	}
	claim, events, err := history.ClaimShellExits(ctx, scope, 0, 2)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.NotEqual(t, rowID, claim)
	got, err := history.ClaimedShellOrigin(ctx, scope, linked)
	require.NoError(t, err)
	assert.Equal(t, rowID, got)
	got, err = history.ClaimedShellOrigin(ctx, scope, standalone)
	require.NoError(t, err)
	assert.Zero(t, got)
	_, err = otherHistory.ClaimedShellOrigin(ctx, conversation.ShellJobScope{Key: otherKey, Generation: generation}, linked)
	require.ErrorIs(t, err, conversation.ErrShellJobNotFound)
	allowed = false
	_, err = history.ClaimedShellOrigin(ctx, scope, linked)
	require.ErrorIs(t, err, ErrNotFound)
	allowed = true
	require.NoError(t, store.Reset(ctx, history.scope, time.Now()))
	_, err = history.ClaimedShellOrigin(ctx, scope, linked)
	require.ErrorIs(t, err, conversation.ErrShellJobNotFound)
}

func TestShellOriginMigrationKeepsExistingExit(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), Filename)
	prior := fstest.MapFS{}
	for _, name := range []string{
		"migrations/00001_workspace.sql", "migrations/00002_session_id.sql",
		"migrations/00003_restart_recovery.sql", "migrations/00004_inbound_file_ref.sql",
		"migrations/00005_ticker_command.sql",
	} {
		migration, err := workspaceMigrations.ReadFile(name)
		require.NoError(t, err)
		prior[name] = &fstest.MapFile{Data: migration}
	}
	writer, _, err := openWriter(path, true)
	require.NoError(t, err)
	defer writer.Close()
	require.NoError(t, prepareSchema(ctx, writer, prior, path, true))
	_, err = writer.ExecContext(ctx, `INSERT INTO channel_chats
		(channel,connector_key,principal_key,external_chat_key,chat_kind)
		VALUES ('telegram','bot:1','2','-3','group')`)
	require.NoError(t, err)
	_, err = writer.ExecContext(ctx, `INSERT INTO conversations (chat_id,external_thread_key)
		SELECT id,'topic:4' FROM channel_chats WHERE external_chat_key='-3'`)
	require.NoError(t, err)
	jobID := generatedid.New(generatedid.Job)
	_, err = writer.ExecContext(ctx, `INSERT INTO shell_jobs
		(job_id,conversation_id,generation,name,state,exit_code,completion_pending)
		SELECT ?,id,generation,'pre-upgrade fixture','exited',0,1 FROM conversations WHERE external_thread_key='topic:4'`, jobID)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	store, err := OpenExisting(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	identity := Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", ChatKind: "group", Chat: "-3", Thread: "topic:4"}
	key := conversation.Key{ChatID: -3, ThreadID: 4}
	history, err := store.BindTextHistory(ctx, identity, nil, key, func(context.Context, Identity) error { return nil }, false)
	require.NoError(t, err)
	scope := conversation.ShellJobScope{Key: key}
	_, events, err := history.ClaimShellExits(ctx, scope, 0, 1)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, jobID, events[0].ID)
	origin, err := history.ClaimedShellOrigin(ctx, scope, jobID)
	require.NoError(t, err)
	assert.Zero(t, origin, "migration must not infer authorization from historical jobs")
}
