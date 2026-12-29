//go:build linux

package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestTelegramBackgroundShellWithSQLite(t *testing.T) {
	const chatID, userID, firstTopic, otherTopic = -1002020, 710, 42, 43
	const privateOutput = "fixture-private-shell-value"
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	workspace := t.TempDir()
	_, channels := storetest.Open(t, workspace)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	t.Setenv("FLASHCLAW_SESSION_ID", "inherited-spoof")
	batches := make(chan []models.Update, 2)
	outputs := make(chan contextTestOutput, 40)
	type response struct{ request, output string }
	responses := make(chan response, 20)
	firstChildPath := filepath.Join(workspace, "first-child")
	var firstChildPID int
	childRunning := func(pid int) bool {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if errors.Is(err, os.ErrNotExist) {
			return false
		}
		suffix := string(stat)
		end := strings.LastIndex(suffix, ") ")
		return err == nil && end >= 0 && !strings.HasPrefix(suffix[end+2:], "Z ")
	}
	model := testTimerModel{func(ctx context.Context, messages []conversation.Message) (string, error) {
		current := messages[len(messages)-1].Content
		set := tools.ForTurn(ctx, tools.New(workspace))
		run := func(name string, value any) tools.TurnResult {
			args, _ := json.Marshal(value)
			return set.Execute(ctx, name, string(args))
		}
		query := func(id string) string { return run("query_command", map[string]string{"id": id}).Output }
		start := func(command string) string {
			return run("exec_command", tools.ShellArgs{Command: command, Description: "构建 RPM"}).Output
		}
		hasStart := false
		for _, def := range set.Definitions() {
			if def.Name == "exec_command" {
				hasStart = true
			}
		}
		result := ""
		switch {
		case current == "start first":
			result = start(`printf '%s' "$FLASHCLAW_SESSION_ID" > first-session; sleep 30 & printf '%s\n' "$!" > first-child; printf '` + privateOutput + `'; wait`)
		case current == "start other":
			result = start(`printf '%s' "$FLASHCLAW_SESSION_ID" > other-session; printf unrelated; exec sleep 30`)
		case strings.HasPrefix(current, "query "):
			result = query(strings.TrimPrefix(current, "query "))
		case strings.HasPrefix(current, "FlashClaw timer events"):
			if !hasStart {
				t.Error("timer-only turn omitted the background shell definition")
			}
			_, payload, _ := strings.Cut(current, "schedule data.\n")
			var events []conversation.TickerEvent
			if err := json.Unmarshal([]byte(payload), &events); err != nil || len(events) != 1 {
				return "", fmt.Errorf("invalid timer fixture")
			}
			responses <- response{"timer", query(strings.TrimPrefix(events[0].Description, "Poll "))}
			done := run("do_nothing", map[string]string{"reason": "Fixture handled"})
			if done.Terminal == nil {
				return "", fmt.Errorf("unable to complete timer fixture")
			}
			return done.Terminal.Text, nil
		case strings.HasPrefix(current, "after reset "):
			pid, _ := strconv.Atoi(strings.TrimSpace(readShellFixture(firstChildPath)))
			// Allow the child to reach its terminal procfs state after SIGKILL
			// before attempting the next launch.
			deadline := time.Now().Add(time.Second)
			for pid > 1 && childRunning(pid) && time.Now().Before(deadline) && ctx.Err() == nil {
				time.Sleep(10 * time.Millisecond)
			}
			if pid <= 1 || childRunning(pid) {
				t.Errorf("new session admitted while old child %d was still running", pid)
				break
			}
			if got := query(strings.TrimPrefix(current, "after reset ")); !strings.Contains(got, "not found in this session") {
				t.Errorf("new session retrieved old ID: %s", got)
			}
			result = start(`printf '%s' "$FLASHCLAW_SESSION_ID" > reset-session; exec sleep 30`)
		case strings.HasPrefix(current, "“FlashClaw timer events”") || current == "forwarded command":
			if !hasStart {
				t.Errorf("workspace shell was not offered: %q", current)
			}
			result = start("exec sleep 30")
		default:
			t.Errorf("unexpected input in inference: %q", current)
		}
		responses <- response{current, result}
		return "fixture response", nil
	}}
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		switch method {
		case "setMyCommands":
			telegramOK(w, true)
		case "getUpdates":
			select {
			case batch := <-batches:
				telegramOK(w, batch)
			case <-r.Context().Done():
				telegramOK(w, []models.Update{})
			}
		default:
			contextTestReply(t, w, r, method, outputs)
		}
	})
	core, logs := observer.New(zap.InfoLevel)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- runScopedFixture(tools.WithShellQueryWaitForTest(tools.WithShellHandoffDelayForTest(ctx, 0), 0), contextTestToken, []int64{chatID}, userID, model, channels, zap.New(core), workspace, "", opts...)
	}()
	defer func() {
		cancel()
		assert.NoError(t, <-done, "stop polling")
	}()
	batches <- []models.Update{
		update(1, 1, firstTopic, chatID, userID+1, "unauthorized"),
		update(2, 2, firstTopic, chatID+1, userID, "wrong chat"),
		update(3, 3, firstTopic, chatID, userID, "start first"),
		update(4, 4, otherTopic, chatID, userID, "start other"),
	}
	ids := make(map[string]string)
	parseStarted := func(r response) string {
		t.Helper()
		var res conversation.ShellJob
		if err := json.Unmarshal([]byte(r.output), &res); err != nil || !generatedid.Valid(generatedid.Job, res.ID) || res.State != conversation.ShellRunning {
			t.Fatalf("%s returned %s, %v", r.request, r.output, err)
		}
		return res.ID
	}
	for range 2 {
		r := waitTicker(t, ctx, responses)
		ids[r.request] = parseStarted(r)
	}
	first, other := ids["start first"], ids["start other"]
	for firstChildPID <= 1 && ctx.Err() == nil {
		firstChildPID, _ = strconv.Atoi(strings.TrimSpace(readShellFixture(firstChildPath)))
		if firstChildPID <= 1 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if firstChildPID <= 1 || !childRunning(firstChildPID) {
		t.Fatal("first shell did not start a live child")
	}
	batches <- []models.Update{update(5, 5, otherTopic, chatID, userID, "query "+first)}
	if r := waitTicker(t, ctx, responses); !strings.Contains(r.output, "not found in this session") {
		t.Fatalf("different topic queried old ID: %+v", r)
	}
	otherKey := conversation.Key{ChatID: chatID, ThreadID: otherTopic}
	store := bindTestTopic(t, channels, userID, otherKey).History
	firstKey := conversation.Key{ChatID: chatID, ThreadID: firstTopic}
	firstStore := bindTestTopic(t, channels, userID, firstKey).History
	assertSession := func(history *sqlite.TextHistory, key conversation.Key, file string) string {
		t.Helper()
		path := filepath.Join(workspace, file)
		require.Eventually(t, func() bool {
			return generatedid.Valid(generatedid.Session, readShellFixture(path))
		}, time.Second, 10*time.Millisecond)
		id, err := history.SessionID(ctx, key)
		require.NoError(t, err)
		require.Equal(t, id, readShellFixture(path))
		return id
	}
	firstSession := assertSession(firstStore, firstKey, "first-session")
	otherSession := assertSession(store, otherKey, "other-session")
	require.NotEqual(t, firstSession, otherSession)
	require.Equal(t, "inherited-spoof", os.Getenv("FLASHCLAW_SESSION_ID"))
	timer := conversation.TickerCommand{Action: "set", Name: "poll", Interval: "5m", ExpiresIn: "1h", Description: "Poll " + other}
	if _, err := timer.Execute(ctx, store, otherKey, time.Now().Add(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if r := waitTicker(t, ctx, responses); r.request != "timer" || !strings.Contains(r.output, `"stdout":"unrelated"`) || !strings.Contains(r.output, `"state":"running"`) {
		t.Fatalf("timer poll result = %+v", r)
	}
	batches <- []models.Update{
		commandUpdate(6, firstTopic, chatID, userID, "/new"),
		update(7, 7, firstTopic, chatID, userID, "after reset "+first),
	}
	if r := waitTicker(t, ctx, responses); parseStarted(r) == first {
		t.Fatal("new session reused old job ID")
	}
	require.NotEqual(t, firstSession, assertSession(firstStore, firstKey, "reset-session"))
	if childRunning(firstChildPID) {
		t.Fatal("/new left a descendant running")
	}
	otherJob, err := store.ReadShellJob(ctx, conversation.ShellJobScope{Key: otherKey}, other)
	if err != nil || otherJob.State != conversation.ShellRunning || otherJob.Stdout != "unrelated" {
		t.Fatalf("/new affected other topic's job: %+v, %v", otherJob, err)
	}
	forwarded := update(8, 8, firstTopic, chatID, userID, "forwarded command")
	forwarded.Message.ForwardOrigin = &models.MessageOrigin{
		Type: models.MessageOriginTypeHiddenUser, MessageOriginHiddenUser: &models.MessageOriginHiddenUser{},
	}
	batches <- []models.Update{forwarded, update(9, 9, otherTopic, chatID, userID, conversation.TickerInput(nil))}
	for range 2 {
		require.NotEmpty(t, parseStarted(waitTicker(t, ctx, responses)))
	}
	cancel()
	require.NoError(t, <-done)
	stopped, err := store.ReadShellJob(t.Context(), conversation.ShellJobScope{Key: otherKey}, other)
	if err != nil || stopped.State != conversation.ShellInterruptedRestart || stopped.Stdout != "unrelated" {
		t.Fatalf("shutdown result = %+v, %v", stopped, err)
	}
	require.NotContains(t, fmt.Sprint(logs.All()), privateOutput, "shell payload appeared in service logs")
}

func readShellFixture(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}
