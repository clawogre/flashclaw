package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/storage/sqlite/db"
)

func TestQueuedTickerCommands(t *testing.T) {
	for _, channel := range []string{"telegram", "feishu"} {
		for _, path := range []string{"standalone", "busy"} {
			t.Run(channel+"/"+path, func(t *testing.T) {
				ctx := t.Context()
				store, _ := fixtureStore(t)
				root, err := os.OpenRoot(t.TempDir())
				require.NoError(t, err)
				defer root.Close()
				startedAt := fixtureTime.Add(time.Hour)
				exitCode := 19
				var runs, runSessions []string
				interrupted, cancel := context.WithCancel(ctx)
				defer cancel()
				channels := NewChannels(store, MediaRoots{Images: root}, WithTickerCommandRunner(
					func(runCtx context.Context, command, sessionID string) (conversation.TickerCommandResult, error) {
						runs = append(runs, command)
						runSessions = append(runSessions, sessionID)
						result := conversation.TickerCommandResult{StartedAt: startedAt}
						switch command {
						case "fixture-first":
							result.Status = "timeout"
						case "fixture-second":
							if runCtx == interrupted {
								cancel()
								return result, runCtx.Err()
							}
							result.Status = string(conversation.ShellLaunchFailed)
						case "fixture-third":
							result.Status = string(conversation.ShellExited)
							result.ExitCode = &exitCode
							result.Stdout = "stdout fixture " + strings.Repeat("<", 20<<10)
							result.Stderr = "stderr fixture " + strings.Repeat("界", 7<<10)
						default:
							t.Fatalf("unexpected fixture command %q", command)
						}
						return result, nil
					}))
				identity := Identity{Channel: channel, Connector: "connector", Principal: "user",
					ChatKind: "group", Chat: "first-chat", Thread: "root"}
				authorize := func(ctx context.Context, native Identity) error {
					if native != identity {
						return ErrNotFound
					}
					return ctx.Err()
				}
				bound, err := channels.Bind(ctx, identity, nil, conversation.Key{}, nil, authorize, false)
				require.NoError(t, err)
				defer bound.Close()
				h, key := bound.History, bound.Key
				for i, name := range []string{"first", "second", "third"} {
					command := "fixture-" + name
					plan := conversation.Ticker{Name: name, Description: "fixture plan " + name, Command: &command,
						NextAt: fixtureTime.Add(time.Duration(i) * time.Second), IntervalMinutes: 3}
					require.NoError(t, h.SetTicker(ctx, key, plan))
				}
				fired, err := store.FireTickers(ctx, h.scope, fixtureTime.Add(2*time.Second), 8)
				require.NoError(t, err)
				require.Equal(t, 3, fired)
				replacement := "unused replacement"
				require.NoError(t, h.SetTicker(ctx, key, conversation.Ticker{Name: "first", Description: "replacement",
					Command: &replacement, NextAt: fixtureTime.Add(time.Hour), IntervalMinutes: 3}))
				plans, err := h.ListTickers(ctx, key, fixtureTime)
				require.NoError(t, err)
				require.Len(t, plans, 3)
				require.Equal(t, &replacement, plans[0].Command)
				announced, err := h.AnnounceTickerEvents(ctx, key, 8)
				require.NoError(t, err)
				require.Len(t, announced, 3)
				assert.Nil(t, announced[0].Result)
				assert.Empty(t, runs)

				other := identity
				other.Chat = "second-chat"
				otherScope, err := store.Resolve(ctx, other, nil, allowFixture)
				require.NoError(t, err)
				otherID, err := store.sessionID(ctx, otherScope)
				require.NoError(t, err)
				before, err := store.readQueries.GetSessionID(ctx, h.scope.id)
				require.NoError(t, err)
				require.False(t, before.Valid, "no ordinary shell has resolved an ID yet")
				_, err = store.queries.GetTickerCommand(ctx, db.GetTickerCommandParams{
					ConversationID: otherScope.id, EventID: announced[0].ID,
				})
				require.ErrorIs(t, err, sql.ErrNoRows)
				_, _, err = h.PrepareTickerTurn(nil)(ctx, conversation.Key{ChatID: 9}, 8)
				require.ErrorIs(t, err, ErrNotFound)

				var turnID int64
				if path == "busy" {
					turnID, err = h.BeginTurn(ctx, key, "fixture user input")
					require.NoError(t, err)
					_, err = h.ClaimTickerInputs(interrupted, key, turnID, 8, nil)
				} else {
					_, _, err = h.PrepareTickerTurn(nil)(interrupted, key, 8)
				}
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, []string{"fixture-first", "fixture-second"}, runs)
				pending, err := store.TickerEvents(ctx, h.scope, 8, false)
				require.NoError(t, err)
				require.Len(t, pending, 3)
				require.NotNil(t, pending[0].Result)
				assert.Equal(t, "timeout", pending[0].Result.Status)
				assert.Nil(t, pending[1].Result)

				var live string
				if path == "busy" {
					live, err = h.ClaimTickerInputs(ctx, key, turnID, 8, nil)
					require.NoError(t, err)
				} else {
					var commit func(context.Context) (int64, error)
					live, commit, err = h.PrepareTickerTurn(nil)(ctx, key, 8)
					require.NoError(t, err)
					require.NotNil(t, commit)
					pending, err = store.TickerEvents(ctx, h.scope, 8, false)
					require.NoError(t, err)
					require.Len(t, pending, 3)
					for _, event := range pending {
						assert.NotNil(t, event.Result)
					}
					turnID, err = commit(ctx)
					require.NoError(t, err)
					_, err = commit(ctx)
					require.ErrorIs(t, err, ErrConflict)
				}
				require.Equal(t, []string{"fixture-first", "fixture-second", "fixture-second", "fixture-third"}, runs)
				allocated, err := store.readQueries.GetSessionID(ctx, h.scope.id)
				require.NoError(t, err)
				require.True(t, allocated.Valid, "the first ticker command creates and persists its ID")
				shellID, err := conversation.SessionIDFor(bound.Session.WithSessionID(ctx), key)
				require.NoError(t, err)
				require.Equal(t, allocated.String, shellID)
				require.NotEqual(t, otherID, shellID)
				require.Equal(t, []string{shellID, shellID, shellID, shellID}, runSessions)
				assert.Contains(t, live, conversation.TickerCommandOutputMarker)
				assert.Contains(t, live, `"scheduled_at":"`+fixtureTime.Format(time.RFC3339)+`"`)
				assert.Contains(t, live, `"started_at":"`+startedAt.Format(time.RFC3339)+`"`)
				assert.Contains(t, live, `"status":"failed_to_start"`)
				assert.Contains(t, live, `"status":"exited"`)
				assert.Contains(t, live, `"exit_code":19`)
				assert.Contains(t, live, `"truncated":true`)
				assert.Contains(t, live, "stdout fixture")
				assert.Contains(t, live, "stderr fixture")
				_, payload, ok := strings.Cut(live, conversation.TickerCommandOutputMarker+"\n")
				require.True(t, ok)
				var decoded []conversation.TickerEvent
				require.NoError(t, json.Unmarshal([]byte(payload), &decoded))
				require.Len(t, decoded, 3)
				assert.Equal(t, new("fixture-first"), decoded[0].Command)
				assert.Equal(t, new("fixture-third"), decoded[2].Command)
				assert.Equal(t, "stdout fixture "+strings.Repeat("<", conversation.MaxTickerOutputBytes-len("stdout fixture ")), decoded[2].Result.Stdout)
				assert.Equal(t, "stderr fixture "+strings.Repeat("界", (conversation.MaxTickerOutputBytes-len("stderr fixture "))/len("界")), decoded[2].Result.Stderr)
				assert.NotContains(t, live, "job_id")
				exits, err := store.hasJobExits(ctx, h.scope)
				require.NoError(t, err)
				assert.False(t, exits)
				pending, err = store.TickerEvents(ctx, h.scope, 8, false)
				require.NoError(t, err)
				assert.Empty(t, pending)

				require.NoError(t, h.FinishTurn(ctx, key, turnID, "fixture reply"))
				turns, err := store.History(ctx, h.scope, 0, math.MaxInt64, 8)
				require.NoError(t, err)
				require.Len(t, turns, 1)
				last := turns[0].Steps[len(turns[0].Steps)-1]
				assert.Equal(t, "ticker", last.Source)
				assert.Contains(t, last.Body, conversation.TickerCommandOutputMarker)
				assert.Contains(t, last.Body, "stdout fixture")
				assert.Contains(t, last.Body, `"command":"fixture-first"`)
				assert.NotContains(t, last.Body, replacement)
			})
		}
	}
}

