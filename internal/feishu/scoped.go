package feishu

import (
	"context"
	"math"
	"regexp"
	"slices"
	"time"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/timers"
)

type feishuScope struct {
	AppID, UserOpenID, ChatID, ChatKind string
}

type feishuMapping struct {
	Key   conversation.Key
	Scope feishuScope
}

var (
	scopeAppID  = regexp.MustCompile(`^cli_[A-Za-z0-9]{1,64}$`)
	scopeUserID = regexp.MustCompile(`^ou_[A-Za-z0-9]{1,64}$`)
)

func (m feishuMapping) Valid() bool {
	s := m.Scope
	return m.Key.ChatID == 0 && m.Key.ThreadID < 0 && m.Key.ThreadID >= -math.MaxInt32 &&
		scopeAppID.MatchString(s.AppID) && scopeUserID.MatchString(s.UserOpenID) && chatID.MatchString(s.ChatID) &&
		(s.ChatKind == "p2p" || s.ChatKind == "group")
}

func allowsScope(cfg config.Feishu, scope feishuScope) bool {
	return scope.AppID == cfg.AppID && scope.UserOpenID == cfg.UserOpenID &&
		(scope.ChatKind == "p2p" || scope.ChatKind == "group" && slices.Contains(cfg.GroupChatIDs, scope.ChatID))
}

func feishuIdentity(scope feishuScope) single.Identity {
	kind := scope.ChatKind
	if kind == "p2p" {
		kind = "private"
	}
	return single.Identity{Channel: "feishu", Connector: scope.AppID, Principal: scope.UserOpenID,
		ChatKind: kind, Chat: scope.ChatID, Thread: "root"}
}

func scopeFromIdentity(identity single.Identity) feishuScope {
	kind := identity.ChatKind
	if kind == "private" {
		kind = "p2p"
	}
	return feishuScope{AppID: identity.Connector, UserOpenID: identity.Principal, ChatID: identity.Chat, ChatKind: kind}
}

func (b bot) authorizes(scope feishuScope) bool {
	return allowsScope(b.cfg, scope) && chatID.MatchString(scope.ChatID) &&
		(scope.ChatKind != "p2p" || !slices.Contains(b.cfg.GroupChatIDs, scope.ChatID))
}

func (b bot) authorizeIdentity(ctx context.Context, identity single.Identity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	scope := scopeFromIdentity(identity)
	if identity != feishuIdentity(scope) || !b.authorizes(scope) {
		return single.ErrNotFound
	}
	return nil
}

func (b *bot) bindSession(ctx context.Context, scope feishuScope, existing bool) (*conversation.Session, conversation.Key, func(), error) {
	if !b.authorizes(scope) {
		return nil, conversation.Key{}, nil, single.ErrNotFound
	}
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

func (b bot) bindTickers(ctx context.Context, key conversation.Key, scope feishuScope) (*scopedTurnTickers, error) {
	if err := b.scoped.Authorize(ctx, feishuIdentity(scope), key); err != nil {
		return nil, err
	}
	return &scopedTurnTickers{TextHistory: b.scoped.History}, nil
}

func (b bot) scopedTickerSource(tryWake tryTickerWake, tryShell func(context.Context, feishuMapping) bool) timers.Source {
	source := b.storage.WorkSource("feishu", b.cfg.AppID, b.cfg.UserOpenID, b.authorizeIdentity,
		func(ctx context.Context, candidate single.ScopedIdentity, shell bool) {
			id := candidate.Scope.ID()
			if id > math.MaxInt32 {
				return
			}
			mapping := feishuMapping{Key: conversation.Key{ThreadID: -int(id)}, Scope: scopeFromIdentity(candidate.Identity)}
			if shell {
				if tryShell != nil {
					tryShell(ctx, mapping)
				}
			} else if tryWake != nil {
				tryWake(ctx, tickerWake{mapping: mapping})
			}
		})
	discover := source.Discover
	source.Discover = func(ctx context.Context, now time.Time, cursor int64) ([]timers.Target, int64, error) {
		targets, next, err := discover(ctx, now, cursor)
		// Revisit existing conversations as their timers become due or their lanes free up.
		if err == nil && cursor != 0 && next == cursor {
			return discover(ctx, now, 0)
		}
		return targets, next, err
	}
	return source
}
