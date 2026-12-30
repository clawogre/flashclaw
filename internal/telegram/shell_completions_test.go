//go:build unix

package telegram

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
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
	*sqlite.TextHistory
	jobs       sqlite.ChannelJobs
	exits      chan shellExitObservation
	beforeExit func(context.Context, conversation.ShellJob)
	afterReset func()
}

func newShellCompletionProbe(lane *sqlite.ChannelSession) *shellCompletionProbe {
	probe := &shellCompletionProbe{TextHistory: lane.History, exits: make(chan shellExitObservation, 8)}
	probe.jobs.Bind(lane)
	return probe
}

func (s *shellCompletionProbe) CreateShellJob(ctx context.Context, scope conversation.ShellJobScope, id, name string) (bool, error) {
	return s.jobs.CreateShellJob(ctx, scope, id, name)
}

func (s *shellCompletionProbe) SaveShellJob(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) error {
	return s.jobs.SaveShellJob(ctx, scope, job)
}

func (s *shellCompletionProbe) RecordShellExit(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) (bool, error) {
	if s.beforeExit != nil {
		s.beforeExit(ctx, job)
	}
	pending, err := s.jobs.RecordShellExit(ctx, scope, job)
	s.exits <- shellExitObservation{scope: scope, job: job, pending: pending, err: err}
	return pending, err
}

func (s *shellCompletionProbe) PendingShellExits(ctx context.Context, scope conversation.ShellJobScope, limit int) ([]conversation.ShellCompletion, error) {
	return s.jobs.PendingShellExits(ctx, scope, limit)
}

func (s *shellCompletionProbe) ResetContext(ctx context.Context, key conversation.Key) error {
	err := s.TextHistory.ResetContext(ctx, key)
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

func startShellBotFixture(t *testing.T, ctx context.Context, provider conversation.Model, channels *sqlite.Channels, key conversation.Key, workspace string, logger *zap.Logger) (chan<- []models.Update, <-chan contextTestOutput, func()) {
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
	ctx, cancel := context.WithCancel(tools.WithShellHandoffDelayForTest(ctx, 0))
	done := make(chan error, 1)
	go func() {
		done <- runScopedFixture(ctx, contextTestToken, []int64{key.ChatID}, 710, provider, channels, logger, workspace, "", opts...)
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	t.Cleanup(stop)
	return batches, outputs, stop
}

func startShellTopicFixture(t *testing.T, ctx context.Context, provider conversation.Model, store *shellCompletionProbe, tickerStore topicTickerStore, workspace string) (*topicInbox, <-chan contextTestOutput, *topicTickers) {
	t.Helper()
	ctx = withTopicShellCompletions(ctx, store, tickerTestKey)
	shellDone := shellCompletionsIn(ctx)
	shells := tools.NewScopedBackgroundShells(tools.WithShellHandoffDelayForTest(ctx, 0), store, []int64{tickerTestKey.ChatID}, false, workspace, zap.NewNop(), func(key conversation.Key) {
		if key != tickerTestKey {
			t.Errorf("shell woke wrong topic: %+v", key)
			return
		}
		shellDone.signal()
	})
	t.Cleanup(shells.Close)
	ctx = context.WithValue(ctx, backgroundShellsKey{}, shells)
	return startTickerTopic(t, ctx, provider, store, tickerStore)
}

func startShellFixtureCall(id string, code int) tickerTestCall {
	cmd := fmt.Sprintf(`while [[ ! -e %s ]]; do sleep .01; done; printf 'fixture stdout'; printf 'fixture stderr' >&2; exit %d`, id, code)
	args, _ := json.Marshal(tools.ShellArgs{Command: cmd, Description: "构建 RPM"})
	return tickerTestCall{id, "exec_command", string(args)}
}

func releaseShellFixture(t *testing.T, workspace, id string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, id), nil, 0600))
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
	if err := json.Unmarshal([]byte(result), &job); err != nil || !generatedid.ValidJob(job.ID) || job.State != state {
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
		_, body, _ := strings.Cut(item.text, "\n")
		data, _, _ := strings.Cut(body, "\n\n")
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
	return tickerTestCall{callID, "query_command", fmt.Sprintf(`{"id":%q}`, jobID)}
}

func waitShellFixtureAnswer(t *testing.T, ctx context.Context, outputs <-chan contextTestOutput, thread int, want string) {
	t.Helper()
	for {
		out := waitTicker(t, ctx, outputs)
		if isRichReply(out) {
			if answer := testRichMarkdown(t, out.form.Get("rich_message")); answer != want || out.form.Get("message_thread_id") != strconv.Itoa(thread) {
				t.Fatalf("reply in topic %s = %q, want %q in %d", out.form.Get("message_thread_id"), answer, want, thread)
			}
			return
		}
	}
}

func checkShellSilentProgress(t *testing.T, ctx context.Context, outputs <-chan contextTestOutput, lines ...string) {
	t.Helper()
	lines = append(lines, tickerTestCompletion)
	first := true
	for {
		out := waitTicker(t, ctx, outputs)
		if first {
			require.Equal(t, "sendRichMessage", out.method)
			require.Equal(t, strconv.Itoa(tickerTestKey.ThreadID), out.form.Get("message_thread_id"))
			first = false
		} else {
			require.Equal(t, "editMessageText", out.method)
		}
		progress := progressTextWithoutTimestamps(t, testProgressText(t, out.form))
		if strings.HasSuffix(progress, tickerTestCompletion) {
			require.Equal(t, strings.Join(lines, "\n"), progress)
			return
		}
	}
}