type tickerBoundaryModel func(context.Context, []conversation.Message) (string, error)

func (m tickerBoundaryModel) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	return m(ctx, messages)
}

func TestTickerCommandWaitsForRequestAndCommitsAtDispatch(t *testing.T) {
	ctx := t.Context()
	store, path := fixtureStore(t)
	scope := fixtureScope(t, store, "telegram", "root")
	key := conversation.Key{ChatID: 82}
	h := &TextHistory{store: store, scope: scope, key: key, authorize: allowFixture}
	command := "synthetic dispatch command"
	require.NoError(t, h.SetTicker(ctx, key, conversation.Ticker{Name: "fixture", Command: &command,
		Description: strings.Repeat("<", 200), NextAt: fixtureTime, IntervalMinutes: 3}))
	fired, err := store.FireTickers(ctx, scope, fixtureTime, 1)
	require.NoError(t, err)
	require.Equal(t, 1, fired)

	runs := 0
	h.runTickerCommand = func(context.Context, string, string) (conversation.TickerCommandResult, error) {
		runs++
		return conversation.TickerCommandResult{
			StartedAt: fixtureTime.Add(time.Second), Status: string(conversation.ShellWaitFailed),
			Stdout: strings.Repeat("<é", 2048),
		}, nil
	}
	room := 2112
	var exactOffset *int
	interrupted := errors.New("synthetic transport interruption")
	provider := tickerBoundaryModel(func(ctx context.Context, messages []conversation.Message) (string, error) {
		encode := func() ([]byte, error) { return json.Marshal(messages) }
		base, err := encode()
		require.NoError(t, err)
		limit := len(base) + room
		if exactOffset != nil {
			events, err := store.TickerEvents(ctx, scope, 1, false)
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.NotNil(t, events[0].Result)
			full, err := json.Marshal(append(messages, conversation.Message{
				Role: "user", Content: h.renderTicker(toTickerEvents(events)),
			}))
			require.NoError(t, err)
			limit = len(full) + *exactOffset
		}
		body, err := prepareTickerBoundaryRequest(ctx, &messages, limit, nil)
		if err != nil {
			return "", err
		}
		assert.Len(t, body, limit-1)
		assert.Contains(t, string(body), "failed_to_wait")
		assert.Contains(t, messages[len(messages)-1].Content, strings.Repeat(`\u003cé`, 2048))
		assert.Equal(t, "user", messages[len(messages)-1].Role)

		events, err := store.TickerEvents(ctx, scope, 1, false)
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.NotNil(t, events[0].Result)
		_, release, err := conversation.DispatchModelRequest(ctx)
		require.NoError(t, err)
		defer release()
		events, err = store.TickerEvents(ctx, scope, 1, false)
		require.NoError(t, err)
		require.Empty(t, events)
		announced, err := h.AnnounceTickerEvents(ctx, key, 1)
		require.NoError(t, err)
		assert.Empty(t, announced, "a background scan must not announce the claimed event")
		return "", interrupted
	})
	session := conversation.New(provider, h, key)
	_, id, err := session.ReplyToTicker(ctx, h.PrepareTickerTurn(nil))
	require.ErrorIs(t, err, conversation.ErrTickerRequestRoom)
	assert.Zero(t, id)
	assert.Equal(t, 1, runs)

	saved, err := store.TickerEvents(ctx, scope, 1, false)
	require.NoError(t, err)
	require.Len(t, saved, 1)
	require.NotNil(t, saved[0].Result)

	exactOffset = new(-1)
	_, id, err = session.ReplyToTicker(ctx, h.PrepareTickerTurn(nil))
	require.ErrorIs(t, err, conversation.ErrTickerRequestRoom)
	assert.Zero(t, id)
	pending, err := store.TickerEvents(ctx, scope, 1, false)
	require.NoError(t, err)
	assert.Equal(t, saved, pending)
	assert.Equal(t, 1, runs)

	exactOffset = new(1)
	_, id, err = session.ReplyToTicker(ctx, h.PrepareTickerTurn(nil))
	require.ErrorIs(t, err, interrupted)
	assert.Positive(t, id)
	assert.Equal(t, 1, runs)

	// The interrupted request leaves a history snapshot but no pending event.
	store, err = OpenExisting(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	scope = fixtureScope(t, store, "telegram", "root")
	h = &TextHistory{store: store, scope: scope, key: key, authorize: allowFixture}
	require.NoError(t, h.Recover(ctx, key))
	pending, err = store.TickerEvents(ctx, scope, 1, false)
	require.NoError(t, err)
	require.Empty(t, pending)
	turns, err := store.History(ctx, scope, 0, id, 1)
	require.NoError(t, err)
	require.Len(t, turns, 1)
	require.NotEmpty(t, turns[0].Steps)
	assert.Contains(t, turns[0].Steps[0].Body, "failed_to_wait")

	// Dequeuing one occurrence does not cancel the next scheduled occurrence.
	fired, err = store.FireTickers(ctx, scope, fixtureTime.Add(3*time.Minute), 1)
	require.NoError(t, err)
	require.Equal(t, 1, fired)
	pending, err = store.TickerEvents(ctx, scope, 1, false)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, fixtureTime.Add(3*time.Minute).UnixNano(), pending[0].ScheduledAt)
	assert.Nil(t, pending[0].Result)
}

