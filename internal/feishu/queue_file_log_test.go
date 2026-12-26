package feishu

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tracing"
)

const queueFixtureBody = "synthetic-queue-body-not-for-logs"

type queueFileLogRow struct {
	Message string    `json:"msg"`
	Chat    string    `json:"chat_id"`
	ID      string    `json:"message_id"`
	Stage   string    `json:"stage"`
	Outcome string    `json:"outcome"`
	Reason  string    `json:"reason"`
	TurnID  string    `json:"turn_id"`
	At      time.Time `json:"event_at"`
	Seq     uint64    `json:"queue_seq"`
}

func (row queueFileLogRow) event() string { return row.Stage + ":" + row.Outcome }

func openQueueFileLog(t *testing.T) (context.Context, func() []queueFileLogRow) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	return servicelog.WithLogger(t.Context(), daily.Logger()), func() []queueFileLogRow {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
		require.NoError(t, err)
		var rows []queueFileLogRow
		for _, path := range paths {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(data), queueFixtureBody)
			for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
				if line == "" {
					continue
				}
				var row queueFileLogRow
				require.NoError(t, json.Unmarshal([]byte(line), &row))
				if row.Message == "Feishu message queue" {
					assert.False(t, row.At.IsZero())
					rows = append(rows, row)
				}
			}
		}
		slices.SortFunc(rows, func(a, b queueFileLogRow) int { return cmp.Compare(a.Seq, b.Seq) })
		for i, row := range rows {
			assert.Equal(t, uint64(i+1), row.Seq)
		}
		return rows
	}
}

func TestFeishuQueueFileLogDistinguishesAdmissionFromDuplicate(t *testing.T) {
	ctx, read := openQueueFileLog(t)
	entered := make(chan incoming, 4)
	release := make(chan struct{})
	q := newInbox(ctx, fixtureConfig, func(ctx context.Context, in incoming) {
		entered <- in
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	defer q.close()
	b := bot{cfg: fixtureConfig}
	accept := b.receiver(q)
	original, duplicate := fixtureEvent(t), fixtureEvent(t)
	original.Event.Message.Content = new(`{"text":"` + queueFixtureBody + `"}`)
	duplicate.Event.Message.Content = original.Event.Message.Content
	id, chat := value(original.Event.Message.MessageId), value(original.Event.Message.ChatId)
	require.NoError(t, accept(t.Context(), original))
	require.Equal(t, id, receive(t, entered).id)
	require.NoError(t, accept(t.Context(), duplicate))
	close(release)
	q.workers.Wait()
	// Completed IDs remain deduplicated within the existing redelivery window.
	require.NoError(t, accept(t.Context(), duplicate))
	q.workers.Wait()
	assert.Empty(t, entered)

	var events []string
	for _, row := range read() {
		assert.Equal(t, chat, row.Chat)
		assert.Equal(t, id, row.ID)
		events = append(events, row.event())
	}
	assert.Equal(t, []string{"admission:enqueued", "dispatch:handler_started", "admission:duplicate_skipped", "admission:duplicate_skipped"}, events)
}

type queueLogGate struct {
	entered chan struct{}
	release chan struct{}
}

func (g queueLogGate) Write(line []byte) (int, error) {
	if bytes.Contains(line, []byte(`"message_id":"om_first"`)) && bytes.Contains(line, []byte(`"outcome":"enqueued"`)) {
		g.entered <- struct{}{}
		<-g.release
	}
	return len(line), nil
}

func (queueLogGate) Sync() error { return nil }

func TestFeishuQueueLogDoesNotHoldAdmissionLock(t *testing.T) {
	gate := queueLogGate{entered: make(chan struct{}, 1), release: make(chan struct{})}
	stopBlocking := sync.OnceFunc(func() { close(gate.release) })
	logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), gate, zap.DebugLevel))
	ctx := servicelog.WithLogger(t.Context(), logger)
	handled := make(chan string, 4)
	q := newInbox(ctx, fixtureConfig, func(_ context.Context, in incoming) { handled <- in.id })
	defer q.close()
	defer stopBlocking()
	first := incoming{chat: "oc_first", id: "om_first", privateAuthorized: true}
	submitted := make(chan error, 1)
	go func() { submitted <- q.submit(ctx, first) }()
	receive(t, gate.entered)
	// The first admission has committed but its sink has not returned. Both
	// a different lane and an identical redelivery must still make progress.
	other := incoming{chat: "oc_other", id: "om_other", privateAuthorized: true}
	second := make(chan error, 1)
	go func() { second <- q.submit(ctx, other) }()
	require.NoError(t, receive(t, second))
	duplicate := make(chan error, 1)
	go func() { duplicate <- q.submit(ctx, first) }()
	require.NoError(t, receive(t, duplicate))
	assert.ElementsMatch(t, []string{first.id, other.id}, []string{receive(t, handled), receive(t, handled)})
	stopBlocking()
	require.NoError(t, receive(t, submitted))
	q.workers.Wait()
	assert.Empty(t, handled)
}

