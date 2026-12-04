package feishu

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
)

func TestMemorySourcesRecoverOnlyAuthorizedChats(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "feishu")
	cfg := fixtureConfig
	cfg.GroupChatIDs = []string{"oc_firstgroup", "oc_secondgroup"}
	sources, err := OpenMemorySources(ctx, root, cfg, zap.NewNop())
	require.NoError(t, err)

	var calls int
	b := bot{
		cfg: cfg, state: sources.state, logger: zap.NewNop(),
		memory: Memory{Sources: sources, Load: func(context.Context) string { return "shared notes fixture" }},
		model: modelFunc(func(_ context.Context, msgs []conversation.Message) (string, error) {
			calls++
			require.Len(t, msgs, 2)
			assert.Contains(t, msgs[0].Content, "shared notes fixture")
			return "synthetic response", nil
		}),
		reply: func(context.Context, incoming, string) error { return nil },
	}
	q := newInbox(ctx, b.turn)
	defer q.close()
	rejected := fixtureEvent(t)
	fixtureGroup(rejected.Event.Message)
	rejected.Event.Message.ChatId = new(cfg.GroupChatIDs[0])
	rejected.Event.Message.Content = new(`{"text":"unmentioned fixture"}`)
	_, ok := accept(cfg, rejected)
	require.False(t, ok)
	require.NoError(t, b.receiver(q)(ctx, rejected))
	rejected.Event.Message.ChatId = new("oc_unauthorized")
	rejected.Event.Message.Content = new(`{"text":"@_user_1 unauthorized fixture"}`)
	_, ok = accept(cfg, rejected)
	require.False(t, ok)
	require.NoError(t, b.receiver(q)(ctx, rejected))
	q.close()

	want := map[string]string{}
	for i, chat := range []string{"oc_private", "oc_firstgroup", "oc_secondgroup"} {
		event := fixtureEvent(t)
		if i > 0 {
			fixtureGroup(event.Event.Message)
		}
		event.Event.Message.ChatId = new(chat)
		event.Event.Message.MessageId = new("om_shared")
		body, err := json.Marshal(map[string]string{"text": "@_user_1 fixture " + chat})
		require.NoError(t, err)
		event.Event.Message.Content = new(string(body))
		in, ok := accept(cfg, event)
		require.True(t, ok)
		want[chat] = in.text
		b.turn(ctx, in)
		b.turn(ctx, in) // Exercises persistent dedup without relying on the inbox.
	}
	require.Equal(t, 3, calls)

	// Simulate a stop after writing input but before finalizing a private turn.
	private := incoming{chat: "oc_private"}
	db, err := sqlite.Open(ctx, b.historyPath(private.chat))
	require.NoError(t, err)
	require.NoError(t, sources.enable(ctx, private, db))
	interrupted, err := db.BeginTurn(ctx, conversation.Key{}, "interrupted fixture")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, sources.Close())

	cfg.GroupChatIDs = []string{"oc_firstgroup"}
	reopened, err := OpenMemorySources(ctx, root, cfg, zap.NewNop())
	require.NoError(t, err)
	defer reopened.Close()
	seen := map[string]bool{}
	ids := map[string]bool{}
	for job := range reopened.Pending(ctx, 10) {
		assert.EqualValues(t, 1, job.ID)
		assert.False(t, ids[job.SourceID])
		ids[job.SourceID] = true
		epoch, err := job.Source.Epoch(ctx, job.ID)
		require.NoError(t, err)
		assert.Zero(t, epoch.MemoryVersion)
		rows, err := job.Source.EpochTurns(ctx, epoch, 0, 8)
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		switch rows[0].User {
		case want["oc_private"]:
			seen["oc_private"] = true
			require.Len(t, rows, 2)
			assert.Equal(t, interrupted, epoch.CurrentVersion)
			assert.True(t, rows[1].Unfinished())
		case want["oc_firstgroup"]:
			seen["oc_firstgroup"] = true
			require.Len(t, rows, 1)
		default:
			t.Fatalf("unexpected conversation %#v", rows)
		}
		require.NoError(t, job.Advance(ctx, job.ID, epoch.CurrentVersion))
	}
	assert.Equal(t, map[string]bool{"oc_private": true, "oc_firstgroup": true}, seen)
	for range reopened.Pending(ctx, 10) {
		t.Error("consumed or revoked source remained visible")
	}
	require.NoFileExists(t, b.historyPath("oc_unauthorized"))

	// A replacement at an authorized path must not inherit its registration.
	path := b.historyPath("oc_firstgroup")
	require.NoError(t, os.Rename(path, path+".old"))
	replacement, err := sqlite.Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, replacement.EnableEpochs(ctx, func(int64) {}))
	id, err := replacement.BeginTurn(ctx, conversation.Key{}, "replacement fixture")
	require.NoError(t, err)
	require.NoError(t, replacement.FinishTurn(ctx, conversation.Key{}, id, "response"))
	require.NoError(t, replacement.Close())
	for range reopened.Pending(ctx, 10) {
		t.Error("replacement source inherited the old registration")
	}
	b.memory.Sources = reopened
	b.turn(ctx, incoming{chat: "oc_firstgroup", group: true, id: "om_replacement", text: "rejected fixture"})
	require.Equal(t, 3, calls)

}

