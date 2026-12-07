package single

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/vision"
)

var fixtureTime = time.Date(2026, 12, 7, 23, 59, 0, 0, time.UTC)

func allowFixture(_ context.Context, _ Identity) error { return nil }

func fixtureScope(t *testing.T, store *Store, channel, thread string) Scope {
	t.Helper()
	scope, err := store.Resolve(t.Context(), Identity{Channel: channel, Connector: "connection", Principal: "owner",
		ChatKind: "group", Chat: "group", Thread: thread}, nil, allowFixture)
	require.NoError(t, err)
	return scope
}

func fixtureStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), Filename)
	store, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	return store, path
}

func pointer[T any](v T) *T { return &v }

func TestWorkspaceSchemaAndAuthorization(t *testing.T) {
	for _, channels := range [][]string{{"telegram"}, {"feishu"}, {"telegram", "feishu"}} {
		t.Run(channels[0]+"/"+channels[len(channels)-1], func(t *testing.T) {
			store, _ := fixtureStore(t)
			ctx := t.Context()
			for _, channel := range channels {
				a := fixtureScope(t, store, channel, "root")
				b := fixtureScope(t, store, channel, "topic:99")
				require.NotEqual(t, a.ID(), b.ID())
				key := Identity{Channel: channel, Connector: "connection", Principal: "owner",
					ChatKind: "group", Chat: "group", Thread: "root"}
				matched, err := store.Lookup(ctx, key, allowFixture)
				require.NoError(t, err)
				require.Equal(t, a.ID(), matched.ID())
				deny := func(context.Context, Identity) error { return ErrNotFound }
				_, err = store.Lookup(ctx, key, deny)
				require.ErrorIs(t, err, ErrNotFound)
				scopes, cursor, err := store.AuthorizedPage(ctx, channel, "connection", "owner", 0, 4, deny)
				require.NoError(t, err)
				assert.Empty(t, scopes)
				assert.Equal(t, b.ID(), cursor)
			}
			rows, err := store.db.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT GLOB 'sqlite_*' ORDER BY name")
			require.NoError(t, err)
			defer rows.Close()
			var names []string
			for rows.Next() {
				var name string
				require.NoError(t, rows.Scan(&name))
				names = append(names, name)
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, []string{"channel_chats", "context_epochs", "conversations", "images", "inbound_media",
				"memory_rollup_results", "memory_rollup_settings", "session_tickers", "shell_jobs", "ticker_events",
				"tool_calls", "turn_steps", "turns"}, names)
		})
	}
}

