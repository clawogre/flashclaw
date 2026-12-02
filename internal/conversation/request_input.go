package conversation

import "context"

// PrepareModelRequest appends newly available inputs in priority order before
// an inference request. The provider owns the user-role encoding and enforces
// its request size limit. Event sources receive the remaining encoded budget.
func PrepareModelRequest(ctx context.Context, maxBytes func() int, appendUser func([]string), encode func() ([]byte, error)) ([]byte, error) {
	followUps, err := TakeFollowUps(ctx)
	if err != nil {
		return nil, err
	}
	appendUser(followUps)
	body, err := encode()
	if err != nil {
		return nil, err
	}
	for _, take := range [...]func(context.Context, int) (string, error){TakeTickerInput, TakeShellCompletionInput} {
		input, err := take(ctx, maxBytes()-len(body))
		if err != nil {
			return nil, err
		}
		if input == "" {
			continue
		}
		appendUser([]string{input})
		body, err = encode()
		if err != nil {
			return nil, err
		}
	}
	return body, nil
}
