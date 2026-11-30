package telegram

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
)

const (
	commandTaskStart  commandName = "task_start"
	commandTasks      commandName = "tasks"
	commandTask       commandName = "task"
	commandTaskCancel commandName = "task_cancel"

	taskCommandQueue    = 16
	maxTaskRequestBytes = 4096
)

var taskCommands = []models.BotCommand{
	{Command: string(commandTaskStart), Description: "发起后台任务（附上任务说明）"},
	{Command: string(commandTasks), Description: "列出本话题近期后台任务"},
	{Command: string(commandTask), Description: "查看后台任务状态（附上 ID）"},
	{Command: string(commandTaskCancel), Description: "取消后台任务（附上 ID）"},
}

type taskCommandInput struct {
	scope tasks.Scope
	name  commandName
	id    int64
	usage string
}

func isTaskCommand(name commandName) bool {
	switch name {
	case commandTaskStart, commandTasks, commandTask, commandTaskCancel:
		return true
	}
	return false
}

func parseTaskCommand(m *models.Message, name commandName) (incoming, bool) {
	if m.ForwardOrigin != nil || m.IsAutomaticForward || m.ViaBot != nil || m.SenderBusinessBot != nil ||
		m.BusinessConnectionID != "" || m.RichMessage != nil || messageAttachment(m) != nil || len(m.Entities) == 0 {
		return incoming{}, false
	}
	// The SDK matches the command entity against the bot's usernames. Also
	// check the text and delimiter, so a shortened entity cannot opt in.
	end := strings.IndexFunc(m.Text, unicode.IsSpace)
	if end < 0 {
		end = len(m.Text)
	}
	token := m.Text[:end]
	bare, _, _ := strings.Cut(token, "@")
	entity := m.Entities[0]
	if bare != "/"+string(name) || entity.Type != models.MessageEntityTypeBotCommand ||
		entity.Offset != 0 || entity.Length != end {
		return incoming{}, false
	}
	nestedCommand := false
	for _, e := range m.Entities[1:] {
		if e.Offset < end {
			return incoming{}, false
		}
		nestedCommand = nestedCommand || e.Type == models.MessageEntityTypeBotCommand
	}
	args := strings.TrimSpace(m.Text[end:])
	item := incoming{messageID: m.ID, command: name}
	switch name {
	case commandTaskStart:
		if nestedCommand || !validTaskRequest(args) {
			item.commandUsage = "用法 /task_start <任务说明>\n请用自然语言描述要做的工作，省略其他斜杠命令。"
		} else {
			item.text = args
		}
	case commandTasks:
		if nestedCommand || args != "" {
			item.commandUsage = "用法 /tasks"
		}
	case commandTask, commandTaskCancel:
		id, err := strconv.ParseInt(args, 10, 64)
		if nestedCommand || err != nil || id <= 0 || strings.HasPrefix(args, "+") {
			item.commandUsage = "用法 /" + string(name) + " <ID>"
		} else {
			item.taskID = id
		}
	}
	return item, true
}

func trimCommandPrefix(text string) string {
	return strings.TrimLeftFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) })
}

func validTaskRequest(text string) bool {
	if text == "" || len(text) > maxTaskRequestBytes || !utf8.ValidString(text) ||
		strings.HasPrefix(trimCommandPrefix(text), "/") || strings.ContainsFunc(text, func(r rune) bool {
		return unicode.Is(unicode.Bidi_Control, r) || unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	}) {
		return false
	}
	for word := range strings.FieldsSeq(text) {
		// Check literal slash commands even when pasted without entities.
		if rest, slash := strings.CutPrefix(trimCommandPrefix(word), "/"); slash && !strings.ContainsRune(rest, '/') {
			return false
		}
	}
	return true
}

func serveTaskCommands(ctx context.Context, b *bot.Bot, manager *tasks.Manager, queue <-chan taskCommandInput, logger *zap.Logger) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case input := <-queue:
			reply, err := taskCommandReply(ctx, manager, input)
			switch {
			case errors.Is(err, tasks.ErrNotFound):
				reply = "本话题未找到该任务。用 /tasks 查看近期任务。"
			case err != nil:
				logger.Warn("Background task command failed", zap.String("error_type", fmt.Sprintf("%T", err)))
				reply = "后台任务记录暂时不可用。请稍后查询状态。"
			}
			sendCtx, cancel := context.WithTimeout(ctx, tasks.SendTimeout)
			err = sendTaskReply(sendCtx, b, input.scope, reply)
			cancel()
			if err != nil && ctx.Err() == nil {
				logger.Warn("Background task command reply failed", zap.String("error_type", fmt.Sprintf("%T", err)))
			}
		}
	}
}

