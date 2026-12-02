//go:build unix

package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

const (
	shellTestLive    = "FlashClaw background shell completions (live platform events"
	shellTestHistory = "Historical FlashClaw background shell completions"
)

type shellExitObservation struct {
	scope   conversation.ShellJobScope
	job     conversation.ShellJob
	pending bool
	err     error
}

type shellCompletionProbe struct {
	*sqlite.Store
	exits      chan shellExitObservation
	beforeExit func(context.Context, conversation.ShellJob)
	afterReset func()
}

func (s *shellCompletionProbe) RecordShellExit(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) (bool, error) {
	if s.beforeExit != nil {
		s.beforeExit(ctx, job)
	}
	pending, err := s.Store.RecordShellExit(ctx, scope, job)
	s.exits <- shellExitObservation{scope: scope, job: job, pending: pending, err: err}
	return pending, err
}

func (s *shellCompletionProbe) ResetContext(ctx context.Context, key conversation.Key) error {
	err := s.Store.ResetContext(ctx, key)
	if err == nil && s.afterReset != nil {
		s.afterReset()
	}
	return err
}

func shellCompletionWorkspace(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	return t.TempDir()
}

func startShellBotFixture(t *testing.T, ctx context.Context, provider conversation.Model, store conversation.ContextStore, workspace string) (chan<- []models.Update, <-chan contextTestOutput, func()) {
	t.Helper()
	batches := make(chan []models.Update, 4)
	outputs := make(chan contextTestOutput, 32)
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
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, contextTestToken, []int64{tickerTestKey.ChatID}, 710, provider, store, zap.NewNop(), workspace, opts...)
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return batches, outputs, stop
}

