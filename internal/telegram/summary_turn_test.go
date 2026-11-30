package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

type pendingSummaryTurn struct {
	key conversation.Key
	id  int64
}

type summaryTurnHistory struct {
	emptyContextStore
	mu      sync.Mutex
	lastID  int64
	pending map[pendingSummaryTurn]string
	saved   chan conversation.Turn
}

func (h *summaryTurnHistory) BeginTurn(ctx context.Context, key conversation.Key, input string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pending == nil {
		h.pending = make(map[pendingSummaryTurn]string)
	}
	h.lastID++
	h.pending[pendingSummaryTurn{key, h.lastID}] = input
	return h.lastID, nil
}

func (h *summaryTurnHistory) AddTurnInputs(ctx context.Context, key conversation.Key, id int64, batch string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	scope := pendingSummaryTurn{key, id}
	input, ok := h.pending[scope]
	if !ok {
		return fmt.Errorf("add inputs to test turn %d in %+v: no pending turn", id, key)
	}
	h.pending[scope] = input + "\n\n" + batch
	return nil
}

func (h *summaryTurnHistory) FinishTurn(ctx context.Context, key conversation.Key, id int64, answer string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	scope := pendingSummaryTurn{key, id}
	input, ok := h.pending[scope]
	if !ok {
		return fmt.Errorf("finish test turn %d in %+v: no pending turn", id, key)
	}
	select {
	case h.saved <- conversation.Turn{User: input, Assistant: answer}:
		delete(h.pending, scope)
		return nil
	default:
		return fmt.Errorf("finish test turn %d: saved channel is full", id)
	}
}

func TestSummaryTurnHistoryScopesConcurrentTurns(t *testing.T) {
	keys := []conversation.Key{{ChatID: 40}, {ChatID: 40, ThreadID: 42}}
	history := &summaryTurnHistory{saved: make(chan conversation.Turn, len(keys))}
	begun := make(chan struct{}, len(keys))
	proceed := make(chan struct{})
	var workers sync.WaitGroup
	for i, key := range keys {
		workers.Go(func() {
			ctx := t.Context()
			id, err := history.BeginTurn(ctx, key, fmt.Sprintf("input %d", i))
			begun <- struct{}{}
			<-proceed
			if err != nil {
				t.Error(err)
				return
			}
			if err := history.AddTurnInputs(ctx, keys[1-i], id, "wrong topic"); err == nil {
				t.Errorf("appended to turn %d from another topic", id)
			}
			if err := history.AddTurnInputs(ctx, key, id, fmt.Sprintf("supplement %d", i)); err != nil {
				t.Error(err)
			}
			if err := history.FinishTurn(ctx, key, id, fmt.Sprintf("reply %d", i)); err != nil {
				t.Error(err)
			}
		})
	}
	for range keys {
		<-begun
	}
	close(proceed)
	workers.Wait()
	close(history.saved)
	want := map[string]string{"reply 0": "input 0\n\nsupplement 0", "reply 1": "input 1\n\nsupplement 1"}
	for turn := range history.saved {
		if input, ok := want[turn.Assistant]; !ok || turn.User != input {
			t.Errorf("unexpected saved turn %+v", turn)
		}
		delete(want, turn.Assistant)
	}
	if len(want) != 0 {
		t.Errorf("missing saved turns %v", want)
	}
}

