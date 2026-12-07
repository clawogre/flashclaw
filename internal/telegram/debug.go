package telegram

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
)

const commandDebug = chatcommands.Debug

const (
	debugIdle  = "空闲"
	debugInput = "处理消息或附件"
	debugStore = "处理数据库"
	debugModel = "等待模型"
	debugSend  = "发送回复"
)

type debugMessage struct {
	id int
	at time.Time
}

type debugTurn struct {
	startMessage   int
	logID, traceID string
	traceEnabled   bool
	rowID          int64
}

type debugTool struct {
	name string
	at   time.Time
}

type debugWork struct {
	phase string
	since time.Time
}

type debugToolArgs struct {
	raw          string
	bytes, units int
	omitted      bool
}

func boundedDebugArgs(raw string) debugToolArgs {
	args := debugToolArgs{bytes: len(raw)}
	for _, r := range raw {
		args.units += utf16.RuneLen(r)
		if args.units >= conversation.MaxTextUnits {
			return debugToolArgs{bytes: args.bytes, omitted: true}
		}
	}
	// A small argument can be a substring backed by a larger model response.
	args.raw = strings.Clone(raw)
	return args
}

type topicDebug struct {
	lastMessage debugMessage
	turn        debugTurn
	active      bool
	phase       string
	since       time.Time
	toolName    string
	args        debugToolArgs
	running     []*debugTool
	work        []*debugWork
}

type debugSnapshot struct {
	key                          conversation.Key
	id                           string
	at                           time.Time
	commandMessage, queued, held int
	lastMessage                  debugMessage
	turn                         debugTurn
	active                       bool
	phase                        string
	since                        time.Time
	toolName                     string
	args                         debugToolArgs
	runningTool                  string
}

type topicDebugKey struct{}

func debugInbox(ctx context.Context) *topicInbox {
	q, _ := ctx.Value(topicDebugKey{}).(*topicInbox)
	return q
}

// All diagnostic fields share the inbox mutex. No I/O runs under this lock.
func (q *topicInbox) debugPhase(phase string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.debug.phase != phase {
		q.debug.phase, q.debug.since = phase, time.Now()
	}
}

func (q *topicInbox) beginDebugTurn(ctx context.Context, messageID int, logID string) context.Context {
	if q == nil {
		return ctx
	}
	q.mu.Lock()
	q.debug.turn = debugTurn{startMessage: messageID, logID: logID, traceEnabled: tracing.Enabled(ctx)}
	q.debug.active, q.debug.phase, q.debug.since = true, debugInput, time.Now()
	q.mu.Unlock()
	ctx = conversation.WithTurnObserver(ctx, conversation.TurnObserver{
		Phase: q.beginDebugWork, TurnRow: q.observeDebugTurnRow,
	})
	return tools.WithExecutionObserver(ctx, q.debugToolStarted)
}

func (q *topicInbox) observeDebugTurnRow(rowID int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.debug.turn.rowID = rowID
}

func (q *topicInbox) beginDebugWork(phase conversation.TurnPhase) func() {
	label := debugInput
	switch phase {
	case conversation.TurnPersistence:
		label = debugStore
	case conversation.TurnModel:
		label = debugModel
	}
	q.mu.Lock()
	work := &debugWork{phase: label, since: time.Now()}
	q.debug.work = append(q.debug.work, work)
	q.mu.Unlock()
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		i := slices.Index(q.debug.work, work)
		q.debug.work = slices.Delete(q.debug.work, i, i+1)
		if i == len(q.debug.work) && len(q.debug.running) == 0 {
			q.resumeDebugWork()
		}
	}
}

// resumeDebugWork is called with the inbox mutex held.
func (q *topicInbox) resumeDebugWork() {
	now := time.Now()
	if n := len(q.debug.work); n != 0 {
		q.debug.work[n-1].since = now
	} else {
		q.debug.since = now
	}
}

func (q *topicInbox) debugTrace(ctx context.Context) {
	if q == nil {
		return
	}
	id := tracing.TurnTraceID(ctx)
	q.mu.Lock()
	q.debug.turn.traceID = id
	q.mu.Unlock()
}

func (q *topicInbox) finishDebugTurn() {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.debug.active = false
	if q.debug.phase != debugIdle {
		q.debug.phase, q.debug.since = debugIdle, time.Now()
	}
	q.mu.Unlock()
}

func (q *topicInbox) clearDebugTool() {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.debug.toolName, q.debug.args = "", debugToolArgs{}
	q.mu.Unlock()
}

