package conversation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"
)

const maxTurns = 10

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
	User      string
	Assistant string
}

// History returns the most recent turns in chronological order, oldest first.
type History interface {
	Recent(context.Context, Key, int) ([]Turn, error)
	Append(context.Context, Key, Turn) error
}

var ErrHistory = errors.New("conversation history unavailable")

// Session coordinates one conversation. Its owner calls Reply serially.
type Session struct {
	model   Model
	history History
	key     Key
}

func New(model Model, history History, key Key) *Session {
	return &Session{model: model, history: history, key: key}
}

func (s *Session) Reply(ctx context.Context, text string) (string, error) {
	text = limit(strings.TrimSpace(text))
	if text == "" {
		return "", errors.New("empty user message")
	}
	turns, err := s.history.Recent(ctx, s.key, maxTurns)
	if err != nil {
		return "", fmt.Errorf("read: %w", ErrHistory)
	}
	request := make([]Message, 0, 2*len(turns)+1)
	for _, turn := range turns {
		request = append(request, Message{Role: "user", Content: turn.User}, Message{Role: "assistant", Content: turn.Assistant})
	}
	request = append(request, Message{Role: "user", Content: text})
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
	reply, err := s.model.Complete(ctx, request)
	if err != nil {
		return "", err
	}
	reply = limit(strings.TrimSpace(reply))
	if reply == "" {
		return "", errors.New("empty model reply")
	}
	if err := s.history.Append(ctx, s.key, Turn{User: strings.Join(userInputs, "\n\n"), Assistant: reply}); err != nil {
		return "", fmt.Errorf("write: %w", ErrHistory)
	}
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
