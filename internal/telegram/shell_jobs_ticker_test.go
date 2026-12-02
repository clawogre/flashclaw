//go:build unix

package telegram

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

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
	const deniedArgs = `{"command":"printf unexpected > denied","description":"Try an additional launch"}`
	const userInput = "Run the fixture in the background"
	workspace := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	path := filepath.Join(t.TempDir(), "state", "history.sqlite3")
	store, err := sqlite.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx, requests, provider := tickerTestModel(t, backend)
	shells, err := tools.NewBackgroundShells(ctx, store, []int64{tickerTestKey.ChatID}, workspace, zap.NewNop(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(shells.Close)
	scope := conversation.ShellJobScope{Key: tickerTestKey}
	if created, err := store.CreateShellJob(ctx, scope, existingID); err != nil || !created {
		t.Fatalf("seed job: created = %v, error = %v", created, err)
	}
	exit := 7
	if err := store.SaveShellJob(ctx, scope, conversation.ShellJob{
		ID: existingID, State: conversation.ShellExited, ExitCode: &exit,
		ShellJobOutput: conversation.ShellJobOutput{Stdout: "existing output"},
	}); err != nil {
		t.Fatal(err)
	}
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
		req.reply <- tickerTestResponse{calls: []tickerTestCall{{"before-fire", "shell_status", pollArgs}}}
		req = waitTicker(t, ctx, requests)
	}
	checkTickerEvents(t, req.items[len(req.items)-1].text, 5)
	if !req.tools["start_shell"] || !req.tools["shell_status"] || !req.tools["run_shell"] {
		t.Fatalf("tool definitions with a live timer = %v", req.tools)
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{
		{"blocked", "start_shell", deniedArgs},
		{"poll", "shell_status", pollArgs},
		{"sync", "run_shell", `{"command":"printf synchronous","description":"Run a synchronous fixture"}`},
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
	assertDenied := func(output string) {
		t.Helper()
		var denial struct{ Error, ID string }
		if err := json.Unmarshal([]byte(output), &denial); err != nil || denial.Error == "" || denial.ID != "" {
			t.Fatalf("background launch with a live timer = %s", output)
		}
	}
	req = waitTicker(t, ctx, requests)
	assertDenied(result(req, "blocked"))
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
	req.reply <- tickerTestResponse{calls: []tickerTestCall{{"still-blocked", "start_shell", deniedArgs}}}
	req = waitTicker(t, ctx, requests)
	assertDenied(result(req, "still-blocked"))
	countJobs := func(want int) {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM shell_jobs").Scan(&count); err != nil || count != want {
			t.Fatalf("shell job count = %d, %v, want %d", count, err, want)
		}
	}
	countJobs(1)
	if _, err := os.Stat(filepath.Join(workspace, "denied")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("blocked command touched the workspace: %v", err)
	}

	req.reply <- tickerTestResponse{text: "Mixed turn complete"}
	for {
		output := waitTicker(t, ctx, outputs)
		if output.method == "sendRichMessage" {
			checkTickerDisplay(t, output, "sendRichMessage", "Mixed turn complete", "")
			break
		}
	}
	queue.enqueue(incoming{messageID: 2, text: "Run another fixture in the background"})
	req = waitTicker(t, ctx, requests)
	if !req.tools["start_shell"] || req.items[len(req.items)-1].text != "Run another fixture in the background" {
		t.Fatalf("fresh turn launch tools/input = %v, %+v", req.tools, req.items)
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{
		{"fresh-launch", "start_shell", `{"command":"printf launched","description":"Launch a local fixture"}`},
	}}
	req = waitTicker(t, ctx, requests)
	var started conversation.ShellJob
	if output := result(req, "fresh-launch"); json.Unmarshal([]byte(output), &started) != nil || started.ID == "" || started.State != conversation.ShellRunning {
		t.Fatalf("fresh turn launch = %s", output)
	}
	countJobs(2)
	req.reply <- tickerTestResponse{text: "Launched"}
}