func startShellTopicFixture(t *testing.T, ctx context.Context, provider conversation.Model, store *shellCompletionProbe, tickerStore conversation.TickerStore, workspace string) (*topicInbox, <-chan contextTestOutput) {
	t.Helper()
	ctx = withTopicShellCompletions(ctx, store, tickerTestKey)
	shellDone := shellCompletionsIn(ctx)
	shells, err := tools.NewBackgroundShells(ctx, store, []int64{tickerTestKey.ChatID}, workspace, zap.NewNop(), func(key conversation.Key) {
		if key != tickerTestKey {
			t.Errorf("shell woke wrong topic: %+v", key)
			return
		}
		shellDone.signal()
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(shells.Close)
	ctx = context.WithValue(ctx, backgroundShellsKey{}, shells)
	queue, outputs, _ := startTickerTopic(t, ctx, provider, store, tickerStore)
	return queue, outputs
}

func startShellFixtureCall(id string, code int) tickerTestCall {
	cmd := fmt.Sprintf(`while [[ ! -e %s ]]; do sleep .01; done; printf 'fixture stdout'; printf 'fixture stderr' >&2; exit %d`, id, code)
	args, _ := json.Marshal(tools.ShellArgs{Command: cmd, Description: "Fixture activity description"})
	return tickerTestCall{id, "start_shell", string(args)}
}

func releaseShellFixture(t *testing.T, workspace, id string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(workspace, id), nil, 0600); err != nil {
		t.Fatal(err)
	}
}

func shellFixtureToolResult(t *testing.T, req tickerTestRequest, id string) string {
	t.Helper()
	for _, item := range req.items {
		if item.kind == "result" && item.id == id {
			return item.text
		}
	}
	t.Fatalf("missing tool result %q in %+v", id, req.items)
	return ""
}

func shellFixtureJob(t *testing.T, req tickerTestRequest, id string, state conversation.ShellJobState) conversation.ShellJob {
	t.Helper()
	var job conversation.ShellJob
	result := shellFixtureToolResult(t, req, id)
	if err := json.Unmarshal([]byte(result), &job); err != nil || len(job.ID) < 26 || job.State != state {
		t.Fatalf("job %q = %s, %v", id, result, err)
	}
	return job
}

func checkLiveShellEvents(t *testing.T, req tickerTestRequest, want ...conversation.ShellCompletion) string {
	t.Helper()
	var got []conversation.ShellCompletion
	var envelope string
	for _, item := range req.items {
		if item.kind != "user" || !strings.HasPrefix(item.text, shellTestLive) {
			continue
		}
		envelope = item.text
		_, data, _ := strings.Cut(item.text, "\n")
		var events []conversation.ShellCompletion
		if err := json.Unmarshal([]byte(data), &events); err != nil {
			t.Fatalf("invalid completion data %q: %v", data, err)
		}
		encoded, _ := json.Marshal(events)
		if string(encoded) != data {
			t.Fatalf("extra completion fields in %s", data)
		}
		got = append(got, events...)
	}
	for _, events := range [][]conversation.ShellCompletion{got, want} {
		slices.SortFunc(events, func(a, b conversation.ShellCompletion) int { return strings.Compare(a.ID, b.ID) })
	}
	if !slices.Equal(got, want) {
		t.Fatalf("live completions = %+v, want %+v; request = %+v", got, want, req.items)
	}
	return envelope
}

func shellEvent(id string, code int) conversation.ShellCompletion {
	return conversation.ShellCompletion{ID: id, State: conversation.ShellExited, ExitCode: code}
}

func shellStatusCall(callID, jobID string) tickerTestCall {
	return tickerTestCall{callID, "shell_status", fmt.Sprintf(`{"id":%q}`, jobID)}
}

func checkCompletionTools(t *testing.T, req tickerTestRequest) {
	t.Helper()
	if !maps.Equal(req.tools, map[string]bool{"do_nothing": true, "shell_status": true}) {
		t.Fatalf("completion tool set = %v", req.tools)
	}
}

func waitShellFixtureAnswer(t *testing.T, ctx context.Context, outputs <-chan contextTestOutput, thread int, want string) {
	t.Helper()
	for {
		out := waitTicker(t, ctx, outputs)
		if out.method == "sendRichMessage" {
			if answer := testRichMarkdown(t, out.form.Get("rich_message")); answer != want || out.form.Get("message_thread_id") != strconv.Itoa(thread) {
				t.Fatalf("reply in topic %s = %q, want %q in %d", out.form.Get("message_thread_id"), answer, want, thread)
			}
			return
		}
	}
}

func checkObservedShellExit(t *testing.T, got shellExitObservation, id string, code int, pending bool) {
	t.Helper()
	if got.err != nil || got.job.ID != id || got.job.State != conversation.ShellExited || got.job.ExitCode == nil ||
		*got.job.ExitCode != code || got.pending != pending || got.scope.Key != tickerTestKey {
		t.Fatalf("observed shell exit = %+v", got)
	}
}

func TestTelegramShellCompletionIdleAndReplay(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			ctx, requests, provider := tickerTestModel(t, backend)
			workspace := shellCompletionWorkspace(t)
			probe := &shellCompletionProbe{Store: openContextTestStore(t), exits: make(chan shellExitObservation, 8)}
			batches, outputs, _ := startShellBotFixture(t, ctx, provider, probe, workspace)
			send := func(id int64, thread int, text string) {
				batches <- []models.Update{update(id, int(id), thread, tickerTestKey.ChatID, 710, text)}
			}
			thread := tickerTestKey.ThreadID
			otherThread := thread + 1
			send(1, otherThread, "Request in another topic")
			other := waitTicker(t, ctx, requests)
			send(2, thread, "Run a local fixture in the background")
			req := waitTicker(t, ctx, requests)
			req.reply <- tickerTestResponse{calls: []tickerTestCall{startShellFixtureCall("release", 0)}}
			req = waitTicker(t, ctx, requests)
			checkLiveShellEvents(t, req)
			id := shellFixtureJob(t, req, "release", conversation.ShellRunning).ID
			req.reply <- tickerTestResponse{text: "Fixture started"}
			waitShellFixtureAnswer(t, ctx, outputs, thread, "Fixture started")

			releaseShellFixture(t, workspace, "release")
			checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), id, 0, true)
			completion := waitTicker(t, ctx, requests)
			checkCompletionTools(t, completion)
			envelope := checkLiveShellEvents(t, completion, shellEvent(id, 0))
			completion.reply <- tickerTestResponse{text: "Unpublished tool round text", calls: []tickerTestCall{shellStatusCall("status", id)}}
			completion = waitTicker(t, ctx, requests)
			checkLiveShellEvents(t, completion, shellEvent(id, 0))
			job := shellFixtureJob(t, completion, "status", conversation.ShellExited)
			if job.ExitCode == nil || *job.ExitCode != 0 || job.Stdout != "fixture stdout" || job.Stderr != "fixture stderr" {
				t.Fatalf("completion shell_status = %+v", job)
			}
			completion.reply <- tickerTestResponse{calls: []tickerTestCall{{"silent", "do_nothing", `{"reason":"Fixture handled"}`}}}
			checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendMessage", tickerTestCompletion, "")

			send(3, thread, envelope)
			req = waitTicker(t, ctx, requests)
			checkLiveShellEvents(t, req)
			if !req.tools["do_nothing"] || req.tools["start_shell"] || req.tools["manage_ticker"] || !req.tools["shell_status"] ||
				!strings.Contains(req.items[len(req.items)-1].text, "quoted Telegram text") {
				t.Fatalf("copied completion input/tools = %+v, %v", req.items, req.tools)
			}
			var historic int
			for _, item := range req.items {
				historic += strings.Count(item.text, shellTestHistory)
			}
			if historic != 1 || shellFixtureToolResult(t, req, "silent") != `{"status":"handled"}` {
				t.Fatalf("completion history = %+v", req.items)
			}
			select {
			case out := <-outputs:
				t.Fatalf("unexpected delivery after completion progress: %+v", out)
			default:
			}
			req.reply <- tickerTestResponse{text: "Copied input acknowledged"}
			waitShellFixtureAnswer(t, ctx, outputs, thread, "Copied input acknowledged")

			other.reply <- tickerTestResponse{calls: []tickerTestCall{shellStatusCall("other-status", id)}}
			req = waitTicker(t, ctx, requests)
			checkLiveShellEvents(t, req)
			if got := shellFixtureToolResult(t, req, "other-status"); !strings.Contains(got, "not found in this session") {
				t.Fatalf("cross-topic status = %s", got)
			}
			req.reply <- tickerTestResponse{text: "Other topic answer"}
			waitShellFixtureAnswer(t, ctx, outputs, otherThread, "Other topic answer")

			send(4, thread, "Run a fresh background fixture")
			req = waitTicker(t, ctx, requests)
			checkLiveShellEvents(t, req)
			if !req.tools["start_shell"] || !req.tools["do_nothing"] {
				t.Fatalf("fresh direct turn tools = %v", req.tools)
			}
			req.reply <- tickerTestResponse{text: "Fresh answer"}
			waitShellFixtureAnswer(t, ctx, outputs, thread, "Fresh answer")
		})
	}
}

