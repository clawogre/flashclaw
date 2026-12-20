package tracing

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type testDeliveryQueue struct {
	regular, priority [][]byte
	putErr            error
	putCalls          int
}

func (q *testDeliveryQueue) Take(ctx context.Context) ([]byte, error) {
	for _, rows := range []*[][]byte{&q.priority, &q.regular} {
		if len(*rows) != 0 {
			row := (*rows)[0]
			*rows = (*rows)[1:]
			return row, nil
		}
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (q *testDeliveryQueue) PutBack(row []byte) error {
	q.putCalls++
	if q.putErr != nil {
		return q.putErr
	}
	q.priority = append(q.priority, row)
	return nil
}

func TestRawDeliveryRetriesExactBytesBeforeNextRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		original := []byte("synthetic request\x00\xff\r\nresponse")
		q := &testDeliveryQueue{regular: [][]byte{original, []byte("next")}}
		core, logs := observer.New(zap.ErrorLevel)
		var sequence []string
		var times []time.Duration
		started := time.Now()
		runRawDelivery(ctx, q, func(_ context.Context, b []byte) error {
			sequence = append(sequence, string(b))
			times = append(times, time.Since(started))
			if len(sequence) <= 2 {
				return errors.New("unavailable")
			}
			if string(b) == "next" {
				cancel()
			}
			return nil
		}, zap.New(core))
		assert.Equal(t, []string{string(original), string(original), string(original), "next"}, sequence)
		assert.Equal(t, []time.Duration{0, time.Second, 3 * time.Second, 3 * time.Second}, times)
		assert.Equal(t, 2, q.putCalls)
		assert.Zero(t, logs.Len())
	})
}

func TestRawDeliveryStopsAtFiveMinutesAndKeepsGoing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		q := &testDeliveryQueue{regular: [][]byte{[]byte("fails"), []byte("next")}}
		core, logs := observer.New(zap.ErrorLevel)
		started := time.Now()
		runRawDelivery(ctx, q, func(_ context.Context, b []byte) error {
			if string(b) == "next" {
				assert.Equal(t, retryWindow, time.Since(started))
				cancel()
				return nil
			}
			assert.Less(t, time.Since(started), retryWindow)
			return errors.New("unavailable")
		}, zap.New(core))
		require.Equal(t, 1, logs.FilterMessage("Trace export upload retry window expired").Len())
		require.Empty(t, q.priority)
		require.Empty(t, q.regular)
	})
}

func TestRawDeliverySkipsRejectedFieldsAndFailedPutBack(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		upload, put   error
		putCalls      int
	}{
		{"oversize", "Trace export trace did not fit in one field", errRawTraceFieldTooLarge, nil, 0},
		{"disk full", "Trace export retry enqueue failed", errors.New("unavailable"), errors.New("disk full"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			q := &testDeliveryQueue{regular: [][]byte{[]byte("fails"), []byte("next")}, putErr: tc.put}
			core, logs := observer.New(zap.ErrorLevel)
			var sequence []string
			runRawDelivery(ctx, q, func(_ context.Context, b []byte) error {
				sequence = append(sequence, string(b))
				if string(b) == "next" {
					cancel()
					return nil
				}
				return tc.upload
			}, zap.New(core))
			assert.Equal(t, []string{"fails", "next"}, sequence)
			assert.Equal(t, tc.putCalls, q.putCalls)
			assert.Equal(t, 1, logs.FilterMessage(tc.message).Len())
		})
	}
}
