package timers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func TestPollFileLogOmitsEverySuccessfulEmptyScan(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), cancel)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx = servicelog.WithLogger(ctx, daily.Logger())
	at := time.Now()
	path := filepath.Join(dir, at.Format("060102")+".log")
	var fired int
	var lanes []int
	var fireErr error
	ops := Operations{
		Fire:    func(context.Context, time.Time, int) (int, error) { return fired, fireErr },
		Pending: func(context.Context) ([]int, error) { return lanes, nil },
	}
	var wakes []int
	wake := func(_ context.Context, lane int) { wakes = append(wakes, lane) }
	for i := range 60 {
		require.NoError(t, Poll(ctx, ops, at.Add(time.Duration(i)*time.Second), wake))
	}
	empty, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Empty(t, empty, "do not log empty polls or an aggregate")
	require.Empty(t, wakes)
	fired, lanes = 1, []int{0}
	require.NoError(t, Poll(ctx, ops, at, wake))
	fired, lanes, fireErr = 0, nil, errors.New("synthetic fire failure")
	require.ErrorIs(t, Poll(ctx, ops, at, wake), fireErr)
	require.Equal(t, []int{0}, wakes)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], `"fired":1`)
	assert.Contains(t, lines[0], `"pending_lanes":[0]`)
	assert.Contains(t, lines[1], `"fire_error":"synthetic fire failure"`)
}