func TestTelegramShellCompletionBusy(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			t.Run("next request", func(t *testing.T) { testShellCompletionBusy(t, backend, true) })
			t.Run("final request", func(t *testing.T) { testShellCompletionBusy(t, backend, false) })
		})
	}
}

func testShellCompletionBusy(t *testing.T, backend string, nextRequest bool) {
	t.Helper()
	ctx, requests, provider := tickerTestModel(t, backend)
	workspace := shellCompletionWorkspace(t)
	store := openContextTestStore(t)
	probe := &shellCompletionProbe{Store: store, exits: make(chan shellExitObservation, 8)}
	gate := &tickerListGate{TickerStore: store, entered: make(chan struct{}), release: make(chan struct{})}
	queue, outputs := startShellTopicFixture(t, ctx, provider, probe, gate, workspace)
	queue.enqueue(incoming{messageID: 1, text: "Explicit background fixture request"})
	req := waitTicker(t, ctx, requests)
	calls := []tickerTestCall{startShellFixtureCall("first", 7)}
	if nextRequest {
		calls = append(calls, startShellFixtureCall("second", 0))
	}
	req.reply <- tickerTestResponse{calls: calls}
	req = waitTicker(t, ctx, requests)
	checkLiveShellEvents(t, req)
	first := shellFixtureJob(t, req, "first", conversation.ShellRunning).ID
	releaseShellFixture(t, workspace, "first")
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), first, 7, true)
	if !nextRequest {
		req.reply <- tickerTestResponse{text: "Initial answer"}
		waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Initial answer")
		req = waitTicker(t, ctx, requests)
		checkCompletionTools(t, req)
		checkLiveShellEvents(t, req, shellEvent(first, 7))
		req.reply <- tickerTestResponse{text: "Model chose to report exit 7"}
		waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Model chose to report exit 7")
		return
	}

	second := shellFixtureJob(t, req, "second", conversation.ShellRunning).ID
	req.reply <- tickerTestResponse{calls: []tickerTestCall{{"list", "manage_ticker", `{"action":"list"}`}}}
	waitTicker(t, ctx, gate.entered)
	releaseShellFixture(t, workspace, "second")
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), second, 0, true)
	select {
	case req := <-requests:
		t.Fatalf("completion interrupted a pending tool: %+v", req.items)
	default:
	}
	close(gate.release)
	req = waitTicker(t, ctx, requests)
	checkLiveShellEvents(t, req, shellEvent(first, 7), shellEvent(second, 0))
	if !req.tools["do_nothing"] || shellFixtureToolResult(t, req, "list") != `{"tickers":[]}` {
		t.Fatalf("pending tool did not finish in original turn: %+v", req.items)
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{startShellFixtureCall("denied", 0), shellStatusCall("verify", first)}}
	req = waitTicker(t, ctx, requests)
	checkLiveShellEvents(t, req, shellEvent(first, 7), shellEvent(second, 0))
	if got := shellFixtureToolResult(t, req, "denied"); !strings.Contains(got, "requires a direct Telegram user request") {
		t.Fatalf("mixed turn shell launch = %s", got)
	}
	shellFixtureJob(t, req, "verify", conversation.ShellExited)
	req.reply <- tickerTestResponse{text: "Mixed answer"}
	waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Mixed answer")
	if threads, err := store.PendingShellCompletionTopics(ctx, tickerTestKey.ChatID, 2); err != nil || len(threads) != 0 {
		t.Fatalf("claimed completions remained pending: %v, %v", threads, err)
	}
	queue.enqueue(incoming{messageID: 2, text: "Next direct request"})
	req = waitTicker(t, ctx, requests)
	checkLiveShellEvents(t, req)
	if !req.tools["start_shell"] || !req.tools["do_nothing"] {
		t.Fatalf("normal tools after mixed turn = %v", req.tools)
	}
	req.reply <- tickerTestResponse{text: "Next answer"}
	waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Next answer")
}

