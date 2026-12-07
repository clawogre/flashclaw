package telegram

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/timers"
)

func topicIdentity(botID, userID int64, key conversation.Key) single.Identity {
	kind, thread := "private", "root"
	if key.ChatID < 0 {
		kind = "group"
	}
	if key.ThreadID > 1 {
		thread = "topic:" + strconv.Itoa(key.ThreadID)
	}
	return single.Identity{
		Channel: "telegram", Connector: fmt.Sprintf("bot:%d", botID), Principal: strconv.FormatInt(userID, 10),
		ChatKind: kind, Chat: strconv.FormatInt(key.ChatID, 10), Thread: thread,
	}
}

func bindTopic(ctx context.Context, storage *single.Channels, botID, userID int64, allowed map[int64]bool, key conversation.Key, title *string, model conversation.Model) (*single.ChannelSession, error) {
	identity := topicIdentity(botID, userID, key)
	return storage.Bind(ctx, identity, title, key, model, authorizeTopics(botID, userID, allowed), false)
}

func keyForIdentity(identity single.Identity) (conversation.Key, error) {
	chat, err := strconv.ParseInt(identity.Chat, 10, 64)
	if err != nil {
		return conversation.Key{}, single.ErrNotFound
	}
	key := conversation.Key{ChatID: chat}
	if identity.Thread != "root" {
		value, ok := strings.CutPrefix(identity.Thread, "topic:")
		thread, err := strconv.Atoi(value)
		if !ok || err != nil || thread < 2 || chat >= 0 {
			return conversation.Key{}, single.ErrNotFound
		}
		key.ThreadID = thread
	}
	return key, nil
}

func authorizeTopics(botID, userID int64, allowed map[int64]bool) single.Authorize {
	return func(ctx context.Context, candidate single.Identity) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		key, err := keyForIdentity(candidate)
		if err != nil || botID <= 0 || userID <= 0 || !allowed[key.ChatID] || candidate != topicIdentity(botID, userID, key) {
			return single.ErrNotFound
		}
		return nil
	}
}

func scopedTickerSource(storage *single.Channels, botID, userID int64, allowed map[int64]bool, wake func(conversation.Key, bool)) timers.Source {
	identity := topicIdentity(botID, userID, conversation.Key{})
	source := storage.WorkSource(identity.Channel, identity.Connector, identity.Principal, authorizeTopics(botID, userID, allowed), func(_ context.Context, candidate single.ScopedIdentity, shell bool) {
		if key, err := keyForIdentity(candidate.Identity); err == nil {
			wake(key, shell)
		}
	})
	discover := source.Discover
	source.Discover = func(ctx context.Context, now time.Time, cursor int64) ([]timers.Target, int64, error) {
		targets, next, err := discover(ctx, now, cursor)
		if err == nil && next == cursor {
			// Revisit previously scanned conversations as their timers become due.
			next = 0
		}
		return targets, next, err
	}
	return source
}

type scopedTraceNames struct {
	storage       *single.Channels
	botID, userID int64
	authorize     single.Authorize
}

func (s scopedTraceNames) TelegramGroupTraceName(ctx context.Context, chatID int64) (string, error) {
	return s.storage.GroupDisplayName(ctx, topicIdentity(s.botID, s.userID, conversation.Key{ChatID: chatID}), s.authorize)
}

func (s scopedTraceNames) SaveTelegramGroupTraceName(ctx context.Context, chatID int64, name string) error {
	return s.storage.SaveGroupDisplayName(ctx, topicIdentity(s.botID, s.userID, conversation.Key{ChatID: chatID}), name, s.authorize)
}
