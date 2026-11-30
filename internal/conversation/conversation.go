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

// Session coordinates one conversation. Its owner calls its methods serially.
type Session struct {
	model Model
	store ContextStore
	key   Key
}

func New(model Model, store ContextStore, key Key) *Session {
	return &Session{model: model, store: store, key: key}
}

func (s *Session) Reply(ctx context.Context, text string) (reply string, err error) {
	ctx, turn := tracing.StartTurn(ctx, "conversation.reply", "")
	defer func() { turn.End(err) }()
	text = limit(strings.TrimSpace(text))
	if text == "" {
		return "", errors.New("empty user message")
	}
	request, err := s.replyMessages(ctx, text)
	if err != nil {
		return "", err
	}
	userInputs := []string{text}
	if _, ok := ctx.Value(followUpKey{}).(func() []string); ok {
		sourceCtx := ctx
		ctx = WithFollowUpSource(ctx, func() []string {
			var batch []string
			for _, raw := range TakeFollowUps(sourceCtx) {
				if message := limit(strings.TrimSpace(raw)); message != "" {
					batch = append(batch, message)
				}
			}
			userInputs = append(userInputs, batch...)
			return batch
		})
	}
	reply, err = s.model.Complete(ctx, request)
	if err != nil {
		return "", err
	}
	reply = limit(strings.TrimSpace(reply))
	if reply == "" {
		return "", errors.New("empty model reply")
	}
	if err := s.store.Append(ctx, s.key, Turn{User: strings.Join(userInputs, "\n\n"), Assistant: reply}); err != nil {
		tracing.Persistence(ctx, "history.append", "failed")
		return "", &sessionError{ErrHistory, "write turn", err}
	}
	tracing.Persistence(ctx, "history.append", "saved")
	return reply, nil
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
