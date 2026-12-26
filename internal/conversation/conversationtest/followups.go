// Package conversationtest provides fixtures shared by conversation callers' tests.
package conversationtest

import (
	"context"

	"flashclaw/internal/conversation"
)

func TextInputs(texts ...string) []conversation.UserInput {
	var inputs []conversation.UserInput
	for _, text := range texts {
		inputs = append(inputs, conversation.UserInput{Text: text})
	}
	return inputs
}

func TakeFollowUpTexts(ctx context.Context) ([]string, error) {
	messages, err := conversation.TakeFollowUpMessages(ctx)
	if err != nil {
		return nil, err
	}
	return texts(messages), nil
}

func PrepareTextModelRequest(ctx context.Context, maxBytes func() int, appendUser func([]string), encode, encodeBatch func() ([]byte, error), recoverRoom ...func(func() ([]byte, error)) ([]byte, error)) ([]byte, error) {
	appendMessages := func(batch []conversation.Message) error {
		appendUser(texts(batch))
		return nil
	}
	if len(recoverRoom) != 0 {
		return conversation.PrepareModelRequestWithMessages(ctx, maxBytes, appendMessages, encode, encodeBatch, recoverRoom[0])
	}
	return conversation.PrepareModelRequestWithMessages(ctx, maxBytes, appendMessages, encode, encodeBatch)
}

func texts(messages []conversation.Message) []string {
	var text []string
	for _, message := range messages {
		text = append(text, message.Content)
	}
	return text
}