func TestOrderedHistoryAndMediaIsolation(t *testing.T) {
	ctx := t.Context()
	store, path := fixtureStore(t)
	a := fixtureScope(t, store, "telegram", "topic:7")
	b := fixtureScope(t, store, "telegram", "topic:9")
	c := fixtureScope(t, store, "feishu", "root")
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()

	var data [2]bytes.Buffer
	for i := range data {
		pixel := image.NewRGBA(image.Rect(0, 0, 1, 1))
		pixel.SetRGBA(0, 0, color.RGBA{R: uint8(i * 255), A: 255})
		require.NoError(t, png.Encode(&data[i], pixel))
	}
	aRoot, aMedia, err := store.OpenMedia(root, a)
	require.NoError(t, err)
	defer aRoot.Close()
	bRoot, bMedia, err := store.OpenMedia(root, b)
	require.NoError(t, err)
	defer bRoot.Close()
	first, err := aMedia.Put(ctx, bytes.NewReader(data[0].Bytes()))
	require.NoError(t, err)
	second, err := aMedia.Put(ctx, bytes.NewReader(data[1].Bytes()))
	require.NoError(t, err)
	duplicate, err := bMedia.Put(ctx, bytes.NewReader(data[0].Bytes()))
	require.NoError(t, err)
	assert.Equal(t, first, duplicate)
	_, err = bMedia.Get(ctx, second)
	require.ErrorIs(t, err, vision.ErrImageNotFound)
	_, err = store.StartTurn(ctx, b, Input{ImageIDs: []string{second}}, false, fixtureTime)
	require.ErrorIs(t, err, vision.ErrImageNotFound)
	id, err := store.StartTurn(ctx, a, Input{Body: "A", ImageIDs: []string{second, first, second}}, false, fixtureTime)
	require.NoError(t, err)
	bad := []Call{{Name: "tool", Arguments: "null"}}
	_, err = store.AppendToolRound(ctx, a, id, "", bad)
	require.Error(t, err)
	calls := []Call{{ProviderID: "one", Name: "inspect", Arguments: `{"x":1}`}}
	seq, err := store.AppendToolRound(ctx, a, id, "", calls)
	require.NoError(t, err)
	require.EqualValues(t, 1, seq)
	require.ErrorIs(t, store.RecordToolResult(ctx, b, id, seq, 0, "wrong scope", nil), ErrConflict)
	require.NoError(t, store.RecordToolResult(ctx, a, id, seq, 0, "", []string{first, second}))
	require.ErrorIs(t, store.RecordToolResult(ctx, a, id, seq, 0, "overwrite", nil), ErrConflict)
	require.NoError(t, store.AppendInput(ctx, a, id, Input{Body: "B", Metadata: []byte(`{"quote":"reference"}`)}))
	_, err = store.AppendToolRound(ctx, a, id, "again", calls)
	require.NoError(t, err)
	parts := []MediaPart{{MessageKey: "11", Kind: "image", ImageID: &first}, {MessageKey: "12", Kind: "image", ImageID: &second}}
	require.Error(t, store.SaveMedia(ctx, b, root, pointer("album"), parts))
	none, err := store.MediaByMessage(ctx, b, "11")
	require.NoError(t, err)
	require.Empty(t, none)
	require.NoError(t, store.SaveMedia(ctx, a, root, pointer("album"), parts))
	for _, part := range parts {
		group, err := store.MediaByMessage(ctx, a, part.MessageKey)
		require.NoError(t, err)
		assert.Equal(t, parts, group)
	}
	doc := []MediaPart{{MessageKey: "13", Kind: "document", FileRef: pointer("test.txt")}}
	require.NoError(t, aRoot.WriteFile("test.txt", []byte("text"), 0600))
	require.NoError(t, store.SaveMedia(ctx, a, root, nil, doc))
	f, err := store.OpenAttachment(ctx, a, root, "13", 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = store.OpenAttachment(ctx, b, root, "13", 0)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = store.StartTurn(ctx, c, Input{ImageIDs: []string{first}}, false, fixtureTime)
	assert.ErrorIs(t, err, vision.ErrImageNotFound)

	reopened, err := Open(ctx, path)
	require.NoError(t, err)
	defer reopened.Close()
	recovered := fixtureScope(t, reopened, "telegram", "topic:7")
	require.NoError(t, reopened.Recover(ctx, recovered, fixtureTime.Add(time.Hour)))
	history, err := reopened.History(ctx, recovered, 0, id, 8)
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Len(t, history[0].Steps, 4)
	assert.Equal(t, "unfinished", history[0].State)
	assert.Equal(t, []string{second, first, second}, history[0].Steps[0].ImageIDs)
	require.Len(t, history[0].Steps[1].Calls, 1)
	assert.Equal(t, []string{first, second}, history[0].Steps[1].Calls[0].ImageIDs)
	assert.Equal(t, "B", history[0].Steps[2].Body)
	require.Len(t, history[0].Steps[3].Calls, 1)
	assert.Nil(t, history[0].Steps[3].Calls[0].Result)
	assert.Contains(t, history[0].Steps[3].Calls[0].HistoryResult(), "execution status unknown")
	require.ErrorIs(t, reopened.AppendInput(ctx, recovered, id, Input{Body: "late"}), ErrNotFound)
	var replayIDs []string
	_, err = reopened.Replay(ctx, recovered, root, 0, id, 8, func(_, _ int64, _ int, id string, _ vision.Image) {
		replayIDs = append(replayIDs, id)
	})
	require.NoError(t, err)
	assert.Equal(t, []string{second, first, second, first, second}, replayIDs)
	rec, err := (imageCatalog{store: store, scope: a}).LookupContent(ctx, first)
	require.NoError(t, err)
	require.NoError(t, aRoot.Remove(filepath.Join("image", rec.Digest[:2], rec.Digest+rec.Suffix)))
	page, err := reopened.Replay(ctx, recovered, root, 0, id, 8, nil)
	require.Error(t, err)
	require.Empty(t, page)
	_, err = bMedia.Get(ctx, first)
	require.NoError(t, err)
}

func TestCompactionResetAndDailyCheckpoint(t *testing.T) {
	store, path := fixtureStore(t)
	ctx := t.Context()
	scope := fixtureScope(t, store, "feishu", "root")
	other := fixtureScope(t, store, "telegram", "root")
	require.NoError(t, store.SetModel(ctx, scope, pointer("model")))
	require.NoError(t, store.SetRoute(ctx, scope, 0, pointer("route")))
	first, err := store.StartTurn(ctx, scope, Input{Body: "covered"}, false, fixtureTime)
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(ctx, scope, first, "answered", pointer("answer"), fixtureTime))
	foreign, err := store.StartTurn(ctx, other, Input{}, false, fixtureTime)
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(ctx, other, foreign, "silent", nil, fixtureTime))
	tail, err := store.StartTurn(ctx, scope, Input{Body: "retained"}, false, fixtureTime)
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(ctx, scope, tail, "silent", nil, fixtureTime))
	epoch, err := store.ActiveEpoch(ctx, scope)
	require.NoError(t, err)
	require.ErrorIs(t, store.Compact(ctx, scope, epoch.ID, tail, foreign, "invalid", true, fixtureTime), ErrConflict)
	running, err := store.StartTurn(ctx, scope, Input{Body: "new stable version"}, false, fixtureTime)
	require.NoError(t, err)
	require.NoError(t, store.Compact(ctx, scope, epoch.ID, tail, first, "summary", true, fixtureTime))
	next, err := store.ActiveEpoch(ctx, scope)
	require.NoError(t, err)
	assert.Equal(t, first, next.BaseThrough)
	assert.Equal(t, tail, next.OwnedAfter)
	assert.Equal(t, tail, next.MemorizedThrough)
	require.NoError(t, store.PrepareDaily(ctx, scope, epoch.ID, 0, first, "2026-12-07"))
	require.NoError(t, store.FinishTurn(ctx, scope, running, "silent", nil, fixtureTime))

	reopened, err := Open(ctx, path)
	require.NoError(t, err)
	defer reopened.Close()
	scope = fixtureScope(t, reopened, "feishu", "root")
	pending, err := reopened.PendingEpochs(ctx, scope, 0, 8)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	require.NotNil(t, pending[0].PendingDay)
	assert.Equal(t, "2026-12-07", *pending[0].PendingDay)
	require.ErrorIs(t, reopened.ConfirmDaily(ctx, scope, epoch.ID, 0, first, "2026-12-08"), ErrConflict)
	require.NoError(t, reopened.ConfirmDaily(ctx, scope, epoch.ID, 0, first, "2026-12-07"))
	pending, err = reopened.PendingEpochs(ctx, scope, 0, 8)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	assert.Equal(t, first, pending[0].MemorizedThrough)
	assert.Equal(t, tail, pending[0].StableThrough)
	now := fixtureTime.Add(2 * time.Minute)
	require.NoError(t, reopened.Reset(ctx, scope, now))
	reset, err := reopened.ActiveEpoch(ctx, scope)
	require.NoError(t, err)
	assert.Equal(t, running, reset.BaseThrough)
	assert.Empty(t, reset.Summary)
	settings, err := reopened.Settings(ctx, scope)
	require.NoError(t, err)
	require.NotNil(t, settings.Model)
	assert.Equal(t, "model", *settings.Model)
	assert.Nil(t, settings.Route)
	assert.EqualValues(t, 1, settings.Generation)
	history, err := reopened.History(ctx, scope, 0, running, 8)
	require.NoError(t, err)
	assert.Len(t, history, 3)
}

