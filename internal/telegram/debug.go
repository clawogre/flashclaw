package telegram

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
)

const commandDebug = chatcommands.Debug

const (
	debugIdle  = busyturn.Idle
	debugStore = busyturn.Store
	debugModel = busyturn.Model
	debugSend  = busyturn.Send
)

type debugMessage struct {
	id int
	at time.Time
}

type topicDebug struct {
	busyturn.Tracker[int]
	lastMessage debugMessage
}

type debugSnapshot struct {
	busyturn.Snapshot[int]
	key                          conversation.Key
	id                           string
	at                           time.Time
	commandMessage, queued, held int
	lastMessage                  debugMessage
}

type topicDebugKey struct{}

func debugInbox(ctx context.Context) *topicInbox {
	q, _ := ctx.Value(topicDebugKey{}).(*topicInbox)
	return q
}

func (q *topicInbox) debugTracker() *busyturn.Tracker[int] {
	if q == nil {
		return nil
	}
	return &q.debug.Tracker
}

func (q *topicInbox) debugPhase(phase string) { q.debugTracker().SetPhase(phase) }

func (q *topicInbox) beginDebugTurn(ctx context.Context, messageID int, logID string) context.Context {
	return q.debugTracker().Begin(ctx, messageID, logID)
}

func (q *topicInbox) debugTrace(ctx context.Context) { q.debugTracker().Trace(ctx) }
func (q *topicInbox) finishDebugTurn()               { q.debugTracker().Finish() }
func (q *topicInbox) clearDebugTool()                { q.debugTracker().ClearTool() }