func checkObservedShellExit(t *testing.T, got shellExitObservation, key conversation.Key, id string, code int, pending bool) {
	t.Helper()
	if got.err != nil || got.job.ID != id || got.job.State != conversation.ShellExited || got.job.ExitCode == nil ||
		*got.job.ExitCode != code || got.pending != pending || got.scope.Key != key {
		t.Fatalf("observed shell exit = %+v", got)
	}
}

func TestTelegramToolCatalogAcrossTurns(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			ctx, requests, provider := tickerTestModel(t, backend)
			workspace := shellCompletionWorkspace(t)
			database, channels := storetest.Open(t, t.TempDir())
			lane := bindTestLane(t, database, channels, tickerTestKey)
			probe := newShellCompletionProbe(lane.ChannelSession)
			model := modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				text, err := provider.Complete(ctx, messages)
				if err != nil && ctx.Err() == nil {
					t.Errorf("fixture provider ended before next request: %v", err)
				}
				return text, err
			})
			queue, outputs, tickers := startShellTopicFixture(t, ctx, model, probe, probe, workspace)
			key := tickerTestKey
			other := conversation.Key{ChatID: key.ChatID, ThreadID: key.ThreadID + 1}

			// The same provider without a Telegram turn exposes the standalone base tools.
			baseDone := make(chan error, 1)
			go func() {
				_, err := provider.Complete(ctx, []conversation.Message{{Role: "user", Content: "Standalone fixture"}})
				baseDone <- err
			}()
			base := waitTicker(t, ctx, requests)
			require.Equal(t, []string{"read_file", "write_file", "exec_command", "load_skill"}, base.toolOrder)
			base.reply <- tickerTestResponse{text: "Standalone answer"}
			require.NoError(t, waitTicker(t, ctx, baseDone))

			require.True(t, queue.enqueue(incoming{messageID: 1, text: "List local fixture timers"}))
			ordinary := waitTicker(t, ctx, requests)
			checkTelegramToolCatalog(t, ordinary)
			checkWire := func(req tickerTestRequest) {
				t.Helper()
				require.Equal(t, ordinary.toolWire, req.toolWire, "raw ordered tools array")
			}
			ordinary.reply <- tickerTestResponse{calls: []tickerTestCall{{"ordinary-list", "manage_ticker", `{"action":"list"}`}}}
			req := waitTicker(t, ctx, requests)
			checkWire(req)
			require.Equal(t, `{"tickers":[]}`, shellFixtureToolResult(t, req, "ordinary-list"))
			req.reply <- tickerTestResponse{text: "Ordinary fixture complete"}
			waitShellFixtureAnswer(t, ctx, outputs, key.ThreadID, "Ordinary fixture complete")

			seedTicker(t, probe, key)
			pollTestTicker(t, ctx, lane, tickers, tickerTestStart.Add(5*time.Minute))
			// Seed the other topic after polling so only the current topic has a live event.
			otherLane := bindTestLane(t, database, channels, other)
			seedTicker(t, otherLane.History, other)
			req = waitTicker(t, ctx, requests)
			checkWire(req)
			checkTickerEvents(t, req.items[len(req.items)-1].text, 5)
			require.True(t, queue.enqueue(incoming{messageID: 2, directText: true, text: "Fixture supplement"}))
			req.reply <- tickerTestResponse{text: "Original timer reply"}
			waitShellFixtureAnswer(t, ctx, outputs, key.ThreadID, "Original timer reply")
			req = waitTicker(t, ctx, requests)
			checkWire(req)
			require.Equal(t, "Fixture supplement", req.items[len(req.items)-1].text)
			req.reply <- tickerTestResponse{calls: []tickerTestCall{
				{"self-remove", "manage_ticker", `{"action":"remove","name":"report"}`},
				startShellFixtureCall("timer-launch", 0),
			}}
			req = waitTicker(t, ctx, requests)
			checkWire(req)
			require.Equal(t, `{"tickers":[]}`, shellFixtureToolResult(t, req, "self-remove"))
			timerJob := shellFixtureJob(t, req, "timer-launch", conversation.ShellRunning)
			remaining, err := probe.ListTickers(ctx, key, tickerTestStart)
			require.NoError(t, err)
			require.Empty(t, remaining)
			remaining, err = otherLane.History.ListTickers(ctx, other, tickerTestStart)
			require.NoError(t, err)
			require.Len(t, remaining, 1)
			req.reply <- tickerTestResponse{text: "Timer fixture complete"}
			progress := tickerProgressBeforeReply(t, ctx, outputs, "Timer fixture complete")
			require.Contains(t, progress, "🛠️ 构建 RPM\n🚀 启动任务：「构建 RPM」")
			require.Contains(t, progress, "⏹️ 终止定时器 report")

			releaseShellFixture(t, workspace, "timer-launch")
			timerExit := waitTicker(t, ctx, probe.exits)
			checkObservedShellExit(t, timerExit, tickerTestKey, timerJob.ID, 0, true)
			secretPath := filepath.Join(workspace, "read-fixture")
			writePath := filepath.Join(workspace, "write-fixture")
			require.NoError(t, os.WriteFile(secretPath, []byte("synthetic read sentinel"), 0600))
			req = waitTicker(t, ctx, requests)
			checkTelegramCompletionTools(t, req)
			require.Contains(t, req.prompt, "Workspace skill catalog")
			checkLiveShellEvents(t, req, shellEvent(timerJob.ID, 0))
			req.reply <- tickerTestResponse{calls: []tickerTestCall{
				{"completion-read", "read_file", fmt.Sprintf(`{"path":%q}`, secretPath)},
				{"completion-write", "write_file", fmt.Sprintf(`{"path":%q,"content":"fixture","create":true}`, writePath)},
			}}
			req = waitTicker(t, ctx, requests)
			checkTelegramCompletionTools(t, req)
			require.Contains(t, shellFixtureToolResult(t, req, "completion-read"), "synthetic read sentinel")
			written, err := os.ReadFile(writePath)
			require.NoError(t, err, shellFixtureToolResult(t, req, "completion-write"))
			require.Equal(t, "fixture", string(written))
			req.reply <- tickerTestResponse{calls: []tickerTestCall{
				shellStatusCall("supported-status", timerJob.ID),
				{"completion-list", "manage_ticker", `{"action":"list"}`},
				{"completion-launch", "exec_command", `{"command":"while [[ ! -e completion-launch ]]; do sleep .01; done; printf '%s' \"$FLASHCLAW_SESSION_ID\"","description":"构建 RPM"}`},
			}}
			req = waitTicker(t, ctx, requests)
			checkTelegramCompletionTools(t, req)
			observed := shellFixtureJob(t, req, "supported-status", conversation.ShellExited)
			require.Equal(t, "fixture stdout", observed.Stdout)
			require.NotContains(t, shellFixtureToolResult(t, req, "supported-status"), "构建 RPM")
			require.Equal(t, `{"tickers":[]}`, shellFixtureToolResult(t, req, "completion-list"))
			chained := shellFixtureJob(t, req, "completion-launch", conversation.ShellRunning)
			req.reply <- tickerTestResponse{calls: []tickerTestCall{{"silent", "do_nothing", `{"reason":"Fixture handled"}`}}}
			checkShellSilentProgress(t, ctx, outputs,
				"🏁 任务结束：「构建 RPM」",
				"🔍 查看 "+secretPath,
				"✏️ 编辑 "+writePath,
				"🔎 查询任务：「构建 RPM」",
				"🗓️ 查询定时器",
				"🛠️ 构建 RPM",
				"🚀 启动任务：「构建 RPM」")
			require.Empty(t, outputs, "file tools produced no separate Telegram delivery")

			releaseShellFixture(t, workspace, "completion-launch")
			chainedExit := waitTicker(t, ctx, probe.exits)
			checkObservedShellExit(t, chainedExit, tickerTestKey, chained.ID, 0, true)
			require.Equal(t, timerExit.scope, chainedExit.scope)
			sessionID, err := probe.SessionID(ctx, key)
			require.NoError(t, err)
			require.Equal(t, sessionID, chainedExit.job.Stdout)
			req = waitTicker(t, ctx, requests)
			checkTelegramCompletionTools(t, req)
			checkLiveShellEvents(t, req, shellEvent(chained.ID, 0))
			if backend == "codex" {
				assertSessionID := func(request tickerTestRequest) {
					t.Helper()
					require.Equal(t, sessionID, request.sessionID)
					require.Equal(t, sessionID, request.cacheKey)
				}
				assertSessionID(ordinary)
				assertSessionID(req)
			}
			req.reply <- tickerTestResponse{text: "Chained fixture complete"}
			waitShellFixtureAnswer(t, ctx, outputs, key.ThreadID, "Chained fixture complete")
		})
	}
}