func prepareTickerBoundaryRequest(ctx context.Context, messages *[]conversation.Message, limit int, recoverRoom func(func() ([]byte, error)) ([]byte, error)) ([]byte, error) {
	encode := func() ([]byte, error) { return json.Marshal(*messages) }
	ctx = conversation.WithTickerRequestProbe(ctx, func(text string) error {
		body, err := json.Marshal(append(*messages, conversation.Message{Role: "user", Content: text}))
		if err == nil && len(body) > limit {
			return conversation.ErrTickerRequestRoom
		}
		return err
	})
	return conversationtest.PrepareTextModelRequest(ctx, func() int { return limit }, func(batch []string) {
		for _, text := range batch {
			*messages = append(*messages, conversation.Message{Role: "user", Content: text})
		}
	}, encode, encode, recoverRoom)
}

func TestBusyTickerRequestSelectsLongestFittingPrefix(t *testing.T) {
	ctx := t.Context()
	store, _ := fixtureStore(t)
	scope := fixtureScope(t, store, "telegram", "root")
	key := conversation.Key{ChatID: 83}
	h := &TextHistory{store: store, scope: scope, key: key, authorize: allowFixture}
	runs := 0
	h.runTickerCommand = func(context.Context, string, string) (conversation.TickerCommandResult, error) {
		runs++
		return conversation.TickerCommandResult{
			StartedAt: fixtureTime.Add(time.Second), Status: string(conversation.ShellWaitFailed),
			Stdout: strings.Repeat("<é", 2048),
		}, nil
	}
	for i, name := range []string{"head", "tail"} {
		require.NoError(t, h.SetTicker(ctx, key, conversation.Ticker{
			Name: name, Command: &name, Description: "fixture " + name,
			NextAt: fixtureTime.Add(time.Duration(i) * time.Second), IntervalMinutes: 3,
		}))
	}
	fired, err := store.FireTickers(ctx, scope, fixtureTime.Add(time.Second), 2)
	require.NoError(t, err)
	require.Equal(t, 2, fired)

	// Prepare both results without committing their turn.
	_, commit, err := h.PrepareTickerTurn(nil)(ctx, key, 2)
	require.NoError(t, err)
	require.NotNil(t, commit)
	saved, err := store.TickerEvents(ctx, scope, 2, false)
	require.NoError(t, err)
	require.Len(t, saved, 2)
	assert.Equal(t, 2, runs)

	ctx = conversation.WithRecordedTickerSource(ctx, func(ctx context.Context, key conversation.Key, id int64, limit int) (string, error) {
		return h.ClaimTickerInputs(ctx, key, id, limit, nil)
	})
	provider := tickerBoundaryModel(func(ctx context.Context, messages []conversation.Message) (string, error) {
		want := h.renderTicker(toTickerEvents(saved[:1]))
		full, err := json.Marshal(append(messages, conversation.Message{Role: "user", Content: want}))
		require.NoError(t, err)
		messages = append([]conversation.Message{{Role: "system", Content: strings.Repeat("x", 1024)}}, messages...)
		recovered := false
		body, err := prepareTickerBoundaryRequest(ctx, &messages, len(full)+1, func(retry func() ([]byte, error)) ([]byte, error) {
			_, err := retry()
			require.ErrorIs(t, err, conversation.ErrTickerRequestRoom)
			messages = messages[1:]
			recovered = true
			return retry()
		})
		require.NoError(t, err)
		assert.True(t, recovered)
		assert.Equal(t, full, body)
		pending, err := store.TickerEvents(ctx, scope, 2, false)
		require.NoError(t, err)
		assert.Equal(t, saved[1:], pending)
		_, release, err := conversation.DispatchModelRequest(ctx)
		require.NoError(t, err)
		defer release()
		return "fixture response", nil
	})
	reply, err := conversation.New(provider, h, key).Reply(ctx, "fixture user input")
	require.NoError(t, err)
	assert.Equal(t, "fixture response", reply)
	pending, err := store.TickerEvents(ctx, scope, 2, false)
	require.NoError(t, err)
	assert.Equal(t, saved[1:], pending)
	assert.Equal(t, 2, runs)
}

