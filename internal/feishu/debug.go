package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/chatcommands"
	"flashclaw/internal/generatedid"
)

type debugTrackerKey struct{}

func withDebugTracker(ctx context.Context, tracker *busyturn.Tracker[string]) context.Context {
	return context.WithValue(ctx, debugTrackerKey{}, tracker)
}

func debugTracker(ctx context.Context) *busyturn.Tracker[string] {
	tracker, _ := ctx.Value(debugTrackerKey{}).(*busyturn.Tracker[string])
	return tracker
}

func (turn queuedTurnContext) debugTracker() *busyturn.Tracker[string] {
	if turn.lane == nil {
		return nil
	}
	return turn.lane.debug.tracker
}

type laneDebug struct {
	tracker *busyturn.Tracker[string]
	lastID  string
	lastAt  time.Time
	idleAt  time.Time
}

type debugSnapshot struct {
	busyturn.Snapshot[string]
	id, lastID   string
	at, lastAt   time.Time
	queued, held int
	busy         bool
}

// noteDequeued and rememberDebug run under the admission lock.
func (l *lane) noteDequeued(in incoming) {
	if in.id != "" && in.questionClick == nil && in.menu == nil {
		l.debug.lastID, l.debug.lastAt = in.id, time.Now()
	}
}

func (q *inbox) rememberDebug(scope feishuScope, recent laneDebug) {
	if len(q.recent) == maxActiveChats {
		var oldest feishuScope
		var at time.Time
		for candidate, state := range q.recent {
			if at.IsZero() || state.idleAt.Before(at) {
				oldest, at = candidate, state.idleAt
			}
		}
		delete(q.recent, oldest)
	}
	recent.idleAt = time.Now()
	q.recent[scope] = recent
}

// submitDebug runs under the admission lock. The reply worker owns a copy of
// the snapshot and never reads live turn input.
func (q *inbox) submitDebug(in incoming, key admissionKey) error {
	if !allowsScope(q.cfg, key.scope) || (!in.group && !in.privateAuthorized) {
		return nil
	}
	if q.debugging[key.scope] || len(q.debugging) >= maxActiveChats {
		return errBusy
	}
	s := debugSnapshot{id: generatedid.New(generatedid.Debug)}
	state := q.recent[key.scope]
	if l := q.lanes[key.scope]; l != nil {
		state = l.debug
		s.busy, s.queued = true, l.waitCount()
		if l.held {
			s.held = 1
		}
	}
	s.Snapshot = state.tracker.Read()
	s.lastID, s.lastAt, s.at = state.lastID, state.lastAt, time.Now()
	q.seen[key] = struct{}{}
	q.debugging[key.scope] = true
	q.workers.Go(func() {
		q.debug(q.ctx, in, s)
		q.mu.Lock()
		defer q.mu.Unlock()
		delete(q.debugging, key.scope)
		q.complete(key)
	})
	return nil
}

func (b bot) debugCommand(ctx context.Context, in incoming, s debugSnapshot) {
	if ctx.Err() != nil || !b.authorizes(scopeFor(b.cfg, in)) {
		return
	}
	logger := b.logger.With(zap.String("debug_id", s.id))
	logger.Info("Feishu debug snapshot",
		zap.Time("sampled_at", s.at), zap.String("chat_id", in.chat), zap.String("debug_message_id", in.id),
		zap.Int("queue_size", s.queued), zap.Int("worker_pending", s.held),
		zap.String("last_dequeued_message_id", s.lastID), zap.Time("last_dequeued_at", s.lastAt),
		zap.String("phase", s.Phase), zap.String("phase_tool", s.RunningTool), zap.Time("phase_started_at", s.Since),
		zap.Bool("turn_active", s.Active), zap.String("turn_start_message_id", s.Turn.StartMessage),
		zap.String("turn_id", s.Turn.LogID), zap.Int64("sqlite_turn_id", s.Turn.RowID),
		zap.Bool("trace_enabled", s.Turn.TraceEnabled), zap.String("trace_id", s.Turn.TraceID),
		zap.String("last_tool", s.ToolName), zap.Int("tool_args_bytes", s.Args.Bytes))

	b.logger = logger
	_ = b.commandReply(ctx, in, s.text(in, b.telemetry.BuildVersion))
}

