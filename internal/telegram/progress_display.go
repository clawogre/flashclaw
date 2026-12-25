package telegram

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
)

type progressLine struct {
	summaryRef servicelog.PublicSummary
	text       string
	// segments holds one logical summary split into physical entries. All of
	// them travel as a single queue item so a full queue drops the whole
	// summary instead of only its tail; the worker expands them in order.
	segments           []string
	literal            bool
	invalidTool        bool
	summary            bool
	ticker             *tickerNotice
	at                 time.Time
	resume             bool
	compactionComplete bool
}

type progressStyle uint8

const (
	progressPlain progressStyle = iota
	progressLiteral
	progressSummary
	progressInvalidTool
)

// A progress message can outlive its segment. Keep its acknowledged text for
// a later trigger or completion while it remains the latest visible message.
type progressMessage struct {
	id      int
	lines   []string
	styles  []progressStyle
	units   int
	version uint64
}

type topicDisplay struct {
	mu       sync.Mutex
	latestID int
	latest   *progressMessage
}

func (d *topicDisplay) latestProgress() (*progressMessage, progressMessage) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.latest == nil {
		return nil, progressMessage{}
	}
	return d.latest, *d.latest
}

func (d *topicDisplay) published(target *progressMessage, next progressMessage, sent bool, version uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if target.id == next.id && target.version > version {
		return
	}
	next.lines = slices.Clone(next.lines)
	next.styles = slices.Clone(next.styles)
	next.version = version
	*target = next
	if sent && next.id >= d.latestID {
		d.latestID, d.latest = next.id, target
	}
}

func (d *topicDisplay) noteMessage(id int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if id > 0 && id >= d.latestID {
		d.latestID, d.latest = id, nil
	}
}

func noteBotMessage(ctx context.Context, m *models.Message, err error) {
	t := tickersIn(ctx)
	if t == nil || err != nil || !acknowledgesTopic(m, t.key) {
		return
	}
	t.display.noteMessage(m.ID)
}

func acknowledgesTopic(m *models.Message, key conversation.Key) bool {
	if m == nil || m.ID <= 0 || (m.Chat.ID != 0 && m.Chat.ID != key.ChatID) {
		return false
	}
	// The send request was already scoped. An omitted thread in its reply
	// is acceptable, but an explicit different topic cannot be reused.
	return m.MessageThreadID <= 1 || m.MessageThreadID == key.ThreadID || (key.ThreadID == 0 && !m.IsTopicMessage)
}