func TestFeishuQueueFileLogAssociatesFollowUpsWithTheirTurns(t *testing.T) {
	ctx, read := openQueueFileLog(t)
	started := make(chan string, 2)
	take := make(chan struct{}, 1)
	q := newInbox(ctx, fixtureConfig, func(laneCtx context.Context, in incoming) {
		turn := laneCtx.(queuedTurnContext)
		turnCtx, trace := tracing.StartTurn(laneCtx, "feishu.turn", "turn-"+in.id)
		defer trace.End(nil)
		modelCtx := turn.withTurnInput(turnCtx, turn.scope, turnInputOptions{})
		started <- in.id
		select {
		case <-take:
		case <-laneCtx.Done():
			return
		}
		texts, err := conversationtest.TakeFollowUpTexts(modelCtx)
		assert.NoError(t, err)
		assert.Equal(t, []string{queueFixtureBody}, texts)
	})
	defer q.close()
	for _, suffix := range []string{"first", "second"} {
		original := incoming{chat: "oc_private", id: "om_" + suffix, text: "initial", privateAuthorized: true}
		followUp := incoming{chat: original.chat, id: "om_follow_" + suffix, text: queueFixtureBody, privateAuthorized: true}
		require.NoError(t, q.submit(ctx, original))
		require.Equal(t, original.id, receive(t, started))
		require.NoError(t, q.submit(ctx, followUp))
		take <- struct{}{}
		q.workers.Wait()
	}
	rows := read()
	require.Len(t, rows, 8)
	for i, suffix := range []string{"first", "second"} {
		group := rows[i*4 : i*4+4]
		assert.Equal(t, "admission:enqueued", group[2].event())
		assert.Equal(t, "om_follow_"+suffix, group[2].ID)
		assert.Equal(t, group[2].ID, group[3].ID)
		assert.Equal(t, "dispatch:selected_for_follow_up", group[3].event())
		assert.Equal(t, "turn-om_"+suffix, group[3].TurnID)
	}
}

func TestFeishuQueueFileLogShowsEachQueuedMessageDiscardedOnShutdown(t *testing.T) {
	ctx, read := openQueueFileLog(t)
	_, channels := storetest.Open(t, t.TempDir())
	intake, stop := context.WithCancel(ctx)
	defer stop()
	work, _, observe, closeService := conversation.ServiceShutdown(intake)
	defer closeService()
	started := make(chan string, 4)
	q := newInbox(work, fixtureConfig, func(ctx context.Context, in incoming) {
		started <- in.id
		<-ctx.Done()
	})
	q.intake, q.observeStop = intake, observe
	q.restartBot = &bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop()}
	defer q.close()
	admit := func(id string) {
		message := incoming{chat: "oc_private", id: id, text: queueFixtureBody, privateAuthorized: true}
		require.NoError(t, q.submit(ctx, message))
	}
	admit("om_active")
	require.Equal(t, "om_active", receive(t, started))
	admit("om_waiting1")
	admit("om_waiting2")
	stop()
	observe()
	q.workers.Wait()
	assert.Empty(t, started)
	byID := make(map[string][]string)
	for _, row := range read() {
		byID[row.ID] = append(byID[row.ID], row.event())
		if row.event() == "dispatch:skipped" {
			assert.Equal(t, "service_shutdown_while_queued", row.Reason)
		}
	}
	assert.Equal(t, map[string][]string{
		"om_active":   {"admission:enqueued", "dispatch:handler_started"},
		"om_waiting1": {"admission:enqueued", "dispatch:skipped"},
		"om_waiting2": {"admission:enqueued", "dispatch:skipped"},
	}, byID)
}