func (s debugSnapshot) text(in incoming, version string) string {
	last, start, scope, row, traceID := "无", orNone(s.Turn.StartMessage), "无", "无", "无"
	if s.lastID != "" {
		last = s.lastID + " · " + s.lastAt.Format(time.RFC3339Nano)
	}
	if s.Turn.LogID != "" {
		scope, row = "最近回合", "尚未生成"
		if s.Active {
			scope = "当前回合"
		}
		if s.Turn.RowID != 0 {
			row = fmt.Sprint(s.Turn.RowID)
		}
		switch {
		case !s.Turn.TraceEnabled:
			traceID = "未启用"
		case s.Turn.TraceID == "":
			traceID = "尚未生成"
		default:
			traceID = s.Turn.TraceID
		}
	}
	status, phase, elapsed := "空闲", s.Phase, "无"
	if s.busy {
		status = "处理中"
	}
	if s.RunningTool != "" {
		phase += " " + s.RunningTool
	}
	if phase != busyturn.Idle && !s.Since.IsZero() {
		elapsed = s.at.Sub(s.Since).Truncate(time.Millisecond).String()
	}
	text := fmt.Sprintf("飞书排障快照\n时间：%s\n会话：%s\n日志 ID：%s\n诊断命令消息：%s\n当前聊天：%s\n排队：%d\nworker 暂存：%d\n最近出队：%s\n当前阶段：%s · %s\n回合关联：%s\n起始消息：%s\n日志回合 ID：%s\nSQLite 回合 ID：%s\nLangfuse Trace ID：%s\n最近函数调用：%s",
		s.at.Format(time.RFC3339Nano), in.chat, s.id, in.id, status, s.queued, s.held, last, phase, elapsed,
		scope, start, orNone(s.Turn.LogID), row, traceID, orNone(s.ToolName))
	if version != "" {
		text += "\n版本：" + chatcommands.LimitLabel(version, 80)
	}
	if s.ToolName != "" {
		prefix := text + "\n参数："
		if !s.Args.Omitted && json.Valid([]byte(s.Args.Raw)) {
			candidate := prefix + "\n" + fencedDebugArguments(s.Args.Raw)
			if withinTextLimit(candidate) {
				return candidate
			}
		}
		text = prefix + "已省略"
	}
	return text
}

func fencedDebugArguments(raw string) string {
	raw = escapeDebugExtensions(raw)
	width, run := 3, 0
	for i := range len(raw) {
		if raw[i] == '`' {
			run++
			width = max(width, run+1)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", width)
	return fence + "json\n" + raw + "\n" + fence
}

var (
	debugPostEntity    = regexp.MustCompile(`&(?:#[xX][0-9a-fA-F]+|#[0-9]+|[a-zA-Z][a-zA-Z0-9]*);?`)
	debugPostExtension = regexp.MustCompile(`(?i)<\s*/?at(?:[\s/>]|$)|!\\*\[`)
	debugJSONEscape    = map[byte]string{'<': `\u003c`, '!': `\u0021`, '&': `\u0026`}
)

// Match Feishu extensions in the same entity-decoded view as the Markdown
// guards. Escape only the corresponding starter in the original JSON so
// decoding the displayed arguments preserves their values.
func escapeDebugExtensions(raw string) string {
	view := raw
	var offsets []int
	if entities := debugPostEntity.FindAllStringIndex(raw, -1); len(entities) != 0 {
		var decoded strings.Builder
		offsets = make([]int, 0, len(raw))
		start := 0
		for _, entity := range entities {
			decoded.WriteString(raw[start:entity[0]])
			for i := start; i < entity[0]; i++ {
				offsets = append(offsets, i)
			}
			value := html.UnescapeString(raw[entity[0]:entity[1]])
			decoded.WriteString(value)
			for range len(value) {
				offsets = append(offsets, entity[0])
			}
			start = entity[1]
		}
		decoded.WriteString(raw[start:])
		for i := start; i < len(raw); i++ {
			offsets = append(offsets, i)
		}
		view = decoded.String()
	}
	matches := debugPostExtension.FindAllStringIndex(view, -1)
	if len(matches) == 0 {
		return raw
	}
	var escaped strings.Builder
	start := 0
	for _, match := range matches {
		index := match[0]
		if offsets != nil {
			index = offsets[index]
		}
		escaped.WriteString(raw[start:index])
		escaped.WriteString(debugJSONEscape[raw[index]])
		start = index + 1
	}
	escaped.WriteString(raw[start:])
	return escaped.String()
}

func orNone(value string) string {
	if value == "" {
		return "无"
	}
	return value
}
