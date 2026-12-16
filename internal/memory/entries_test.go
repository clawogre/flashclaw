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
	run := func(response string) error {
		entries, err := decodeEntries(response)
		if err != nil {
			return err
		}
		return publishEntries(t.Context(), r, day, entries, record)
	}
	err := run(`["A","B","C"]`)
	require.ErrorContains(t, err, "2/3")
	require.Equal(t, []string{"A"}, r.entries)
	require.Len(t, reported, 1)
	for _, bad := range []string{`null`, `{"items":[]}`, `["uncommitted",null]`, `["uncommitted","  "]`} {
		require.Error(t, run(bad))
		require.Len(t, r.entries, 1)
	}
	require.NoError(t, run(`[]`))
	r.failOn = ""
	require.NoError(t, run(`["B\n\n- detail","C"]`))
	require.Equal(t, []string{"A", "B\n\n- detail", "C"}, r.entries)
}
