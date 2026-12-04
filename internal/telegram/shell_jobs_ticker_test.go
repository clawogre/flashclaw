//go:build unix

package telegram

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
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
	const syncArgs = `{"command":"printf synchronous","description":"Run a synchronous fixture"}`
	const userInput = "Run the fixture in the background"
	workspace := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	path := filepath.Join(t.TempDir(), "state", "history.sqlite3")
	store, err := sqlite.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx, requests, provider := tickerTestModel(t, backend)
	shells, err := tools.NewBackgroundShells(tools.WithShellHandoffDelayForTest(ctx, 0), store, []int64{tickerTestKey.ChatID}, workspace, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(shells.Close)
	scope := conversation.ShellJobScope{Key: tickerTestKey}
	if created, err := store.CreateShellJob(ctx, scope, existingID, ""); err != nil || !created {
		t.Fatalf("seed job: created = %v, error = %v", created, err)
	}
	exit := 7
	require.NoError(t, store.SaveShellJob(ctx, scope, conversation.ShellJob{
		ID: existingID, State: conversation.ShellExited, ExitCode: &exit,
		ShellJobOutput: conversation.ShellJobOutput{Stdout: "existing output"},
	}))
	seedTicker(t, store, tickerTestKey)
	fireTimer := func() {
		t.Helper()
		// Leave the event pending for the user's request checkpoint.
		if n, err := store.FireTickers(ctx, tickerTestKey.ChatID, tickerTestStart.Add(5*time.Minute), 1); err != nil || n != 1 {
			t.Fatalf("fire fixture timer = %d, %v", n, err)
		}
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
		{"sync", "exec_shell", syncArgs},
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
	if output := result(req, "sync"); output != `{"exit_code":0,"stdout":"synchronous","stderr":"","truncated":false}` {
		t.Fatalf("mixed turn synchronous shell = %s", output)
	}
	if pending, err := store.HasPendingTickerEvents(ctx, tickerTestKey); err != nil || pending {
		t.Fatalf("timer checkpoint pending = %v, %v", pending, err)
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{{"still-sync", "exec_shell", syncArgs}}}
	req = waitTicker(t, ctx, requests)
	require.JSONEq(t, `{"exit_code":0,"stdout":"synchronous","stderr":"","truncated":false}`, result(req, "still-sync"))
	countJobs := func(want int) {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM shell_jobs").Scan(&count); err != nil || count != want {
			t.Fatalf("shell job count = %d, %v, want %d", count, err, want)
		}
	}
	countJobs(1)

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
	countJobs(2)
	req.reply <- tickerTestResponse{text: "Launched"}
}