func TestTelegramShellCompletionResetBoundary(t *testing.T) {
	ctx, requests, provider := tickerTestModel(t, "openai")
	workspace := shellCompletionWorkspace(t)
	store := openContextTestStore(t)
	exitObserved, releaseWrite, resetCommitted := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseWrite) })
	probe := &shellCompletionProbe{
		Store: store, exits: make(chan shellExitObservation, 8),
		beforeExit: func(ctx context.Context, job conversation.ShellJob) {
			if *job.ExitCode == 29 {
				close(exitObserved)
				select {
				case <-releaseWrite:
				case <-ctx.Done():
				}
			}
		},
		afterReset: func() { close(resetCommitted) },
	}
	queue, outputs := startShellTopicFixture(t, ctx, provider, probe, store, workspace)
	t.Cleanup(unblock)
	queue.enqueue(incoming{messageID: 1, text: "Run two background fixtures"})
	req := waitTicker(t, ctx, requests)
	req.reply <- tickerTestResponse{calls: []tickerTestCall{startShellFixtureCall("before-reset", 23), startShellFixtureCall("races-reset", 29)}}
	req = waitTicker(t, ctx, requests)
	queued := shellFixtureJob(t, req, "before-reset", conversation.ShellRunning).ID
	racing := shellFixtureJob(t, req, "races-reset", conversation.ShellRunning).ID
	releaseShellFixture(t, workspace, "before-reset")
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), queued, 23, true)
	releaseShellFixture(t, workspace, "races-reset")
	waitTicker(t, ctx, exitObserved)
	queue.enqueue(incoming{messageID: 2, command: commandNew})
	req.reply <- tickerTestResponse{calls: []tickerTestCall{shellStatusCall("before-boundary", queued)}}
	req = waitTicker(t, ctx, requests)
	checkLiveShellEvents(t, req)
	shellFixtureJob(t, req, "before-boundary", conversation.ShellExited)
	req.reply <- tickerTestResponse{text: "Old turn finished"}
	waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Old turn finished")
	waitTicker(t, ctx, resetCommitted)
	unblock()
	raced := waitTicker(t, ctx, probe.exits)
	checkObservedShellExit(t, raced, racing, 29, false)
	if raced.scope.Generation != 0 {
		t.Fatalf("recorded racing exit against generation %d", raced.scope.Generation)
	}
	if out := waitTicker(t, ctx, outputs); out.method != "sendMessage" || out.form.Get("text") != "已开启新对话。" {
		t.Fatalf("reset reply = %+v", out)
	}
	if threads, err := store.PendingShellCompletionTopics(ctx, tickerTestKey.ChatID, 2); err != nil || len(threads) != 0 {
		t.Fatalf("reset retained completion events: %v, %v", threads, err)
	}
	fresh := conversation.ShellJobScope{Key: tickerTestKey, Generation: 1}
	for _, id := range []string{queued, racing} {
		if _, err := store.ReadShellJob(ctx, fresh, id); !errors.Is(err, conversation.ErrShellJobNotFound) {
			t.Fatalf("new generation could query old job %q: %v", id, err)
		}
	}
	queue.enqueue(incoming{messageID: 3, text: "Run a fresh fixture in the new session"})
	req = waitTicker(t, ctx, requests)
	if len(req.items) != 1 || !req.tools["start_shell"] {
		t.Fatalf("new generation provider request = %+v, %v", req.items, req.tools)
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{startShellFixtureCall("fresh", 0)}}
	req = waitTicker(t, ctx, requests)
	started := shellFixtureJob(t, req, "fresh", conversation.ShellRunning)
	req.reply <- tickerTestResponse{text: "Started fresh fixture"}
	waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Started fresh fixture")
	releaseShellFixture(t, workspace, "fresh")
	exited := waitTicker(t, ctx, probe.exits)
	checkObservedShellExit(t, exited, started.ID, 0, true)
	if exited.scope != fresh {
		t.Fatalf("new job exit scope = %+v, want %+v", exited.scope, fresh)
	}
	req = waitTicker(t, ctx, requests)
	checkCompletionTools(t, req)
	checkLiveShellEvents(t, req, shellEvent(started.ID, 0))
	req.reply <- tickerTestResponse{calls: []tickerTestCall{{"silent", "do_nothing", `{"reason":"Fixture handled"}`}}}
}

