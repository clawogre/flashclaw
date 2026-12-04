package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

const scopedImageID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png"

func TestScopedFeishuEpochs(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path)
	topic := conversation.Key{ChatID: -100123, ThreadID: 42}
	var notifications []int64
	notify := func(id int64) { notifications = append(notifications, id) }
	require.NoError(t, store.EnableEpochs(ctx, notify))
	first, err := store.BeginImageTurn(ctx, topic, "original Telegram topic", "Telegram target", []string{scopedImageID})
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(ctx, topic, first, "Telegram reply"))
	require.Len(t, notifications, 1)
	telegramID := notifications[0]
	require.NoError(t, store.AdvanceEpochMemory(ctx, telegramID, first))
	pending, err := store.BeginTurn(ctx, topic, "pending Telegram work")
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(ctx, topic, pending, "pending reply"))
	telegram, err := store.Epoch(ctx, telegramID)
	require.NoError(t, err)
	require.Equal(t, first, telegram.MemoryVersion)
	require.Equal(t, pending, telegram.CurrentVersion)

	scope := FeishuScope{AppID: "cli_first", UserOpenID: "ou_first", ChatID: "oc_same", ChatKind: "group"}
	otherApp, otherAccount := scope, scope
	otherApp.AppID = "cli_second"
	otherAccount.UserOpenID = "ou_second"
	allowed := map[FeishuScope]bool{scope: true, otherApp: true, otherAccount: true}
	authorize := func(_ context.Context, scope FeishuScope) bool { return allowed[scope] }
	keys := make([]conversation.Key, 0, 3)
	sources := make([]*ScopedFeishuEpochs, 0, 3)
	for _, scoped := range []FeishuScope{scope, otherApp, otherAccount} {
		key, err := store.ResolveFeishuKey(ctx, scoped)
		require.NoError(t, err)
		source, err := store.BindFeishuEpochs(ctx, key, scoped, authorize)
		require.NoError(t, err)
		keys = append(keys, key)
		sources = append(sources, source)
	}
	require.NotEqual(t, keys[0], keys[1])
	require.NotEqual(t, keys[0], keys[2])
	_, err = store.BindFeishuEpochs(ctx, keys[0], otherApp, authorize)
	require.Error(t, err)
	_, err = store.BindFeishuEpochs(ctx, conversation.Key{ThreadID: -999}, scope, authorize)
	require.ErrorIs(t, err, sql.ErrNoRows)

	epochs, stable, unfinished := make([]int64, 3), make([]int64, 3), make([]int64, 3)
	for i, key := range keys {
		// Seed the shared lifecycle directly while mapped runtime writes remain history-only.
		stable[i] = seedScopedEpochTurn(t, store, key, "stable Feishu text", "text target")
		require.NoError(t, store.finishEpochTurn(ctx, key, db.FinishTurnParams{
			ID: stable[i], ChatID: key.ChatID, ThreadID: int64(key.ThreadID), AssistantText: "text reply",
		}))
		unfinished[i] = seedScopedEpochTurn(t, store, key, "unfinished Feishu text", "")
		epochs[i], err = sources[i].NextPendingEpoch(ctx, 0)
		require.NoError(t, err)
		require.NoError(t, sources[i].RecordDailyCommit(ctx, epochs[i], "2026-12-05"))
	}

	t.Run("foreign epochs and revoked source", func(t *testing.T) {
		source := sources[0]
		for _, id := range []int64{telegramID, epochs[1], epochs[2]} {
			foreign, err := store.memoryEpoch(ctx, id)
			require.NoError(t, err)
			_, err = source.Epoch(ctx, id)
			require.ErrorIs(t, err, sql.ErrNoRows)
			_, err = source.EpochTurns(ctx, foreign, 0, 16)
			require.ErrorIs(t, err, sql.ErrNoRows)
			foreign.Key = keys[0]
			_, err = source.EpochTurns(ctx, foreign, 0, 16)
			require.ErrorIs(t, err, sql.ErrNoRows)
			require.ErrorIs(t, source.Advance(ctx, id, foreign.CurrentVersion), sql.ErrNoRows)
			require.ErrorIs(t, source.RecordDailyCommit(ctx, id, "2026-12-06"), sql.ErrNoRows)
			_, err = source.DailyCommit(ctx, id)
			require.ErrorIs(t, err, sql.ErrNoRows)
		}
		own, err := source.Epoch(ctx, epochs[0])
		require.NoError(t, err)
		own.Key = topic
		_, err = source.EpochTurns(ctx, own, 0, 16)
		require.Error(t, err)

		allowed[scope] = false
		defer func() { allowed[scope] = true }()
		_, err = source.NextPendingEpoch(ctx, 0)
		require.Error(t, err)
		require.Error(t, source.Advance(ctx, epochs[0], stable[0]))
	})

	t.Run("scoped recovery and legacy fences", func(t *testing.T) {
		idle := func(recover func() error) error { return recover() }
		live := func(func() error) error { return nil }
		captured, err := sources[0].Epoch(ctx, epochs[0])
		require.NoError(t, err)
		require.NoError(t, sources[1].RecoverInterruptedTurns(ctx, live))
		require.NoError(t, store.FinalizeUnfinishedEpochTurn(ctx, topic, unfinished[1]))
		require.NoError(t, store.EnableEpochs(ctx, notify))
		require.NoError(t, store.RecoverMemoryEpochs(ctx))
		require.NoError(t, sources[0].RecoverInterruptedTurns(ctx, idle))
		require.Equal(t, []int64{telegramID, telegramID}, notifications)
		require.NoError(t, store.DisableEpochs(ctx))
		for i, source := range sources {
			row, err := store.q.ActiveEpoch(ctx, db.ActiveEpochParams{ChatID: 0, ThreadID: int64(keys[i].ThreadID)})
			require.NoError(t, err)
			want := stable[i]
			if i == 0 {
				want = unfinished[i]
			}
			require.Equal(t, want, row.CurrentVersion)
			id, err := source.NextPendingEpoch(ctx, 0)
			require.NoError(t, err)
			require.Equal(t, epochs[i], id)
			_, err = store.Epoch(ctx, id)
			require.ErrorIs(t, err, sql.ErrNoRows)
			own, err := source.Epoch(ctx, id)
			require.NoError(t, err)
			_, err = store.EpochTurns(ctx, own, 0, 16)
			require.ErrorIs(t, err, sql.ErrNoRows)
			require.ErrorIs(t, store.AdvanceEpochMemory(ctx, id, want), sql.ErrNoRows)
			require.ErrorIs(t, store.AdvanceFeishuEpochMemory(ctx, id, want), sql.ErrNoRows)
			require.ErrorIs(t, store.RecordFeishuDailyCommit(ctx, id, "2026-12-06"), sql.ErrNoRows)
		}
		_, err = store.NextFeishuMemoryEpoch(ctx, telegramID)
		require.ErrorIs(t, err, sql.ErrNoRows)
		turns, err := sources[0].EpochTurns(ctx, captured, 0, 16)
		require.NoError(t, err)
		require.Len(t, turns, 1)
		require.Equal(t, stable[0], turns[0].ID)
		recovered, err := sources[0].Epoch(ctx, epochs[0])
		require.NoError(t, err)
		turns, err = sources[0].EpochTurns(ctx, recovered, stable[0], 16)
		require.NoError(t, err)
		require.Len(t, turns, 1)
		require.Equal(t, unfinished[0], turns[0].ID)
		require.True(t, turns[0].Unfinished())
		require.NoError(t, sources[0].Advance(ctx, epochs[0], unfinished[0]))
		for i, source := range sources {
			day, err := source.DailyCommit(ctx, epochs[i])
			require.NoError(t, err)
			if i == 0 {
				require.Empty(t, day)
				_, err := source.NextPendingEpoch(ctx, 0)
				require.ErrorIs(t, err, sql.ErrNoRows)
			} else {
				require.Equal(t, "2026-12-05", day)
				e, err := source.Epoch(ctx, epochs[i])
				require.NoError(t, err)
				require.Zero(t, e.MemoryVersion)
			}
		}
		reader, err := OpenEpochReader(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reader.Close() })
		got, err := reader.Epoch(ctx, telegramID)
		require.NoError(t, err)
		require.Equal(t, telegram, got)
		turns, err = reader.EpochTurns(ctx, got, 0, 16)
		require.NoError(t, err)
		require.Len(t, turns, 2)
		require.Equal(t, []string{scopedImageID}, turns[0].ImageIDs)
		require.Equal(t, "Telegram target", turns[0].MemoryReplyTarget)
		_, err = store.q.ActiveEpoch(ctx, db.ActiveEpochParams{ChatID: topic.ChatID, ThreadID: int64(topic.ThreadID)})
		require.ErrorIs(t, err, sql.ErrNoRows)
	})
}

