package telegram

import (
	"context"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

const (
	traceNameStoreTimeout  = 500 * time.Millisecond
	traceNameLookupTimeout = 2 * time.Second
)

type groupTraceNameStore interface {
	TelegramGroupTraceName(context.Context, int64) (string, error)
	SaveTelegramGroupTraceName(context.Context, int64, string) error
}

type chatTraceNameKey struct{}

// All topics in one authorized chat share a display label. A Telegram message
// received during an in-flight lookup takes precedence over the lookup result.
type chatTraceName struct {
	chatID int64
	store  groupTraceNameStore
	wake   chan<- struct{}

	mu        sync.Mutex
	name      string
	persisted string
	dirty     bool
	checked   bool
	loading   chan struct{}
}

func (c *chatTraceName) observeMessage(ctx context.Context, m *models.Message) {
	if c.chatID > 0 {
		c.observeUser(ctx, m.From)
	} else if groupChat(m.Chat.Type) {
		c.observe(ctx, m.Chat.Title)
	}
}

func (c *chatTraceName) observeUser(ctx context.Context, u *models.User) {
	if c.chatID > 0 && u != nil {
		c.observe(ctx, u.FirstName+" "+u.LastName)
	}
}

func groupChat(kind models.ChatType) bool {
	return kind == models.ChatTypeGroup || kind == models.ChatTypeSupergroup
}

func (c *chatTraceName) observe(ctx context.Context, raw string) {
	name := tracing.CleanTraceName(ctx, raw)
	if name == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := c.name != name
	c.name = name
	if changed || name != c.persisted {
		c.scheduleSaveLocked()
	}
}

func (c *chatTraceName) scheduleSaveLocked() {
	if c.wake == nil {
		return
	}
	c.dirty = true
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// A single writer serializes saves. An observation during I/O can immediately
// update the visible name and mark the new value for the next pass.
func (c *chatTraceName) savePending(ctx context.Context, final bool) {
	c.mu.Lock()
	dirty := c.dirty
	c.dirty = false
	name := c.name
	needed := (dirty || final) && name != "" && name != c.persisted
	c.mu.Unlock()
	if !needed {
		return
	}
	write, cancel := context.WithTimeout(ctx, traceNameStoreTimeout)
	err := c.store.SaveTelegramGroupTraceName(write, c.chatID, name)
	cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.persisted = name
	} else {
		// Do not assume which value is on disk after a failed write.
		c.persisted = ""
	}
}

// The fixed list and one wake slot bound the work independently of the number
// of Telegram updates. Each chat retains only its most recent pending name.
type chatTraceNameWriter struct {
	groups []*chatTraceName
	wake   chan struct{}
}

func (w *chatTraceNameWriter) add(chatID int64, store groupTraceNameStore) *chatTraceName {
	c := &chatTraceName{chatID: chatID, store: store}
	if chatID < 0 && store != nil {
		if w.wake == nil {
			w.wake = make(chan struct{}, 1)
		}
		c.wake = w.wake
		w.groups = append(w.groups, c)
	}
	return c
}

func (w *chatTraceNameWriter) flush(ctx context.Context, final bool) {
	deadline, limited := ctx.Deadline()
	for _, group := range w.groups {
		if ctx.Err() != nil || limited && !time.Now().Before(deadline) {
			return
		}
		group.savePending(ctx, final)
	}
}

// Stop after the update handler and topic workers have exited. Cancel any
// current write, and use the remaining shutdown budget for a final pass.
// The store must honor context cancellation, as it does for normal writes.
func (w *chatTraceNameWriter) start(ctx context.Context) func() {
	if w.wake == nil {
		return func() {}
	}
	base := context.WithoutCancel(ctx)
	run, cancel := context.WithCancel(base)
	shutdown := make(chan context.Context, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for run.Err() == nil {
			select {
			case <-run.Done():
			case <-w.wake:
				w.flush(run, false)
			}
		}
		// Retry only unconfirmed latest values, including failures that did
		// not receive another observation during normal operation.
		w.flush(<-shutdown, true)
	}()
	return sync.OnceFunc(func() {
		flush, stop := context.WithTimeout(base, traceNameStoreTimeout)
		defer stop()
		shutdown <- flush
		cancel()
		<-done
	})
}

func (c *chatTraceName) resolve(ctx context.Context, b *bot.Bot) string {
	for {
		c.mu.Lock()
		if c.name != "" || c.chatID > 0 || c.checked || ctx.Err() != nil {
			name := c.name
			c.mu.Unlock()
			return name
		}
		if flight := c.loading; flight != nil {
			c.mu.Unlock()
			select {
			case <-flight:
				continue
			case <-ctx.Done():
				return ""
			}
		}
		flight := make(chan struct{})
		c.loading = flight
		c.mu.Unlock()

		name, saved := c.load(ctx, b)
		c.mu.Lock()
		if c.name == "" && name != "" {
			c.name = name
			if saved {
				c.persisted = name
			} else {
				c.scheduleSaveLocked()
			}
		}
		c.checked, c.loading = true, nil
		name = c.name
		close(flight)
		c.mu.Unlock()
		return name
	}
}

func (c *chatTraceName) load(ctx context.Context, b *bot.Bot) (name string, saved bool) {
	if c.store != nil {
		read, cancel := context.WithTimeout(ctx, traceNameStoreTimeout)
		raw, err := c.store.TelegramGroupTraceName(read, c.chatID)
		cancel()
		if err != nil {
			return "", false
		}
		if name = tracing.CleanTraceName(ctx, raw); name != "" {
			return name, true
		}
	}
	c.mu.Lock()
	observed := c.name != ""
	c.mu.Unlock()
	if observed || ctx.Err() != nil {
		return "", false
	}
	lookup, cancel := context.WithTimeout(ctx, traceNameLookupTimeout)
	defer cancel()
	chat, err := b.GetChat(lookup, &bot.GetChatParams{ChatID: c.chatID})
	if err != nil || chat == nil || chat.ID != c.chatID || !groupChat(chat.Type) {
		return "", false
	}
	return tracing.CleanTraceName(ctx, chat.Title), false
}

func startTelegramTurn(ctx context.Context, b *bot.Bot, kind, id string) (context.Context, *tracing.Turn) {
	if c, _ := ctx.Value(chatTraceNameKey{}).(*chatTraceName); c != nil {
		return tracing.StartTurnWithName(ctx, kind, id, c.resolve(ctx, b))
	}
	return tracing.StartTurn(ctx, kind, id)
}