func TestTelegramShellCompletionStartupRecovery(t *testing.T) {
	ctx, requests, provider := tickerTestModel(t, "codex")
	workspace := shellCompletionWorkspace(t)
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	previous, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = previous.Close() })
	if err := previous.ResetContext(ctx, tickerTestKey); err != nil {
		t.Fatal(err)
	}
	scope := conversation.ShellJobScope{Key: tickerTestKey, Generation: 1}
	observed, releaseWrite := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseWrite) })
	probe := &shellCompletionProbe{
		Store: previous, exits: make(chan shellExitObservation, 8),
		beforeExit: func(ctx context.Context, job conversation.ShellJob) {
			if *job.ExitCode == 9 {
				close(observed)
				select {
				case <-releaseWrite:
				case <-ctx.Done():
				}
			}
		},
	}
	lifetime, stop := context.WithCancel(ctx)
	defer stop()
	wakes := make(chan conversation.Key, 8)
	shells, err := tools.NewBackgroundShells(lifetime, probe, []int64{tickerTestKey.ChatID}, workspace, zap.NewNop(), func(key conversation.Key) { wakes <- key })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(shells.Close)
	t.Cleanup(unblock)
	set := tools.ForTurn(shells.WithTools(ctx, scope, func() bool { return true }), nil)
	start := func(command string) string {
		t.Helper()
		args, _ := json.Marshal(tools.ShellArgs{Command: command, Description: "Local recovery fixture"})
		var result conversation.ShellJob
		out := set.Execute(ctx, "start_shell", string(args)).Output
		if err := json.Unmarshal([]byte(out), &result); err != nil || result.ID == "" || result.State != conversation.ShellRunning {
			t.Fatalf("start fixture = %s, %v", out, err)
		}
		return result.ID
	}
	claimed := start("exit 14")
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), claimed, 14, true)
	if key := waitTicker(t, ctx, wakes); key != tickerTestKey {
		t.Fatalf("wake key = %+v", key)
	}
	if events, err := previous.TakeShellCompletions(ctx, scope, 1); err != nil || !slices.Equal(events, []conversation.ShellCompletion{shellEvent(claimed, 14)}) {
		t.Fatalf("claim with uncertain delivery = %v, %v", events, err)
	}
	interrupted := start("exec sleep 30")
	older := start("exit 11")
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), older, 11, true)
	waitTicker(t, ctx, wakes)
	completed := start("printf once >> launch-count; exit 9")
	waitTicker(t, ctx, observed)
	stop()
	unblock()
	shells.Close()
	exit := waitTicker(t, ctx, probe.exits)
	checkObservedShellExit(t, exit, completed, 9, true)
	if exit.scope != scope || len(wakes) != 0 {
		t.Fatalf("exit during shutdown used scope %+v or woke a stopped service", exit.scope)
	}
	// A running row left behind by an abrupt stop has no observed exit.
	const abandoned = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	if created, err := previous.CreateShellJob(ctx, scope, abandoned); !created || err != nil {
		t.Fatalf("persist interrupted fixture = %v, %v", created, err)
	}
	if err := previous.Close(); err != nil {
		t.Fatal(err)
	}
	current, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = current.Close() })
	batches, outputs, stopBot := startShellBotFixture(t, ctx, provider, current, workspace)
	req := waitTicker(t, ctx, requests)
	checkCompletionTools(t, req)
	checkLiveShellEvents(t, req, shellEvent(completed, 9), shellEvent(older, 11))
	req.reply <- tickerTestResponse{calls: []tickerTestCall{{"silent", "do_nothing", `{"reason":"Fixture handled"}`}}}
	batches <- []models.Update{update(1, 1, scope.ThreadID, scope.ChatID, 710, "Check the interrupted jobs")}
	req = waitTicker(t, ctx, requests)
	checkLiveShellEvents(t, req)
	req.reply <- tickerTestResponse{calls: []tickerTestCall{shellStatusCall("interrupted", interrupted), shellStatusCall("abandoned", abandoned)}}
	req = waitTicker(t, ctx, requests)
	checkLiveShellEvents(t, req)
	for _, id := range []string{"interrupted", "abandoned"} {
		shellFixtureJob(t, req, id, conversation.ShellInterruptedRestart)
	}
	req.reply <- tickerTestResponse{text: "Status checked"}
	waitShellFixtureAnswer(t, ctx, outputs, scope.ThreadID, "Status checked")
	stopBot()
	if data, err := os.ReadFile(filepath.Join(workspace, "launch-count")); err != nil || string(data) != "once" {
		t.Fatalf("fixture launch count = %q, %v", data, err)
	}
}

