package memory

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/viking/vikingtest"
)

func TestWorkspaceExtractionContinuesAfterAnotherScopeFails(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store, err := storetest.OpenDatabase(ctx, filepath.Join(root, sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	identity := sqlite.Identity{Channel: "telegram", Connector: "bot", Principal: "owner",
		ChatKind: "group", Chat: "group", Thread: "root"}
	authorize := func(context.Context, sqlite.Identity) error { return nil }
	start := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	writeTurn := func(scope sqlite.Scope, body string, excluded bool) int64 {
		t.Helper()
		id, err := store.StartTurn(ctx, scope, sqlite.Input{Body: body}, excluded, start)
		require.NoError(t, err)
		require.NoError(t, store.FinishTurn(ctx, scope, id, "silent", nil, start))
		return id
	}
	a, err := store.Resolve(ctx, identity, nil, authorize)
	require.NoError(t, err)
	failedTurn := writeTurn(a, "failure", false)
	failedEpoch, err := store.ActiveEpoch(ctx, a)
	require.NoError(t, err)
	require.NoError(t, store.Compact(ctx, a, failedEpoch.ID, failedTurn, failedTurn, "earlier context", true, start))
	later := writeTurn(a, "later epoch", false)
	identity.Thread = "topic:42"
	b, err := store.Resolve(ctx, identity, nil, authorize)
	require.NoError(t, err)
	writeTurn(b, "excluded", true)
	last := writeTurn(b, "eligible", false)
	var seen []string
	worker, err := Open(root, new(vikingtest.Entries), nil, func(_ context.Context, _ sqlite.Scope, payload string, ids []string) (string, error) {
		require.Empty(t, ids)
		var input dailyInput
		require.NoError(t, json.Unmarshal([]byte(payload), &input))
		require.Len(t, input.Turns, 1)
		seen = append(seen, input.Turns[0].User)
		if input.Turns[0].User == "failure" {
			return "", context.DeadlineExceeded
		}
		return `[]`, nil
	}, zap.NewNop())
	require.NoError(t, err)
	defer worker.Close()
	require.NoError(t, worker.ActivateWorkspaceMemory(ctx, store, "UTC", start,
		func(ctx context.Context, after int64, limit int) ([]sqlite.ScopedIdentity, int64, error) {
			return store.AuthorizedPage(ctx, identity.Channel, identity.Connector, identity.Principal, after, limit, authorize)
		}))
	worker.drainWorkspace(ctx)
	assert.Equal(t, []string{"failure", "eligible"}, seen)
	aEpoch, err := store.Epoch(ctx, a, failedEpoch.ID)
	require.NoError(t, err)
	assert.Zero(t, aEpoch.MemorizedThrough)
	bEpoch, err := store.ActiveEpoch(ctx, b)
	require.NoError(t, err)
	assert.Equal(t, last, bEpoch.MemorizedThrough)

	// The next scan skips the previously failed epoch.
	worker.drainWorkspace(ctx)
	require.Equal(t, []string{"failure", "eligible", "later epoch"}, seen)
	aEpoch, err = store.ActiveEpoch(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, later, aEpoch.MemorizedThrough)

	// After exhausting newer epochs, the failed epoch is eligible for retry.
	worker.drainWorkspace(ctx)
	require.Equal(t, []string{"failure", "eligible", "later epoch", "failure"}, seen)
}

func openTestWorkspace(t *testing.T, channel string) (string, *sqlite.Store, sqlite.Identity, sqlite.Scope) {
	t.Helper()
	dir := t.TempDir()
	store, err := storetest.OpenDatabase(t.Context(), filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	identity := sqlite.Identity{Channel: channel, Connector: "fixture", Principal: "owner",
		ChatKind: "private", Chat: "chat", Thread: "root"}
	scope, err := store.Resolve(t.Context(), identity, nil, allowTestScope)
	require.NoError(t, err)
	return dir, store, identity, scope
}

func allowTestScope(context.Context, sqlite.Identity) error { return nil }

func finishTestTurn(t *testing.T, store *sqlite.Store, scope sqlite.Scope, input sqlite.Input, state string, now time.Time) int64 {
	t.Helper()
	id, err := store.StartTurn(t.Context(), scope, input, false, now)
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(t.Context(), scope, id, state, nil, now))
	return id
}

func TestExtractUsesCoherentVersionAndDeduplicates(t *testing.T) {
	ctx := t.Context()
	dir, store, _, scope := openTestWorkspace(t, "telegram")
	day := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	first := finishTestTurn(t, store, scope, sqlite.Input{Body: "already processed"}, "silent", day)
	e, err := store.ActiveEpoch(ctx, scope)
	require.NoError(t, err)
	require.NoError(t, store.MemorizeNoChange(ctx, scope, e.ID, 0, first))
	last := finishTestTurn(t, store, scope, sqlite.Input{Body: "new unfinished decision", Metadata: json.RawMessage(`{"reply_target":"option text"}`)}, "unfinished", day)
	calls := 0
	var added int64
	entries := new(vikingtest.Entries)
	w, err := Open(dir, entries, nil, func(_ context.Context, _ sqlite.Scope, payload string, ids []string) (string, error) {
		calls++
		require.Empty(t, ids)
		var got dailyInput
		require.NoError(t, json.Unmarshal([]byte(payload), &got))
		if calls == 1 {
			require.Equal(t, []memoryTurn{
				{ID: first, User: "already processed"},
				{ID: last, User: "new unfinished decision", ReplyTarget: "option text", Unfinished: true, New: true},
			}, got.Turns)
			added = finishTestTurn(t, store, scope, sqlite.Input{Body: "arrived during request"}, "silent", day)
			return `[{"type":"事实","title":"New decision","body":"","refs":[]}]`, nil
		}
		require.Len(t, got.Turns, 3)
		require.False(t, got.Turns[1].New)
		require.Equal(t, memoryTurn{ID: added, User: "arrived during request", New: true}, got.Turns[2])
		return `[]`, nil
	}, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	require.NoError(t, w.ExtractWorkspaceEpoch(ctx, store, scope, e.ID, day))
	advanced, err := store.Epoch(ctx, scope, e.ID)
	require.NoError(t, err)
	require.Equal(t, last, advanced.MemorizedThrough)
	require.Equal(t, added, advanced.StableThrough)
	require.NoError(t, w.ExtractWorkspaceEpoch(ctx, store, scope, e.ID, day))
	require.NoError(t, w.ExtractWorkspaceEpoch(ctx, store, scope, e.ID, day))
	require.Equal(t, 2, calls)
	body, err := entries.Existing(ctx, day)
	require.NoError(t, err)
	require.Contains(t, string(body), "# [事实] New decision")
}

func TestWorkspaceScanBoundsAndResumesAcrossChannels(t *testing.T) {
	ctx := t.Context()
	dir, store, telegram, tg := openTestWorkspace(t, "telegram")
	feishu := telegram
	feishu.Channel = "feishu"
	fs, err := store.Resolve(ctx, feishu, nil, allowTestScope)
	require.NoError(t, err)
	now := time.Now()
	first := finishTestTurn(t, store, tg, sqlite.Input{Body: "telegram fixture"}, "silent", now)
	second := finishTestTurn(t, store, fs, sqlite.Input{Body: "feishu fixture"}, "silent", now)
	var seen []string
	entries := new(vikingtest.Entries)
	w, err := Open(dir, entries, nil, func(_ context.Context, _ sqlite.Scope, payload string, _ []string) (string, error) {
		var input dailyInput
		require.NoError(t, json.Unmarshal([]byte(payload), &input))
		require.Len(t, input.Turns, 1)
		seen = append(seen, input.Turns[0].User)
		return `[]`, nil
	}, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	// Empty advancing pages represent candidates denied by the scope provider.
	require.NoError(t, w.ActivateWorkspaceMemory(ctx, store, "UTC", now,
		func(_ context.Context, after int64, limit int) ([]sqlite.ScopedIdentity, int64, error) {
			require.Equal(t, 1, limit)
			switch after {
			case 0:
				return []sqlite.ScopedIdentity{{Scope: fs, Identity: feishu}}, 1, nil
			case maxHourlyItems:
				return []sqlite.ScopedIdentity{{Scope: tg, Identity: telegram}}, after + 1, nil
			case maxHourlyItems + 1:
				return nil, after, nil
			default:
				return nil, after + 1, nil
			}
		}))
	w.drainWorkspace(ctx)
	require.Equal(t, []string{"feishu fixture"}, seen)
	epoch, err := store.ActiveEpoch(ctx, tg)
	require.NoError(t, err)
	require.Zero(t, epoch.MemorizedThrough)
	epoch, err = store.ActiveEpoch(ctx, fs)
	require.NoError(t, err)
	require.Equal(t, second, epoch.MemorizedThrough)
	w.drainWorkspace(ctx)
	require.Equal(t, []string{"feishu fixture", "telegram fixture"}, seen)
	epoch, err = store.ActiveEpoch(ctx, tg)
	require.NoError(t, err)
	require.Equal(t, first, epoch.MemorizedThrough)
}

type secondWriteFails struct {
	vikingtest.Entries
	fail bool
}

func (s *secondWriteFails) Add(ctx context.Context, day time.Time, text string) (string, error) {
	if s.fail && text == "# [事实] B" {
		return "", context.DeadlineExceeded
	}
	return s.Entries.Add(ctx, day, text)
}

func TestPartialBatchRetriesAgainstCurrentDayWithoutCheckpoint(t *testing.T) {
	for _, crossDay := range []bool{false, true} {
		name := "same day"
		if crossDay {
			name = "next day"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir, db, _, scope := openTestWorkspace(t, "telegram")
			day := time.Date(2026, 12, 16, 23, 55, 0, 0, time.UTC)
			end := finishTestTurn(t, db, scope, sqlite.Input{Body: "two decisions"}, "silent", day)
			epoch, err := db.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			entries := &secondWriteFails{fail: true}
			calls := 0
			worker, err := Open(dir, entries, nil, func(_ context.Context, _ sqlite.Scope, raw string, _ []string) (string, error) {
				calls++
				var input dailyInput
				require.NoError(t, json.Unmarshal([]byte(raw), &input))
				if calls == 1 {
					require.Empty(t, input.ExistingDaily)
					return `[{"type":"事实","title":"A","body":"","refs":[]},{"type":"事实","title":"B","body":"","refs":[]}]`, nil
				}
				if crossDay {
					require.Empty(t, input.ExistingDaily)
					return `[{"type":"事实","title":"A","body":"","refs":[]},{"type":"事实","title":"B","body":"","refs":[]}]`, nil
				}
				require.Equal(t, "# [事实] A", input.ExistingDaily)
				return `[{"type":"事实","title":"B","body":"","refs":[]}]`, nil
			}, zap.NewNop())
			require.NoError(t, err)
			defer worker.Close()
			worker.loc = time.UTC
			require.Error(t, worker.ExtractWorkspaceEpoch(ctx, db, scope, epoch.ID, day))
			saved, err := db.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			require.Zero(t, saved.MemorizedThrough)
			require.Nil(t, saved.PendingDay)
			body, err := entries.Existing(ctx, day)
			require.NoError(t, err)
			require.Equal(t, "# [事实] A", body)
			retry := day
			if crossDay {
				retry = day.Add(time.Hour)
			}
			entries.fail = false
			require.NoError(t, worker.ExtractWorkspaceEpoch(ctx, db, scope, epoch.ID, retry))
			saved, err = db.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			require.Equal(t, end, saved.MemorizedThrough)
			body, err = entries.Existing(ctx, retry)
			require.NoError(t, err)
			require.Equal(t, "# [事实] A\n\n# [事实] B", body)
			require.Equal(t, 2, calls)
		})
	}
}