func (q *topicInbox) debugToolStarted(name, args string) func() {
	retained := boundedDebugArgs(args)
	q.mu.Lock()
	call := &debugTool{name: name, at: time.Now()}
	q.debug.running = append(q.debug.running, call)
	q.debug.toolName, q.debug.args = name, retained
	q.mu.Unlock()
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		for i, running := range q.debug.running {
			if running == call {
				last := len(q.debug.running) - 1
				copy(q.debug.running[i:], q.debug.running[i+1:])
				q.debug.running[last] = nil
				q.debug.running = q.debug.running[:last]
				if last == 0 {
					q.resumeDebugWork()
				}
				break
			}
		}
	}
}

func (q *topicInbox) takeDebugSnapshot(key conversation.Key, commandMessage int) debugSnapshot {
	s := debugSnapshot{key: key, id: generatedid.New(generatedid.Debug), commandMessage: commandMessage, phase: debugIdle}
	if q == nil {
		s.at = time.Now()
		return s
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	s.at = time.Now()
	s.queued = len(q.items)
	if q.pending != (incoming{}) {
		s.held = 1
	}
	d := &q.debug
	s.lastMessage, s.turn, s.active = d.lastMessage, d.turn, d.active
	s.toolName, s.args = d.toolName, d.args
	if d.phase != "" {
		s.phase, s.since = d.phase, d.since
	}
	if n := len(d.work); n != 0 {
		work := d.work[n-1]
		s.phase, s.since = work.phase, work.since
	}
	if n := len(d.running); n != 0 {
		running := d.running[n-1]
		s.phase, s.since, s.runningTool = "执行工具", running.at, running.name
	}
	return s
}

func (s debugSnapshot) log(logger *zap.Logger) {
	logger.Info("Telegram debug snapshot",
		zap.String("debug_id", s.id), zap.Time("sampled_at", s.at),
		zap.Int64("chat_id", s.key.ChatID), zap.Int("thread_id", s.key.ThreadID),
		zap.Int("debug_message_id", s.commandMessage),
		zap.Int("queue_size", s.queued), zap.Int("worker_pending", s.held),
		zap.Int("last_dequeued_message_id", s.lastMessage.id), zap.Time("last_dequeued_at", s.lastMessage.at),
		zap.String("phase", s.phase), zap.String("phase_tool", s.runningTool), zap.Time("phase_started_at", s.since),
		zap.Bool("turn_active", s.active), zap.Int("turn_start_message_id", s.turn.startMessage),
		zap.String("turn_id", s.turn.logID), zap.Int64("sqlite_turn_id", s.turn.rowID),
		zap.Bool("trace_enabled", s.turn.traceEnabled), zap.String("trace_id", s.turn.traceID),
		zap.String("last_tool", s.toolName), zap.Int("tool_args_bytes", s.args.bytes))
}

func (s debugSnapshot) sendParams() *bot.SendMessageParams {
	const unknown = "未知"
	last, start, scope, row, traceID := "无", "无", "无", unknown, unknown
	if s.lastMessage.id != 0 {
		last = fmt.Sprintf("%d · %s", s.lastMessage.id, s.lastMessage.at.Format(time.RFC3339Nano))
	}
	if s.turn.startMessage != 0 {
		start = fmt.Sprint(s.turn.startMessage)
	}
	if s.turn.logID != "" {
		scope = "最近回合"
		if s.active {
			scope = "当前回合"
		}
		row, traceID = "尚未生成", "尚未生成"
		if s.turn.rowID != 0 {
			row = fmt.Sprint(s.turn.rowID)
		}
		if !s.turn.traceEnabled {
			traceID = "未启用"
		} else if s.turn.traceID != "" {
			traceID = s.turn.traceID
		}
	}
	phase := s.phase
	if s.runningTool != "" {
		phase += " " + s.runningTool
	}
	elapsed := unknown
	if !s.since.IsZero() {
		elapsed = s.at.Sub(s.since).Truncate(time.Millisecond).String()
	}
	text := fmt.Sprintf("时间：%s\n会话：chat_id=%d / thread_id=%d\n日志 ID：%s\n诊断命令消息：%d\n队列待处理：%d（另有 worker 暂存 %d）\n最近出队：%s\n当前阶段：%s · %s\n回合关联：%s\n起始消息（%s）：%s\n日志回合 ID：%s\nSQLite 回合 ID：%s\nLangfuse Trace ID：%s\n最近函数调用：%s",
		s.at.Format(time.RFC3339Nano), s.key.ChatID, s.key.ThreadID, s.id, s.commandMessage, s.queued, s.held, last, phase, elapsed,
		scope, scope, start, debugValue(s.turn.logID, unknown), row, traceID, debugValue(s.toolName, "无"))
	units := utf16Units(text)
	if s.toolName != "" {
		text += "\n参数："
		units += utf16Units("\n参数：")
		args, argsUnits := s.args.raw, s.args.units
		if s.args.omitted || units+argsUnits > conversation.MaxTextUnits {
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