func TestMemorySourcesKeepLiveAndPausedTurnsOutOfPendingProgress(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "feishu")
	sources, err := OpenMemorySources(ctx, root, fixtureConfig, zap.NewNop())
	require.NoError(t, err)
	defer sources.Close()
	in := incoming{chat: "oc_group", group: true}
	b := bot{state: sources.state}
	history, err := sqlite.Open(ctx, b.historyPath(in.chat))
	require.NoError(t, err)
	key := conversation.Key{}
	finish := func(store *sqlite.Store, text string) int64 {
		t.Helper()
		id, err := store.BeginTurn(ctx, key, text)
		require.NoError(t, err)
		require.NoError(t, store.FinishTurn(ctx, key, id, "fixture response"))
		return id
	}

	old := finish(history, "before feature activation")
	require.NoError(t, sources.enable(ctx, in, history))
	active := sources.enter(in.chat)
	first, err := history.BeginTurn(ctx, key, "input from a live turn")
	require.NoError(t, err)
	for range sources.Pending(ctx, 32) {
		t.Error("work was published before the live turn stabilized")
	}
	require.NoError(t, history.FinishTurn(ctx, key, first, "fixture response"))
	active()
	require.NoError(t, history.Close())

	paused, err := sqlite.Open(ctx, b.historyPath(in.chat))
	require.NoError(t, err)
	require.NoError(t, paused.DisableEpochs(ctx))
	pauseID := finish(paused, "during feature suspension")
	require.NoError(t, paused.Close())

	restarted, err := sqlite.Open(ctx, b.historyPath(in.chat))
	require.NoError(t, err)
	defer restarted.Close()
	require.Error(t, sources.enable(ctx, incoming{chat: in.chat}, restarted))
	require.NoError(t, sources.enable(ctx, in, restarted))
	resumed := finish(restarted, "after resuming feature")
	for _, want := range []struct{ ownedAfter, version int64 }{{old, first}, {pauseID, resumed}} {
		count := 0
		for job := range sources.Pending(ctx, 32) {
			count++
			epoch, err := job.Source.Epoch(ctx, job.ID)
			require.NoError(t, err)
			assert.Equal(t, want.ownedAfter, epoch.OwnedAfterID)
			assert.Equal(t, want.version, epoch.CurrentVersion)
			require.NoError(t, job.Advance(ctx, job.ID, epoch.CurrentVersion))
		}
		require.Equal(t, 1, count)
	}

	// A changed authorized app or user cannot discover the old scope's rows.
	for _, scope := range []struct{ app, user string }{
		{"cli_other", fixtureConfig.UserOpenID},
		{fixtureConfig.AppID, "ou_other"},
	} {
		cfg := fixtureConfig
		cfg.AppID, cfg.UserOpenID = scope.app, scope.user
		other, err := OpenMemorySources(ctx, root, cfg, zap.NewNop())
		require.NoError(t, err)
		for range other.Pending(ctx, 32) {
			t.Error("found epochs from a different app or user")
		}
		require.NoError(t, other.Close())
	}
}