func TestTelegramShellCompletionIdleAndReplay(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			ctx, requests, provider := tickerTestModel(t, backend)
			workspace := shellCompletionWorkspace(t)
			_, channels := storetest.Open(t, t.TempDir())
			key := conversation.Key{ChatID: -40, ThreadID: tickerTestKey.ThreadID}
			batches, outputs, _ := startShellBotFixture(t, ctx, provider, channels, key, workspace, zap.NewNop())
			send := func(id int64, thread int, text string) {
				batches <- []models.Update{update(id, int(id), thread, key.ChatID, 710, text)}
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
			require.True(t, generatedid.Valid(generatedid.Job, id))
			req.reply <- tickerTestResponse{text: "Fixture started"}
			waitShellFixtureAnswer(t, ctx, outputs, thread, "Fixture started")

			releaseShellFixture(t, workspace, "release")
			completion := waitTicker(t, ctx, requests)
			checkTelegramCompletionTools(t, completion)
			envelope := checkLiveShellEvents(t, completion, shellEvent(id, 0))
			require.Contains(t, envelope, `Original texts (JSON):`+"\n\n"+`["Run a local fixture in the background"]`)
			require.NotContains(t, envelope, "Request in another topic")
			joined := rand.Text()
			scope := conversation.ShellJobScope{Key: key}
			lane := bindTestTopic(t, channels, 710, key)
			var jobs sqlite.ChannelJobs
			jobs.Bind(lane)
			generation, err := jobs.ShellGeneration(ctx, scope.Key)
			require.NoError(t, err)
			scope.Generation = generation
			created, err := jobs.CreateShellJob(ctx, scope, joined, "发布 RPM")
			require.NoError(t, err)
			require.True(t, created)
			code := 9
			queued, err := jobs.RecordShellExit(ctx, scope, conversation.ShellJob{ID: joined, State: conversation.ShellExited, ExitCode: &code})
			require.NoError(t, err)
			require.True(t, queued)
			completion.reply <- tickerTestResponse{text: "Unpublished tool round text", calls: []tickerTestCall{
				shellStatusCall("unknown", rand.Text()), shellStatusCall("status", id),
			}}
			completion = waitTicker(t, ctx, requests)
			checkLiveShellEvents(t, completion, shellEvent(id, 0), shellEvent(joined, 9))
			require.Contains(t, shellFixtureToolResult(t, completion, "unknown"), "shell job not found")
			job := shellFixtureJob(t, completion, "status", conversation.ShellExited)
			if job.ExitCode == nil || *job.ExitCode != 0 || job.Stdout != "fixture stdout" || job.Stderr != "fixture stderr" {
				t.Fatalf("completion query_command = %+v", job)
			}
			completion.reply <- tickerTestResponse{calls: []tickerTestCall{{"silent", "do_nothing", `{"reason":"Fixture handled"}`}}}
			checkShellSilentProgress(t, ctx, outputs,
				"🏁 任务结束：「构建 RPM」",
				"🔎 查询任务：「构建 RPM」",
				"🏁 任务结束：「发布 RPM」")

			send(3, thread, envelope)
			req = waitTicker(t, ctx, requests)
			checkLiveShellEvents(t, req)
			if !req.tools["do_nothing"] || !req.tools["exec_command"] || !req.tools["manage_ticker"] || !req.tools["query_command"] ||
				!strings.Contains(req.items[len(req.items)-1].text, "quoted Telegram text") {
				t.Fatalf("copied completion input/tools = %+v, %v", req.items, req.tools)
			}
			var historic int
			for _, item := range req.items {
				historic += strings.Count(item.text, shellTestHistory)
			}
			if historic != 2 || shellFixtureToolResult(t, req, "silent") != `{"status":"handled"}` {
				t.Fatalf("completion history = %+v", req.items)
			}
			select {
			case out := <-outputs:
				t.Fatalf("unexpected delivery after completion progress: %+v", out)
			default:
			}
			req.reply <- tickerTestResponse{calls: []tickerTestCall{
				startShellFixtureCall("copied-launch", 0),
				{"copied-timer", "manage_ticker", `{"action":"list"}`},
			}}
			req = waitTicker(t, ctx, requests)
			copied := shellFixtureJob(t, req, "copied-launch", conversation.ShellRunning).ID
			require.NotEqual(t, id, copied)
			require.JSONEq(t, `{"tickers":[]}`, shellFixtureToolResult(t, req, "copied-timer"))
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
			if !req.tools["exec_command"] || !req.tools["do_nothing"] {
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
	lane := openTestLane(t, tickerTestKey)
	probe := newShellCompletionProbe(lane.ChannelSession)
	gate := &tickerListGate{topicTickerStore: lane.History, entered: make(chan struct{}), release: make(chan struct{})}
	queue, outputs, _ := startShellTopicFixture(t, ctx, provider, probe, gate, workspace)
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
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), tickerTestKey, first, 7, true)
	if !nextRequest {
		req.reply <- tickerTestResponse{text: "Initial answer"}
		waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Initial answer")
		req = waitTicker(t, ctx, requests)
		checkTelegramCompletionTools(t, req)
		checkLiveShellEvents(t, req, shellEvent(first, 7))
		req.reply <- tickerTestResponse{text: "Model chose to report exit 7"}
		waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Model chose to report exit 7")
		return
	}

	second := shellFixtureJob(t, req, "second", conversation.ShellRunning).ID
	req.reply <- tickerTestResponse{calls: []tickerTestCall{{"list", "manage_ticker", `{"action":"list"}`}}}
	waitTicker(t, ctx, gate.entered)
	releaseShellFixture(t, workspace, "second")
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), tickerTestKey, second, 0, true)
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
	req.reply <- tickerTestResponse{calls: []tickerTestCall{startShellFixtureCall("mixed-launch", 0), shellStatusCall("verify", first)}}
	req = waitTicker(t, ctx, requests)
	checkLiveShellEvents(t, req, shellEvent(first, 7), shellEvent(second, 0))
	third := shellFixtureJob(t, req, "mixed-launch", conversation.ShellRunning).ID
	require.NotEqual(t, first, third)
	require.NotEqual(t, second, third)
	shellFixtureJob(t, req, "verify", conversation.ShellExited)
	req.reply <- tickerTestResponse{text: "Mixed answer"}
	progress := tickerProgressBeforeReply(t, ctx, outputs, "Mixed answer")
	require.Equal(t, 2, strings.Count(progress, "🏁 任务结束：「构建 RPM」"))
	const startup = "🚀 启动任务：「构建 RPM」"
	completion := strings.Index(progress, "🏁 任务结束：「构建 RPM」")
	require.GreaterOrEqual(t, completion, 0)
	require.Equal(t, 2, strings.Count(progress[:completion], startup))
	require.Equal(t, 1, strings.Count(progress[completion:], startup))
	require.NotContains(t, progress, first)
	require.NotContains(t, progress, second)
	require.NotContains(t, progress, third)
	require.Contains(t, progress, "🔎 查询任务：「构建 RPM」")
	require.NotContains(t, progress, "fixture stdout")
	if threads, err := lane.database.PendingJobExits(ctx, lane.scope, 0, 2); err != nil || len(threads) != 0 {
		t.Fatalf("claimed completions remained pending: %v, %v", threads, err)
	}
	queue.enqueue(incoming{messageID: 2, text: "Next direct request"})
	req = waitTicker(t, ctx, requests)
	checkLiveShellEvents(t, req)
	if !req.tools["exec_command"] || !req.tools["do_nothing"] {
		t.Fatalf("normal tools after mixed turn = %v", req.tools)
	}
	req.reply <- tickerTestResponse{text: "Next answer"}
	waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Next answer")
}

