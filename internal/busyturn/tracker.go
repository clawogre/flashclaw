// Package busyturn tracks live conversation phases and the latest tool call.
package busyturn

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
)

const (
	Idle  = "空闲"
	Input = "处理消息或附件"
	Store = "处理数据库"
	Model = "等待模型"
	Send  = "发送回复"
)

type Turn[ID comparable] struct {
	StartMessage   ID
	LogID, TraceID string
	TraceEnabled   bool
	RowID          int64
}

type debugTool struct {
	name string
	at   time.Time
}

type debugWork struct {
	phase string
	since time.Time
}

type Args struct {
	Raw          string
	Bytes, Units int
	Omitted      bool
}

func BoundedArgs(raw string) Args {
	args := Args{Bytes: len(raw)}
	for _, r := range raw {
		args.Units += utf16.RuneLen(r)
		if args.Units >= conversation.MaxTextUnits {
			return Args{Bytes: args.Bytes, Omitted: true}
		}
	}
	// A small argument can be a substring backed by a larger model response.
	args.Raw = strings.Clone(raw)
	return args
}

type Tracker[ID comparable] struct {
	mu      sync.Mutex
	state   Snapshot[ID]
	running []*debugTool
	work    []*debugWork
}

type Snapshot[ID comparable] struct {
	Turn        Turn[ID]
	Active      bool
	Phase       string
	Since       time.Time
	ToolName    string
	Args        Args
	RunningTool string
}

func (q *Tracker[ID]) SetPhase(phase string) {
	q.setPhase(phase, time.Now(), false)
}

// Handoff starts a new input phase even when the previous phase was input.
func (q *Tracker[ID]) Handoff(at time.Time) {
	q.setPhase(Input, at, true)
}

func (q *Tracker[ID]) setPhase(phase string, at time.Time, force bool) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if force || q.state.Phase != phase {
		q.state.Phase, q.state.Since = phase, at
	}
}

func (q *Tracker[ID]) Begin(ctx context.Context, messageID ID, logID string) context.Context {
	if q == nil {
		return ctx
	}
	q.mu.Lock()
	q.state.Turn = Turn[ID]{StartMessage: messageID, LogID: logID, TraceEnabled: tracing.UsesLangfuse(ctx)}
	q.state.Active, q.state.Phase, q.state.Since = true, Input, time.Now()
	q.mu.Unlock()
	ctx = conversation.WithTurnObserver(ctx, conversation.TurnObserver{
		Phase: q.beginDebugWork, TurnRow: q.ObserveRow,
	})
	return tools.WithExecutionObserver(ctx, q.ToolStarted)
}

func (q *Tracker[ID]) ObserveRow(rowID int64) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.state.Turn.RowID = rowID
}

func (q *Tracker[ID]) beginDebugWork(phase conversation.TurnPhase) func() {
	label := Input
	switch phase {
	case conversation.TurnPersistence:
		label = Store
	case conversation.TurnModel:
		label = Model
	}
	q.mu.Lock()
	work := &debugWork{phase: label, since: time.Now()}
	q.work = append(q.work, work)
	q.mu.Unlock()
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		i := slices.Index(q.work, work)
		if i < 0 {
			return
		}
		q.work = slices.Delete(q.work, i, i+1)
		if i == len(q.work) && len(q.running) == 0 {
			q.resumeDebugWork()
		}
	}
}

// resumeDebugWork runs with the tracker mutex held.
func (q *Tracker[ID]) resumeDebugWork() {
	now := time.Now()
	if n := len(q.work); n != 0 {
		q.work[n-1].since = now
	} else {
		q.state.Since = now
	}
}

func (q *Tracker[ID]) Trace(ctx context.Context) {
	if q == nil {
		return
	}
	id := tracing.TurnTraceID(ctx)
	q.mu.Lock()
	if q.state.Turn.TraceEnabled {
		q.state.Turn.TraceID = id
	}
	q.mu.Unlock()
}

func (q *Tracker[ID]) Finish() {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.state.Active = false
	if q.state.Phase != Idle {
		q.state.Phase, q.state.Since = Idle, time.Now()
	}
	q.mu.Unlock()
}

func (q *Tracker[ID]) ClearTool() {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.state.ToolName, q.state.Args = "", Args{}
	q.mu.Unlock()
}

func (q *Tracker[ID]) ToolStarted(name, args string) func() {
	retained := BoundedArgs(args)
	q.mu.Lock()
	call := &debugTool{name: name, at: time.Now()}
	q.running = append(q.running, call)
	q.state.ToolName, q.state.Args = name, retained
	q.mu.Unlock()
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		for i, running := range q.running {
			if running == call {
				last := len(q.running) - 1
				copy(q.running[i:], q.running[i+1:])
				q.running[last] = nil
				q.running = q.running[:last]
				if last == 0 {
					q.resumeDebugWork()
				}
				break
			}
		}
	}
}

func (d *Tracker[ID]) Read() Snapshot[ID] {
	if d == nil {
		return Snapshot[ID]{Phase: Idle}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.state
	if s.Phase == "" {
		s.Phase = Idle
	}
	if n := len(d.work); n != 0 {
		work := d.work[n-1]
		s.Phase, s.Since = work.phase, work.since
	}
	if n := len(d.running); n != 0 {
		running := d.running[n-1]
		s.Phase, s.Since, s.RunningTool = "执行工具", running.at, running.name
	}
	return s
}