func seedScopedEpochTurn(t *testing.T, store *Store, key conversation.Key, text, target string) int64 {
	t.Helper()
	id, err := store.beginEpochTurn(t.Context(), key, db.BeginTurnParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), UserText: text, ImageIds: `["` + scopedImageID + `"]`,
	}, target)
	require.NoError(t, err)
	return id
}

func TestScopedFeishuEpochImageProjection(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path)
	scope := FeishuScope{AppID: "cli_first", UserOpenID: "ou_first", ChatID: "oc_same", ChatKind: "p2p"}
	key, err := store.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	historical, err := store.BeginImageTurn(ctx, key, "historical image", "", []string{scopedImageID})
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(ctx, key, historical, "history-only reply"))
	active := seedScopedEpochTurn(t, store, key, "", "quoted question")
	round, err := store.SaveToolRound(ctx, key, active, "", []conversation.ToolCall{{
		ID: "lookup", Name: conversation.ImageRetrievalTool, Arguments: `{"image_id":"` + scopedImageID + `"}`,
	}})
	require.NoError(t, err)
	require.NoError(t, store.SaveToolResult(ctx, key, active, round, 0, conversation.ImageToolResult(scopedImageID)))
	require.NoError(t, store.finishEpochTurn(ctx, key, db.FinishTurnParams{
		ID: active, ChatID: key.ChatID, ThreadID: int64(key.ThreadID), AssistantText: "active text reply",
	}))
	reader, err := OpenEpochReader(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	source, err := reader.BindFeishuEpochs(ctx, key, scope, func(context.Context, FeishuScope) bool { return true })
	require.NoError(t, err)
	id, err := source.NextPendingEpoch(ctx, 0)
	require.NoError(t, err)
	e, err := source.Epoch(ctx, id)
	require.NoError(t, err)
	require.Equal(t, historical, e.MemoryVersion)
	turns, err := source.EpochTurns(ctx, e, 0, 16)
	require.NoError(t, err)
	require.Equal(t, []conversation.StoredTurn{{
		ID:                active,
		User:              "User sent an image.",
		Assistant:         "active text reply",
		MemoryReplyTarget: "quoted question",
	}}, turns)
	chat, err := store.OldestTurns(ctx, key, 0, active, 16)
	require.NoError(t, err)
	require.Len(t, chat, 2)
	require.Equal(t, []string{scopedImageID}, chat[0].ImageIDs)
	require.Equal(t, []string{scopedImageID}, chat[1].ImageIDs)
	require.Equal(t, []string{scopedImageID}, chat[1].RetrievedImageIDs())
}