func TestTickerCommandResultCannotCrossReset(t *testing.T) {
	ctx := t.Context()
	store, _ := fixtureStore(t)
	scope := fixtureScope(t, store, "telegram", "topic:9")
	key := conversation.Key{ChatID: -82, ThreadID: 9}
	h := &TextHistory{store: store, scope: scope, key: key, authorize: allowFixture}
	command := "synthetic reset fixture"
	require.NoError(t, h.SetTicker(ctx, key, conversation.Ticker{Name: "fixture", Command: &command,
		Description: "fixture plan", NextAt: fixtureTime, IntervalMinutes: 3}))
	fired, err := store.FireTickers(ctx, scope, fixtureTime, 1)
	require.NoError(t, err)
	require.Equal(t, 1, fired)
	oldEvents, err := store.TickerEvents(ctx, scope, 1, false)
	require.NoError(t, err)
	require.Len(t, oldEvents, 1)
	oldGeneration, err := store.readQueries.GetGeneration(ctx, scope.id)
	require.NoError(t, err)
	var oldID string
	h.runTickerCommand = func(ctx context.Context, _, sessionID string) (conversation.TickerCommandResult, error) {
		oldID = sessionID
		require.NotEmpty(t, oldID)
		require.NoError(t, h.ResetContext(ctx, key))
		return conversation.TickerCommandResult{StartedAt: fixtureTime, Status: "timeout"}, nil
	}
	_, _, err = h.PrepareTickerTurn(nil)(ctx, key, 1)
	require.ErrorIs(t, err, ErrConflict)
	pending, err := h.HasPendingTickerEvents(ctx, key)
	require.NoError(t, err)
	assert.False(t, pending)
	tickers, err := h.ListTickers(ctx, key, fixtureTime)
	require.NoError(t, err)
	assert.Empty(t, tickers)
	var newRuns []string
	h.runTickerCommand = func(_ context.Context, _, sessionID string) (conversation.TickerCommandResult, error) {
		newRuns = append(newRuns, sessionID)
		return conversation.TickerCommandResult{StartedAt: fixtureTime, Status: "timeout"}, nil
	}
	require.ErrorIs(t, h.prepareTickerCommand(ctx, key, EventTarget{Generation: oldGeneration}, &oldEvents[0]), ErrConflict)
	assert.Empty(t, newRuns, "a stale wake cannot rerun the old command under the new identity")
	require.NoError(t, h.SetTicker(ctx, key, conversation.Ticker{Name: "fixture", Command: &command,
		Description: "after reset", NextAt: fixtureTime, IntervalMinutes: 3}))
	fired, err = store.FireTickers(ctx, scope, fixtureTime, 1)
	require.NoError(t, err)
	require.Equal(t, 1, fired)
	_, _, err = h.PrepareTickerTurn(nil)(ctx, key, 1)
	require.NoError(t, err)
	newID, err := h.SessionID(ctx, key)
	require.NoError(t, err)
	assert.NotEqual(t, oldID, newID)
	assert.Equal(t, []string{newID}, newRuns)
}

