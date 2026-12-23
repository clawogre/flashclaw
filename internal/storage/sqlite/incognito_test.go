package sqlite

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPromptLookupFailureKeepsQueueHead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		checked := make(chan string, 4)
		fail := errors.New("temporary read error")
		items := make(chan string, 2)
		items <- "A"
		items <- "B"
		close(items)
		done := make(chan error, 1)
		go func() {
			for item := range items {
				first := true
				err := awaitPromptSelection(ctx, nil, func() error {
					if item == "A" && first {
						first = false
						checked <- "A failed"
						return fail
					}
					checked <- item
					return nil
				})
				if err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		require.NoError(t, <-done)
		close(checked)
		var order []string
		for item := range checked {
			order = append(order, item)
		}
		assert.Equal(t, []string{"A failed", "A", "B"}, order)

		ctx, cancelWait := context.WithCancel(ctx)
		defer cancelWait()
		go func() { done <- awaitPromptSelection(ctx, nil, func() error { return fail }) }()
		synctest.Wait()
		cancelWait()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}