type taskReplyKey struct{}

func sendTaskReply(ctx context.Context, b *bot.Bot, scope tasks.Scope, reply string) error {
	ctx = context.WithValue(ctx, taskReplyKey{}, true)
	msg, err := sendPlainText(ctx, b, taskKey(scope), reply, &models.LinkPreviewOptions{IsDisabled: new(true)})
	if err == nil && (msg == nil || msg.ID <= 0) {
		return errors.New("Telegram send returned no message confirmation")
	}
	return err
}

func taskCommandReply(ctx context.Context, manager *tasks.Manager, input taskCommandInput) (string, error) {
	if input.usage != "" {
		return input.usage, nil
	}
	switch input.name {
	case commandTasks:
		list, err := manager.List(ctx, input.scope)
		if err != nil {
			return "", err
		}
		if len(list) == 0 {
			return "本话题暂无后台任务。用 /task_start <任务说明> 发起。", nil
		}
		var text strings.Builder
		text.WriteString("本话题的近期后台任务")
		for _, task := range list {
			fmt.Fprintf(&text, "\n#%d · %s · %s", task.ID, taskStatus(task), task.Description)
		}
		text.WriteString("\n用 /task <ID> 查看详情。")
		return text.String(), nil
	case commandTask:
		task, err := manager.Get(ctx, input.scope, input.id)
		if err != nil {
			return "", err
		}
		return taskDetails(task) + taskNotificationStatus(task), nil
	case commandTaskCancel:
		task, err := manager.Cancel(ctx, input.scope, input.id)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("后台任务 #%d · %s", task.ID, taskStatus(task)), nil
	}
	return "", errors.New("unrecognized task command")
}

func taskKey(scope tasks.Scope) conversation.Key {
	return conversation.Key{ChatID: scope.ChatID, ThreadID: scope.ThreadID}
}

func taskStatus(task tasks.Task) string {
	switch task.Status {
	case tasks.Queued:
		return "排队中"
	case tasks.Running:
		if task.CancelRequested {
			return "正在取消，等待阶段退出"
		}
		return "运行中"
	case tasks.Succeeded:
		return "已成功"
	case tasks.Failed:
		return "失败"
	case tasks.Canceled:
		return "已取消"
	case tasks.Interrupted:
		return "已中断"
	default:
		return "状态未知"
	}
}

func taskDetails(task tasks.Task) string {
	var text strings.Builder
	fmt.Fprintf(&text, "后台任务 #%d · %s\n%s", task.ID, taskStatus(task), task.Description)
	if task.Step != "" {
		fmt.Fprintf(&text, "\n阶段 · %s", task.Step)
	}
	if task.ResultURL != "" {
		fmt.Fprintf(&text, "\n结果 · %s", task.ResultURL)
	}
	switch task.Status {
	case tasks.Failed:
		text.WriteString("\n" + taskDiagnostic(task))
		text.WriteString("\n请先核对已有变更和外部操作，再决定是否用 /task_start 重新发起。")
	case tasks.Interrupted:
		text.WriteString("\n执行未能确认完成。请先检查工作区和外部操作，再决定是否用 /task_start 重新发起。")
	case tasks.Canceled:
		if task.Step != "" {
			text.WriteString("\n执行器已结束本阶段。请检查已产生的变更。")
		}
	}
	return text.String()
}

func taskDiagnostic(task tasks.Task) string {
	switch task.Diagnostic {
	case tasks.StepExit:
		if task.ExitCode >= 0 {
			return fmt.Sprintf("阶段退出码 %d。", task.ExitCode)
		}
		return "阶段进程被信号终止。"
	case tasks.StepAsync:
		return "阶段退出后仍有子进程或输出管道未结束。"
	case tasks.TimeLimit:
		return "任务超过运行时限。"
	case tasks.ResultMissing:
		return "最后阶段缺少结果链接标记。"
	case tasks.ResultInvalid:
		return "最后阶段的结果链接标记无效。"
	case tasks.ResultTruncated:
		return "最后阶段的输出超出验证上限，无法确认结果链接。"
	default:
		return "阶段无法正常执行。"
	}
}

func taskNotificationStatus(task tasks.Task) string {
	switch task.Notification {
	case tasks.NotificationPending:
		return "\n终态通知 · 等待发送"
	case tasks.NotificationAttempting:
		return "\n终态通知 · 已尝试，送达未确认"
	case tasks.NotificationSent:
		return "\n终态通知 · 已发送"
	}
	return ""
}
