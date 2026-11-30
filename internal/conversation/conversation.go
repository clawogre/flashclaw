package conversation

import (
	"context"
	"errors"
	"strings"
	"unicode/utf16"

	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

const maxTextUnits = 4096

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type Model interface {
	Complete(context.Context, []Message) (string, error)
}

type Key struct {
	ChatID   int64
	ThreadID int
}

type Turn struct {
	User      string `json:"user"`
	Assistant string `json:"assistant"`
}

var ErrHistory = errors.New("conversation history unavailable")

// Session coordinates one conversation. Calls for the same key are serial.
type Session struct {
	model Model
	store ContextStore
	key   Key
}

func New(model Model, store ContextStore, key Key) *Session {
	return &Session{model: model, store: store, key: key}
}

func (s *Session) Reply(ctx context.Context, text string) (string, error) {
	return s.ReplyWithModelContext(ctx, text, nil)
}

// ReplyWithModelContext binds turn capabilities only during the normal model
// completion, after history persistence and any automatic compaction.
func (s *Session) ReplyWithModelContext(ctx context.Context, text string, prepare func(context.Context) context.Context) (reply string, err error) {
	ctx, turn := tracing.StartTurn(ctx, "conversation.reply", "")
	defer func() { turn.End(err) }()
	text = limit(strings.TrimSpace(text))
	if text == "" {
		return "", errors.New("empty user message")
	}
	id, err := s.store.BeginTurn(ctx, s.key, text)
	if err != nil {
		tracing.Persistence(ctx, "history.begin", "failed")
		return "", &sessionError{ErrHistory, "begin turn", err}
	}
	tracing.Persistence(ctx, "history.begin", "saved")

	request, err := s.replyMessages(ctx, id, text)
	if err != nil {
		return "", err
	}
	reply, err = s.complete(s.withPersistedFollowUps(ctx, id), request, prepare)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	reply = limit(strings.TrimSpace(reply))
	if reply == "" {
		return "", errors.New("empty model reply")
	}
	if err := s.store.FinishTurn(ctx, s.key, id, reply); err != nil {
		tracing.Persistence(ctx, "history.finish", "failed")
		return "", &sessionError{ErrHistory, "finish turn", err}
	}
	tracing.Persistence(ctx, "history.finish", "saved")
	return reply, nil
}

func (s *Session) complete(ctx context.Context, request []Message, prepare func(context.Context) context.Context) (string, error) {
	if prepare != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		ctx = prepare(ctx)
	}
	return s.model.Complete(ctx, request)
}

// Telegram and CLI turns use the same UTF-16 limit for each input and the reply.
func limit(text string) string {
	units, ellipsis := 0, 0
	for i, r := range text {
		units += utf16.RuneLen(r)
		if units == maxTextUnits {
			ellipsis = i
		}
		if units > maxTextUnits {
			if ellipsis == 0 {
				ellipsis = i
			}
			return text[:ellipsis] + "…"
		}
	}
	return text
}
