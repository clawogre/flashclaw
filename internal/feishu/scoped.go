package feishu

import (
	"context"
	"slices"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/timers"
)

func feishuIdentity(scope sqlite.FeishuScope) single.Identity {
	kind := scope.ChatKind
	if kind == "p2p" {
		kind = "private"
	}
	return single.Identity{Channel: "feishu", Connector: scope.AppID, Principal: scope.UserOpenID,
		ChatKind: kind, Chat: scope.ChatID, Thread: "root"}
}

func feishuScope(identity single.Identity) sqlite.FeishuScope {
	kind := identity.ChatKind
	if kind == "private" {
		kind = "p2p"
	}
	return sqlite.FeishuScope{AppID: identity.Connector, UserOpenID: identity.Principal, ChatID: identity.Chat, ChatKind: kind}
}

func (b bot) authorizes(scope sqlite.FeishuScope) bool {
	if b.storage == nil {
		return b.history != nil && b.history.writer != nil && b.history.authorize(context.Background(), scope)
	}
	return allowsScope(b.cfg, scope) && chatID.MatchString(scope.ChatID) &&
		(scope.ChatKind != "p2p" || !slices.Contains(b.cfg.GroupChatIDs, scope.ChatID))
}

func (b bot) authorizeIdentity(ctx context.Context, identity single.Identity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	scope := feishuScope(identity)
	if identity != feishuIdentity(scope) || !b.authorizes(scope) {
		return single.ErrNotFound
	}
	return nil
}

func (b *bot) bindSession(ctx context.Context, scope sqlite.FeishuScope, existing bool) (*conversation.Session, conversation.Key, func(), error) {
	if !b.authorizes(scope) {
		return nil, conversation.Key{}, nil, single.ErrNotFound
	}
	if b.storage != nil {
		var scoped *single.ChannelSession
		var err error
		if existing {
			scoped, err = b.storage.BindExisting(ctx, feishuIdentity(scope), conversation.Key{}, b.model, b.authorizeIdentity)
		} else {
			scoped, err = b.storage.Bind(ctx, feishuIdentity(scope), nil, conversation.Key{}, b.model, b.authorizeIdentity, false)
		}
		if err != nil {
			return nil, conversation.Key{}, nil, err
		}
		b.scoped = scoped
		if b.scopedJobs != nil {
			b.scopedJobs.Bind(scoped)
		}
		return b.withModelResolver(scoped.Session), scoped.Key, func() { _ = scoped.Media.Close() }, nil
	}
	key, err := b.history.writer.ResolveFeishuKey(ctx, scope)
	if err != nil {
		return nil, conversation.Key{}, nil, err
	}
	return b.withModelResolver(conversation.New(b.model, b.history.writer, key)), key, b.history.enter(key), nil
}

type turnTickers interface {
	conversation.TickerCommandStore
	HasPendingTickerEvents(context.Context, conversation.Key) (bool, error)
	PrepareTickerTurn(context.Context, conversation.Key, int) (string, func(context.Context) (int64, error), error)
	ClaimTurnInputs(context.Context, conversation.Key, int64, int) (string, error)
}

type scopedTurnTickers struct {
	*single.TextHistory
	claimed func(int64, []conversation.TickerEvent)
}

func (s scopedTurnTickers) PrepareTickerTurn(ctx context.Context, key conversation.Key, limit int) (string, func(context.Context) (int64, error), error) {
	return s.TextHistory.PrepareTickerTurn(s.claimed)(ctx, key, limit)
}

func (s scopedTurnTickers) ClaimTurnInputs(ctx context.Context, key conversation.Key, id int64, limit int) (string, error) {
	return s.ClaimTickerInputs(ctx, key, id, limit, s.claimed)
}

func withTickerClaimObserver(bound turnTickers, claimed func(int64, []conversation.TickerEvent)) turnTickers {
	switch store := bound.(type) {
	case *sqlite.ScopedFeishuTickers:
		return store.WithClaimObserver(claimed)
	case scopedTurnTickers:
		store.claimed = claimed
		return store
	}
	return bound
}

func (b bot) bindTickers(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) (turnTickers, error) {
	if b.scoped != nil {
		if err := b.scoped.Authorize(ctx, feishuIdentity(scope), key); err != nil {
			return nil, err
		}
		return scopedTurnTickers{TextHistory: b.scoped.History}, nil
	}
	bound, err := b.history.writer.BindFeishuTickers(ctx, key, scope, b.history.authorize)
	if err != nil {
		return nil, err
	}
	return bound, nil
}

func (b bot) scopedTickerSource(tryWake tryTickerWake, tryShell func(context.Context, sqlite.FeishuMapping) bool) timers.Source {
	return b.storage.WorkSource("feishu", b.cfg.AppID, b.cfg.UserOpenID, b.authorizeIdentity,
		func(ctx context.Context, candidate single.ScopedIdentity, shell bool) {
			id := candidate.Scope.ID()
			if id > 1<<31-1 {
				return
			}
			mapping := sqlite.FeishuMapping{Key: conversation.Key{ThreadID: -int(id)}, Scope: feishuScope(candidate.Identity)}
			if shell {
				tryShell(ctx, mapping)
			} else {
				tryWake(ctx, tickerWake{mapping: mapping})
			}
		})
}