func TestShellCompletionProviderRequestBudget(t *testing.T) {
	for _, backend := range []struct {
		name  string
		limit int
	}{{"openai", 1 << 20}, {"codex", 2 << 20}} {
		t.Run(backend.name, func(t *testing.T) {
			const text = "Check request headroom"
			ctx, requests, provider := tickerTestModelWithPrompt(t, backend.name, "")
			done := make(chan error, 1)
			go func() {
				_, err := provider.Complete(ctx, []conversation.Message{{Role: "user", Content: text}})
				done <- err
			}()
			base := waitTicker(t, ctx, requests)
			base.reply <- tickerTestResponse{text: "Measured"}
			if err := waitTicker(t, ctx, done); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name string
				room int
				want int
			}{{"no event fits", 96, 0}, {"bounded claim", 640, 1}} {
				t.Run(tc.name, func(t *testing.T) {
					prompt := strings.Repeat("x", backend.limit-base.bytes-tc.room)
					ctx, requests, provider := tickerTestModelWithPrompt(t, backend.name, prompt)
					store := openContextTestStore(t)
					scope := conversation.ShellJobScope{Key: tickerTestKey}
					want := []conversation.ShellCompletion{shellEvent(strings.Repeat("A", 26), 0), shellEvent(strings.Repeat("B", 26), 7)}
					for _, event := range want {
						if created, err := store.CreateShellJob(ctx, scope, event.ID); err != nil || !created {
							t.Fatalf("create fixture job: %v, %v", created, err)
						}
						job := conversation.ShellJob{ID: event.ID, State: event.State, ExitCode: &event.ExitCode}
						if queued, err := store.RecordShellExit(ctx, scope, job); err != nil || !queued {
							t.Fatalf("record fixture exit: %v, %v", queued, err)
						}
					}
					modelCtx := conversation.WithShellCompletionSource(ctx, func(limit int) ([]conversation.ShellCompletion, error) {
						return store.TakeShellCompletions(ctx, scope, limit)
					})
					done := make(chan error, 1)
					go func() {
						_, err := conversation.New(provider, store, scope.Key).Reply(modelCtx, text)
						done <- err
					}()
					var req tickerTestRequest
					select {
					case req = <-requests:
					case err := <-done:
						t.Fatalf("provider failed before sending the request: %v", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					checkLiveShellEvents(t, req, want[:tc.want]...)
					if req.bytes > backend.limit {
						t.Fatalf("sent %d bytes, request limit %d", req.bytes, backend.limit)
					}
					req.reply <- tickerTestResponse{text: "Budget checked"}
					if err := waitTicker(t, ctx, done); err != nil {
						t.Fatal(err)
					}
					unclaimed, err := store.TakeShellCompletions(ctx, scope, 2)
					if err != nil || !slices.Equal(unclaimed, want[tc.want:]) {
						t.Fatalf("remaining events = %+v, %v", unclaimed, err)
					}
				})
			}
		})
	}
}
