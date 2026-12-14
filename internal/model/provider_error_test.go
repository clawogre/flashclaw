package model

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderDiagnosticOmitsOnlyInlineImageURLs(t *testing.T) {
	cause := errors.New("fixture classification")
	const plain = "data:image/png;base64,AA+/BB=="
	const quoted = `"prefix\n\u0064ata:image\/png;base64,AA+\u002fBB== suffix"`
	const omitted = "[inline image omitted]"
	for _, tc := range []struct{ name, input, want string }{
		{"plain", "before " + plain + " after AA+/BB==", "before " + omitted + " after AA+/BB=="},
		{"JSON", "{\n  \"message\": " + quoted + ", \"bare\": \"AA+/BB==\"\n}", "{\n  \"message\": \"prefix\\n" + omitted + " suffix\", \"bare\": \"AA+/BB==\"\n}"},
		{"SSE", `{"message": "` + plain + ` and data:image\/png;base64,CC\/=="}`, `{"message": "` + omitted + ` and ` + omitted + `"}`},
		{"literal backslash", `{"message":"data:image\\/png;base64,AA+/BB=="}`, `{"message":"data:image\\/png;base64,AA+/BB=="}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := WithProviderDiagnostic(cause, tc.input, nil, len(tc.input))
			require.ErrorIs(t, err, cause)
			require.EqualError(t, err, "fixture classification: "+tc.want)
			original, state := ProviderOriginal(fmt.Errorf("outer: %w", err))
			require.Equal(t, ProviderOriginalComplete, state)
			require.Equal(t, tc.input, original)
		})
	}
}

func TestProviderDiagnosticDoesNotExposeIncompleteText(t *testing.T) {
	cause := errors.New("fixture classification")
	for _, tc := range []struct {
		name, body string
		readErr    error
		limit      int
		want       ProviderOriginalState
	}{
		{"empty", "", nil, 16, ProviderOriginalAbsent},
		{"interrupted", "partial", io.ErrUnexpectedEOF, 16, ProviderOriginalIncomplete},
		{"too large", "oversized", nil, 4, ProviderOriginalTooLarge},
		{"binary", "text\x00", nil, 16, ProviderOriginalNotText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := WithProviderDiagnostic(cause, tc.body, tc.readErr, tc.limit)
			require.ErrorIs(t, err, cause)
			original, state := ProviderOriginal(err)
			require.Equal(t, tc.want, state)
			require.Empty(t, original)
		})
	}
}
