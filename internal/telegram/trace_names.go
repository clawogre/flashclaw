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

	mu        sync.Mutex
	name      string
	persisted string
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
	c.name = name
	c.saveLocked(ctx)
}

func (c *chatTraceName) saveLocked(ctx context.Context) {
	if c.store == nil || c.chatID > 0 || c.name == "" || c.name == c.persisted {
		return
	}
	write, cancel := context.WithTimeout(ctx, traceNameStoreTimeout)
	defer cancel()
	if c.store.SaveTelegramGroupTraceName(write, c.chatID, c.name) == nil {
		c.persisted = c.name
	}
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
				c.saveLocked(ctx)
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