func (q *topicInbox) takeDebugSnapshot(key conversation.Key, commandMessage int) debugSnapshot {
	s := debugSnapshot{key: key, id: generatedid.New(generatedid.Debug), commandMessage: commandMessage, Snapshot: busyturn.Snapshot[int]{Phase: debugIdle}}
	if q == nil {
		s.at = time.Now()
		return s
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	s.queued = len(q.items)
	if q.pending != (incoming{}) {
		s.held = 1
	}
	s.lastMessage = q.debug.lastMessage
	s.Snapshot = q.debug.Read()
	s.at = time.Now()
	return s
}

func (s debugSnapshot) log(logger *zap.Logger) {
	logger.Info("Telegram debug snapshot",
		zap.String("debug_id", s.id), zap.Time("sampled_at", s.at),
		zap.Int64("chat_id", s.key.ChatID), zap.Int("thread_id", s.key.ThreadID),
		zap.Int("debug_message_id", s.commandMessage),
		zap.Int("queue_size", s.queued), zap.Int("worker_pending", s.held),
		zap.Int("last_dequeued_message_id", s.lastMessage.id), zap.Time("last_dequeued_at", s.lastMessage.at),
		zap.String("phase", s.Phase), zap.String("phase_tool", s.RunningTool), zap.Time("phase_started_at", s.Since),
		zap.Bool("turn_active", s.Active), zap.Int("turn_start_message_id", s.Turn.StartMessage),
		zap.String("turn_id", s.Turn.LogID), zap.Int64("sqlite_turn_id", s.Turn.RowID),
		zap.Bool("trace_enabled", s.Turn.TraceEnabled), zap.String("trace_id", s.Turn.TraceID),
		zap.String("last_tool", s.ToolName), zap.Int("tool_args_bytes", s.Args.Bytes))
}

func (s debugSnapshot) sendParams() *bot.SendMessageParams {
	const unknown = "未知"
	last, start, scope, row, traceID := "无", "无", "无", unknown, unknown
	if s.lastMessage.id != 0 {
		last = fmt.Sprintf("%d · %s", s.lastMessage.id, s.lastMessage.at.Format(time.RFC3339Nano))
	}
	if s.Turn.StartMessage != 0 {
		start = fmt.Sprint(s.Turn.StartMessage)
	}
	if s.Turn.LogID != "" {
		scope = "最近回合"
		if s.Active {
			scope = "当前回合"
		}
		row, traceID = "尚未生成", "尚未生成"
		if s.Turn.RowID != 0 {
			row = fmt.Sprint(s.Turn.RowID)
		}
		if !s.Turn.TraceEnabled {
			traceID = "未启用"
		} else if s.Turn.TraceID != "" {
			traceID = s.Turn.TraceID
		}
	}
	phase := s.Phase
	if s.RunningTool != "" {
		phase += " " + s.RunningTool
	}
	elapsed := unknown
	if !s.Since.IsZero() {
		elapsed = s.at.Sub(s.Since).Truncate(time.Millisecond).String()
	}
	text := fmt.Sprintf("时间：%s\n会话：chat_id=%d / thread_id=%d\n日志 ID：%s\n诊断命令消息：%d\n队列待处理：%d（另有 worker 暂存 %d）\n最近出队：%s\n当前阶段：%s · %s\n回合关联：%s\n起始消息（%s）：%s\n日志回合 ID：%s\nSQLite 回合 ID：%s\nLangfuse Trace ID：%s\n最近函数调用：%s",
		s.at.Format(time.RFC3339Nano), s.key.ChatID, s.key.ThreadID, s.id, s.commandMessage, s.queued, s.held, last, phase, elapsed,
		scope, scope, start, debugValue(s.Turn.LogID, unknown), row, traceID, debugValue(s.ToolName, "无"))
	units := utf16Units(text)
	if s.ToolName != "" {
		text += "\n参数："
		units += utf16Units("\n参数：")
		args, argsUnits := s.Args.Raw, s.Args.Units
		if s.Args.Omitted || units+argsUnits > conversation.MaxTextUnits {
			args = "已省略"
			argsUnits = utf16Units(args)
		}
		text += args
		units += argsUnits
	}
	return &bot.SendMessageParams{
		ChatID: s.key.ChatID, MessageThreadID: s.key.ThreadID, Text: text,
		Entities: []models.MessageEntity{{Type: models.MessageEntityTypePre, Length: units}},
	}
}

func debugValue(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func validDebugMessage(m *models.Message, userID int64) bool {
	return humanSender(m) && m.From.ID == userID && standaloneCommand(m) &&
		m.ExternalReply == nil && m.Quote == nil && validDebugReplyTarget(m) &&
		!m.IsAutomaticForward && m.ViaBot == nil && m.SenderBusinessBot == nil && !m.IsFromOffline &&
		messageAttachment(m) == nil && !strings.ContainsAny(m.Text, " \t\r\n")
}

// Bot API can attach the forum topic starter as an implicit reply target. An
// explicit reply to that starter without distinguishing metadata can look
// identical. This exception is limited to the starter and grants no access.
func validDebugReplyTarget(m *models.Message) bool {
	target := m.ReplyToMessage
	if target == nil {
		return true
	}
	return m.IsTopicMessage && m.MessageThreadID > 1 && m.Chat.Type == models.ChatTypeSupergroup && m.Chat.IsForum &&
		m.ReplyToStory == nil && m.ReplyToChecklistTaskID == 0 && m.ReplyToPollOptionID == "" &&
		target.Chat.ID == m.Chat.ID && target.ForumTopicCreated != nil && target.ID == m.MessageThreadID &&
		(target.MessageThreadID == 0 || target.MessageThreadID == m.MessageThreadID)
}

func sendDebugSnapshot(ctx context.Context, b *bot.Bot, snapshot debugSnapshot, logger *zap.Logger) {
	m, err := sendTelegram(ctx, snapshot.key.ChatID, outboxSendText, sendTimeout, b.SendMessage, snapshot.sendParams())
	if confirmSend(snapshot.key, m, err) != nil {
		// Telegram errors may echo request or response content.
		logger.Warn("Telegram debug reply failed", zap.String("debug_id", snapshot.id))
	}
}
