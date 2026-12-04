package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
)

const (
	progressPreparing = "正在准备对话"
	progressModel     = "正在生成答复"
	progressSaving    = "正在处理结果"
	progressDone      = "答复已发送"
	progressFailed    = "本轮未能完成"
	progressCanceled  = "本轮已取消"

	progressInterval = time.Second
	progressTimeout  = 3 * time.Second
	progressMaxLines = 12
	progressMaxRunes = 200
)

type progressCards struct {
	create func(context.Context, string, string) (string, error)
	update func(context.Context, string, string) error
}

type progressHistory struct {
	mu        sync.Mutex
	phase     string
	lines     []string
	truncated bool
}

func (h *progressHistory) setPhase(phase string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.phase = phase
}

func (h *progressHistory) append(prefix, text string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.truncated {
		return
	}
	line := progressLine(text)
	if line == "" {
		return
	}
	line = prefix + line
	n := len(h.lines)
	if n > 0 && h.lines[n-1] == line {
		return
	}
	if n == progressMaxLines {
		h.truncated = true
		return
	}
	h.lines = append(h.lines, line)
}

func progressLine(text string) string {
	var line strings.Builder
	count := 0
	space := false
	for _, r := range text {
		if unicode.IsSpace(r) {
			space = count > 0
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			continue
		}
		if count == progressMaxRunes || (space && count == progressMaxRunes-1) {
			return line.String() + "…"
		}
		if space {
			line.WriteByte(' ')
			count++
			space = false
		}
		line.WriteRune(r)
		count++
	}
	return line.String()
}

// snapshot keeps the status separate from the ordered public event lines.
func (h *progressHistory) snapshot(status string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if status == "" {
		status = h.phase
	}
	if len(h.lines) == 0 {
		return status, false
	}
	content := status + "\n" + strings.Join(h.lines, "\n")
	if h.truncated {
		content += "\n… 后续过程已省略"
	}
	return content, true
}

func (b bot) startProgress(ctx context.Context, sourceID string) (context.Context, func(string)) {
	if b.cards == nil {
		return ctx, func(string) {}
	}

	history := &progressHistory{phase: progressPreparing}
	finished := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.runProgress(ctx, sourceID, history, finished)
	}()

	observed := conversation.WithTurnObserver(ctx, conversation.TurnObserver{
		Phase: func(phase conversation.TurnPhase) func() {
			if phase == conversation.TurnModel {
				history.setPhase(progressModel)
				return func() { history.setPhase(progressSaving) }
			}
			return func() {}
		},
	})
	observed = conversation.WithReasoningSummarySink(observed, func(text string) {
		history.append("🧠 ", text)
	})
	observed = conversation.WithToolRoundTextSink(observed, func(text string) {
		history.append("💬 ", text)
	})
	observed = tools.WithActivitySink(observed, func(name, _ string) {
		// Use only the action label. Display details can identify paths, jobs,
		// or other values supplied to tools.
		history.append("工具 · ", progressToolLabel(name))
	})
	observed = conversation.WithCompactionObserver(observed, func(event conversation.CompactionProgress) {
		history.append("", turnprogress.CompactionLine(event))
	})
	return observed, func(status string) {
		finished <- status
		<-done
	}
}

func progressToolLabel(name string) string {
	switch name {
	case "read_file":
		return "查看文件"
	case "write_file":
		return "编辑文件"
	case "exec_shell":
		return "运行命令"
	case "shell_handoff":
		return "启动后台任务"
	case "query_shell":
		return "查询后台任务"
	case "load_skill":
		return "加载技能"
	case "import_image":
		return "导入图片"
	case "get_image":
		return "查看图片"
	case "wait_for":
		return "等待"
	case "manage_ticker":
		return "管理定时器"
	default:
		return ""
	}
}