func TestCatalogFailureUsesVerifiedHistoryWithoutExtractingTheTurn(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "feishu")
	logger := zap.NewNop()
	sources, err := OpenMemorySources(ctx, root, fixtureConfig, logger)
	require.NoError(t, err)
	var replies []string
	var requests [][]conversation.Message
	b := bot{
		cfg: fixtureConfig, state: sources.state, logger: logger, memory: Memory{Sources: sources},
		model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			requests = append(requests, messages)
			return "fixture reply", nil
		}),
		reply: func(_ context.Context, in incoming, _ string) error {
			replies = append(replies, in.id)
			return nil
		},
	}
	b.turn(ctx, incoming{chat: "oc_group", group: true, id: "om_first", text: "eligible before failure"})
	require.NoError(t, sources.Close())

	// The closed catalog cannot be queried. Only the registered chat has a
	// local binding that still proves the original history scope.
	b.turn(ctx, incoming{chat: "oc_group", group: true, id: "om_degraded", text: "exclude this fixture"})
	b.turn(ctx, incoming{chat: "oc_group", group: true, id: "om_degraded", text: "duplicate fixture"})
	b.turn(ctx, incoming{chat: "oc_group", id: "om_wronggrade", text: "wrong grade fixture"})
	b.turn(ctx, incoming{chat: "oc_unbound", id: "om_unbound", text: "unverified fixture"})
	require.Equal(t, []string{"om_first", "om_degraded"}, replies)
	require.Len(t, requests, 2)
	require.Len(t, requests[1], 3)
	assert.Equal(t, "eligible before failure", requests[1][0].Content)

	reopened, err := OpenMemorySources(ctx, root, fixtureConfig, logger)
	require.NoError(t, err)
	defer reopened.Close()
	b.memory.Sources = reopened
	before := 0
	for job := range reopened.Pending(ctx, 10) {
		e, err := job.Source.Epoch(ctx, job.ID)
		require.NoError(t, err)
		require.EqualValues(t, 1, e.CurrentVersion, "a restart must not finalize the degraded input")
		before++
	}
	require.Equal(t, 1, before)
	b.turn(ctx, incoming{chat: "oc_group", group: true, id: "om_next", text: "eligible after failure"})
	require.Len(t, requests, 3)
	require.Len(t, requests[2], 5)
	assert.Equal(t, "exclude this fixture", requests[2][2].Content, "original chat history remains readable")
	jobs := 0
	for job := range reopened.Pending(ctx, 10) {
		jobs++
		e, err := job.Source.Epoch(ctx, job.ID)
		require.NoError(t, err)
		rows, err := job.Source.EpochTurns(ctx, e, 0, 16)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		assert.Equal(t, "eligible before failure", rows[0].User)
		assert.Equal(t, "eligible after failure", rows[1].User)
	}
	require.Equal(t, 1, jobs)
}

func TestHistoryOnlyTurnDoesNotPublishOrSealEpoch(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "feishu")
	logger := zap.NewNop()
	sources, err := OpenMemorySources(ctx, root, fixtureConfig, logger)
	require.NoError(t, err)
	defer sources.Close()
	group := incoming{chat: "oc_group", group: true, id: "om_historyonly", text: "history only fixture"}
	calls := 0
	b := bot{cfg: fixtureConfig, state: sources.state, logger: logger,
		model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
			calls++
			return "response", nil
		}),
		reply: func(context.Context, incoming, string) error { return nil },
	}
	// A never-registered chat can reply with memory disabled.
	b.turn(ctx, group)
	require.Equal(t, 1, calls)
	history, err := sqlite.Open(ctx, b.historyPath(group.chat))
	require.NoError(t, err)
	_, err = history.FeishuMemorySource(ctx, digest(sources.scope+digest(group.chat)))
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.NoError(t, history.Close())

	// Simulate a registered chat interrupted before normal finalization.
	history, err = sqlite.Open(ctx, b.historyPath(group.chat))
	require.NoError(t, err)
	require.NoError(t, sources.enable(ctx, group, history))
	key := conversation.Key{}
	interrupted, err := history.BeginTurn(ctx, key, "previous active input")
	require.NoError(t, err)
	require.NoError(t, history.Close())

	group.id = "om_readonly"
	b.memory.Load = func(context.Context) string { return "existing workspace notes" }
	b.turn(ctx, group)
	require.Equal(t, 2, calls)
	history, err = sqlite.Open(ctx, b.historyPath(group.chat))
	require.NoError(t, err)
	defer history.Close()
	e, err := history.Epoch(ctx, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, e.CurrentVersion, "history-only handling must not run epoch recovery")
	require.NoError(t, sources.enable(ctx, group, history))
	e, err = history.Epoch(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, interrupted, e.CurrentVersion, "the existing active epoch was recovered without the read-only turn")
}