func TestServeDisplaysOrderedProgressWithoutPersistingIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	type display struct{ method, text, messageID, topic string }
	displays := make(chan display, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/bot100:summary-test/"
		method, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			t.Errorf("wrong API path %q", r.URL.Path)
			http.Error(w, "unexpected API path", http.StatusNotFound)
			return
		}
		var result any = true
		switch method {
		case "setMessageReaction", "sendChatAction":
		case "sendMessage", "editMessageText", "sendRichMessage":
			if err := r.ParseMultipartForm(1 << 16); err != nil {
				t.Error(err)
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			defer r.MultipartForm.RemoveAll()
			text := r.FormValue("text")
			if method == "sendRichMessage" {
				text = testRichMarkdown(t, r.FormValue("rich_message"))
			}
			select {
			case displays <- display{method, text, r.FormValue("message_id"), r.FormValue("message_thread_id")}:
			case <-r.Context().Done():
				return
			}
			result = map[string]int{"message_id": 71}
		default:
			t.Errorf("unexpected API method %q", method)
			http.Error(w, "unexpected API method", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	}))
	defer srv.Close()
	b, err := bot.New("100:summary-test", bot.WithSkipGetMe(), bot.WithServerURL(srv.URL), bot.WithHTTPClient(time.Second, srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	const first, second, answer = "先核对输入", "再核对边界条件", "最终回复"
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".gitignore"), []byte("private-file-content"), 0600); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(workspace, "skills", "web-search")
	if err := os.MkdirAll(skill, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: web-search\ndescription: Test skill\n---\nprivate-skill-content"), 0600); err != nil {
		t.Fatal(err)
	}
	registry := tools.New(workspace)
	release := make(chan struct{})
	model := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
		conversation.ReportReasoningSummary(ctx, first)
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		registry.Execute(ctx, "read_file", `{"path":".gitignore"}`)
		registry.Execute(ctx, "write_file", `{"path":"../made.txt","create":true,"content":"private-write-content"}`)
		registry.Execute(ctx, "run_shell", `{"command":"printf private-shell-output","description":"检查工作区"}`)
		conversation.ReportReasoningSummary(ctx, second)
		registry.Execute(ctx, "list_skills", "{}")
		registry.Execute(ctx, "load_skill", `{"name":"web-search"}`)
		return answer, nil
	})
	history := &summaryTurnHistory{saved: make(chan conversation.Turn, 2)}
	queue := make(chan incoming, 1)
	queue <- incoming{messageID: 19, text: "测试问题"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(ctx, b, conversation.Key{ChatID: -1001234567890, ThreadID: 42}, queue, model, history, zap.NewNop(), nil, nil)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("Telegram worker did not shut down")
		}
	}()
	next := func() display {
		t.Helper()
		select {
		case d := <-displays:
			return d
		case <-ctx.Done():
			t.Fatal("timed out waiting for Telegram display")
			return display{}
		}
	}
	sent := next()
	if sent.method != "sendMessage" || progressTextWithoutTimestamps(t, sent.text) != "🧠 "+first || sent.topic != "42" {
		t.Fatalf("first send = %+v", sent)
	}
	close(release)
	want := []string{"🧠 " + first, "🔍 查看 .gitignore", "✏️ 编辑 ../made.txt",
		"🛠️ 检查工作区", "🧠 " + second, "📚 查询技能列表", "📖 加载技能 web-search"}
	// Slow tools may let the pacer publish intermediate edits. Each edit must
	// extend the same ordered message, with all records present before the reply.
	for seen, previous := 1, sent.text; seen < len(want); {
		d := next()
		n := strings.Count(d.text, "\n") + 1
		if d.method != "editMessageText" || d.messageID != "71" || n <= seen || n > len(want) ||
			!strings.HasPrefix(d.text, previous+"\n") || progressTextWithoutTimestamps(t, d.text) != strings.Join(want[:n], "\n") {
			t.Fatalf("summary edit after %d lines = %+v", seen, d)
		}
		seen, previous = n, d.text
	}
	if d := next(); d.method != "sendRichMessage" || d.text != answer || d.topic != "42" {
		t.Fatalf("separate final reply = %+v", d)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "made.txt")); err != nil || string(data) != "private-write-content" {
		t.Fatalf("file outside the workspace = %q, %v", data, err)
	}
	select {
	case turn := <-history.saved:
		if turn != (conversation.Turn{User: "测试问题", Assistant: answer}) {
			t.Fatalf("unexpected saved turn: %+v", turn)
		}
	case <-ctx.Done():
		t.Fatal("no turn was saved")
	}
}
