package conversation

import (
	"context"
	"errors"
	"slices"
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

// Session stores recent successful turns. Its owner calls Reply serially.
type Session struct {
	model   Model
	history []Message
}

func New(model Model) *Session { return &Session{model: model} }

func (s *Session) Reply(ctx context.Context, text string) (string, error) {
	user := Message{Role: "user", Content: limit(strings.TrimSpace(text))}
	if user.Content == "" {
		return "", errors.New("empty user message")
	}
	request := append(slices.Clone(s.history), user)
	reply, err := s.model.Complete(ctx, request)
	if err != nil {
		return "", err
	}
	reply = limit(strings.TrimSpace(reply))
	if reply == "" {
		return "", errors.New("empty model reply")
	}
	s.history = append(s.history, user, Message{Role: "assistant", Content: reply})
	if len(s.history) > 2*maxTurns {
		n := copy(s.history, s.history[len(s.history)-2*maxTurns:])
		clear(s.history[n:])
		s.history = s.history[:n]
	}
	return reply, nil
}

// Keep the reply within Telegram's limit even for non-BMP characters.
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
