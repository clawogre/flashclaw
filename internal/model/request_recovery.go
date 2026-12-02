package model

import (
	"errors"
	"maps"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

// EncodeWithPrefixRecovery retries serialization after replacing only the
// prior-history prefix. It never retries a transport error.
func EncodeWithPrefixRecovery(encode func() ([]byte, error), recoverPrefix *func() ([]conversation.Message, error), replace func([]conversation.Message) error) ([]byte, error) {
	body, err := encode()
	var overflow *LocalImageRequestOverflow
	if *recoverPrefix == nil || !errors.As(err, &overflow) {
		return body, err
	}
	recover := *recoverPrefix
	*recoverPrefix = nil
	prefix, recoveryErr := recover()
	if recoveryErr != nil {
		return nil, errors.Join(err, recoveryErr)
	}
	if recoveryErr := replace(prefix); recoveryErr != nil {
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