func (b bot) runProgress(ctx context.Context, sourceID string, history *progressHistory, finished <-chan string) {
	// Use one worker per turn. Reports only update the bounded history in memory.
	tick := time.NewTicker(progressInterval)
	defer tick.Stop()
	var id, shown string
	publish := func(parent context.Context, content string) error {
		request, cancel := context.WithTimeout(parent, progressTimeout)
		defer cancel()
		if id == "" {
			var err error
			id, err = b.cards.create(request, sourceID, content)
			return err
		}
		return b.cards.update(request, id, content)
	}

	for {
		var terminal string
		select {
		case terminal = <-finished:
		case <-ctx.Done():
			terminal = progressCanceled
		case <-tick.C:
		}
		// Prefer completion to a pending refresh, including on cancellation.
		select {
		case terminal = <-finished:
		default:
		}
		if terminal == "" && ctx.Err() != nil {
			terminal = progressCanceled
		}
		if terminal != "" {
			content, hasHistory := history.snapshot(terminal)
			if id == "" && (!hasHistory || ctx.Err() != nil) {
				return
			}
			if err := publish(context.WithoutCancel(ctx), content); err != nil {
				b.logger.Warn("Feishu progress card close failed")
			}
			return
		}

		content, hasHistory := history.snapshot("")
		if id == "" && !hasHistory {
			content = progressPreparing
		}
		if content == shown {
			continue
		}
		if err := publish(ctx, content); err != nil {
			if id == "" || ctx.Err() == nil {
				b.logger.Warn("Feishu progress card refresh failed")
				return
			}
			// Try to close a known card even if cancellation interrupted a patch.
			continue
		}
		shown = content
		tick.Reset(progressInterval)
	}
}

func progressContent(status string) string {
	card := map[string]any{
		"config": map[string]bool{"update_multi": true},
		"elements": []map[string]any{{
			"tag": "div", "text": map[string]string{"tag": "plain_text", "content": status},
		}},
	}
	content, _ := json.Marshal(card)
	return string(content)
}

func newProgressCards(api *lark.Client) *progressCards {
	return &progressCards{
		create: func(ctx context.Context, sourceID, status string) (string, error) {
			return sendCard(ctx, api, sourceID, "", "progress:"+sourceID, progressContent(status))
		},
		update: func(ctx context.Context, id, status string) error {
			return updateCard(ctx, api, id, progressContent(status))
		},
	}
}

func questionSender(api *lark.Client) func(context.Context, incoming, int, string) (string, error) {
	return func(ctx context.Context, in incoming, number int, content string) (string, error) {
		return sendCard(ctx, api, in.id, in.chat, questionReplyKey(in.id, number), content)
	}
}

func sendCard(ctx context.Context, api *lark.Client, sourceID, chat, key, content string) (string, error) {
	resp, err := sendReply(ctx, api, sourceID, "interactive", key, content)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Data == nil ||
		!messageID.MatchString(value(resp.Data.MessageId)) || value(resp.Data.MessageId) == sourceID ||
		(chat != "" && value(resp.Data.ChatId) != chat) {
		return "", errors.New("the Feishu card reply failed")
	}
	return value(resp.Data.MessageId), nil
}

func updateCard(ctx context.Context, api *lark.Client, id, content string) error {
	if !messageID.MatchString(id) {
		return errors.New("the Feishu card message ID is invalid")
	}
	path := "/open-apis/im/v1/messages/" + id
	body := map[string]string{"content": content}
	for attempt := range 2 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Use the raw response so a text/plain 429 retains its status and headers.
		resp, err := api.Patch(ctx, path, body, larkcore.AccessTokenTypeTenant)
		if resp == nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			break
		}
		var result struct {
			Code *int `json:"code"`
		}
		hasCode := json.Unmarshal(resp.RawBody, &result) == nil && result.Code != nil
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && hasCode && *result.Code == 0 {
			return nil
		}
		rateLimited := resp.StatusCode == http.StatusTooManyRequests ||
			(hasCode && (*result.Code == 230020 || *result.Code == 99991400))
		if attempt > 0 || !rateLimited {
			break
		}
		for _, header := range []string{"Retry-After", "X-RateLimit-Reset"} {
			hint := resp.Header.Get(header)
			if hint == "" {
				continue
			}
			seconds, err := strconv.Atoi(hint)
			if err != nil || seconds < 0 || seconds > 1 {
				return errors.New("the Feishu card retry exceeds its budget")
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("the Feishu card rate-limit retry was canceled")
		case <-time.After(progressInterval):
		}
	}
	return errors.New("the Feishu card update failed")
}