func TestTelegramShellCompletionResetBoundary(t *testing.T) {
	ctx, requests, provider := tickerTestModel(t, "openai")
	workspace := shellCompletionWorkspace(t)
	lane := openTestLane(t, tickerTestKey)
	store := lane.History
	exitObserved, releaseWrite, resetCommitted := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseWrite) })
	probe := newShellCompletionProbe(lane.ChannelSession)
	probe.beforeExit = func(ctx context.Context, job conversation.ShellJob) {
		if *job.ExitCode == 29 {
			close(exitObserved)
			select {
			case <-releaseWrite:
			case <-ctx.Done():
			}
		}
	}
	probe.afterReset = func() { close(resetCommitted) }
	queue, outputs, _ := startShellTopicFixture(t, ctx, provider, probe, store, workspace)
	t.Cleanup(unblock)
	queue.enqueue(incoming{messageID: 1, text: "Run two background fixtures"})
	req := waitTicker(t, ctx, requests)
	req.reply <- tickerTestResponse{calls: []tickerTestCall{startShellFixtureCall("before-reset", 23), startShellFixtureCall("races-reset", 29)}}
	req = waitTicker(t, ctx, requests)
	queued := shellFixtureJob(t, req, "before-reset", conversation.ShellRunning).ID
	racing := shellFixtureJob(t, req, "races-reset", conversation.ShellRunning).ID
	releaseShellFixture(t, workspace, "before-reset")
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), tickerTestKey, queued, 23, true)
	releaseShellFixture(t, workspace, "races-reset")
	waitTicker(t, ctx, exitObserved)
	queue.enqueue(incoming{messageID: 2, command: commandNew})
	req.reply <- tickerTestResponse{calls: []tickerTestCall{shellStatusCall("before-boundary", queued)}}
	// Reset cancels the old request and suppresses its tool call and final output.
	waitTicker(t, ctx, resetCommitted)
	unblock()
	raced := waitTicker(t, ctx, probe.exits)
	checkObservedShellExit(t, raced, tickerTestKey, racing, 29, false)
	if raced.scope.Generation != 0 {
		t.Fatalf("recorded racing exit against generation %d", raced.scope.Generation)
	}
	out := waitTicker(t, ctx, outputs)
	for isProgressRich(out.form.Get("rich_message")) {
		out = waitTicker(t, ctx, outputs)
	}
	if out.method != "sendMessage" || out.form.Get("text") != "本会话已重置。" {
		t.Fatalf("reset reply = %+v", out)
	}
	if threads, err := lane.database.PendingJobExits(ctx, lane.scope, 1, 2); err != nil || len(threads) != 0 {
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
	if len(req.items) != 1 || !req.tools["exec_command"] {
		t.Fatalf("new generation provider request = %+v, %v", req.items, req.tools)
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{startShellFixtureCall("fresh", 0)}}
	req = waitTicker(t, ctx, requests)
	started := shellFixtureJob(t, req, "fresh", conversation.ShellRunning)
	req.reply <- tickerTestResponse{text: "Started fresh fixture"}
	waitShellFixtureAnswer(t, ctx, outputs, tickerTestKey.ThreadID, "Started fresh fixture")
	releaseShellFixture(t, workspace, "fresh")
	exited := waitTicker(t, ctx, probe.exits)
	checkObservedShellExit(t, exited, tickerTestKey, started.ID, 0, true)
	if exited.scope != fresh {
		t.Fatalf("new job exit scope = %+v, want %+v", exited.scope, fresh)
	}
	req = waitTicker(t, ctx, requests)
	checkTelegramCompletionTools(t, req)
	checkLiveShellEvents(t, req, shellEvent(started.ID, 0))
	req.reply <- tickerTestResponse{calls: []tickerTestCall{{"silent", "do_nothing", `{"reason":"Fixture handled"}`}}}
}

