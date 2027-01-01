package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/generatedid"
)

type sessionHistoryModel struct {
	complete func(context.Context, []conversation.Message) (string, error)
}

func (m sessionHistoryModel) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	return m.complete(ctx, messages)
}

func (m sessionHistoryModel) Summarize(context.Context, string) (string, error) {
	return "Short summary.", nil
}

type selectingHistoryModel struct {
	sessionHistoryModel
	resolve func(string) (conversation.Model, error)
}

func (m selectingHistoryModel) ResolveTopicModel(ref, _ string) (conversation.Model, error) {
	return m.resolve(ref)
}

func TestTextSessionHistoryAcrossChannels(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), Filename)
	store, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() {
		if store != nil {
			assert.NoError(t, store.Close())
		}
	})

	key := conversation.Key{ChatID: 23, ThreadID: 4}
	telegram := Identity{Channel: "telegram", Connector: "bot", Principal: "owner",
		ChatKind: "group", Chat: "-23", Thread: "topic:4"}
	feishu := Identity{Channel: "feishu", Connector: "app", Principal: "owner",
		ChatKind: "private", Chat: "chat", Thread: "root"}
	allowed := true
	authorize := func(_ context.Context, identity Identity) error {
		if allowed && (identity == telegram || identity == feishu) {
			return nil
		}
		return ErrNotFound
	}

	tg, err := store.BindTextHistory(ctx, telegram, nil, key, authorize, false)
	require.NoError(t, err)
	fs, err := store.BindTextHistory(ctx, feishu, nil, key, authorize, true)
	require.NoError(t, err)
	require.NotEqual(t, tg.scope.ID(), fs.scope.ID())

	var sessionID string
	calls := []conversation.ToolCall{{ID: "same-id", Name: "read_file", Arguments: "{}"}}
	model := sessionHistoryModel{complete: func(ctx context.Context, _ []conversation.Message) (string, error) {
		var err error
		sessionID, err = conversation.SessionID(ctx)
		require.NoError(t, err)
		record, err := conversation.RecordToolRound(ctx, "first batch", calls)
		require.NoError(t, err)
		require.NoError(t, record(0, "saved output"))
		for _, want := range []string{"follow-up A", "follow-up B"} {
			batch, err := conversationtest.TakeFollowUpTexts(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{want}, batch)
		}
		record, err = conversation.RecordToolRound(ctx, "second batch", calls)
		require.NoError(t, err)
		require.NoError(t, record(0, "second output"))
		return "saved answer", nil
	}}
	followups := []string{"follow-up A", "follow-up B"}
	turnCtx := conversation.WithUserInputFollowUpSource(ctx, func() ([]conversation.UserInput, error) {
		batch := followups[:1]
		followups = followups[1:]
		return conversationtest.TextInputs(batch...), nil
	})
	tgSession := conversation.New(model, tg, key)
	reply, err := tgSession.Reply(conversation.WithReplyTarget(turnCtx, "prior reference"), strings.Repeat("initial ", 50))
	require.NoError(t, err)
	assert.Equal(t, "saved answer", reply)
	require.True(t, generatedid.Valid(generatedid.Session, sessionID))

	silent := conversation.New(sessionHistoryModel{complete: func(ctx context.Context, messages []conversation.Message) (string, error) {
		require.Len(t, messages, 1)
		assert.Equal(t, "Feishu input", messages[0].Content)
		return "", nil
	}}, fs, key)
	_, err = silent.Reply(conversation.WithSilentCompletion(ctx, func() bool { return true }), "Feishu input")
	require.NoError(t, err)
	fsID, err := fs.SessionID(ctx, key)
	require.NoError(t, err)
	assert.True(t, generatedid.Valid(generatedid.Session, fsID))
	assert.NotEqual(t, sessionID, fsID)
	fsState, err := fs.LoadContext(ctx, key)
	require.NoError(t, err)
	fsRows, err := store.History(ctx, fs.scope, 0, fsState.LastID, 1)
	require.NoError(t, err)
	require.Len(t, fsRows, 1)
	assert.Equal(t, "silent", fsRows[0].State)
	assert.True(t, fsRows[0].MemoryExcluded)

	state, err := tg.LoadContext(ctx, key)
	require.NoError(t, err)
	answered := state.LastID
	rows, err := tg.NewestTurns(ctx, key, 0, answered, 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "prior reference", rows[0].MemoryReplyTarget)
	assert.ErrorIs(t, fs.AddUserInputs(ctx, key, answered, []conversation.UserInput{{Text: "wrong scope"}}), ErrNotFound)
	assert.ErrorIs(t, tg.AddUserInputs(ctx, conversation.Key{ChatID: 24}, answered, []conversation.UserInput{{Text: "wrong key"}}), ErrNotFound)

	interrupted, err := tg.BeginTurn(ctx, key, "interrupted work")
	require.NoError(t, err)
	_, err = tg.SaveToolRound(ctx, key, interrupted, "unrecorded tool", calls)
	require.NoError(t, err)
	assert.ErrorIs(t, fs.AddUserInputs(ctx, key, interrupted, []conversation.UserInput{{Text: "wrong scope"}}), ErrNotFound)
	require.NoError(t, tg.SetTopicModel(ctx, key, "provider/model", "default"))

	require.NoError(t, store.Close())
	store = nil
	store, err = Open(ctx, path)
	require.NoError(t, err)
	tg, err = store.BindTextHistory(ctx, telegram, nil, key, authorize, false)
	require.NoError(t, err)
	require.NoError(t, tg.Recover(ctx, key))
	recovered, err := tg.LoadContext(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, interrupted, recovered.StableID)
	selectedModel := sessionHistoryModel{complete: func(ctx context.Context, messages []conversation.Message) (string, error) {
		currentID, err := conversation.SessionID(ctx)
		require.NoError(t, err)
		assert.Equal(t, sessionID, currentID)
		require.Len(t, messages, 8)
		assert.Equal(t, "first batch", messages[1].Content)
		assert.Equal(t, "saved output", messages[1].ToolRound.Calls[0].HistoryResult())
		assert.Equal(t, "follow-up A\n\nfollow-up B", messages[2].Content)
		assert.Equal(t, "second batch", messages[3].Content)
		assert.Equal(t, "saved answer", messages[4].Content)
		assert.Contains(t, messages[5].Content, "Unfinished historical user input")
		assert.Contains(t, messages[6].ToolRound.Calls[0].HistoryResult(), "execution status unknown")
		assert.Equal(t, "next", messages[7].Content)
		return "after recovery", nil
	}}
	tgSession = conversation.New(selectingHistoryModel{
		resolve: func(ref string) (conversation.Model, error) {
			assert.Equal(t, "provider/model", ref)
			return selectedModel, nil
		},
	}, tg, key)
	_, err = tgSession.Reply(ctx, "next")
	require.NoError(t, err)

	applied, err := tg.SaveCompaction(ctx, key, recovered, answered, "stale summary")
	require.NoError(t, err)
	assert.False(t, applied)
	state, err = tg.LoadContext(ctx, key)
	require.NoError(t, err)
	applied, err = tg.SaveCompaction(ctx, key, state, answered, "prefix summary")
	require.NoError(t, err)
	require.True(t, applied)
	compacted, err := tg.LoadContext(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, answered, compacted.ThroughID)
	assert.Equal(t, state.LastID, compacted.LastID)
	result, err := tgSession.Compact(ctx)
	require.NoError(t, err)
	assert.Equal(t, conversation.CompactionApplied, result.Outcome)
	compactedID, err := tg.SessionID(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, sessionID, compactedID)

	require.NoError(t, tgSession.Reset(ctx))
	reset, err := tg.LoadContext(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, state.LastID, reset.ThroughID)
	assert.Empty(t, reset.Summary)
	ref, _, err := tg.TopicModel(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, "provider/model", ref)
	newID, err := tg.SessionID(ctx, key)
	require.NoError(t, err)
	assert.NotEqual(t, sessionID, newID)
	archive, err := tg.NewestTurns(ctx, key, 0, reset.LastID, 3)
	require.NoError(t, err)
	require.Len(t, archive, 3)
	assert.Equal(t, answered, archive[2].ID)
	assert.Equal(t, "saved answer", archive[2].Assistant)

	allowed = false
	_, err = tg.LoadContext(ctx, key)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = tg.BeginTurn(ctx, key, "revoked")
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = tg.SessionID(ctx, key)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestSessionIDConcurrentInitialization(t *testing.T) {
	ctx := t.Context()
	store, path := fixtureStore(t)
	writer, err := OpenExisting(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, writer.Close()) })

	key := conversation.Key{ChatID: 23, ThreadID: 4}
	identity := Identity{Channel: "telegram", Connector: "bot", Principal: "owner",
		ChatKind: "group", Chat: "-23", Thread: "topic:4"}
	first, err := store.BindTextHistory(ctx, identity, nil, key, allowFixture, false)
	require.NoError(t, err)
	second, err := writer.BindTextHistory(ctx, identity, nil, key, allowFixture, false)
	require.NoError(t, err)

	var sharedID string
	for _, previous := range []struct {
		name  string
		value any
	}{
		{"uninitialized", nil},
		{"legacy", "rte_ABCDEFGHIJKLMNOP"},
		{"wrong length", "ses_short"},
		{"wrong alphabet", "ses_ABCDEFGHIJKLMNO+"},
		{"extra bytes", "ses_ABCDEFGHIJKLMNOP\x00"},
		{"valid", "ses_ABCDEFGHIJKLMNOP"},
	} {
		t.Run(previous.name, func(t *testing.T) {
			_, err := store.db.ExecContext(ctx, "UPDATE conversations SET session_id=? WHERE id=?", previous.value, first.scope.id)
			require.NoError(t, err)
			type result struct {
				id  string
				err error
			}
			start := make(chan struct{})
			results := make(chan result, 2)
			for _, history := range []*TextHistory{first, second} {
				go func() {
					<-start
					id, err := history.SessionID(ctx, key)
					results <- result{id, err}
				}()
			}
			close(start)
			a, b := <-results, <-results
			require.NoError(t, a.err)
			require.NoError(t, b.err)
			require.True(t, generatedid.Valid(generatedid.Session, a.id))
			assert.Equal(t, a.id, b.id)
			if previous.name == "valid" {
				assert.Equal(t, previous.value, a.id)
			} else {
				assert.NotEqual(t, previous.value, a.id)
			}
			sharedID = a.id
		})
	}

	otherKey := conversation.Key{ChatID: 23, ThreadID: 5}
	identity.Thread = "topic:5"
	other, err := store.BindTextHistory(ctx, identity, nil, otherKey, allowFixture, false)
	require.NoError(t, err)
	otherID, err := other.SessionID(ctx, otherKey)
	require.NoError(t, err)
	assert.NotEqual(t, sharedID, otherID)

	otherChatKey := conversation.Key{ChatID: 24, ThreadID: 4}
	identity.Chat, identity.Thread = "-24", "topic:4"
	otherChat, err := store.BindTextHistory(ctx, identity, nil, otherChatKey, allowFixture, false)
	require.NoError(t, err)
	otherChatID, err := otherChat.SessionID(ctx, otherChatKey)
	require.NoError(t, err)
	assert.NotEqual(t, sharedID, otherChatID)

	require.NoError(t, first.ResetContext(ctx, key))
	cleared, err := writer.queries.GetSessionID(ctx, second.scope.id)
	require.NoError(t, err)
	assert.False(t, cleared.Valid)
	resetID, err := second.SessionID(ctx, key)
	require.NoError(t, err)
	require.NotEmpty(t, resetID)
	assert.NotEqual(t, sharedID, resetID)
	unchanged, err := other.SessionID(ctx, otherKey)
	require.NoError(t, err)
	assert.Equal(t, otherID, unchanged)
}

