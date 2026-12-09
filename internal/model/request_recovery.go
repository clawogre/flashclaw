package model

import (
	"errors"
	"maps"

	"flashclaw/internal/conversation"
	"flashclaw/internal/vision"
)

// EncodeWithPrefixRecovery retries serialization after replacing only the
// prior-history prefix. It never retries a transport error.
func EncodeWithPrefixRecovery(encode func() ([]byte, error), recoverPrefix *func() ([]conversation.Message, error), replace func([]conversation.Message) error) ([]byte, error) {
	body, err := encode()
	if *recoverPrefix == nil || (!IsLocalImageOverflow(err) && !errors.Is(err, conversation.ErrTickerRequestRoom)) {
		return body, err
	}
	recover := *recoverPrefix
	*recoverPrefix = nil
	prefix, recoveryErr := recover()
	if recoveryErr == nil {
		recoveryErr = replace(prefix)
	}
	if recoveryErr != nil {
		if errors.Is(err, conversation.ErrTickerRequestRoom) {
			if errors.Is(recoveryErr, conversation.ErrRequestPrefixUnchanged) {
				return body, err
			}
			return nil, recoveryErr
		}
		return nil, errors.Join(err, recoveryErr)
	}
	return encode()
}

// ReplaceImageIndexes keeps image parts attached to their retained wire items.
func ReplaceImageIndexes[T any](old, replacement map[int]T, oldBoundary, newBoundary int) map[int]T {
	indexes := make(map[int]T, len(old)+len(replacement))
	maps.Copy(indexes, replacement)
	for index, value := range old {
		if index >= oldBoundary {
			indexes[newBoundary+index-oldBoundary] = value
		}
	}
	return indexes
}

// PrefixImages keeps removed images available to response echo guards.
func PrefixImages(urls map[int][]vision.ModelImage, boundary int) map[int][]vision.ModelImage {
	prefix := make(map[int][]vision.ModelImage)
	for index, value := range urls {
		if index < boundary {
			prefix[index] = value
		}
	}
	return prefix
}
