package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/vision"
)

type failingImageLookup struct {
	vision.Storage
	cause error
	calls int
}

func (s *failingImageLookup) Get(context.Context, string) (vision.Image, error) {
	s.calls++
	return vision.Image{}, fmt.Errorf("fixture-private-path: %w", s.cause)
}

func TestGetImageReturnsRecoverableToolErrors(t *testing.T) {
	id := strings.Repeat("a", 40) + ".jpg"
	valid := fmt.Sprintf(`{"image_id":%q}`, id)
	for _, tc := range []struct {
		name, args, output string
		failure, terminal  error
		calls              int
	}{
		{name: "malformed JSON", args: "{", output: "expected a JSON object with a string image_id"},
		{name: "local path reference", args: `{"image_id":"image://gen_t3.jpg"}`, output: "for a local file call import_image first"},
		{name: "missing", args: valid, failure: vision.ErrImageNotFound, output: id, calls: 1},
		{name: "unavailable", args: valid, failure: errors.New("fixture-private-error"), output: vision.ErrImageStoreUnavailable.Error(), calls: 1},
		{name: "canceled", args: valid, failure: context.Canceled, terminal: context.Canceled, output: context.Canceled.Error(), calls: 1},
		{name: "deadline", args: valid, failure: context.DeadlineExceeded, terminal: context.DeadlineExceeded, output: context.DeadlineExceeded.Error(), calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &failingImageLookup{cause: tc.failure}
			result := retrieveImage(t.Context(), store, tc.args)
			if tc.terminal == nil {
				require.NoError(t, result.Err)
			} else {
				require.ErrorIs(t, result.Err, tc.terminal)
			}
			require.Nil(t, result.Image)
			require.Contains(t, result.Output, tc.output)
			require.NotContains(t, result.Output, "fixture-private")
			require.Equal(t, tc.calls, store.calls)
		})
	}
}
