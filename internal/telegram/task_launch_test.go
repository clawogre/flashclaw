//go:build unix

package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

const taskTool = "start_background_task"

func advertises(set tools.ToolSet, name string) bool {
	if set != nil {
		for _, def := range set.Definitions() {
			if def.Name == name {
				return true
			}
		}
	}
	return false
}

func launchTask(ctx context.Context, set tools.ToolSet, args string) (int64, error) {
	if set == nil {
		return 0, errors.New("fixture launch turn did not receive tools")
	}
	var result struct {
		TaskID int64 `json:"task_id"`
	}
	if err := json.Unmarshal([]byte(set.Execute(ctx, taskTool, args)), &result); err != nil || result.TaskID <= 0 {
		return 0, errors.New("fixture did not receive a durable task ID")
	}
	return result.TaskID, nil
}

func TestTaskLaunchPersistsInputAndDeliversFullPipelineToOriginalTopic(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	owner := tasks.Owner{ChatID: -1004040, UserID: 710}
	unauthorized := tasks.Owner{ChatID: owner.ChatID, UserID: owner.UserID + 1}
	scope := tasks.Scope{Owner: owner, ThreadID: 42}
	workspace := t.TempDir()
	store := openTaskBotStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	const request = "修改项目，运行测试并发布变更"
	const link = "https://forge.example.invalid/wolf/flashclaw/pulls/38"
	const ordinary = "继续处理日常咨询"
	const plan = "仅起草后台工作的计划"
	for file, script := range map[string]string{
		"fake-codex": "printf 'codex\n' >> stages.log\nprintf 'private-codex-output\n'\n",
		"fake-test":  "printf 'test\n' >> stages.log\nwhile [[ ! -f allow-pr ]]; do sleep .02; done\n",
		"fake-pr":    "printf 'pr\n' >> stages.log\nprintf 'FLASHCLAW_TASK_URL=%s\n' '" + link + "'\nprintf 'private-pr-output\n' >&2\n",
	} {
		if err := os.WriteFile(filepath.Join(workspace, file), []byte("#!/bin/bash\nset -e\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	spec := `{"description":"验证并发布变更","steps":[
		{"name":"修改代码","command":"shopt -q login_shell && ./fake-codex"},
		{"name":"运行测试","command":"shopt -q login_shell && ./fake-test"},
		{"name":"发布变更","command":"shopt -q login_shell && ./fake-pr"}
	],"require_result_url":true}`
	released := make(chan struct{})
	registered := make(chan struct {
		id  int64
		set tools.ToolSet
	}, 2)
	model := modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
		set := tools.ForTurn(ctx, tools.New(workspace))
		switch current := messages[len(messages)-1].Content; current {
		case request:
			for _, name := range []string{taskTool, "send_telegram_media", "run_shell"} {
				if !advertises(set, name) {
					t.Errorf("launch turn did not advertise %s", name)
				}
			}
			key := taskKey(scope)
			state, err := store.LoadContext(ctx, key)
			if err != nil {
				return "", err
			}
			turns, err := store.NewestTurns(ctx, key, state.ThroughID, state.LastID, 1)
			if err != nil || len(turns) != 1 || turns[0].User != request || turns[0].Assistant != "" {
				t.Errorf("launch input was not already in the conversation: %+v, %v", turns, err)
			}
			if result := set.Execute(ctx, taskTool, strings.Replace(spec, "{", `{"thread_id":77,`, 1)); !strings.Contains(result, `"error"`) {
				t.Errorf("task tool accepted a destination: %s", result)
			}
			id, err := launchTask(ctx, set, spec)
			if err != nil {
				return "", err
			}
			changed := `{"description":"重复申请","steps":[{"name":"不能执行","command":"touch duplicate-ran"}]}`
			dup, err := launchTask(ctx, set, changed)
			if err != nil || dup != id {
				t.Errorf("repeated tool call returned %d, %v; want #%d", dup, err, id)
			}
			registered <- struct {
				id  int64
				set tools.ToolSet
			}{id, set}
			select {
			case <-released:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			if batch, err := conversation.TakeFollowUps(ctx); err != nil || len(batch) != 0 {
				t.Errorf("launch turn accepted follow-ups: %v, %v", batch, err)
			}
			return "任务已登记。", nil
		case ordinary:
			if advertises(set, taskTool) || !advertises(set, "send_telegram_media") ||
				!strings.Contains(set.Execute(ctx, taskTool, spec), "unknown tool") {
				t.Error("ordinary turn gained task registration or lost its media tool")
			}
			return "普通会话可用。", nil
		case plan:
			if !advertises(set, taskTool) {
				t.Error("plan turn lacks its launch-scoped tool")
			}
			return "先修改，再测试，最后核对发布结果。", nil
		default:
			t.Errorf("task command or untrusted message entered model input: %q", current)
			return "", errors.New("unexpected fixture model input")
		}
	})
	f := startTaskBot(t, owner, workspace, store, store, model, nil)
	launch := taskUpdate(100, scope.ThreadID, owner, "/task_start@FlashClaw_Alias_Bot "+request)
	f.updates <- []models.Update{launch}
	nextRegistration := func() (int64, tools.ToolSet) {
		t.Helper()
		select {
		case r := <-registered:
			return r.id, r.set
		case <-time.After(6 * time.Second):
			t.Fatal("registration did not return while the job was blocked")
			return 0, nil
		}
	}
	id, retained := nextRegistration()
	idText := fmt.Sprint(id)
	f.expect(t, owner, scope.ThreadID, "sendMessage", "已登记后台任务 #"+idText, "/task "+idText)
	waitTaskRecord(t, store, scope, id, func(task tasks.Task) bool {
		return task.Status == tasks.Running && task.Step == "运行测试"
	})
	f.updates <- []models.Update{
		taskUpdate(101, scope.ThreadID, unauthorized, "/task_cancel "+idText),
		taskUpdate(102, scope.ThreadID, owner, "/task@FlashClaw_Test_Bot "+idText),
		taskUpdate(103, scope.ThreadID+1, owner, "/task_cancel "+idText),
		taskUpdate(104, scope.ThreadID, owner, "/task "+idText+"\n修改权限"),
	}
	f.expect(t, owner, scope.ThreadID, "sendMessage", "#"+idText+" · 运行中", "运行测试")
	f.expect(t, owner, scope.ThreadID+1, "sendMessage", "本话题未找到该任务")
	f.expect(t, owner, scope.ThreadID, "sendMessage", "用法 /task <ID>")
	close(released)
	f.expect(t, owner, scope.ThreadID, "sendRichMessage", "任务已登记。")
	f.updates <- []models.Update{
		commandUpdate(105, scope.ThreadID, owner.ChatID, owner.UserID, "/new"),
		update(106, 106, scope.ThreadID, owner.ChatID, owner.UserID, ordinary),
	}
	f.expect(t, owner, scope.ThreadID, "sendMessage", "已开启新对话")
	f.expect(t, owner, scope.ThreadID, "sendRichMessage", "普通会话可用")
	if advertises(retained, taskTool) || !strings.Contains(retained.Execute(t.Context(), taskTool, spec), "tool call canceled") {
		t.Error("retained tool set could still register after its launch turn")
	}
	if task, err := store.GetTask(t.Context(), scope, id); err != nil || task.Status != tasks.Running || task.CancelRequested {
		t.Fatalf("foreground work or /new changed the background task: %+v, %v", task, err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "allow-pr"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	terminal := f.expect(t, owner, scope.ThreadID, "sendMessage", "#"+idText+" · 已成功", "阶段 · 发布变更", link)
	if strings.Contains(terminal.Text, "private-") || strings.Contains(terminal.Text, "FLASHCLAW_TASK_URL=") {
		t.Fatalf("terminal notification exposed raw output: %q", terminal.Text)
	}
	waitTaskRecord(t, store, scope, id, func(task tasks.Task) bool {
		return task.Status == tasks.Succeeded && task.Notification == tasks.NotificationSent && task.ResultURL == link
	})
	launch.ID = 107 // A new update carrying the original launch message.
	f.updates <- []models.Update{launch, taskUpdate(108, scope.ThreadID, owner, "/task_start "+plan)}
	f.expect(t, owner, scope.ThreadID, "sendRichMessage", "先修改，再测试")
	select {
	case replay := <-registered:
		t.Fatalf("replayed launch reached the model: #%d", replay.id)
	default:
	}
	f.updates <- []models.Update{taskUpdate(109, scope.ThreadID, owner, "/tasks")}
	f.expect(t, owner, scope.ThreadID, "sendMessage", "#"+idText+" · 已成功")
	recorded, err := store.ListTasks(t.Context(), scope)
	if err != nil || len(recorded) != 1 || recorded[0].ID != id {
		t.Fatalf("duplicate or plan produced another task: %+v, %v", recorded, err)
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "stages.log")); err != nil || string(data) != "codex\ntest\npr\n" {
		t.Fatalf("pipeline stages = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "duplicate-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("duplicate ran an alternative pipeline: %v", err)
	}
}

func TestTaskLaunchReplayAfterAcknowledgementAndRestart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	owner := tasks.Owner{ChatID: -1004044, UserID: 714}
	scope := tasks.Scope{Owner: owner, ThreadID: 42}
	workspace := t.TempDir()
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	store := openTaskBotStore(t, path)
	model := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
		set := tools.ForTurn(ctx, nil)
		if _, err := launchTask(ctx, set, `{"description":"等待重启","steps":[{"name":"运行","command":"sleep 120"}]}`); err != nil {
			return "", err
		}
		<-ctx.Done()
		return "", ctx.Err()
	})
	f := startTaskBot(t, owner, workspace, store, store, model, nil)
	launch := taskUpdate(100, scope.ThreadID, owner, "/task_start 验证重启")
	f.updates <- []models.Update{launch}
	f.expect(t, owner, scope.ThreadID, "sendMessage", "已登记后台任务 #1")
	waitTaskRecord(t, store, scope, 1, func(task tasks.Task) bool { return task.Status == tasks.Running })
	f.stop()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openTaskBotStore(t, path)
	noModel := modelFunc(func(context.Context, []conversation.Message) (string, error) {
		t.Error("a registered launch replay or status command reached the model")
		return "", errors.New("unexpected fixture model call")
	})
	f = startTaskBot(t, owner, workspace, store, store, noModel, nil)
	f.expect(t, owner, scope.ThreadID, "sendMessage", "#1 · 已中断")
	waitTaskRecord(t, store, scope, 1, func(task tasks.Task) bool { return task.Notification == tasks.NotificationSent })
	launch.ID++
	f.updates <- []models.Update{
		launch,
		taskUpdate(102, scope.ThreadID, owner, "/task_cancel 1"),
		taskUpdate(103, scope.ThreadID, owner, "/task 1"),
	}
	f.expect(t, owner, scope.ThreadID, "sendMessage", "#1 · 已中断")
	f.expect(t, owner, scope.ThreadID, "sendMessage", "#1 · 已中断", "终态通知 · 已发送")
	_, history := loadContextTestTurns(t, store, taskKey(scope))
	if len(history) != 1 || history[0].User != "验证重启" {
		t.Fatalf("launch replay created another turn: %+v", history)
	}
}

func TestTaskCancellationCommandRunsWhileLaunchModelIsBlocked(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	owner := tasks.Owner{ChatID: -1004043, UserID: 713}
	scope := tasks.Scope{Owner: owner} // General has no message_thread_id.
	workspace := t.TempDir()
	store := openTaskBotStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	model := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
		set := tools.ForTurn(ctx, nil)
		_, err := launchTask(ctx, set, `{"description":"等待测试操作","steps":[{"name":"等待","command":"sleep 20"}]}`)
		if err != nil {
			return "", err
		}
		<-ctx.Done()
		return "", ctx.Err()
	})
	f := startTaskBot(t, owner, workspace, store, store, model, nil)
	f.updates <- []models.Update{taskUpdate(100, 1, owner, "/task_start 等待测试操作")}
	f.expect(t, owner, 0, "sendMessage", "已登记后台任务 #1")
	waitTaskRecord(t, store, scope, 1, func(task tasks.Task) bool { return task.Status == tasks.Running })
	f.updates <- []models.Update{taskUpdate(101, 1, owner, "/task_cancel 1")}
	seen := map[string]bool{}
	for range 2 {
		d := f.expect(t, owner, 0, "sendMessage", "后台任务 #1")
		switch {
		case strings.Contains(d.Text, "正在取消"):
			seen["command"] = true
		case strings.Contains(d.Text, "已取消") && strings.Contains(d.Text, "阶段 · 等待"):
			seen["notification"] = true
		default:
			t.Fatalf("unexpected cancellation reply %q", d.Text)
		}
	}
	if !seen["command"] || !seen["notification"] {
		t.Fatalf("did not receive both cancellation replies: %v", seen)
	}
	waitTaskRecord(t, store, scope, 1, func(task tasks.Task) bool {
		return task.Status == tasks.Canceled && task.Notification == tasks.NotificationSent
	})
}

type waitForTaskFinish struct {
	tasks.Store
	entered chan<- struct{}
	release <-chan struct{}
}

func (s waitForTaskFinish) FinishTask(ctx context.Context, id int64, outcome tasks.Outcome) error {
	close(s.entered)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.release:
		return s.Store.FinishTask(ctx, id, outcome)
	}
}

func TestTaskShutdownWaitsForFinishBeforeSQLiteClose(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	owner := tasks.Owner{ChatID: -1004046, UserID: 716}
	scope := tasks.Scope{Owner: owner, ThreadID: 42}
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	store := openTaskBotStore(t, path)
	entered, release := make(chan struct{}), make(chan struct{})
	model := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
		_, err := launchTask(ctx, tools.ForTurn(ctx, nil), `{"description":"等待停机","steps":[{"name":"运行","command":"sleep 120"}]}`)
		if err != nil {
			return "", err
		}
		<-ctx.Done()
		return "", ctx.Err()
	})
	f := startTaskBot(t, owner, t.TempDir(), store, waitForTaskFinish{store, entered, release}, model, nil)
	f.updates <- []models.Update{taskUpdate(101, scope.ThreadID, owner, "/task_start 验证停机")}
	f.expect(t, owner, scope.ThreadID, "sendMessage", "#1")
	waitTaskRecord(t, store, scope, 1, func(task tasks.Task) bool { return task.Status == tasks.Running })

	closed := make(chan error, 1)
	go func() { f.stop(); closed <- store.Close() }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not reach its shutdown write")
	}
	task, err := store.GetTask(t.Context(), scope, 1)
	close(release)
	if err != nil || task.Status != tasks.Running {
		t.Fatalf("SQLite during blocked finish = %+v, %v", task, err)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bot did not join the worker and release SQLite")
	}
	reopened := openTaskBotStore(t, path)
	task, err = reopened.GetTask(t.Context(), scope, 1)
	if err != nil || task.Status != tasks.Interrupted || task.Notification != tasks.NotificationPending {
		t.Fatalf("final shutdown state before startup recovery = %+v, %v", task, err)
	}
}

func TestTaskLaunchCapabilitiesAreOnlyAvailableDuringModelCompletion(t *testing.T) {
	owner := tasks.Owner{ChatID: -1004045, UserID: 715}
	scope := tasks.Scope{Owner: owner, ThreadID: 42}
	key := taskKey(scope)
	store := openContextTestStore(t)
	workspace := t.TempDir()
	manager, err := tasks.New(t.Context(), owner, store, workspace, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	appendContextTestTurns(t, store, key, conversation.Turn{User: strings.Repeat("雪", 200_010), Assistant: "legacy answer"})
	var summaries, completions int
	var retained tools.ToolSet
	model := contextTestModel{
		modelFunc: func(ctx context.Context, _ []conversation.Message) (string, error) {
			completions++
			retained = tools.ForTurn(ctx, tools.New(workspace))
			if !advertises(retained, taskTool) || !advertises(retained, "send_telegram_media") {
				t.Error("launch model lacks its transport capabilities")
			}
			return "确认计划", nil
		},
		summarize: func(ctx context.Context, _ string) (string, error) {
			summaries++
			if tools.ForTurn(ctx, nil) != nil {
				t.Error("automatic compaction gained transport capabilities")
			}
			return "压缩后的历史", nil
		},
	}
	opts := contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
		switch method {
		case "sendMessage", "editMessageText", "sendRichMessage":
			telegramOK(w, models.Message{ID: 42})
		case "setMessageReaction", "sendChatAction":
			telegramOK(w, true)
		default:
			t.Errorf("unexpected Telegram method: %s", method)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	b, err := bot.New(contextTestToken, opts...)
	if err != nil {
		t.Fatal(err)
	}
	media := newMediaTransport(workspace, nil)
	serveTurn(t.Context(), b, key, conversation.New(model, store, key), nil, nil, incoming{
		messageID: 100, text: "起草计划",
		launch: &taskLaunch{manager: manager, Launch: tasks.Launch{Scope: scope, MessageID: 100}},
	}, zap.NewNop(), media)
	if summaries == 0 || completions != 1 || advertises(retained, taskTool) || advertises(retained, "send_telegram_media") {
		t.Fatalf("unexpected completion lifecycle: %d summaries and %d completions", summaries, completions)
	}
	if cli := tools.ForTurn(t.Context(), tools.New(workspace)); advertises(cli, taskTool) || advertises(cli, "send_telegram_media") {
		t.Fatal("the CLI toolset gained Telegram capabilities")
	}
}