func TestTickerAndJobClaims(t *testing.T) {
	store, path := fixtureStore(t)
	ctx := t.Context()
	scope := fixtureScope(t, store, "telegram", "root")
	other := fixtureScope(t, store, "feishu", "root")
	plan := conversation.Ticker{Name: "timer", Description: "old", IntervalMinutes: 3, NextAt: fixtureTime}
	require.NoError(t, store.SetTicker(ctx, scope, plan))
	fired, err := store.FireTickers(ctx, scope, fixtureTime.Add(3*time.Minute), 8)
	require.NoError(t, err)
	require.Equal(t, 2, fired)
	plan.Description = "replacement"
	require.NoError(t, store.SetTicker(ctx, scope, plan))
	require.NoError(t, store.StartJob(ctx, scope, 0, "exited", "job"))
	require.NoError(t, store.StartJob(ctx, scope, 0, "running", "job"))
	require.NoError(t, store.FinishJob(ctx, scope, 0, conversation.ShellJob{
		ID: "exited", State: conversation.ShellExited, ExitCode: pointer(0),
	}))
	_, err = store.ReadJob(ctx, other, "exited")
	require.ErrorIs(t, err, conversation.ErrShellJobNotFound)

	reopened, err := Open(ctx, path)
	require.NoError(t, err)
	defer reopened.Close()
	scope = fixtureScope(t, reopened, "telegram", "root")
	require.NoError(t, reopened.Recover(ctx, scope, fixtureTime))
	job, err := reopened.ReadJob(ctx, scope, "running")
	require.NoError(t, err)
	require.Equal(t, conversation.ShellInterruptedRestart, job.State)
	plans, err := reopened.ListTickers(ctx, scope)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	assert.Equal(t, "replacement", plans[0].Description)
	target := EventTarget{Now: fixtureTime, TurnID: 999}
	_, _, err = reopened.ClaimTickerEvents(ctx, scope, target, 8)
	require.ErrorIs(t, err, ErrNotFound)
	_, _, err = reopened.ClaimJobExits(ctx, scope, target, 8)
	require.ErrorIs(t, err, ErrNotFound)
	target.TurnID = 0
	turn, events, err := reopened.ClaimTickerEvents(ctx, scope, target, 8)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, "old", events[0].Description)
	target.TurnID = turn
	_, exits, err := reopened.ClaimJobExits(ctx, scope, target, 8)
	require.NoError(t, err)
	require.Len(t, exits, 1)
	history, err := reopened.History(ctx, scope, 0, turn, 8)
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Len(t, history[0].Steps, 2)
	assert.Equal(t, "ticker", history[0].Steps[0].Source)
	assert.Equal(t, "shell_completion", history[0].Steps[1].Source)
	_, exits, err = reopened.ClaimJobExits(ctx, scope, target, 8)
	require.NoError(t, err)
	assert.Empty(t, exits)
	require.NoError(t, reopened.StartJob(ctx, scope, 0, "reset", "job"))
	require.NoError(t, reopened.Reset(ctx, scope, fixtureTime))
	require.ErrorIs(t, reopened.FinishJob(ctx, scope, 0, conversation.ShellJob{
		ID: "reset", State: conversation.ShellExited, ExitCode: pointer(0),
	}), ErrConflict)
	_, err = reopened.ReadJob(ctx, scope, "reset")
	assert.ErrorIs(t, err, conversation.ErrShellJobNotFound)
}

func TestRollupLedgerAllowsHoles(t *testing.T) {
	store, _ := fixtureStore(t)
	ctx := t.Context()
	settings, err := store.ActivateRollups(ctx, "2026-12-01", "Europe/Paris")
	require.NoError(t, err)
	require.NoError(t, store.CompleteRollup(ctx, "day_to_week", "2026-12-03", "no_change"))
	unchanged, err := store.ActivateRollups(ctx, "2026-12-07", "UTC")
	require.NoError(t, err)
	assert.Equal(t, settings, unchanged)
	missing, err := store.RollupResult(ctx, "day_to_week", "2026-12-02")
	require.NoError(t, err)
	assert.Empty(t, missing)
	result, err := store.RollupResult(ctx, "day_to_week", "2026-12-03")
	require.NoError(t, err)
	assert.Equal(t, "no_change", result)
	require.ErrorIs(t, store.CompleteRollup(ctx, "day_to_week", "2026-12-03", "appended"), ErrConflict)
	require.Error(t, store.CompleteRollup(ctx, "week_to_month", "2026-12-02", "appended"))
}