type historyCompactionModel func(context.Context, string) (string, error)

func (m historyCompactionModel) Summarize(ctx context.Context, transcript string) (string, error) {
	return m(ctx, transcript)
}

func (historyCompactionModel) Complete(context.Context, []conversation.Message) (string, error) {
	return "", errors.New("unexpected normal completion")
}

func TestSessionCompactionFailurePreservesSQLiteContext(t *testing.T) {
	providerErr := errors.New("simulated provider error")
	for _, tc := range []struct {
		name, summary string
		cause         error
		cancel        bool
		reset         bool
		noSavings     bool
	}{
		{name: "provider error", cause: providerErr},
		{name: "request timeout", cause: context.DeadlineExceeded},
		{name: "context overflow", cause: conversation.ErrCompactionInputTooLarge},
		{name: "canceled during request", cause: context.Canceled, cancel: true},
		{name: "empty summary", summary: " \t "},
		{name: "invalid UTF-8 summary", summary: "partial text\xff"},
		{name: "truncated provider response", summary: "partial text", cause: providerErr},
		{name: "reset races with save", summary: "stale summary", reset: true},
		{name: "summary would grow context", summary: strings.Repeat("long summary ", 50), noSavings: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Both connections are local to this case and use its own database.
			t.Parallel()
			store, path := fixtureStore(t)
			writer, err := OpenExisting(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, writer.Close()) })
			key := conversation.Key{ChatID: -20, ThreadID: 5}
			identity := Identity{Channel: "telegram", Connector: "bot", Principal: "owner",
				ChatKind: "group", Chat: "-20", Thread: "topic:5"}
			history, err := store.BindTextHistory(t.Context(), identity, nil, key, allowFixture, false)
			require.NoError(t, err)
			other, err := writer.BindTextHistory(t.Context(), identity, nil, key, allowFixture, false)
			require.NoError(t, err)
			load := func() conversation.ContextState {
				state, err := other.LoadContext(t.Context(), key)
				require.NoError(t, err)
				return state
			}
			turns := []conversation.Turn{{User: "archived", Assistant: "archived answer"}}
			if tc.noSavings {
				turns = append(turns, conversation.Turn{User: "short", Assistant: "answer"})
			} else {
				turns = append(turns, conversation.Turn{User: "earlier", Assistant: "earlier answer"},
					conversation.Turn{User: strings.Repeat("雪😀\x00", 80_000), Assistant: "last answer"})
			}
			var ids []int64
			for _, turn := range turns {
				id, err := history.BeginTurn(t.Context(), key, turn.User)
				require.NoError(t, err)
				require.NoError(t, history.FinishTurn(t.Context(), key, id, turn.Assistant))
				ids = append(ids, id)
			}
			applied, err := history.SaveCompaction(t.Context(), key, load(), ids[0], "previous summary")
			require.NoError(t, err)
			require.True(t, applied)
			initial := load()
			require.Equal(t, ids[0], initial.ThroughID)
			require.Equal(t, "previous summary", initial.Summary)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			var phases []conversation.CompactionPhase
			ctx = conversation.WithCompactionObserver(ctx, func(e conversation.CompactionProgress) { phases = append(phases, e.Phase) })
			model := historyCompactionModel(func(_ context.Context, transcript string) (string, error) {
				require.Equal(t, initial, load())
				calls++
				var body struct {
					PreviousSummary string `json:"previous_summary"`
					Turns           []conversation.Turn
				}
				if err := json.Unmarshal([]byte(transcript), &body); err != nil || body.PreviousSummary != initial.Summary || !slices.Equal(body.Turns, turns[1:]) {
					t.Fatalf("manual request lost history or prior summary: %v", err)
				}
				switch {
				case tc.reset:
					if err := conversation.New(nil, other, key).Reset(ctx); err != nil {
						t.Fatalf("reset during compaction: %v", err)
					}
				case tc.cancel:
					cancel()
					// A result arriving after cancellation must not be saved.
					return "late summary", nil
				case tc.cause != nil:
					return tc.summary, tc.cause
				}
				return tc.summary, nil
			})
			result, err := conversation.New(model, history, key).Compact(ctx)
			if tc.noSavings {
				if err != nil || result.Outcome != conversation.CompactionNoSavings || result.BeforeTokens != result.AfterTokens {
					t.Fatalf("manual result = %+v, err = %v", result, err)
				}
			} else if !errors.Is(err, conversation.ErrCompaction) || (tc.cause != nil && !errors.Is(err, tc.cause)) {
				t.Fatalf("manual result = %+v, err = %v", result, err)
			}
			if calls != 1 || !slices.Equal(phases, []conversation.CompactionPhase{conversation.CompactionStarted}) {
				t.Fatalf("summaries = %d, progress phases = %v", calls, phases)
			}
			current := load()
			if tc.reset {
				assert.Equal(t, initial.LastID, current.ThroughID)
				assert.Empty(t, current.Summary)
			} else {
				assert.Equal(t, initial, current)
			}
			rows, err := other.OldestTurns(t.Context(), key, 0, initial.LastID, len(turns))
			if err != nil || len(rows) != len(turns) {
				t.Fatalf("archive has %d rows, err = %v", len(rows), err)
			}
			for i, row := range rows {
				if row.ID != ids[i] || row.Turn != turns[i] {
					t.Fatalf("archived turn %d changed", i)
				}
			}
		})
	}
}