func TestTelegramShellCompletionStartupRecovery(t *testing.T) {
	ctx, requests, provider := tickerTestModel(t, "codex")
	workspace := shellCompletionWorkspace(t)
	dir := t.TempDir()
	previous, channels := storetest.Open(t, dir)
	key := conversation.Key{ChatID: -40, ThreadID: tickerTestKey.ThreadID}
	lane := bindTestTopic(t, channels, 710, key)
	require.NoError(t, lane.History.ResetContext(ctx, key))
	scope := conversation.ShellJobScope{Key: key, Generation: 1}
	observed, releaseWrite := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseWrite) })
	probe := newShellCompletionProbe(lane)
	probe.beforeExit = func(ctx context.Context, job conversation.ShellJob) {
		if *job.ExitCode == 9 {
			close(observed)
			select {
			case <-releaseWrite:
			case <-ctx.Done():
			}
		}
	}
	lifetime, stop := context.WithCancel(ctx)
	defer stop()
	wakes := make(chan conversation.Key, 8)
	shells := tools.NewScopedBackgroundShells(tools.WithShellHandoffDelayForTest(lifetime, 0), probe, []int64{key.ChatID}, false, workspace, zap.NewNop(), func(key conversation.Key) { wakes <- key })
	t.Cleanup(shells.Close)
	t.Cleanup(unblock)
	bound := shells.WithTools(ctx, scope, func() bool { return true })
	set := tools.ForTurn(lane.Session.WithSessionID(bound), nil)
	start := func(command string) string {
		t.Helper()
		gate := rand.Text()
		command = fmt.Sprintf("while [[ ! -e %s ]]; do sleep .01; done; %s", gate, command)
		args, _ := json.Marshal(tools.ShellArgs{Command: command, Description: "恢复任务"})
		var result conversation.ShellJob
		out := set.Execute(ctx, "exec_command", string(args)).Output
		if err := json.Unmarshal([]byte(out), &result); err != nil || result.ID == "" || result.State != conversation.ShellRunning {
			t.Fatalf("start fixture = %s, %v", out, err)
		}
		releaseShellFixture(t, workspace, gate)
		return result.ID
	}
	claimed := start("exit 14")
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), key, claimed, 14, true)
	if woke := waitTicker(t, ctx, wakes); woke != key {
		t.Fatalf("wake key = %+v", woke)
	}
	turnID, events, err := lane.History.ClaimShellExits(ctx, scope, 0, 1)
	require.NoError(t, err)
	require.Positive(t, turnID)
	require.Equal(t, []conversation.ShellCompletion{{ID: claimed, Name: "恢复任务", State: conversation.ShellExited, ExitCode: 14}}, events)
	interrupted := start("exec sleep 30")
	older := start("exit 11")
	checkObservedShellExit(t, waitTicker(t, ctx, probe.exits), key, older, 11, true)
	waitTicker(t, ctx, wakes)
	completed := start("printf once >> launch-count; exit 9")
	waitTicker(t, ctx, observed)
	stop()
	unblock()
	shells.Close()
	exit := waitTicker(t, ctx, probe.exits)
	checkObservedShellExit(t, exit, key, completed, 9, true)
	if exit.scope != scope || len(wakes) != 0 {
		t.Fatalf("exit during shutdown used scope %+v or woke a stopped service", exit.scope)
	}
	// A running row left behind by an abrupt stop has no observed exit.
	const abandoned = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	if created, err := probe.jobs.CreateShellJob(ctx, scope, abandoned, ""); !created || err != nil {
		t.Fatalf("persist interrupted fixture = %v, %v", created, err)
	}
	require.NoError(t, previous.Close())
	_, current := storetest.Open(t, dir)
	logDir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, logDir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	batches, outputs, stopBot := startShellBotFixture(t, ctx, provider, current, key, workspace, daily.Logger())
	defer stopBot()
	req := waitTicker(t, ctx, requests)
	checkTelegramCompletionTools(t, req)
	checkLiveShellEvents(t, req, shellEvent(completed, 9), shellEvent(older, 11))
	req.reply <- tickerTestResponse{text: "Shared fixture reply"}
	waitShellFixtureAnswer(t, ctx, outputs, scope.ThreadID, "Shared fixture reply")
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
	paths, err := filepath.Glob(filepath.Join(logDir, "*.log"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	log, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	acks := make(map[string]int)
	for line := range strings.SplitSeq(strings.TrimSpace(string(log)), "\n") {
		var row struct {
			Message   string `json:"msg"`
			JobID     string `json:"job_id"`
			MessageID int    `json:"message_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		if row.Message == "shell completion delivery acknowledged" {
			require.NotContains(t, acks, row.JobID)
			acks[row.JobID] = row.MessageID
		}
	}
	assert.Equal(t, map[string]int{completed: 801, older: 801}, acks)
	if data, err := os.ReadFile(filepath.Join(workspace, "launch-count")); err != nil || string(data) != "once" {
		t.Fatalf("fixture launch count = %q, %v", data, err)
	}
}

func TestShellCompletionProviderRequestBudget(t *testing.T) {
	const limit = 1 << 20
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			const text = "Check request headroom"
			ctx, requests, provider := tickerTestModelWithPrompt(t, backend, "")
			done := make(chan error, 1)
			go func() {
				_, err := provider.Complete(ctx, []conversation.Message{{Role: "user", Content: text}})
				done <- err
			}()
			base := waitTicker(t, ctx, requests)
			base.reply <- tickerTestResponse{text: "Measured"}
			require.NoError(t, waitTicker(t, ctx, done))
			for _, tc := range []struct {
				name string
				room int
				want int
			}{{"no event fits", 96, 0}, {"bounded claim", 640, 1}} {
				t.Run(tc.name, func(t *testing.T) {
					prompt := strings.Repeat("x", limit-base.bytes-tc.room)
					ctx, requests, provider := tickerTestProviderWithPrompt(t, backend, prompt, limit)
					lane := openTestLane(t, tickerTestKey)
					var jobs sqlite.ChannelJobs
					jobs.Bind(lane.ChannelSession)
					scope := conversation.ShellJobScope{Key: tickerTestKey}
					want := []conversation.ShellCompletion{shellEvent(strings.Repeat("A", 26), 0), shellEvent(strings.Repeat("B", 26), 7)}
					for _, event := range want {
						if created, err := jobs.CreateShellJob(ctx, scope, event.ID, ""); err != nil || !created {
							t.Fatalf("create fixture job: %v, %v", created, err)
						}
						job := conversation.ShellJob{ID: event.ID, State: event.State, ExitCode: &event.ExitCode}
						if queued, err := jobs.RecordShellExit(ctx, scope, job); err != nil || !queued {
							t.Fatalf("record fixture exit: %v, %v", queued, err)
						}
					}
					modelCtx := conversation.WithRecordedShellCompletionSource(ctx, func(ctx context.Context, turnID int64, limit int) ([]conversation.ShellCompletion, error) {
						_, events, err := lane.History.ClaimShellExits(ctx, scope, turnID, limit)
						return events, err
					})
					done := make(chan error, 1)
					go func() {
						_, err := conversation.New(provider, lane.History, scope.Key).Reply(modelCtx, text)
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
					if req.bytes > limit {
						t.Fatalf("sent %d bytes, request limit %d", req.bytes, limit)
					}
					req.reply <- tickerTestResponse{text: "Budget checked"}
					require.NoError(t, waitTicker(t, ctx, done))
					unclaimed, err := lane.database.PendingJobExits(ctx, lane.scope, scope.Generation, 2)
					if err != nil || !slices.Equal(unclaimed, want[tc.want:]) {
						t.Fatalf("remaining events = %+v, %v", unclaimed, err)
					}
				})
			}
		})
	}
}

func TestTelegramQueryShellWakesForTopicInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	workspace := shellCompletionWorkspace(t)
	lane := openTestLane(t, tickerTestKey)
	var jobs sqlite.ChannelJobs
	jobs.Bind(lane.ChannelSession)
	scope := conversation.ShellJobScope{Key: tickerTestKey}
	shells := tools.NewScopedBackgroundShells(tools.WithShellHandoffDelayForTest(ctx, 100*time.Millisecond),
		&jobs, []int64{scope.ChatID}, false, workspace, zap.NewNop(), nil)
	t.Cleanup(shells.Close)
	primary, foreign := newTopicInbox(), newTopicInbox()
	observing := make(chan struct{}, 2)
	turn := shells.WithTools(ctx, scope, func() bool { return true })
	turn = tools.WithTelegramWait(turn, func(ctx context.Context) tools.WaitReason {
		observing <- struct{}{}
		return primary.waitFor(ctx, nil, true, nil, zap.NewNop())
	})
	turn = lane.Session.WithSessionID(turn)
	bound := tools.ForTurn(turn, nil)
	start := bound.Execute(turn, "exec_command", `{"command":"printf fixture; while [[ ! -e release ]]; do sleep .01; done","description":"Wait for fixture"}`)
	var job conversation.ShellJob
	require.NoError(t, json.Unmarshal([]byte(start.Output), &job))
	require.Equal(t, conversation.ShellRunning, job.State)
	require.Eventually(t, func() bool {
		got, err := jobs.ReadShellJob(ctx, scope, job.ID)
		return err == nil && got.Stdout == "fixture"
	}, 2*time.Second, 10*time.Millisecond)

	query := func() string {
		return bound.Execute(turn, "query_command", fmt.Sprintf(`{"id":%q}`, job.ID)).Output
	}
	check := func(output string) {
		t.Helper()
		var got conversation.ShellJob
		require.NoError(t, json.Unmarshal([]byte(output), &got))
		require.Equal(t, job.ID, got.ID)
		require.Equal(t, conversation.ShellRunning, got.State)
		require.Equal(t, "fixture", got.Stdout)
		require.Nil(t, got.ExitCode)
	}
	queued := incoming{text: "already queued"}
	require.True(t, primary.enqueue(queued))
	<-primary.arrived
	check(query())
	waitTicker(t, ctx, observing)
	require.Equal(t, []incoming{queued}, primary.drainFollowUps(nil))

	result := make(chan string, 1)
	go func() { result <- query() }()
	waitTicker(t, ctx, observing)
	require.True(t, foreign.enqueue(incoming{text: "another topic"}))
	select {
	case output := <-result:
		t.Fatalf("another topic woke query: %s", output)
	case <-time.After(50 * time.Millisecond):
	}
	live := incoming{text: "arrived during query"}
	require.True(t, primary.enqueue(live))
	check(waitTicker(t, ctx, result))
	require.Equal(t, []incoming{live}, primary.drainFollowUps(nil))

	go func() { result <- query() }()
	waitTicker(t, ctx, observing)
	blocked := incoming{attachment: &attachment{kind: "photo"}}
	text := incoming{text: "behind attachment"}
	require.True(t, primary.enqueue(blocked))
	require.True(t, primary.enqueue(text))
	select {
	case output := <-result:
		t.Fatalf("ineligible topic input woke query: %s", output)
	case <-time.After(50 * time.Millisecond):
	}
	command := incoming{command: commandNew}
	require.True(t, primary.enqueue(command))
	check(waitTicker(t, ctx, result))
	require.Equal(t, commandNew, primary.next().command)
	require.Equal(t, incoming{}, primary.next())
}

func TestShellExitPreviewMatchesStartAndQueryOnWire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		for _, input := range []string{"abcdefghij0123456789", "abcdefghij中0123456789", "abcdefghij中9876543210", ""} {
			name := conversation.ShellJobProgressName(input)
			progress.reportActivity("shell_handoff", name)
			progress.reportActivity("query_command", name)
			reportShellCompletion(progress.reportLine, conversation.ShellCompletion{Name: input, State: conversation.ShellRunning})
			reportShellCompletion(progress.reportLine, conversation.ShellCompletion{Name: input, State: conversation.ShellExited, ExitCode: 2})
		}
		progress.finish()
		var visible string
		for len(calls) > 0 {
			visible = testProgressText(t, (<-calls).form)
		}
		for _, name := range []string{"abcdefghij0123456789", "abcdefghij…0123456789", "abcdefghij…9876543210", "未命名任务"} {
			for _, prefix := range []string{"🚀 启动任务", "🔎 查询任务", "🏁 任务结束"} {
				require.Equal(t, 1, strings.Count(visible, prefix+"：「"+name+"」"))
			}
		}
	})
}

func TestTelegramShellLifecycleIsReconstructibleFromFile(t *testing.T) {
	ctx, requests, provider := tickerTestModel(t, "openai")
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	logger := daily.Logger()
	ctx = servicelog.WithLogger(ctx, logger)
	workspace := shellCompletionWorkspace(t)
	_, channels := storetest.Open(t, t.TempDir())
	key := conversation.Key{ChatID: -40, ThreadID: tickerTestKey.ThreadID}
	batches, outputs, stop := startShellBotFixture(t, ctx, provider, channels, key, workspace, logger)
	defer stop()
	batches <- []models.Update{update(1, 1, key.ThreadID, key.ChatID, 710, "Run a synthetic task")}
	req := waitTicker(t, ctx, requests)
	req.reply <- tickerTestResponse{calls: []tickerTestCall{startShellFixtureCall("release", 7)}}
	req = waitTicker(t, ctx, requests)
	id := shellFixtureJob(t, req, "release", conversation.ShellRunning).ID
	req.reply <- tickerTestResponse{text: "Fixture started"}
	waitShellFixtureAnswer(t, ctx, outputs, key.ThreadID, "Fixture started")
	releaseShellFixture(t, workspace, "release")
	req = waitTicker(t, ctx, requests)
	envelope := checkLiveShellEvents(t, req, shellEvent(id, 7))
	require.Contains(t, envelope, `Original texts (JSON):`+"\n\n"+`["Run a synthetic task"]`)
	req.reply <- tickerTestResponse{calls: []tickerTestCall{shellStatusCall("status", id)}}
	req = waitTicker(t, ctx, requests)
	req.reply <- tickerTestResponse{text: "Fixture completed"}
	waitShellFixtureAnswer(t, ctx, outputs, key.ThreadID, "Fixture completed")
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	var log []byte
	require.Eventually(t, func() bool {
		body, readErr := os.ReadFile(paths[0])
		if readErr != nil || !strings.Contains(string(body), `"msg":"shell completion delivery acknowledged"`) {
			return false
		}
		log = body
		return true
	}, 5*time.Second, 10*time.Millisecond)
	stop()
	want := []string{"shell process started", "shell job handed to background", "background shell process finished",
		"background shell result persistence finished", "background shell exit claim finished",
		"shell job query finished", "shell completion delivery acknowledged"}
	var got []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(log)), "\n") {
		var row struct {
			Message   string `json:"msg"`
			JobID     string `json:"job_id"`
			ExitCode  *int   `json:"exit_code"`
			MessageID int    `json:"message_id"`
			Thread    int    `json:"thread_id"`
			Queued    bool   `json:"exit_queued"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		if row.JobID != id || !slices.Contains(want, row.Message) {
			continue
		}
		got = append(got, row.Message)
		switch row.Message {
		case "background shell process finished", "shell job query finished":
			require.NotNil(t, row.ExitCode)
			assert.Equal(t, 7, *row.ExitCode)
		case "background shell result persistence finished":
			assert.True(t, row.Queued)
		case "shell completion delivery acknowledged":
			assert.Equal(t, 801, row.MessageID)
			assert.Equal(t, key.ThreadID, row.Thread)
		}
	}
	assert.Equal(t, want, got)
	assert.Contains(t, string(log), `"msg":"background shell wake requested","job_id":"`+id+`"`)
}
