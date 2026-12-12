package timers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func TestScheduledPollFileLogIdentifiesConcurrentTargets(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	var workers sync.WaitGroup
	for i, source := range []string{"telegram", "feishu", "empty"} {
		workers.Go(func() {
			target := Target{ID: int64(i + 10), Wake: func(context.Context, int) {}, Open: func(context.Context) (Operations, error) {
				return Operations{Pending: func(context.Context) ([]int, error) {
					if source == "empty" {
						return nil, nil
					}
					return []int{0}, nil
				}}, nil
			}}
			runPass(ctx, time.Time{}, zap.NewNop(), source, pass{target: target, active: true}, true)
		})
	}
	workers.Wait()
	raw, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, lines, 2)
	got := make(map[int64]string)
	for _, line := range lines {
		var row struct {
			ID     int64  `json:"target_id"`
			Source string `json:"work_source"`
			Lanes  []int  `json:"pending_lanes"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		assert.Equal(t, []int{0}, row.Lanes)
		got[row.ID] = row.Source
	}
	assert.Equal(t, map[int64]string{10: "telegram", 11: "feishu"}, got)
}
