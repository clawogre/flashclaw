package conversation

import "context"

func takeTextFollowUps(ctx context.Context) ([]string, error) {
	messages, err := TakeFollowUpMessages(ctx)
	if err != nil {
		return nil, err
	}
	return followUpTestTexts(messages), nil
}

func prepareTextModelRequest(ctx context.Context, maxBytes func() int, appendUser func([]string), encode, encodeBatch func() ([]byte, error)) ([]byte, error) {
	return PrepareModelRequestWithMessages(ctx, maxBytes, func(batch []Message) error {
		appendUser(followUpTestTexts(batch))
		return nil
	}, encode, encodeBatch)
}

func followUpTestTexts(messages []Message) []string {
	var texts []string
	for _, message := range messages {
		texts = append(texts, message.Content)
	}
	return texts
}
