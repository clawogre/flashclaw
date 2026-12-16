package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type recordingEntries struct {
	entries []string
	failOn  string
}

func (r *recordingEntries) Existing(context.Context, time.Time) (string, error) { return "", nil }
func (r *recordingEntries) Add(_ context.Context, _ time.Time, text string) (string, error) {
	if text == r.failOn {
		return "", errors.New("unavailable")
	}
	r.entries = append(r.entries, text)
	return "viking://user/default/resources/fc/fixture", nil
}
func TestPartialEntryPublication(t *testing.T) {
	day := time.Now()
	r := &recordingEntries{failOn: "B"}
	var reported []string
	record := func(uri string) { reported = append(reported, uri) }
	err := publishEntries(t.Context(), r, day, `["A","B","C"]`, record)
	require.ErrorContains(t, err, "2/3")
	require.Equal(t, []string{"A"}, r.entries)
	require.Len(t, reported, 1)
	for _, bad := range []string{`null`, `{"items":[]}`, `["uncommitted",null]`, `["uncommitted","  "]`} {
		require.Error(t, publishEntries(t.Context(), r, day, bad, record))
		require.Len(t, r.entries, 1)
	}
	require.NoError(t, publishEntries(t.Context(), r, day, `[]`, record))
	r.failOn = ""
	require.NoError(t, publishEntries(t.Context(), r, day, `["B\n\n- detail","C"]`, record))
	require.Equal(t, []string{"A", "B\n\n- detail", "C"}, r.entries)
}