func TestTickerCommandMigrationKeepsOlderPlansAndEvents(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), Filename)
	before := fstest.MapFS{}
	for _, name := range []string{"00001_workspace.sql", "00002_session_id.sql", "00003_restart_recovery.sql", "00004_inbound_file_ref.sql"} {
		name = "migrations/" + name
		file, err := workspaceMigrations.ReadFile(name)
		require.NoError(t, err)
		before[name] = &fstest.MapFile{Data: file}
	}
	writer, _, err := openWriter(path, true)
	require.NoError(t, err)
	defer writer.Close()
	require.NoError(t, prepareSchema(ctx, writer, before, path, true))
	for _, setup := range []string{
		`INSERT INTO channel_chats (id,channel,connector_key,principal_key,external_chat_key,chat_kind)
		 VALUES (1,'telegram','connector','user','chat','private')`,
		`INSERT INTO conversations (id,chat_id,external_thread_key) VALUES (1,1,'root')`,
		`INSERT INTO session_tickers (conversation_id,name,description,interval_ns,next_at)
		 VALUES (1,'legacy','legacy plan',180000000000,1200000000000)`,
		`INSERT INTO ticker_events (conversation_id,ticker_name,description,scheduled_at,is_last_trigger)
		 VALUES (1,'legacy','older event',900000000000,0)`,
	} {
		_, err := writer.ExecContext(ctx, setup)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	store, err := OpenExisting(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	scope, err := store.Lookup(ctx, Identity{Channel: "telegram", Connector: "connector", Principal: "user",
		ChatKind: "private", Chat: "chat", Thread: "root"}, allowFixture)
	require.NoError(t, err)
	plans, err := store.ListTickers(ctx, scope)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	assert.Equal(t, "legacy plan", plans[0].Description)
	fired, err := store.FireTickers(ctx, scope, plans[0].NextAt, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, fired)
	events, err := store.TickerEvents(ctx, scope, 8, false)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, "older event", events[0].Description)
	assert.Equal(t, "legacy plan", events[1].Description)
	for _, event := range events {
		assert.Nil(t, event.Command)
		assert.Nil(t, event.Result)
	}
}
