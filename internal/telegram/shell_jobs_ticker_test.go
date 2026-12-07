//go:build unix

package telegram

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/tools"
)

func TestTelegramBackgroundShellWithLiveTicker(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			t.Run("first request", func(t *testing.T) {
				testBackgroundShellWithLiveTicker(t, backend, true)
			})
			t.Run("later request", func(t *testing.T) {
				testBackgroundShellWithLiveTicker(t, backend, false)
			})
		})
	}
}

func testBackgroundShellWithLiveTicker(t *testing.T, backend string, fireBeforeTurn bool) {
	t.Helper()
	const existingID = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const pollArgs = `{"id":"` + existingID + `"}`
	const launchArgs = `{"command":"exec sleep 30","description":"Run a background fixture"}`
	const userInput = "Run the fixture in the background"
	workspace := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	lane := openTestLane(t, tickerTestKey)
	store := lane.History
	var jobs single.ChannelJobs
	jobs.Bind(lane.ChannelSession)
	ctx, requests, provider := tickerTestModel(t, backend)
	shells := tools.NewScopedBackgroundShells(tools.WithShellHandoffDelayForTest(ctx, 0), &jobs, []int64{tickerTestKey.ChatID}, false, workspace, zap.NewNop(), nil)
	t.Cleanup(shells.Close)
	scope := conversation.ShellJobScope{Key: tickerTestKey}
	if created, err := jobs.CreateShellJob(ctx, scope, existingID, ""); err != nil || !created {
		t.Fatalf("seed job: created = %v, error = %v", created, err)
	}
	exit := 7
	require.NoError(t, jobs.SaveShellJob(ctx, scope, conversation.ShellJob{
		ID: existingID, State: conversation.ShellExited, ExitCode: &exit,
		Stdout: "existing output",
	}))
	seedTicker(t, store, tickerTestKey)
	fireTimer := func() {
		t.Helper()
		// Leave the event pending for the user's request checkpoint.
		lane.fire(t, ctx, tickerTestStart.Add(5*time.Minute), 1, 1)
	}
	if fireBeforeTurn {
		fireTimer()
	}
	workerCtx := context.WithValue(ctx, backgroundShellsKey{}, shells)
	queue, outputs, _ := startTickerTopic(t, workerCtx, provider, store, store)
	queue.enqueue(incoming{messageID: 1, text: userInput})
	req := waitTicker(t, ctx, requests)
	if len(req.items) == 0 || req.items[0] != (tickerTestItem{kind: "user", text: userInput}) || !req.tools["do_nothing"] {
		t.Fatalf("expected a direct user turn, got %+v", req)
	}
	if !fireBeforeTurn {
		if len(req.items) != 1 {
			t.Fatalf("first request before firing = %+v", req.items)
		}
		fireTimer()
		req.reply <- tickerTestResponse{calls: []tickerTestCall{{"before-fire", "query_shell", pollArgs}}}
		req = waitTicker(t, ctx, requests)
	}
	checkTickerEvents(t, req.items[len(req.items)-1].text, 5)
	if !req.tools["exec_shell"] || !req.tools["query_shell"] {
		t.Fatalf("tool definitions with a live timer = %v", req.tools)
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{
		{"poll", "query_shell", pollArgs},
		{"launch", "exec_shell", launchArgs},
	}}
	result := func(req tickerTestRequest, id string) string {
		t.Helper()
		for _, item := range req.items {
			if item.kind == "result" && item.id == id {
				return item.text
			}
		}
		t.Fatalf("missing tool result %q in %+v", id, req.items)
		return ""
	}
	req = waitTicker(t, ctx, requests)
	var polled conversation.ShellJob
	if output := result(req, "poll"); json.Unmarshal([]byte(output), &polled) != nil || polled.ID != existingID ||
		polled.State != conversation.ShellExited || polled.ExitCode == nil || *polled.ExitCode != exit || polled.Stdout != "existing output" {
		t.Fatalf("mixed turn poll = %s", output)
	}
	checkStarted := func(req tickerTestRequest, id string) {
		t.Helper()
		output := result(req, id)
		var started conversation.ShellJob
		require.NoError(t, json.Unmarshal([]byte(output), &started))
		require.NotEmpty(t, started.ID, output)
		require.Equal(t, conversation.ShellRunning, started.State)
	}
	checkStarted(req, "launch")
	if pending, err := store.HasPendingTickerEvents(ctx, tickerTestKey); err != nil || pending {
		t.Fatalf("timer checkpoint pending = %v, %v", pending, err)
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{{"still-launch", "exec_shell", launchArgs}}}
	req = waitTicker(t, ctx, requests)
	checkStarted(req, "still-launch")
	pending, err := lane.database.PendingJobExits(ctx, lane.scope, scope.Generation, 8)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, existingID, pending[0].ID)
	dbURL := url.URL{Scheme: "file", Path: filepath.Join(filepath.Dir(lane.Media.Name()), single.Filename), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", dbURL.String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	checkJobCount := func(want int) {
		t.Helper()
		var count int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM shell_jobs").Scan(&count))
		require.Equal(t, want, count)
	}
	checkJobCount(3)

	req.reply <- tickerTestResponse{text: "Mixed turn complete"}
	progress := tickerProgressBeforeReply(t, ctx, outputs, "Mixed turn complete")
	require.Contains(t, progress, "🔎 查询任务：「未命名任务」")
	require.NotContains(t, progress, existingID)
	require.NotContains(t, progress, "existing output")
	queue.enqueue(incoming{messageID: 2, text: "Run another fixture in the background"})
	req = waitTicker(t, ctx, requests)
	if !req.tools["exec_shell"] || req.items[len(req.items)-1].text != "Run another fixture in the background" {
		t.Fatalf("fresh turn launch tools/input = %v, %+v", req.tools, req.items)
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{
		{"fresh-launch", "exec_shell", `{"command":"exec sleep 30","description":"Local fixture"}`},
	}}
	req = waitTicker(t, ctx, requests)
	var started conversation.ShellJob
	if output := result(req, "fresh-launch"); json.Unmarshal([]byte(output), &started) != nil || started.ID == "" || started.State != conversation.ShellRunning {
		t.Fatalf("fresh turn launch = %s", output)
	}
	persisted, err := jobs.ReadShellJob(ctx, scope, started.ID)
	require.NoError(t, err)
	require.Equal(t, conversation.ShellRunning, persisted.State)
	checkJobCount(4)
	req.reply <- tickerTestResponse{text: "Launched"}
}
